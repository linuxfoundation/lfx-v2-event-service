// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package confirmation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

const (
	eventUID     = "lfx-event"
	cventEventID = "e1e2e3e4-0000-4000-8000-000000000001"
	attendeeID   = "a1b2c3d4-0000-4000-8000-000000000001"
	contactID    = "c1c2c3c4-0000-4000-8000-000000000001"
	confirmation = "CONF-98765"
	address      = "jane.canary@example.com"
	firstName    = "Janecanary"
	myEvents     = "https://app.example.org/my-events"
)

// fakeCvent answers the sender's reads.
type fakeCvent struct {
	mu       sync.Mutex
	event    cvent.Event
	contact  cvent.Contact
	attendee cvent.Attendee
	// answerID, when set, is the ID the attendee is returned with.
	answerID string
	// during, when set, runs as the contact is read.
	during func()
	err    error
	reads  int
}

func newCvent() *fakeCvent {
	return &fakeCvent{
		event: cvent.Event{ID: cventEventID, Name: "Open Source Summit", StartDate: "2027-02-02T14:00:00.000Z",
			EndDate: "2027-02-04T22:00:00.000Z", Timezone: "America/New_York",
			Venue: cvent.Venue{Name: "Convention Center", Address1: "1 Main St", City: "Denver"}},
		contact: cvent.Contact{ID: contactID, Email: address},
		attendee: cvent.Attendee{ID: attendeeID, EventID: cventEventID, ContactID: contactID, Status: "Accepted",
			AdmissionItemName: "General Admission", RegistrationTypeName: "Attendee", FirstName: firstName,
			ConfirmationNumber: confirmation},
	}
}

func (c *fakeCvent) read() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	return c.err
}

func (c *fakeCvent) GetEvent(_ context.Context, id string) (*cvent.Event, error) {
	if err := c.read(); err != nil {
		return nil, err
	}
	if id != c.event.ID {
		return nil, errors.New("unknown event")
	}
	e := c.event
	return &e, nil
}

func (c *fakeCvent) GetContact(_ context.Context, id string) (*cvent.Contact, error) {
	if err := c.read(); err != nil {
		return nil, err
	}
	if c.during != nil {
		c.during()
	}
	if id != c.contact.ID {
		return nil, errors.New("unknown contact")
	}
	v := c.contact
	return &v, nil
}

func (c *fakeCvent) GetAttendee(_ context.Context, id string) (*cvent.Attendee, error) {
	if err := c.read(); err != nil {
		return nil, err
	}
	if id != c.attendee.ID {
		return nil, errors.New("unknown attendee")
	}
	a := c.attendee
	if c.answerID != "" {
		a.ID = c.answerID
	}
	return &a, nil
}

// fakeMailer records sends and answers them with scripted IDs and errors,
// then success.
type fakeMailer struct {
	mu       sync.Mutex
	messages []Message
	errs     []error
	ids      []string
}

func (m *fakeMailer) Send(_ context.Context, msg Message) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.messages = append(m.messages, msg)
	id, err := "email-1", error(nil)
	if len(m.ids) > 0 {
		id, m.ids = m.ids[0], m.ids[1:]
	}
	if len(m.errs) > 0 {
		err, m.errs = m.errs[0], m.errs[1:]
	}
	if err != nil {
		return "", err
	}
	return id, nil
}

func (m *fakeMailer) sent() []Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Message(nil), m.messages...)
}

type harness struct {
	store  *attempts.Store
	cvent  *fakeCvent
	mailer *fakeMailer
	s      *Sender
	kv     jetstream.KeyValue
	reader *sdkmetric.ManualReader
	// skew moves the clock ahead of the real time.
	skew atomic.Int64
	keys int
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	srv, err := server.NewServer(&server.Options{
		Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true,
		JetStream: true, StoreDir: t.TempDir(),
	})
	require.NoError(t, err)
	go srv.Start()
	require.True(t, srv.ReadyForConnections(5*time.Second))
	t.Cleanup(srv.Shutdown)
	nc, err := nats.Connect(srv.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	ctx := context.Background()
	kv, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "registrations"})
	require.NoError(t, err)

	h := &harness{kv: kv, cvent: newCvent(), mailer: &fakeMailer{}, reader: sdkmetric.NewManualReader()}
	now := func() time.Time { return time.Now().Add(time.Duration(h.skew.Load())) }
	h.store, err = attempts.Open(ctx, js, "registrations", []byte("0123456789abcdef0123456789abcdef"),
		attempts.WithClock(now), attempts.WithConfirmationEmails())
	require.NoError(t, err)
	h.s = New(h.store, h.cvent, h.mailer,
		Config{From: "events@lfx.example.org", FromName: "LFX Events", ReplyTo: "help@example.org", MyEventsURL: myEvents},
		WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(h.reader))), WithClock(now))
	return h
}

func (h *harness) advance(d time.Duration) { h.skew.Add(int64(d)) }

// confirmed records a registration made here and confirmed in Cvent.
func (h *harness) confirmed(t *testing.T) *attempts.Attempt {
	t.Helper()
	return h.register(t, "", "")
}

// register records a confirmed registration, by someone else when
// registeredBy is set.
func (h *harness) register(t *testing.T, registeredBy, registrarEmail string) *attempts.Attempt {
	t.Helper()
	ctx := context.Background()
	h.keys++
	c, err := h.store.Claim(ctx, attempts.Request{Principal: fmt.Sprintf("jdoe-%d", h.keys), EventUID: eventUID,
		RegisteredBy: registeredBy, RegistrarEmail: registrarEmail,
		IdempotencyKey: "key-1", RegistrationTypeID: "type-1", AdmissionItemID: "item-1", FormRevision: "rev-1"})
	require.NoError(t, err)
	_, err = h.store.RecordContact(ctx, c.Attempt.UID, c.LeaseToken, contactID)
	require.NoError(t, err)
	_, err = h.store.MarkCreating(ctx, c.Attempt.UID, c.LeaseToken)
	require.NoError(t, err)
	_, err = h.store.MarkAwaiting(ctx, c.Attempt.UID, attendeeID)
	require.NoError(t, err)
	a, err := h.store.Confirm(ctx, c.Attempt.UID, confirmation)
	require.NoError(t, err)
	return a
}

func (h *harness) run(t *testing.T) {
	t.Helper()
	require.NoError(t, h.s.SendPending(context.Background()))
}

// progress returns the attempt's email progress.
func (h *harness) progress(t *testing.T, uid string) attempts.Progress {
	t.Helper()
	a, err := h.store.Get(context.Background(), uid)
	require.NoError(t, err)
	return a.Progress
}

func (h *harness) owed(t *testing.T) []string {
	t.Helper()
	uids, err := h.store.ToEmail(context.Background())
	require.NoError(t, err)
	return uids
}

// counts returns MetricEmails by outcome.
func (h *harness) counts(t *testing.T) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, h.reader.Collect(context.Background(), &rm))
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != MetricEmails {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				v, _ := dp.Attributes.Value(attribute.Key("outcome"))
				out[v.AsString()] += dp.Value
			}
		}
	}
	return out
}

// captureLogs sends the default logger to a buffer for the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func TestAConfirmedRegistrationIsEmailedOnce(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)

	h.run(t)

	sent := h.mailer.sent()
	require.Len(t, sent, 1)
	m := sent[0]
	assert.Equal(t, address, m.To, "the address is read from the Cvent contact")
	assert.Equal(t, "events@lfx.example.org", m.From)
	assert.Equal(t, "LFX Events", m.FromName)
	assert.Equal(t, "help@example.org", m.ReplyTo)
	assert.Equal(t, "Your registration for Open Source Summit is confirmed", m.Subject)
	for _, want := range []string{"Hi " + firstName, "Open Source Summit", "Tuesday, February 2, 2027 – Thursday, February 4, 2027",
		"Convention Center", "1 Main St", "Denver", "Attendee", confirmation, myEvents} {
		assert.Contains(t, m.Text, want)
		assert.Contains(t, m.HTML, want)
	}
	assert.Contains(t, m.HTML, `href="`+myEvents+`"`)
	assert.NotContains(t, m.Text, "General Admission", "the ticket picked is named, not its admission item")
	p := h.progress(t, a.UID)
	assert.Equal(t, attempts.EmailSent, p.EmailResult)
	assert.Empty(t, h.owed(t))
	assert.Equal(t, map[string]int64{"sent": 1}, h.counts(t))

	h.advance(time.Hour)
	h.run(t)
	assert.Len(t, h.mailer.sent(), 1, "never sent twice")
}

func TestTheEmailEscapesWhatCventReturns(t *testing.T) {
	h := newHarness(t)
	h.cvent.event.Name = "<script>alert(1)</script>\r\nBcc: x@example.com"
	h.confirmed(t)

	h.run(t)

	m := h.mailer.sent()[0]
	assert.NotContains(t, m.HTML, "<script>")
	assert.Contains(t, m.HTML, "&lt;script&gt;")
	assert.NotContains(t, m.Subject, "\n", "a name cannot add a header")
	assert.NotContains(t, m.Subject, "\r")
}

func TestTheEmailLeavesOutWhatCventDoesNotHave(t *testing.T) {
	h := newHarness(t)
	h.cvent.event.Venue = cvent.Venue{}
	h.cvent.event.StartDate = ""
	h.cvent.attendee.FirstName = ""
	h.cvent.attendee.RegistrationTypeName = ""
	h.confirmed(t)

	h.run(t)

	m := h.mailer.sent()[0]
	for _, body := range []string{m.Text, m.HTML} {
		assert.Contains(t, body, "Hello,")
		assert.NotContains(t, body, "Venue")
		assert.NotContains(t, body, "Dates")
		assert.Contains(t, body, "General Admission", "the admission item names a ticket whose registration type has no name")
	}
}

func TestASuppressedEmailIsNotSentAgain(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	h.mailer.ids = []string{""}

	h.run(t)
	h.advance(time.Hour)
	h.run(t)

	assert.Len(t, h.mailer.sent(), 1)
	assert.Equal(t, attempts.EmailSuppressed, h.progress(t, a.UID).EmailResult)
	assert.Equal(t, map[string]int64{"suppressed": 1}, h.counts(t))
}

func TestAnEmailKnownNotSentIsSentAgain(t *testing.T) {
	for name, err := range map[string]error{
		"refused":       fmt.Errorf("%w: sending throttled", ErrRefused),
		"not delivered": ErrNotDelivered,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			a := h.confirmed(t)
			h.mailer.errs = []error{err}

			h.run(t)
			p := h.progress(t, a.UID)
			assert.False(t, p.EmailUnsure, "known not sent")
			assert.Empty(t, p.EmailResult)
			h.run(t)
			assert.Len(t, h.mailer.sent(), 1, "not before its retry")

			h.advance(firstRetry)
			h.run(t)

			assert.Len(t, h.mailer.sent(), 2)
			assert.Equal(t, attempts.EmailSent, h.progress(t, a.UID).EmailResult)
			assert.Equal(t, map[string]int64{"retried": 1, "sent": 1}, h.counts(t))
		})
	}
}

func TestAnEmailThatMayHaveBeenSentIsNeverSentAgain(t *testing.T) {
	for name, err := range map[string]error{
		"no reply":           context.DeadlineExceeded,
		"a delivery error":   errors.New("send email: email delivery failed"),
		"an unknown refusal": errors.New("send email: internal error"),
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			logs := captureLogs(t)
			a := h.confirmed(t)
			h.mailer.errs = []error{err}

			h.run(t)
			h.advance(maxRetryWait)
			h.run(t)

			assert.Len(t, h.mailer.sent(), 1)
			assert.Equal(t, attempts.EmailUnknown, h.progress(t, a.UID).EmailResult)
			assert.Empty(t, h.owed(t))
			assert.Equal(t, map[string]int64{"unknown": 1}, h.counts(t))
			assert.Contains(t, logs.String(), "needs attention")
		})
	}
}

func TestAnEmailWhoseSendWasCutShortIsNeverSentAgain(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	// A replica claimed it and stopped before recording anything.
	_, ok, err := h.store.ClaimEmail(context.Background(), a.UID)
	require.NoError(t, err)
	require.True(t, ok)

	h.advance(attempts.EmailLease)
	h.run(t)

	assert.Empty(t, h.mailer.sent())
	assert.Zero(t, h.cvent.reads)
	assert.Equal(t, attempts.EmailUnknown, h.progress(t, a.UID).EmailResult)
}

func TestAnEmailIsNotSentWhileCventCannotConfirmTheRegistration(t *testing.T) {
	tests := map[string]func(c *fakeCvent){
		"Cvent unavailable": func(c *fakeCvent) { c.err = errors.New("cvent down") },
		"not accepted":      func(c *fakeCvent) { c.attendee.Status = "Cancelled" },
		"another attendee":  func(c *fakeCvent) { c.answerID = "a1b2c3d4-0000-4000-8000-000000000002" },
		"no contact":        func(c *fakeCvent) { c.attendee.ContactID = "" },
		"another person": func(c *fakeCvent) {
			// Cvent moved the attendee to someone it can read.
			c.attendee.ContactID = "c1c2c3c4-0000-4000-8000-000000000002"
			c.contact.ID = c.attendee.ContactID
		},
		"no event":             func(c *fakeCvent) { c.attendee.EventID = "" },
		"no address":           func(c *fakeCvent) { c.contact.Email = "" },
		"the contact is gone":  func(c *fakeCvent) { c.contact.ID = "other" },
		"the event is unknown": func(c *fakeCvent) { c.event.ID = "other" },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			a := h.confirmed(t)
			change(h.cvent)

			h.run(t)

			assert.Empty(t, h.mailer.sent())
			p := h.progress(t, a.UID)
			assert.False(t, p.EmailUnsure)
			assert.Empty(t, p.EmailResult)
			assert.Equal(t, []string{a.UID}, h.owed(t))
			assert.Equal(t, map[string]int64{"retried": 1}, h.counts(t))
		})
	}
}

func TestAnEmailFoundLateIsStillSent(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)

	h.advance(72 * time.Hour)
	h.run(t)

	assert.Len(t, h.mailer.sent(), 1, "a mark restored late by the retention scan still sends")
	assert.Equal(t, attempts.EmailSent, h.progress(t, a.UID).EmailResult)
}

func TestAnEmailIsGivenUpAfterItsTries(t *testing.T) {
	h := newHarness(t)
	logs := captureLogs(t)
	a := h.confirmed(t)
	h.cvent.err = errors.New("cvent down")

	for range maxTries {
		h.run(t)
		h.advance(maxRetryWait)
	}
	assert.Empty(t, h.progress(t, a.UID).EmailResult, "still tried up to its last try")
	h.run(t)

	assert.Equal(t, attempts.EmailFailed, h.progress(t, a.UID).EmailResult)
	assert.Empty(t, h.owed(t))
	assert.Equal(t, map[string]int64{"retried": maxTries, "failed": 1}, h.counts(t))
	assert.Contains(t, logs.String(), "needs attention")
}

func TestTheRetryWaitGrowsUpToItsBound(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	h.cvent.err = errors.New("cvent down")
	var waits []time.Duration
	for range 9 {
		before := time.Now().Add(time.Duration(h.skew.Load()))
		h.run(t)
		p := h.progress(t, a.UID)
		waits = append(waits, p.EmailExpires.Sub(before).Round(time.Minute))
		h.advance(p.EmailExpires.Sub(before) + time.Second)
	}
	assert.Equal(t, []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
		16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour, time.Hour}, waits)
}

func TestACancelledRegistrationIsNotEmailed(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	_, err := h.store.MarkCancelled(context.Background(), a.UID)
	require.NoError(t, err)

	h.run(t)

	assert.Empty(t, h.mailer.sent())
	assert.Empty(t, h.owed(t))
}

func TestTheEmailNamesNoOneInTheLogs(t *testing.T) {
	h := newHarness(t)
	logs := captureLogs(t)
	h.confirmed(t)
	h.mailer.errs = []error{fmt.Errorf("%w: from address domain not allowed", ErrRefused)}

	for range 3 {
		h.run(t)
		h.advance(maxRetryWait)
	}

	require.Len(t, h.mailer.sent(), 2)
	out := logs.String()
	assert.Contains(t, out, "confirmation email sent")
	for _, secret := range []string{address, firstName, confirmation, "Open Source Summit"} {
		assert.NotContains(t, out, secret)
	}
}

func TestRunSendsUntilItsContextEnds(t *testing.T) {
	h := newHarness(t)
	h.confirmed(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.s.Run(ctx); close(done) }()
	require.Eventually(t, func() bool { return len(h.mailer.sent()) == 1 }, 5*time.Second, 10*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
}

func TestEventDates(t *testing.T) {
	tests := []struct {
		name  string
		event cvent.Event
		want  string
	}{
		{name: "one day", event: cvent.Event{StartDate: "2027-02-02T14:00:00Z", EndDate: "2027-02-02T22:00:00Z",
			Timezone: "America/New_York"}, want: "Tuesday, February 2, 2027"},
		{name: "in the event's time zone", event: cvent.Event{StartDate: "2027-02-03T03:00:00Z",
			EndDate: "2027-02-03T04:00:00Z", Timezone: "America/Los_Angeles"}, want: "Tuesday, February 2, 2027"},
		{name: "several days", event: cvent.Event{StartDate: "2027-02-02T14:00:00Z", EndDate: "2027-02-03T14:00:00Z"},
			want: "Tuesday, February 2, 2027 – Wednesday, February 3, 2027"},
		{name: "an unknown time zone is UTC", event: cvent.Event{StartDate: "2027-02-03T03:00:00Z",
			Timezone: "Nowhere/Else"}, want: "Wednesday, February 3, 2027"},
		{name: "no readable end", event: cvent.Event{StartDate: "2027-02-03T03:00:00Z", EndDate: "soon"},
			want: "Wednesday, February 3, 2027"},
		{name: "an end before the start", event: cvent.Event{StartDate: "2027-02-03T03:00:00Z",
			EndDate: "2027-02-01T03:00:00Z"}, want: "Wednesday, February 3, 2027"},
		{name: "no readable start", event: cvent.Event{StartDate: "2027-02-03", EndDate: "2027-02-04T03:00:00Z"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, eventDates(&tt.event))
		})
	}
}

func TestTheSubjectWithoutAnEventName(t *testing.T) {
	assert.Equal(t, "Your event registration is confirmed", details{}.subject())
}

func TestAnAttendeeIDCventReturnsInAnotherCaseIsTheSame(t *testing.T) {
	h := newHarness(t)
	h.confirmed(t)
	h.cvent.answerID = "A1B2C3D4-0000-4000-8000-000000000001"

	h.run(t)

	assert.Len(t, h.mailer.sent(), 1)
}

func TestACancellationRecordedWhileTheEmailIsPreparedStopsIt(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	h.cvent.during = func() {
		_, err := h.store.MarkCancelled(context.Background(), a.UID)
		require.NoError(t, err)
	}

	h.run(t)
	assert.Empty(t, h.mailer.sent())
	assert.False(t, h.progress(t, a.UID).EmailUnsure, "known not sent")
	h.run(t)

	assert.Empty(t, h.mailer.sent())
	assert.Empty(t, h.owed(t), "the next pass removes its mark")
	assert.Empty(t, h.progress(t, a.UID).EmailResult)
}

func TestAnEmailWhoseLeaseRanOutWhileItWasPreparedIsNotSent(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	h.cvent.during = func() { h.advance(attempts.EmailLease) }

	h.run(t)
	assert.Empty(t, h.mailer.sent())
	assert.False(t, h.progress(t, a.UID).EmailUnsure, "released as not sent")

	h.cvent.during = nil
	h.advance(maxRetryWait)
	h.run(t)
	assert.Len(t, h.mailer.sent(), 1)
	assert.Equal(t, attempts.EmailSent, h.progress(t, a.UID).EmailResult)
}

func TestAnEmailWhoseClaimWasTakenWhileItWasPreparedIsLeftToItsTaker(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	var taken *attempts.EmailClaim
	h.cvent.during = func() {
		h.advance(attempts.EmailLease)
		var ok bool
		var err error
		taken, ok, err = h.store.ClaimEmail(context.Background(), a.UID)
		require.NoError(t, err)
		require.True(t, ok)
	}

	h.run(t)

	assert.Empty(t, h.mailer.sent())
	p := h.progress(t, a.UID)
	assert.True(t, p.EmailUnsure, "the taker's claim is left as it is")
	assert.Equal(t, 2, p.EmailTries)
	require.NotNil(t, taken)
}

func TestARegistrationErasedWhileItsEmailIsPreparedIsNotEmailed(t *testing.T) {
	h := newHarness(t)
	a := h.confirmed(t)
	h.cvent.during = func() {
		ctx := context.Background()
		_, err := h.store.MarkCancelled(ctx, a.UID)
		require.NoError(t, err)
		require.NoError(t, h.store.Erase(ctx, a.Principal, eventUID))
	}

	h.run(t)

	assert.Empty(t, h.mailer.sent())
	assert.Empty(t, h.owed(t))
}
