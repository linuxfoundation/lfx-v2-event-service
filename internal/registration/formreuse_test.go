// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// memForms is a FormCache in memory, as the state bucket shares it.
type memForms struct {
	mu      sync.Mutex
	data    map[string][]byte
	readAt  map[string]time.Time
	loadErr error
	saveErr error
	loads   int
	saves   int
	forgets int
}

func newMemForms() *memForms {
	return &memForms{data: map[string][]byte{}, readAt: map[string]time.Time{}}
}

func (m *memForms) LoadForm(_ context.Context, id string) ([]byte, time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loads++
	if m.loadErr != nil {
		return nil, time.Time{}, m.loadErr
	}
	d, ok := m.data[id]
	if !ok {
		return nil, time.Time{}, attempts.ErrNotFound
	}
	return d, m.readAt[id], nil
}

func (m *memForms) SaveForm(_ context.Context, id string, data []byte, readAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saves++
	if m.saveErr != nil {
		return m.saveErr
	}
	m.data[id], m.readAt[id] = data, readAt
	return nil
}

func (m *memForms) ForgetForm(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.forgets++
	delete(m.data, id)
	return nil
}

func (m *memForms) kept(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.data[id]
	return ok
}

// formReads is the number of Cvent reads one form read makes in the fake.
const formReads = 5

func reusing(t *testing.T, window time.Duration) (*Tickets, *fakeCvent, *memForms, *time.Time) {
	t.Helper()
	fake := newFake()
	forms := newMemForms()
	now := time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)
	tickets := newTickets(t, true, fake).WithFormReuse(forms, window)
	tickets.now = func() time.Time { return now }
	return tickets, fake, forms, &now
}

func submission(questions []cvent.Question) Submission {
	return Submission{RegistrationTypeID: attendeeType, AdmissionItemID: itemID,
		FormRevision: Revision(questions, nil, nil)}
}

func TestASubmissionReusesTheReadItsFormWasOpenedFrom(t *testing.T) {
	tickets, fake, forms, _ := reusing(t, 5*time.Minute)
	form, err := tickets.Form(context.Background(), eventUID)
	require.NoError(t, err)
	require.Equal(t, int32(formReads), fake.reads.Load())
	require.True(t, forms.kept(cventEventID), "the form open's read is kept")

	sel, _, err := tickets.CheckSubmission(context.Background(), eventUID,
		Submission{RegistrationTypeID: attendeeType, AdmissionItemID: itemID, FormRevision: form.Revision})
	require.NoError(t, err)
	assert.Equal(t, int32(formReads), fake.reads.Load(), "no Cvent read at submission")
	assert.Equal(t, attendeeType, sel.Ticket.RegistrationTypeID)
	assert.Equal(t, fake.questions, sel.Questions, "the kept read decodes as Cvent returned it")
}

func TestAFormOpenReusesAnotherOpensRead(t *testing.T) {
	tickets, fake, _, _ := reusing(t, 5*time.Minute)
	first, err := tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)
	second, err := tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)
	assert.Equal(t, int32(formReads), fake.reads.Load(), "one Cvent read for both")
	assert.Equal(t, first, second)
}

func TestASubmissionsOwnReadIsKeptForTheNext(t *testing.T) {
	tickets, fake, forms, _ := reusing(t, 5*time.Minute)
	_, _, err := tickets.CheckSubmission(context.Background(), eventUID, submission(fake.questions))
	require.NoError(t, err)
	require.True(t, forms.kept(cventEventID))
	_, err = tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)
	assert.Equal(t, int32(formReads), fake.reads.Load())
}

func TestAReadOlderThanTheWindowIsNotReused(t *testing.T) {
	tickets, fake, _, now := reusing(t, 5*time.Minute)
	_, err := tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)

	*now = now.Add(5*time.Minute - time.Second)
	_, _, err = tickets.CheckSubmission(context.Background(), eventUID, submission(fake.questions))
	require.NoError(t, err)
	require.Equal(t, int32(formReads), fake.reads.Load(), "reused just inside the window")

	*now = now.Add(time.Second)
	_, _, err = tickets.CheckSubmission(context.Background(), eventUID, submission(fake.questions))
	require.NoError(t, err)
	assert.Equal(t, int32(2*formReads), fake.reads.Load(), "read again once the window has passed")
}

func TestAReadFromAClockAheadIsReusedOnlyWithinTheWindow(t *testing.T) {
	tickets, fake, forms, now := reusing(t, 5*time.Minute)
	_, err := tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)

	forms.readAt[cventEventID] = now.Add(time.Minute)
	_, err = tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)
	require.Equal(t, int32(formReads), fake.reads.Load(), "another replica's clock a little ahead")

	forms.readAt[cventEventID] = now.Add(5 * time.Minute)
	_, err = tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)
	assert.Equal(t, int32(2*formReads), fake.reads.Load(), "a read dated a window ahead is not trusted")
}

func TestAChangedFormIsSeenOnceTheKeptReadExpires(t *testing.T) {
	tickets, fake, _, now := reusing(t, 5*time.Minute)
	form, err := tickets.Form(context.Background(), eventUID)
	require.NoError(t, err)
	fake.questions = append(fake.questions, cvent.Question{ID: "q3", Text: "New", Type: "OpenEndedTextOneLine"})

	sub := Submission{RegistrationTypeID: attendeeType, AdmissionItemID: itemID, FormRevision: form.Revision}
	_, _, err = tickets.CheckSubmission(context.Background(), eventUID, sub)
	require.NoError(t, err, "within the window the form it was opened from is used")

	*now = now.Add(5 * time.Minute)
	_, _, err = tickets.CheckSubmission(context.Background(), eventUID, sub)
	assert.ErrorIs(t, err, ErrFormChanged)
}

func TestAFailedReadIsNotKept(t *testing.T) {
	tickets, fake, forms, _ := reusing(t, 5*time.Minute)
	fake.feesErr = &cvent.Error{Reason: cvent.ReasonServerError, Status: 503}
	_, err := tickets.Offer(context.Background(), eventUID)
	require.Error(t, err)
	_, _, err = tickets.CheckSubmission(context.Background(), eventUID, submission(fake.questions))
	require.Error(t, err)
	assert.False(t, forms.kept(cventEventID))
	assert.Zero(t, forms.saves)
}

func TestAnUnusableKeptReadIsReadFromCvent(t *testing.T) {
	for name, spoil := range map[string]func(m *memForms){
		"not loaded":       func(m *memForms) { m.loadErr = errors.New("bucket unavailable") },
		"not gzip":         func(m *memForms) { m.data[cventEventID] = []byte("not gzip") },
		"truncated":        func(m *memForms) { m.data[cventEventID] = mustEncode(t, twiceQuestioned())[:10] },
		"no event":         func(m *memForms) { m.data[cventEventID] = mustEncode(t, &cventData{event: &cvent.Event{}}) },
		"a question twice": func(m *memForms) { m.data[cventEventID] = mustEncode(t, twiceQuestioned()) },
	} {
		t.Run(name, func(t *testing.T) {
			tickets, fake, forms, _ := reusing(t, 5*time.Minute)
			_, err := tickets.Offer(context.Background(), eventUID)
			require.NoError(t, err)
			spoil(forms)
			_, _, err = tickets.CheckSubmission(context.Background(), eventUID, submission(fake.questions))
			require.NoError(t, err)
			assert.Equal(t, int32(2*formReads), fake.reads.Load())
		})
	}
}

func mustEncode(t *testing.T, d *cventData) []byte {
	t.Helper()
	raw, err := encodeForm(d)
	require.NoError(t, err)
	return raw
}

func twiceQuestioned() *cventData {
	f := newFake()
	return &cventData{event: &f.event, types: f.types, items: f.items, fees: f.fees,
		questions: append(f.questions, f.questions[0])}
}

func TestAReadNotKeptIsReadAgainNextTime(t *testing.T) {
	tickets, fake, forms, _ := reusing(t, 5*time.Minute)
	forms.saveErr = errors.New("bucket unavailable")
	_, err := tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err, "keeping the read is best effort")
	_, err = tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)
	assert.Equal(t, int32(2*formReads), fake.reads.Load())
}

func TestNoKeptReadIsNotAWarning(t *testing.T) {
	logs := captureLogs(t)
	tickets, _, _, _ := reusing(t, 5*time.Minute)
	_, err := tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)
	assert.NotContains(t, logs.String(), "not loaded", "an event read for the first time")
}

func TestNoReuseWindowReadsCventEveryTime(t *testing.T) {
	for name, window := range map[string]time.Duration{"zero": 0, "negative": -time.Minute} {
		t.Run(name, func(t *testing.T) {
			tickets, fake, forms, _ := reusing(t, window)
			_, err := tickets.Offer(context.Background(), eventUID)
			require.NoError(t, err)
			_, _, err = tickets.CheckSubmission(context.Background(), eventUID, submission(fake.questions))
			require.NoError(t, err)
			tickets.Forget(context.Background(), cventEventID)
			assert.Equal(t, int32(2*formReads), fake.reads.Load())
			assert.Zero(t, forms.saves)
			assert.Zero(t, forms.forgets)
			assert.Zero(t, forms.loads, "the cache is not read")
		})
	}
	t.Run("no cache", func(t *testing.T) {
		fake := newFake()
		tickets := newTickets(t, true, fake).WithFormReuse(nil, time.Minute)
		_, err := tickets.Offer(context.Background(), eventUID)
		require.NoError(t, err)
		_, err = tickets.Offer(context.Background(), eventUID)
		require.NoError(t, err)
		tickets.Forget(context.Background(), cventEventID)
		assert.Equal(t, int32(2*formReads), fake.reads.Load())
	})
	t.Run("no tickets", func(t *testing.T) {
		var tickets *Tickets
		assert.NotPanics(t, func() { tickets.Forget(context.Background(), cventEventID) })
	})
}

func TestForgettingTheKeptReadMakesTheNextReadCvent(t *testing.T) {
	tickets, fake, forms, _ := reusing(t, 5*time.Minute)
	_, err := tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)
	tickets.Forget(context.Background(), cventEventID)
	assert.False(t, forms.kept(cventEventID))
	_, err = tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)
	assert.Equal(t, int32(2*formReads), fake.reads.Load())
}

func TestAKeptReadIsStillCheckedAgainstTheConfiguration(t *testing.T) {
	tickets, fake, forms, _ := reusing(t, 5*time.Minute)
	_, err := tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)
	closed := newFake()
	closed.event.Status = "Closed"
	forms.data[cventEventID] = mustEncode(t, &cventData{event: &closed.event, types: closed.types,
		items: closed.items, fees: closed.fees, questions: closed.questions})

	_, _, err = tickets.CheckSubmission(context.Background(), eventUID, submission(fake.questions))
	assert.Equal(t, ReasonEventClosed, reason(t, err), "the kept read is checked as a new one is")
}

func TestAFormOpenFromAKeptReadIsMeasuredAtNoCalls(t *testing.T) {
	tickets, _, _, _ := reusing(t, 5*time.Minute)
	reader := sdkmetric.NewManualReader()
	tickets.metrics = newMetrics(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	_, err := tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)
	_, err = tickets.Offer(context.Background(), eventUID)
	require.NoError(t, err)
	assert.Equal(t, map[attribute.Distinct]int64{attrs(attribute.String("operation", opFormOpen)): 2},
		collected(t, reader)[MetricCventCalls], "both opens are counted")
}

func TestARegistrationReusingTheFormSpendsNoFormRead(t *testing.T) {
	run := func(reuse bool) int32 {
		h := newHarness(t)
		if reuse {
			h.r.tickets.WithFormReuse(newMemForms(), 5*time.Minute)
			_, err := h.r.tickets.Offer(context.Background(), eventUID)
			require.NoError(t, err)
		}
		before := h.writer.calls.Load() + h.reader.reads.Load()
		h.register(t, "key-1")
		return h.writer.calls.Load() + h.reader.reads.Load() - before
	}
	assert.Equal(t, run(false)-formReads, run(true))
}

func TestACreateCventRefusedDropsTheKeptForm(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		kept bool
	}{
		"refused values":       {&cvent.Error{Reason: cvent.ReasonItemRejected, Status: http.StatusBadRequest}, false},
		"refused":              {&cvent.Error{Reason: cvent.ReasonRejected, Status: http.StatusUnprocessableEntity}, false},
		"refused credentials":  {&cvent.Error{Reason: cvent.ReasonForbidden, Status: http.StatusForbidden}, true},
		"outcome unknown":      {&cvent.Error{Reason: cvent.ReasonOutcomeUnknown}, true},
		"refused item, denied": {&cvent.Error{Reason: cvent.ReasonItemRejected, Status: http.StatusForbidden}, true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			forms := newMemForms()
			h.r.tickets.WithFormReuse(forms, 5*time.Minute)
			_, err := h.r.tickets.Offer(context.Background(), eventUID)
			require.NoError(t, err)
			h.writer.attendeeErr = tc.err
			h.register(t, "key-1")
			assert.Equal(t, tc.kept, forms.kept(cventEventID))
		})
	}
}

func TestAReacceptanceCventRefusedDropsTheKeptForm(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		kept bool
	}{
		"refused values":      {&cvent.Error{Reason: cvent.ReasonItemRejected, Status: http.StatusBadRequest}, false},
		"refused credentials": {&cvent.Error{Reason: cvent.ReasonForbidden, Status: http.StatusForbidden}, true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			forms := newMemForms()
			h.r.tickets.WithFormReuse(forms, 5*time.Minute)
			h.cancelledInCvent()
			_, err := h.r.tickets.Offer(context.Background(), eventUID)
			require.NoError(t, err)
			h.writer.reacceptErr = tc.err
			h.register(t, "key-1")
			require.NotEmpty(t, h.writer.reaccepts, "re-accepted, not created")
			assert.Equal(t, tc.kept, forms.kept(cventEventID))
		})
	}
}

// gzipped compresses plain as a kept read is.
func gzipped(t *testing.T, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(plain)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func TestAKeptReadDecodingPastTheLimitIsRefused(t *testing.T) {
	f := newFake()
	plain, err := json.Marshal(storedForm{Event: f.event, Types: f.types, Items: f.items, Fees: f.fees,
		Questions: f.questions})
	require.NoError(t, err)
	padded := append(bytes.Clone(plain), bytes.Repeat([]byte(" "), maxFormReadDecoded+1-len(plain))...)

	_, err = decodeForm(gzipped(t, padded[:maxFormReadDecoded]))
	require.NoError(t, err, "valid up to the limit")
	_, err = decodeForm(gzipped(t, padded))
	require.Error(t, err, "the same read one byte past it")
}
