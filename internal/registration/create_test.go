// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/profile"
)

const (
	lfid      = "jdoe"
	email     = "jdoe@example.com"
	contactID = "c0ffee00-0000-4000-8000-000000000001"
	otherID   = "c0ffee00-0000-4000-8000-000000000002"
	attendee  = "a77e0dee-0000-4000-8000-000000000001"
)

// fakeWriter is the Cvent contact and attendee API, counting writes.
type fakeWriter struct {
	mu        sync.Mutex
	contacts  []cvent.Contact
	attendees map[string][]cvent.Attendee
	listErr   error
	// contactLists counts the submissions' contact lookups.
	contactLists int
	// onList runs before each submission's contact lookup, and each list by
	// email, answers; onSourceIDList before each list by LFID alone.
	onList         func()
	onSourceIDList func()
	// onScreen runs before each contact's attendees are listed.
	onScreen func()
	// readTakes is how long each attendee read takes.
	readTakes time.Duration
	// attendeeReads counts GetAttendee calls.
	attendeeReads atomic.Int32
	// orIgnoresSourceID makes the combined contact lookup ignore its LFID
	// clause, as a Cvent that dropped part of the filter would.
	orIgnoresSourceID bool
	// createContactErr fails the contact create; created, when set, is
	// still added, as Cvent may do before a lost response.
	createContactErr error
	createdOnError   bool
	// refuseContact, when set, may refuse a contact create, as Cvent does
	// with values it does not accept.
	refuseContact func(cvent.NewContact) error
	attendeeErr   error
	// contactDelay holds the contact create, as a slow Cvent would.
	contactDelay time.Duration
	// onCreateAttendee runs before the attendee create answers.
	onCreateAttendee func()

	// byID is what reading an attendee by ID returns; orders are keyed by
	// attendee ID. readErr fails reading an attendee, its orders and a
	// contact's attendees, as an unavailable Cvent would; ordersErr and
	// attendeesErr fail only one of them.
	byID         map[string]cvent.Attendee
	orders       map[string][]cvent.Order
	readErr      error
	ordersErr    error
	attendeesErr error

	contactCreates  []cvent.NewContact
	attendeeCreates []cvent.NewAttendee
	// contactUpdates records updates; refuseUpdate may fail one.
	contactUpdates []cvent.ContactUpdate
	// onGetContact runs before a contact read answers.
	onGetContact func()
	refuseUpdate func(cvent.ContactUpdate) error
	// updateDeadlines records each update's deadline, zero for none.
	updateDeadlines []time.Time
	// cancels records cancellations. cancelErr fails one; cancelApplied,
	// with it, says whether Cvent applied it anyway. A cancellation shows
	// in a read only once cancelLag is false, as Cvent shows it seconds late.
	cancels       []cvent.Cancellation
	cancelErr     error
	cancelApplied bool
	cancelLag     bool
	// onCancel runs before a cancellation is recorded.
	onCancel func()
	// answers are each attendee's answers, as an expanded read shows them.
	// answerUpdates records updates; updateErr fails one, and
	// updateApplied, with it, says whether Cvent applied it anyway. An
	// update shows in a read only after answerLag more reads.
	answers       map[string][]cvent.Answer
	answerUpdates []cvent.AnswerUpdate
	updateErr     error
	updateApplied bool
	answerLag     int
	answersErr    error
	answerReads   int
	// updateDeadline is the last update's deadline, zero for none.
	updateDeadline time.Time
	// onAnswerRead runs, holding the lock, before each answers read.
	onAnswerRead func(*fakeWriter)
	pending      map[string][]cvent.Answer
	pendingReads int
	// reaccepts records re-acceptances. reacceptErr fails one;
	// reacceptApplied, with it, says whether Cvent applied it anyway. It
	// shows in a read only once reacceptLag is false.
	reaccepts       []cvent.Reacceptance
	reacceptErr     error
	reacceptApplied bool
	reacceptLag     bool
	// reacceptRefusesClear lists questions Cvent refuses to clear, as LF's
	// account does some: a re-acceptance clearing one is refused (422).
	reacceptRefusesClear []string
	calls                atomic.Int32
	// disc simulates the discount calls (discount_test.go).
	disc discountSim
}

func newWriter() *fakeWriter {
	return &fakeWriter{attendees: map[string][]cvent.Attendee{}, byID: map[string]cvent.Attendee{},
		orders: map[string][]cvent.Order{}, answers: map[string][]cvent.Answer{}}
}

func (f *fakeWriter) CancelAttendee(_ context.Context, x cvent.Cancellation) error {
	f.calls.Add(1)
	if f.onCancel != nil {
		f.onCancel()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels = append(f.cancels, x)
	if f.cancelErr != nil && !f.cancelApplied {
		return f.cancelErr
	}
	if a, ok := f.byID[x.AttendeeID]; ok && !f.cancelLag {
		a.Status = "Cancelled"
		f.byID[x.AttendeeID] = a
	}
	return f.cancelErr
}

// showCancellation shows a cancellation sent while cancelLag was set.
func (f *fakeWriter) showCancellation(attendeeID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelLag = false
	if a, ok := f.byID[attendeeID]; ok && len(f.cancels) > 0 {
		a.Status = "Cancelled"
		f.byID[attendeeID] = a
	}
}

func (f *fakeWriter) UpdateAttendeeAnswers(ctx context.Context, x cvent.AnswerUpdate) error {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updateDeadline, _ = ctx.Deadline()
	x.Answers = slices.Clone(x.Answers)
	f.answerUpdates = append(f.answerUpdates, x)
	if f.updateErr != nil && !f.updateApplied {
		return f.updateErr
	}
	current := f.answers[x.AttendeeID]
	for _, a := range x.Answers {
		i := slices.IndexFunc(current, func(c cvent.Answer) bool { return cvent.SameID(c.QuestionID, a.QuestionID) })
		switch {
		case i >= 0 && len(a.Values) == 0:
			current = slices.Delete(slices.Clone(current), i, i+1)
		case i >= 0:
			current = slices.Clone(current)
			current[i] = a
		case len(a.Values) > 0:
			current = append(slices.Clone(current), a)
		}
	}
	if f.pending == nil {
		f.pending = map[string][]cvent.Answer{}
	}
	f.pending[x.AttendeeID] = current
	f.pendingReads = f.answerLag
	if f.pendingReads == 0 {
		f.answers[x.AttendeeID] = current
		delete(f.pending, x.AttendeeID)
	}
	return f.updateErr
}

func (f *fakeWriter) GetAttendeeAnswers(ctx context.Context, id string) (*cvent.Attendee, []cvent.Answer, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answerReads++
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if f.onAnswerRead != nil {
		f.onAnswerRead(f)
	}
	if f.answersErr != nil {
		return nil, nil, f.answersErr
	}
	if p, ok := f.pending[id]; ok {
		if f.pendingReads == 0 {
			f.answers[id] = p
			delete(f.pending, id)
		} else {
			f.pendingReads--
		}
	}
	a, ok := f.byID[id]
	if !ok {
		return nil, nil, &cvent.Error{Reason: cvent.ReasonNotFound, Status: 404}
	}
	return &a, slices.Clone(f.answers[id]), nil
}

func (f *fakeWriter) GetAttendee(_ context.Context, id string) (*cvent.Attendee, error) {
	f.calls.Add(1)
	f.attendeeReads.Add(1)
	time.Sleep(f.readTakes)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return nil, f.readErr
	}
	a, ok := f.byID[id]
	if !ok {
		return nil, &cvent.Error{Reason: cvent.ReasonNotFound, Status: 404}
	}
	return &a, nil
}

func (f *fakeWriter) GetContact(_ context.Context, id string) (*cvent.Contact, error) {
	f.calls.Add(1)
	if f.onGetContact != nil {
		f.onGetContact()
	}
	if !cvent.IsID(id) {
		// As the client refuses it, before calling Cvent.
		return nil, &cvent.Error{Reason: cvent.ReasonInvalidInput}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return nil, f.readErr
	}
	for _, c := range f.contacts {
		if c.ID == id {
			return &c, nil
		}
	}
	return nil, &cvent.Error{Reason: cvent.ReasonNotFound, Status: 404}
}

func (f *fakeWriter) ListOrdersForAttendee(_ context.Context, _, id string) ([]cvent.Order, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := errors.Join(f.readErr, f.ordersErr); err != nil {
		return nil, err
	}
	return f.orders[id], nil
}

func (f *fakeWriter) ListContactsByEmail(_ context.Context, e string) ([]cvent.Contact, error) {
	f.calls.Add(1)
	if f.onList != nil {
		f.onList()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []cvent.Contact
	for _, c := range f.contacts {
		if strings.EqualFold(c.Email, e) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeWriter) ListContactsByEmailOrSourceID(_ context.Context, e, sourceID string) ([]cvent.Contact, error) {
	f.calls.Add(1)
	if f.onList != nil {
		f.onList()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.contactLists++
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []cvent.Contact
	for _, c := range f.contacts {
		if strings.EqualFold(c.Email, e) || (!f.orIgnoresSourceID && c.SourceID == sourceID) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeWriter) ListContactsBySourceID(_ context.Context, sourceID string) ([]cvent.Contact, error) {
	f.calls.Add(1)
	if f.onSourceIDList != nil {
		f.onSourceIDList()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []cvent.Contact
	for _, c := range f.contacts {
		if c.SourceID == sourceID {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeWriter) UpdateContact(ctx context.Context, id string, u cvent.ContactUpdate) error {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	deadline, _ := ctx.Deadline()
	f.updateDeadlines = append(f.updateDeadlines, deadline)
	if f.refuseUpdate != nil {
		if err := f.refuseUpdate(u); err != nil {
			return err
		}
	}
	f.contactUpdates = append(f.contactUpdates, u)
	for i := range f.contacts {
		if f.contacts[i].ID == id {
			c := &f.contacts[i]
			c.HasFirstName = c.HasFirstName || c.Named || u.FirstName != ""
			c.HasLastName = c.HasLastName || c.Named || u.LastName != ""
			c.Named = c.HasFirstName && c.HasLastName
		}
	}
	return nil
}

func (f *fakeWriter) CreateContact(_ context.Context, c cvent.NewContact) (string, error) {
	f.calls.Add(1)
	time.Sleep(f.contactDelay)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.contactCreates = append(f.contactCreates, c)
	if f.refuseContact != nil {
		if err := f.refuseContact(c); err != nil {
			return "", err
		}
	}
	if f.createContactErr != nil && !f.createdOnError {
		return "", f.createContactErr
	}
	f.contacts = append(f.contacts, cvent.Contact{ID: contactID, Email: c.Email, SourceID: c.SourceID,
		Named: c.FirstName != "" && c.LastName != ""})
	return contactID, f.createContactErr
}

func (f *fakeWriter) ListAttendeesForContact(_ context.Context, _, id string) ([]cvent.Attendee, error) {
	f.calls.Add(1)
	if f.onScreen != nil {
		f.onScreen()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := errors.Join(f.readErr, f.attendeesErr); err != nil {
		return nil, err
	}
	return f.attendees[id], nil
}

func (f *fakeWriter) CreateAttendee(_ context.Context, a cvent.NewAttendee) (string, error) {
	f.calls.Add(1)
	if f.onCreateAttendee != nil {
		f.onCreateAttendee()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attendeeCreates = append(f.attendeeCreates, a)
	if f.attendeeErr != nil {
		return "", f.attendeeErr
	}
	return attendee, nil
}

func (f *fakeWriter) ReacceptAttendee(_ context.Context, x cvent.Reacceptance) error {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	x.Answers = slices.Clone(x.Answers)
	f.reaccepts = append(f.reaccepts, x)
	if slices.ContainsFunc(x.Answers, func(a cvent.Answer) bool {
		return len(a.Values) == 0 && slices.Contains(f.reacceptRefusesClear, a.QuestionID)
	}) {
		return &cvent.Error{Reason: cvent.ReasonRejected, Status: http.StatusUnprocessableEntity}
	}
	if f.reacceptErr != nil && !f.reacceptApplied {
		return f.reacceptErr
	}
	if !f.reacceptLag {
		f.acceptLocked(x.AttendeeID)
	}
	return f.reacceptErr
}

// showReacceptance shows a re-acceptance sent while reacceptLag was set.
func (f *fakeWriter) showReacceptance(attendeeID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reacceptLag = false
	f.acceptLocked(attendeeID)
}

func (f *fakeWriter) acceptLocked(attendeeID string) {
	if a, ok := f.byID[attendeeID]; ok {
		a.Status = "Accepted"
		f.byID[attendeeID] = a
	}
	for contact, list := range f.attendees {
		for i := range list {
			if list[i].ID == attendeeID {
				list = slices.Clone(list)
				list[i].Status = "Accepted"
				f.attendees[contact] = list
			}
		}
	}
}

func (f *fakeWriter) creates() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.attendeeCreates)
}

// newStore returns an attempt store on a fresh JetStream server, and its
// bucket.
func newStore(t *testing.T, opts ...attempts.Option) (*attempts.Store, jetstream.KeyValue) {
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
	store, err := attempts.Open(ctx, js, "registrations", []byte("0123456789abcdef0123456789abcdef"), opts...)
	require.NoError(t, err)
	return store, kv
}

type harness struct {
	reader *fakeCvent
	writer *fakeWriter
	store  *attempts.Store
	kv     jetstream.KeyValue
	r      *Registrar
	// skew moves the store's clock ahead of the real time.
	skew atomic.Int64
}

// advance moves the store's clock forward.
func (h *harness) advance(d time.Duration) { h.skew.Add(int64(d)) }

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{reader: newFormFake(), writer: newWriter()}
	h.store, h.kv = newStore(t, attempts.WithClock(func() time.Time {
		return time.Now().Add(time.Duration(h.skew.Load()))
	}))
	h.r = NewRegistrar(newTickets(t, true, h.reader), h.writer, h.store,
		WithProfiles(&fakeProfiles{profile: profile.Profile{GivenName: "Jane", FamilyName: "Doe"}}))
	// Left to reconciliation unless a test confirms within the request.
	h.r.confirmDelays = nil
	h.r.cancelDelays = nil
	return h
}

func (h *harness) request(key string) CreateRequest {
	return CreateRequest{
		EventUID:       eventUID,
		IdempotencyKey: key,
		Submission: Submission{
			RegistrationTypeID: attendeeType,
			AdmissionItemID:    itemID,
			FormRevision:       Revision(h.reader.questions, nil, nil),
			Answers: []cvent.Answer{
				{QuestionID: companyQ, Values: []string{"Acme"}},
				{QuestionID: dietQ, Values: []string{"Vegetarian"}},
			},
		},
		Attribution: map[string]string{"utm_source": "newsletter", "email": "ignored@example.com"},
	}
}

var who = Registrant{Principal: lfid, Email: email}

func (h *harness) register(t *testing.T, key string) *attempts.Attempt {
	t.Helper()
	a, err := h.r.Register(context.Background(), who, h.request(key))
	require.NoError(t, err)
	require.NotNil(t, a)
	return a
}

func TestRegisterCreatesContactAndAttendee(t *testing.T) {
	h := newHarness(t)
	h.writer.contacts = []cvent.Contact{{ID: otherID, Email: email}}

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State, "a created attendee is not yet confirmed")
	assert.Equal(t, attendee, a.AttendeeID)
	assert.Equal(t, contactID, a.ContactID)
	require.Len(t, h.writer.contactCreates, 1, "a contact matched by email alone is not reused")
	assert.Equal(t, cvent.NewContact{Email: email, SourceID: lfid, FirstName: "Jane", LastName: "Doe"},
		h.writer.contactCreates[0], "the contact carries the LFID as sourceId and the profile's name")
	require.Len(t, h.writer.attendeeCreates, 1)
	assert.Equal(t, cvent.NewAttendee{
		EventID:            cventEventID,
		ContactID:          contactID,
		AdmissionItemID:    itemID,
		RegistrationTypeID: attendeeType,
		RegistrationPathID: pathID,
		Answers: []cvent.Answer{
			{QuestionID: companyQ, Values: []string{"Acme"}},
			{QuestionID: dietQ, Values: []string{"Vegetarian"}},
		},
		SendEmail:   false,
		ReferenceID: "utm_source=newsletter",
	}, h.writer.attendeeCreates[0])
}

func TestRegisterUsesTheContactCarryingTheLFID(t *testing.T) {
	h := newHarness(t)
	h.writer.contacts = []cvent.Contact{
		{ID: otherID, Email: email},
		{ID: contactID, Email: email, SourceID: lfid, Named: true},
	}

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Equal(t, contactID, a.ContactID)
	assert.Empty(t, h.writer.contactCreates)
}

func TestRegisterStopsBeforeAnyAttendeeWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		setup func(*fakeWriter)
		state attempts.State
		code  string
	}{
		"registered under a contact with the same email": {
			setup: func(f *fakeWriter) {
				f.contacts = []cvent.Contact{{ID: otherID, Email: email}}
				f.attendees[otherID] = []cvent.Attendee{{ID: "x", Status: "Accepted"}}
			},
			state: attempts.StateRejected, code: CodeAlreadyRegistered,
		},
		"several contacts carry the LFID": {
			setup: func(f *fakeWriter) {
				f.contacts = []cvent.Contact{
					{ID: contactID, Email: email, SourceID: lfid, Named: true},
					{ID: otherID, Email: email, SourceID: lfid, Named: true},
				}
			},
			state: attempts.StateFailedNeedsAttention, code: CodeContactAmbiguous,
		},
		"contacts cannot be read": {
			setup: func(f *fakeWriter) { f.listErr = &cvent.Error{Reason: cvent.ReasonServerError} },
			state: attempts.StateRejected, code: CodeUpstreamUnavailable,
		},
		"contacts cannot be read with the credentials": {
			setup: func(f *fakeWriter) { f.listErr = &cvent.Error{Reason: cvent.ReasonUnauthorized, Status: 401} },
			state: attempts.StateRejected, code: CodeCventAccessDenied,
		},
		"contact create refused for the credentials": {
			setup: func(f *fakeWriter) { f.createContactErr = &cvent.Error{Reason: cvent.ReasonForbidden, Status: 403} },
			state: attempts.StateRejected, code: CodeCventAccessDenied,
		},
		"contact create item refused for the credentials": {
			setup: func(f *fakeWriter) { f.createContactErr = &cvent.Error{Reason: cvent.ReasonItemRejected, Status: 401} },
			state: attempts.StateRejected, code: CodeCventAccessDenied,
		},
		"contact create refused": {
			setup: func(f *fakeWriter) { f.createContactErr = &cvent.Error{Reason: cvent.ReasonItemRejected} },
			state: attempts.StateRejected, code: CodeCventRejected,
		},
		"contact create uncertain and not found again": {
			setup: func(f *fakeWriter) { f.createContactErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown} },
			state: attempts.StateRejected, code: CodeContactOutcomeUnknown,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			tc.setup(h.writer)

			a := h.register(t, "key-1")

			assert.Equal(t, tc.state, a.State)
			assert.Equal(t, tc.code, a.ErrorCode)
			assert.Zero(t, h.writer.creates(), "no attendee is created")
		})
	}
}

func TestCancelledRegistrationDoesNotBlock(t *testing.T) {
	h := newHarness(t)
	h.writer.contacts = []cvent.Contact{{ID: contactID, Email: email, SourceID: lfid, Named: true}}
	h.writer.attendees[contactID] = []cvent.Attendee{{ID: "old", Status: "Cancelled"}}

	assert.Equal(t, attempts.StateAwaitingConfirmation, h.register(t, "key-1").State)
	assert.Empty(t, h.writer.reaccepts, "an attendee without a Cvent ID is never written to")
	assert.Equal(t, 1, h.writer.creates())
}

func TestUncertainContactCreateIsFoundBeforeContinuing(t *testing.T) {
	h := newHarness(t)
	h.writer.createContactErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	h.writer.createdOnError = true

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Equal(t, contactID, a.ContactID)
	assert.Len(t, h.writer.contactCreates, 1, "the contact create is not sent again")
}

func TestAttendeeCreateOutcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		err   error
		state attempts.State
		code  string
	}{
		"timeout after send":              {&cvent.Error{Reason: cvent.ReasonOutcomeUnknown}, attempts.StateOutcomeUnknown, CodeCreateOutcomeUnknown},
		"unexpected failure":              {errors.New("boom"), attempts.StateOutcomeUnknown, CodeCreateOutcomeUnknown},
		"item rejected in 207":            {&cvent.Error{Reason: cvent.ReasonItemRejected, Status: 400}, attempts.StateRejected, CodeCventRejected},
		"rate limited":                    {&cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}, attempts.StateRejected, CodeUpstreamUnavailable},
		"credentials refused":             {&cvent.Error{Reason: cvent.ReasonForbidden, Status: 403}, attempts.StateRejected, CodeCventAccessDenied},
		"item credentials refused in 207": {&cvent.Error{Reason: cvent.ReasonItemRejected, Status: 403}, attempts.StateRejected, CodeCventAccessDenied},
		"quota exhausted":                 {&cvent.Error{Reason: cvent.ReasonQuotaExhausted, Status: 429}, attempts.StateRejected, CodeUpstreamUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.writer.attendeeErr = tc.err

			a := h.register(t, "key-1")

			assert.Equal(t, tc.state, a.State)
			assert.Equal(t, tc.code, a.ErrorCode)
			assert.Equal(t, 1, h.writer.creates())
		})
	}
}

func TestUncertainCreateIsNeverSentAgain(t *testing.T) {
	h := newHarness(t)
	h.writer.attendeeErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	first := h.register(t, "key-1")
	h.writer.attendeeErr = nil

	replay := h.register(t, "key-1")
	other := h.register(t, "key-2")

	assert.Equal(t, first.UID, replay.UID, "the same key returns the same attempt")
	assert.Equal(t, first.UID, other.UID, "a new key reports the attempt holding the reservation")
	assert.Equal(t, attempts.StateOutcomeUnknown, other.State)
	assert.Equal(t, 1, h.writer.creates())
}

func TestRejectedCreateLetsThePersonTryAgain(t *testing.T) {
	h := newHarness(t)
	h.writer.attendeeErr = &cvent.Error{Reason: cvent.ReasonItemRejected, Status: 400}
	first := h.register(t, "key-1")
	h.writer.attendeeErr = nil

	second := h.register(t, "key-2")

	assert.NotEqual(t, first.UID, second.UID)
	assert.Equal(t, attempts.StateAwaitingConfirmation, second.State)
}

func TestLostResponseIsRecoveredWithoutCvent(t *testing.T) {
	h := newHarness(t)
	first := h.register(t, "key-1")
	calls := h.writer.calls.Load()
	reads := h.reader.reads.Load()
	h.reader.questionsErr = &cvent.Error{Reason: cvent.ReasonServerError}
	admitted := false
	req := h.request("key-1")
	req.Admit = func() error { admitted = true; return nil }

	replay, err := h.r.Register(context.Background(), who, req)

	require.NoError(t, err)
	assert.Equal(t, first.UID, replay.UID)
	assert.Equal(t, attempts.StateAwaitingConfirmation, replay.State)
	assert.Equal(t, calls, h.writer.calls.Load(), "nothing is written again")
	assert.Equal(t, reads, h.reader.reads.Load(), "Cvent is not read")
	assert.False(t, admitted, "a replay is not rate limited")
}

func TestReusedKeyForAnotherTicketConflicts(t *testing.T) {
	h := newHarness(t)
	h.register(t, "key-1")
	req := h.request("key-1")
	req.Attribution = map[string]string{"utm_source": "other"}

	_, err := h.r.Register(context.Background(), who, req)

	assert.ErrorIs(t, err, attempts.ErrIdempotencyConflict)
}

func TestConcurrentSubmissionsCreateOnce(t *testing.T) {
	h := newHarness(t)
	h.writer.contacts = []cvent.Contact{{ID: contactID, Email: email, SourceID: lfid, Named: true}}
	var wg sync.WaitGroup
	results := make([]*attempts.Attempt, 8)
	for i := range results {
		wg.Go(func() {
			a, err := h.r.Register(context.Background(), who, h.request("key-"+string(rune('a'+i))))
			assert.NoError(t, err)
			results[i] = a
		})
	}
	wg.Wait()

	assert.Equal(t, 1, h.writer.creates())
	for _, a := range results {
		require.NotNil(t, a)
		assert.Equal(t, results[0].UID, a.UID, "every submission reports the one attempt")
	}
}

func TestOutcomeIsRecordedWhenTheCallerGoesAway(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	h.writer.onCreateAttendee = cancel

	a, err := h.r.Register(ctx, who, h.request("key-1"))

	require.NoError(t, err)
	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	stored, err := h.store.Get(context.Background(), a.UID)
	require.NoError(t, err)
	assert.Equal(t, attendee, stored.AttendeeID)
}

func TestInvalidSubmissionsRecordNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*harness, *CreateRequest)
		want   func(*testing.T, error)
	}{
		"unknown question": {
			change: func(_ *harness, r *CreateRequest) {
				r.Submission.Answers = append(r.Submission.Answers, cvent.Answer{QuestionID: "d4444444-4444-4444-8444-444444444444", Values: []string{"x"}})
			},
			want: func(t *testing.T, err error) {
				var invalid *InvalidRequestError
				assert.ErrorAs(t, err, &invalid)
			},
		},
		"changed form": {
			change: func(_ *harness, r *CreateRequest) { r.Submission.FormRevision = "stale" },
			want:   func(t *testing.T, err error) { assert.ErrorIs(t, err, ErrFormChanged) },
		},
		"paid ticket": {
			change: func(h *harness, _ *CreateRequest) { h.reader.fees[0].Amount = 10 },
			want:   func(t *testing.T, err error) { assert.Equal(t, ReasonNotFree, reason(t, err)) },
		},
		"ticket not approved": {
			change: func(_ *harness, r *CreateRequest) { r.Submission.RegistrationTypeID = speakerType },
			want:   func(t *testing.T, err error) { assert.ErrorIs(t, err, ErrTicketNotOffered) },
		},
		"rate limited": {
			change: func(_ *harness, r *CreateRequest) { r.Admit = func() error { return errors.New("slow down") } },
			want:   func(t *testing.T, err error) { assert.EqualError(t, err, "slow down") },
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			req := h.request("key-1")
			tc.change(h, &req)

			a, err := h.r.Register(context.Background(), who, req)

			assert.Nil(t, a)
			tc.want(t, err)
			assert.Zero(t, h.writer.calls.Load(), "Cvent is not written")
			_, err = h.store.Lookup(context.Background(), attempts.Request{
				Principal: lfid, EventUID: eventUID, IdempotencyKey: "key-1",
				RegistrationTypeID: req.Submission.RegistrationTypeID, AdmissionItemID: itemID,
				FormRevision: req.Submission.FormRevision, ReferenceID: ReferenceID(req.Attribution),
			})
			assert.ErrorIs(t, err, attempts.ErrNotFound, "no attempt is recorded")
		})
	}
}

func TestRegistrantNeedsAnEmail(t *testing.T) {
	h := newHarness(t)

	_, err := h.r.Register(context.Background(), Registrant{Principal: lfid}, h.request("key-1"))

	assert.ErrorIs(t, err, ErrNoEmail)
}

func TestFirstRegistrationsForTwoEventsCreateOneContact(t *testing.T) {
	regs, err := config.ParseRegistrations(true, `{
		"`+eventUID+`": {"enabled": true, "cvent_event_id": "`+cventEventID+`", "tickets": [
			{"registration_type_id": "`+attendeeType+`", "admission_item_id": "`+itemID+`", "eligibility": "public"}], "questions": {}},
		"lfx-event-2": {"enabled": true, "cvent_event_id": "e2e2e2e2-0000-4000-8000-000000000002", "tickets": [
			{"registration_type_id": "`+attendeeType+`", "admission_item_id": "`+itemID+`", "eligibility": "public"}], "questions": {}}}`)
	require.NoError(t, err)
	h := newHarness(t)
	h.r = NewRegistrar(NewTickets(regs, h.reader), h.writer, h.store, WithProfiles(h.r.profiles))
	h.writer.contactDelay = 100 * time.Millisecond

	var wg sync.WaitGroup
	for _, event := range []string{eventUID, "lfx-event-2"} {
		wg.Go(func() {
			req := h.request("key-1")
			req.EventUID = event
			a, err := h.r.Register(context.Background(), who, req)
			if assert.NoError(t, err) {
				assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
				assert.Equal(t, contactID, a.ContactID)
			}
		})
	}
	wg.Wait()

	assert.Len(t, h.writer.contactCreates, 1, "the second attempt finds the contact the first created")
	assert.Equal(t, 2, h.writer.creates())
}

// lostLease is the store with the attempt superseded before the contact write.
type lostLease struct{ *attempts.Store }

func (lostLease) CheckLease(context.Context, string, string) error { return attempts.ErrLeaseLost }

func TestSupersededAttemptCreatesNoContact(t *testing.T) {
	h := newHarness(t)
	h.r = NewRegistrar(newTickets(t, true, h.reader), h.writer, lostLease{h.store})

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateStarted, a.State, "the attempt is reported as it now is")
	assert.Empty(t, h.writer.contactCreates)
	assert.Zero(t, h.writer.creates())
}

func TestContactLockLostDuringLookupCreatesNoContact(t *testing.T) {
	h := newHarness(t)
	lists := 0
	// While the second lookup runs under the lock, the lock expires and
	// another attempt takes it over.
	h.writer.onList = func() {
		if lists++; lists != 2 {
			return
		}
		keys, err := h.kv.ListKeysFiltered(context.Background(), "contact-locks.>")
		require.NoError(t, err)
		for k := range keys.Keys() {
			_, err := h.kv.Put(context.Background(), k, []byte(`{"token":"other"}`))
			require.NoError(t, err)
		}
	}

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateRejected, a.State)
	assert.Equal(t, CodeUpstreamUnavailable, a.ErrorCode)
	assert.Empty(t, h.writer.contactCreates)
}

func TestContactFirstListedUnderTheLockIsCheckedForARegistration(t *testing.T) {
	h := newHarness(t)
	lists := 0
	h.writer.onList = func() {
		if lists++; lists == 2 {
			h.writer.contacts = []cvent.Contact{{ID: otherID, Email: email}}
			h.writer.attendees[otherID] = []cvent.Attendee{{ID: "x", Status: "Accepted"}}
		}
	}

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateRejected, a.State)
	assert.Equal(t, CodeAlreadyRegistered, a.ErrorCode)
	assert.Empty(t, h.writer.contactCreates)
}

func TestContactRegisteredWhileWaitingForTheLockIsCheckedAgain(t *testing.T) {
	h := newHarness(t)
	h.writer.contacts = []cvent.Contact{{ID: otherID, Email: email}}
	lists := 0
	h.writer.onList = func() {
		if lists++; lists == 2 {
			h.writer.attendees[otherID] = []cvent.Attendee{{ID: "x", Status: "Accepted"}}
		}
	}

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateRejected, a.State)
	assert.Equal(t, CodeAlreadyRegistered, a.ErrorCode)
	assert.Empty(t, h.writer.contactCreates)
}

func TestUncertainContactCreateIsNotSentAgainUnderANewKey(t *testing.T) {
	h := newHarness(t)
	h.writer.createContactErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	first := h.register(t, "key-1")
	require.Equal(t, CodeContactOutcomeUnknown, first.ErrorCode)
	h.writer.createContactErr = nil

	retry := h.register(t, "key-2")

	assert.Equal(t, attempts.StateRejected, retry.State)
	assert.Equal(t, CodeContactOutcomeUnknown, retry.ErrorCode, "the person waits while the create may still land")
	assert.Len(t, h.writer.contactCreates, 1, "no second contact is created")

	// Cvent processed the first create after all.
	h.writer.mu.Lock()
	h.writer.contacts = []cvent.Contact{{ID: contactID, Email: email, SourceID: lfid, Named: true}}
	h.writer.mu.Unlock()
	last := h.register(t, "key-3")

	assert.Equal(t, attempts.StateAwaitingConfirmation, last.State)
	assert.Equal(t, contactID, last.ContactID)
	assert.Len(t, h.writer.contactCreates, 1)
}

func TestNamelessContactFoundUnderTheLockSettlesAnUncertainCreate(t *testing.T) {
	h := newHarness(t)
	h.writer.createContactErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	require.Equal(t, CodeContactOutcomeUnknown, h.register(t, "key-1").ErrorCode)
	h.writer.createContactErr = nil
	// The contact turns up, without a name, once the lock is held.
	lists := 0
	h.writer.onList = func() {
		lists++
		if lists == 2 {
			h.writer.mu.Lock()
			h.writer.contacts = []cvent.Contact{{ID: contactID, Email: email, SourceID: lfid}}
			h.writer.mu.Unlock()
		}
	}

	a := h.register(t, "key-2")

	assert.Equal(t, CodeContactIncomplete, a.ErrorCode)
	lock, err := h.store.LockContact(context.Background(), lfid)
	require.NoError(t, err)
	assert.False(t, lock.CreateBlocked(), "the contact with the LFID exists, so the create is settled")
	lock.Release(context.Background())
}

// fakeProfiles returns one profile, or fails, counting reads.
type fakeProfiles struct {
	profile profile.Profile
	err     error
	reads   []string
}

func (f *fakeProfiles) Profile(_ context.Context, username string) (profile.Profile, error) {
	f.reads = append(f.reads, username)
	return f.profile, f.err
}

func TestNewContactIsFilledFromTheLFXProfile(t *testing.T) {
	for name, tc := range map[string]struct {
		profile profile.Profile
		want    cvent.NewContact
	}{
		"full profile": {
			profile.Profile{GivenName: "Jane", FamilyName: "Doe", JobTitle: "Engineer", Organization: "Acme",
				Address: "1 Main St\nSuite 2", City: "Springfield", StateProvince: "California", PostalCode: "90210",
				Country: "United States"},
			cvent.NewContact{Email: email, SourceID: lfid, FirstName: "Jane", LastName: "Doe", Company: "Acme",
				Title: "Engineer", WorkAddress: cvent.Address{Address1: "1 Main St", Address2: "Suite 2",
					City: "Springfield", RegionCode: "CA", PostalCode: "90210", CountryCode: "US"}},
		},
		"only the name": {
			profile.Profile{GivenName: "Jane", FamilyName: "Doe", Country: "Narnia", StateProvince: "Lantern Waste"},
			cvent.NewContact{Email: email, SourceID: lfid, FirstName: "Jane", LastName: "Doe"},
		},
		"over-long values left out, the rest sent": {
			profile.Profile{GivenName: "Jane", FamilyName: "Doe", JobTitle: strings.Repeat("t", 100),
				Organization: strings.Repeat("c", 101), Address: strings.Repeat("a", 41) + "\nSuite 2",
				City: strings.Repeat("😀", 21), PostalCode: "90210"},
			cvent.NewContact{Email: email, SourceID: lfid, FirstName: "Jane", LastName: "Doe", Title: strings.Repeat("t", 100),
				WorkAddress: cvent.Address{Address2: "Suite 2", PostalCode: "90210"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			profiles := &fakeProfiles{profile: tc.profile}
			h.r.profiles = profiles

			a := h.register(t, "key-1")

			assert.Equal(t, attempts.StateAwaitingConfirmation, a.State, "missing details other than the name do not block")
			assert.Equal(t, []string{lfid}, profiles.reads, "read by the LFID from the token")
			assert.Equal(t, []cvent.NewContact{tc.want}, h.writer.contactCreates)
		})
	}
}

// Cvent refuses to register a contact without a first and last name, so a
// profile without a usable name stops the attempt before any Cvent write.
func TestProfileWithoutAUsableNameStopsBeforeAnyCventWrite(t *testing.T) {
	for name, p := range map[string]profile.Profile{
		"person not in the auth service": {},
		"no family name":                 {GivenName: "Jane", Organization: "Acme"},
		"blank given name":               {GivenName: "  ", FamilyName: "Doe"},
		"given name over Cvent's limit":  {GivenName: strings.Repeat("é", 31), FamilyName: "Doe"},
		"family name over Cvent's limit": {GivenName: "Jane", FamilyName: strings.Repeat("d", 51)},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.r.profiles = &fakeProfiles{profile: p}

			a := h.register(t, "key-1")

			assert.Equal(t, attempts.StateRejected, a.State)
			assert.Equal(t, CodeProfileIncomplete, a.ErrorCode)
			assert.Empty(t, h.writer.contactCreates)
			assert.Zero(t, h.writer.creates())
			lock, err := h.store.LockContact(context.Background(), lfid)
			require.NoError(t, err)
			assert.False(t, lock.CreateBlocked(), "no contact create was recorded as uncertain")
			lock.Release(context.Background())
		})
	}
}

func TestExistingContactWithoutANameIsNotRegistered(t *testing.T) {
	h := newHarness(t)
	h.writer.contacts = []cvent.Contact{{ID: contactID, Email: email, SourceID: lfid, Named: false}}

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateRejected, a.State)
	assert.Equal(t, CodeContactIncomplete, a.ErrorCode, "Cvent would refuse it; it is never filled from LFX")
	assert.Empty(t, h.writer.contactCreates)
	assert.Zero(t, h.writer.creates())
}

func TestRegistrarWithoutProfilesCreatesNoContact(t *testing.T) {
	h := newHarness(t)
	h.r.profiles = nil

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateRejected, a.State)
	assert.Equal(t, CodeUpstreamUnavailable, a.ErrorCode)
	assert.Empty(t, h.writer.contactCreates, "a contact without a name could never be registered")
}

func TestUnreadableProfileStopsBeforeAnyCventWrite(t *testing.T) {
	h := newHarness(t)
	h.r.profiles = &fakeProfiles{err: profile.ErrUnavailable}

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateRejected, a.State)
	assert.Equal(t, CodeUpstreamUnavailable, a.ErrorCode, "the person can submit again")
	assert.Empty(t, h.writer.contactCreates)
	assert.Zero(t, h.writer.creates())
	lock, err := h.store.LockContact(context.Background(), lfid)
	require.NoError(t, err)
	assert.False(t, lock.CreateBlocked(), "no contact create was recorded as uncertain")
	lock.Release(context.Background())
}

func TestExistingContactIsNeitherReadFromNorOverwritten(t *testing.T) {
	h := newHarness(t)
	h.writer.contacts = []cvent.Contact{{ID: contactID, Email: email, SourceID: lfid, Named: true}}
	profiles := &fakeProfiles{profile: profile.Profile{GivenName: "Jane", Organization: "Acme"}}
	h.r.profiles = profiles

	a := h.register(t, "key-1")

	assert.Equal(t, contactID, a.ContactID)
	assert.Empty(t, profiles.reads, "Cvent's details are kept as they are")
	assert.Empty(t, h.writer.contactCreates)
}

var fullProfile = profile.Profile{GivenName: "Jane", FamilyName: "Doe", JobTitle: "Engineer", Organization: "Acme",
	Address: "1 Main St", City: "Springfield", StateProvince: "California", PostalCode: "90210", Country: "United States"}

func TestRefusedProfileDetailsDoNotBlockRegistration(t *testing.T) {
	refused := &cvent.Error{Reason: cvent.ReasonItemRejected, Status: 400}
	for name, tc := range map[string]struct {
		refuse func(cvent.NewContact) error
		state  attempts.State
	}{
		"details refused": {func(c cvent.NewContact) error {
			if c.HasDetails() {
				return refused
			}
			return nil
		}, attempts.StateAwaitingConfirmation},
		"contact refused either way": {func(cvent.NewContact) error { return refused }, attempts.StateRejected},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.r.profiles = &fakeProfiles{profile: fullProfile}
			h.writer.refuseContact = tc.refuse

			a := h.register(t, "key-1")

			assert.Equal(t, tc.state, a.State)
			require.Len(t, h.writer.contactCreates, 2, "one more create, without the details")
			assert.True(t, h.writer.contactCreates[0].HasDetails())
			assert.Equal(t, cvent.NewContact{Email: email, SourceID: lfid, FirstName: "Jane", LastName: "Doe"},
				h.writer.contactCreates[1], "the names stay: Cvent registers no contact without them")
		})
	}
}

func TestNonValueRefusalIsNotRetriedWithoutDetails(t *testing.T) {
	for name, tc := range map[string]struct {
		err  *cvent.Error
		code string
	}{
		"401":             {&cvent.Error{Reason: cvent.ReasonUnauthorized, Status: 401}, CodeCventAccessDenied},
		"403":             {&cvent.Error{Reason: cvent.ReasonForbidden, Status: 403}, CodeCventAccessDenied},
		"429":             {&cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}, CodeUpstreamUnavailable},
		"item 429":        {&cvent.Error{Reason: cvent.ReasonItemRejected, Status: 429}, CodeCventRejected},
		"quota exhausted": {&cvent.Error{Reason: cvent.ReasonQuotaExhausted, Status: 429}, CodeUpstreamUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.r.profiles = &fakeProfiles{profile: fullProfile}
			h.writer.refuseContact = func(cvent.NewContact) error { return tc.err }

			a := h.register(t, "key-1")

			assert.Equal(t, attempts.StateRejected, a.State)
			assert.Equal(t, tc.code, a.ErrorCode)
			assert.Len(t, h.writer.contactCreates, 1, "fewer values would not change the outcome")
		})
	}
}

func TestUncertainProfileCreateIsNeverRetried(t *testing.T) {
	h := newHarness(t)
	h.r.profiles = &fakeProfiles{profile: fullProfile}
	h.writer.createContactErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}

	a := h.register(t, "key-1")

	assert.Equal(t, CodeContactOutcomeUnknown, a.ErrorCode)
	assert.Len(t, h.writer.contactCreates, 1, "a create that may have taken effect is not sent again")
}

func TestProfileIsReadOnlyForAContactAboutToBeCreated(t *testing.T) {
	t.Run("contact found under the lock", func(t *testing.T) {
		h := newHarness(t)
		profiles := &fakeProfiles{profile: fullProfile}
		h.r.profiles = profiles
		lists := 0
		h.writer.onList = func() {
			if lists++; lists == 2 {
				h.writer.contacts = []cvent.Contact{{ID: contactID, Email: email, SourceID: lfid, Named: true}}
			}
		}

		a := h.register(t, "key-1")

		assert.Equal(t, contactID, a.ContactID)
		assert.Empty(t, profiles.reads)
	})
	t.Run("creation blocked", func(t *testing.T) {
		h := newHarness(t)
		h.writer.createContactErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
		h.register(t, "key-1")
		h.writer.createContactErr = nil
		profiles := &fakeProfiles{profile: fullProfile}
		h.r.profiles = profiles

		a := h.register(t, "key-2")

		assert.Equal(t, CodeContactOutcomeUnknown, a.ErrorCode)
		assert.Empty(t, profiles.reads)
	})
}

func TestProfileDetailsAreNeverLogged(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	paths := map[string]func(h *harness){
		"refused, then created without details": func(h *harness) {
			h.writer.refuseContact = func(c cvent.NewContact) error {
				if c.HasDetails() {
					return &cvent.Error{Reason: cvent.ReasonItemRejected, Status: 400}
				}
				return nil
			}
		},
		"outcome unknown": func(h *harness) {
			h.writer.createContactErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
		},
		"profile unreadable": func(h *harness) {
			h.r.profiles = &fakeProfiles{err: profile.ErrUnavailable}
		},
	}
	for _, setup := range paths {
		h := newHarness(t)
		h.r.profiles = &fakeProfiles{profile: fullProfile}
		setup(h)
		h.register(t, "key-1")
	}

	require.NotEmpty(t, logs.String())
	for _, value := range []string{"Jane", "Doe", "Engineer", "Acme", "1 Main St", "Springfield", "90210", email} {
		assert.NotContains(t, logs.String(), value)
	}
}

func TestContactCarryingTheLFIDIsFoundAfterAnEmailChange(t *testing.T) {
	h := newHarness(t)
	h.writer.contacts = []cvent.Contact{{ID: contactID, Email: "old@example.com", SourceID: lfid, Named: true}}

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Equal(t, contactID, a.ContactID)
	assert.Empty(t, h.writer.contactCreates, "no second contact with the LFID")
}

func TestUncertainCreateUnderAnOldEmailIsFoundAfterAnEmailChange(t *testing.T) {
	h := newHarness(t)
	h.writer.createContactErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	first := h.register(t, "key-1")
	require.Equal(t, CodeContactOutcomeUnknown, first.ErrorCode)
	h.writer.createContactErr = nil
	// Cvent processed the create after all, under the old email.
	h.writer.mu.Lock()
	h.writer.contacts = []cvent.Contact{{ID: contactID, Email: email, SourceID: lfid, Named: true}}
	h.writer.mu.Unlock()

	moved := Registrant{Principal: lfid, Email: "new@example.com"}
	a, err := h.r.Register(context.Background(), moved, h.request("key-2"))
	require.NoError(t, err)

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Equal(t, contactID, a.ContactID)
	assert.Len(t, h.writer.contactCreates, 1, "no second contact with the LFID")
}

// dueStore reports the principal as due a contact create check, whatever the
// time, so the check runs without waiting for the lookup spacing.
type dueStore struct {
	*attempts.Store
	principal string
}

func (d dueStore) UnresolvedContactCreates(context.Context) ([]string, error) {
	return []string{d.principal}, nil
}

func TestContactCheckResolvesAnUncertainCreateWithoutThePerson(t *testing.T) {
	h := newHarness(t)
	h.writer.createContactErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	first := h.register(t, "key-1")
	require.Equal(t, CodeContactOutcomeUnknown, first.ErrorCode)
	checker := NewRegistrar(nil, h.writer, dueStore{Store: h.store, principal: lfid})
	blocked := func() bool {
		lock, err := h.store.LockContact(context.Background(), lfid)
		require.NoError(t, err)
		defer lock.Release(context.Background())
		return lock.CreateBlocked()
	}
	reads := func() int32 { return h.writer.calls.Load() }

	before := reads()
	require.NoError(t, checker.CheckContactCreates(context.Background()))
	assert.Equal(t, before, reads(), "no lookup is due right after the create")

	h.advance(attempts.ContactLookupSpacing)
	require.NoError(t, checker.CheckContactCreates(context.Background()))
	assert.Equal(t, before+1, reads())
	assert.True(t, blocked(), "a lookup that misses the contact resolves nothing")
	require.NoError(t, checker.CheckContactCreates(context.Background()))
	assert.Equal(t, before+1, reads(), "another replica does not look again within the spacing")

	// Cvent processed the create after all, under an email the person no
	// longer uses.
	h.writer.mu.Lock()
	h.writer.contacts = []cvent.Contact{{ID: contactID, Email: "old@example.com", SourceID: lfid, Named: true}}
	h.writer.mu.Unlock()
	h.advance(attempts.ContactLookupSpacing)
	require.NoError(t, checker.CheckContactCreates(context.Background()))

	assert.False(t, blocked(), "the contact found by LFID resolves the create")
	assert.Len(t, h.writer.contactCreates, 1, "the check never creates a contact")
}

func TestStatusIsReadOnlyByItsOwner(t *testing.T) {
	h := newHarness(t)
	a := h.register(t, "key-1")
	calls := h.writer.calls.Load()

	got, err := h.r.Status(context.Background(), lfid, a.UID)
	require.NoError(t, err)
	assert.Equal(t, a.UID, got.UID)
	assert.Equal(t, attempts.StateAwaitingConfirmation, got.State)
	assert.Equal(t, calls, h.writer.calls.Load(), "status does not read Cvent")

	_, err = h.r.Status(context.Background(), "asmith", a.UID)
	assert.ErrorIs(t, err, ErrNotOwner)
	_, err = h.r.Status(context.Background(), "", a.UID)
	assert.ErrorIs(t, err, ErrNotOwner)
	_, err = h.r.Status(context.Background(), lfid, "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b")
	assert.ErrorIs(t, err, attempts.ErrNotFound)
}

func TestRecordedAttemptIsRecoveredAfterTheEventIsSwitchedOff(t *testing.T) {
	h := newHarness(t)
	first := h.register(t, "key-1")
	off := NewRegistrar(newTickets(t, false, h.reader), h.writer, h.store)

	replay, err := off.Register(context.Background(), who, h.request("key-1"))
	require.NoError(t, err)
	assert.Equal(t, first.UID, replay.UID)

	_, err = off.Register(context.Background(), who, h.request("key-2"))
	assert.ErrorIs(t, err, config.ErrRegistrationDisabled, "a new submission is refused")
}

func TestRefusedCredentialsAreLoggedForAnOperator(t *testing.T) {
	for name, tc := range map[string]struct {
		err   *cvent.Error
		level string
	}{
		"403":             {&cvent.Error{Reason: cvent.ReasonForbidden, Status: 403}, "level=ERROR"},
		"item 403":        {&cvent.Error{Reason: cvent.ReasonItemRejected, Status: 403}, "level=ERROR"},
		"item 400":        {&cvent.Error{Reason: cvent.ReasonItemRejected, Status: 400}, "level=WARN"},
		"quota exhausted": {&cvent.Error{Reason: cvent.ReasonQuotaExhausted, Status: 429}, "level=WARN"},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			h := newHarness(t)
			h.writer.attendeeErr = tc.err

			h.register(t, "key-1")

			assert.Contains(t, logs.String(), tc.level+" msg=\"cvent attendee create refused")
		})
	}
	t.Run("before any write", func(t *testing.T) {
		var logs bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		t.Cleanup(func() { slog.SetDefault(previous) })
		h := newHarness(t)
		h.writer.listErr = &cvent.Error{Reason: cvent.ReasonForbidden, Status: 403}

		h.register(t, "key-1")

		assert.Contains(t, logs.String(), "level=ERROR msg=\"registration stopped: cvent refused the service's credentials\"")
	})
}
