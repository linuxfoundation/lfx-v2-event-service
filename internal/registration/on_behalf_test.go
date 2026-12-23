// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

const (
	registrar = "boss"
)

// onBehalfOf is the person lfid, registered by registrar.
var onBehalfOf = Registrant{Principal: lfid, Email: email, RegisteredBy: registrar}

func (h *harness) onBehalfRequest(key string) CreateRequest {
	req := h.request(key)
	req.Contact = &ContactDetails{FirstName: "Janet", LastName: "Doer", Company: "Registrar Typed Co"}
	return req
}

func (h *harness) registerOnBehalf(t *testing.T, key string) *attempts.Attempt {
	t.Helper()
	a, err := h.r.Register(context.Background(), onBehalfOf, h.onBehalfRequest(key))
	require.NoError(t, err)
	require.NotNil(t, a)
	return a
}

func TestOnBehalfTheRegistrationIsTheAttendees(t *testing.T) {
	h := newHarness(t)

	a := h.registerOnBehalf(t, "key-1")

	assert.Equal(t, lfid, a.Principal)
	assert.True(t, h.store.IsRegistrar(a, registrar))
	assert.False(t, a.CreatedAt.IsZero())
	require.Len(t, h.writer.contactCreates, 1)
	assert.Equal(t, lfid, h.writer.contactCreates[0].SourceID)
	assert.Equal(t, email, h.writer.contactCreates[0].Email)
	assert.Equal(t, "Janet", h.writer.contactCreates[0].FirstName, "as the registrar entered it")
	require.Len(t, h.writer.attendeeCreates, 1)
	assert.False(t, h.writer.attendeeCreates[0].SendEmail)

	exported, err := h.store.Export(context.Background(), lfid, eventUID)
	require.NoError(t, err)
	require.Len(t, exported, 1, "the attendee's export covers attempts made for them")
	assert.True(t, h.store.IsRegistrar(exported[0], registrar))

	for _, key := range h.keys(t) {
		entry, err := h.kv.Get(context.Background(), key)
		require.NoError(t, err)
		assert.NotContains(t, string(entry.Value()), registrar, "who registered is not kept")
	}
}

func TestTheRegistrarsHashLinksNoTwoAttempts(t *testing.T) {
	a := newHarness(t).registerOnBehalf(t, "key-1")
	b := newHarness(t).registerOnBehalf(t, "key-1")

	assert.Len(t, a.RegisteredByHash, 64)
	assert.NotEqual(t, a.RegisteredByHash, b.RegisteredByHash, "one registrar, two attempts")
}

func TestOnBehalfLeavesTheAttendeesContactAsItIs(t *testing.T) {
	h := newHarness(t)
	h.writer.contacts = []cvent.Contact{{ID: contactID, Email: email, SourceID: lfid, Named: true,
		HasFirstName: true, HasLastName: true}}

	h.registerOnBehalf(t, "key-1")

	assert.Empty(t, h.writer.contactUpdates)
	assert.Empty(t, h.writer.contactCreates)
}

func TestOnBehalfFillsOnlyAMissingName(t *testing.T) {
	h := newHarness(t)
	h.writer.contacts = []cvent.Contact{{ID: contactID, Email: email, SourceID: lfid}}

	h.registerOnBehalf(t, "key-1")

	require.Len(t, h.writer.contactUpdates, 1)
	assert.Equal(t, cvent.ContactUpdate{FirstName: "Janet", LastName: "Doer"}, h.writer.contactUpdates[0])
}

func TestOnBehalfNeedsTheAttendeesDetails(t *testing.T) {
	h := newHarness(t)

	_, err := h.r.Register(context.Background(), onBehalfOf, h.request("key-1"))

	var bad *InvalidRequestError
	require.ErrorAs(t, err, &bad)
	assert.Zero(t, h.writer.creates())
}

func TestOnBehalfRetryIsAnsweredFromTheStore(t *testing.T) {
	h := newHarness(t)
	first := h.registerOnBehalf(t, "key-1")
	calls := h.writer.calls.Load()

	again := h.registerOnBehalf(t, "key-1")

	assert.Equal(t, first.UID, again.UID)
	assert.Equal(t, calls, h.writer.calls.Load())
	// Another key is refused while it is pending, and still once it settles:
	// no key is accepted that a retry could not be answered for.
	_, err := h.r.Register(context.Background(), onBehalfOf, h.onBehalfRequest("key-2"))
	assert.ErrorIs(t, err, ErrAlreadyRegistered)
	_, err = h.store.Confirm(context.Background(), first.UID, confirmation)
	require.NoError(t, err)
	_, err = h.r.Register(context.Background(), onBehalfOf, h.onBehalfRequest("key-2"))
	assert.ErrorIs(t, err, ErrAlreadyRegistered)
	assert.Equal(t, first.UID, h.registerOnBehalf(t, "key-1").UID, "a retry of the first is still answered")
	assert.Equal(t, 1, h.writer.creates())
}

func TestOnBehalfSaysNothingOfAnotherPersonsAttempt(t *testing.T) {
	h := newHarness(t)
	h.register(t, "key-1") // the attendee registered themselves

	_, err := h.r.Register(context.Background(), onBehalfOf, h.onBehalfRequest("key-1"))
	assert.ErrorIs(t, err, ErrAlreadyRegistered, "the same key is no replay for another caller")

	other := onBehalfOf
	other.RegisteredBy = "asmith"
	h2 := newHarness(t)
	h2.registerOnBehalf(t, "key-1")
	_, err = h2.r.Register(context.Background(), other, h2.onBehalfRequest("key-1"))
	assert.ErrorIs(t, err, ErrAlreadyRegistered)
	assert.Equal(t, 1, h2.writer.creates())
}

func TestOnBehalfOfSomeoneRegisteredOnCvent(t *testing.T) {
	h := newHarness(t)
	h.writer.contacts = []cvent.Contact{{ID: otherID, Email: email}}
	h.writer.attendees[otherID] = []cvent.Attendee{{ID: attendee, Status: "Accepted"}}

	a := h.registerOnBehalf(t, "key-1")

	assert.Equal(t, attempts.StateRejected, a.State)
	assert.Equal(t, CodeAlreadyRegistered, a.ErrorCode)
	assert.Zero(t, h.writer.creates())
}

func TestOnBehalfWithACodeThatBringsThePriceToZero(t *testing.T) {
	h := newDiscountHarness(t)
	req := h.onBehalfRequest("key-1")
	req.Submission.RegistrationTypeID = sponsorType
	req.Submission.DiscountCode = codeFree
	h.writer.onCreateAttendee = h.chargedInFull

	a, err := h.r.Register(context.Background(), onBehalfOf, req)

	require.NoError(t, err)
	assert.True(t, h.store.IsRegistrar(a, registrar))
	assert.Len(t, h.writer.disc.applies, 1)
}

func TestTheRegistrarReadsStatusAndNothingElse(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.registerOnBehalf(t, "key-1")

	got, asRegistrar, err := h.r.StatusFor(ctx, registrar, a.UID)
	require.NoError(t, err)
	assert.True(t, asRegistrar)
	assert.Equal(t, a.UID, got.UID)
	_, asRegistrar, err = h.r.StatusFor(ctx, lfid, a.UID)
	require.NoError(t, err)
	assert.False(t, asRegistrar)
	_, _, err = h.r.StatusFor(ctx, "asmith", a.UID)
	assert.ErrorIs(t, err, ErrNotOwner)
	_, _, err = h.r.StatusFor(ctx, "", a.UID)
	assert.ErrorIs(t, err, ErrNotOwner)

	// Cancel and edit check ownership with Status.
	_, err = h.r.Status(ctx, registrar, a.UID)
	assert.ErrorIs(t, err, ErrNotOwner)
	_, err = h.r.Cancel(ctx, registrar, a.UID)
	assert.ErrorIs(t, err, ErrNotOwner)

	_, err = h.store.Confirm(ctx, a.UID, confirmation)
	require.NoError(t, err)
	_, err = h.store.MarkCancelled(ctx, a.UID)
	require.NoError(t, err)
	_, _, err = h.r.StatusFor(ctx, registrar, a.UID)
	assert.ErrorIs(t, err, attempts.ErrNotFound, "once cancelled it is the attendee's alone")
}

func (h *harness) keys(t *testing.T) []string {
	t.Helper()
	keys, err := h.kv.Keys(context.Background())
	require.NoError(t, err)
	return keys
}

func TestErasingTheAttendeeCoversARegistrationMadeForThem(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.registerOnBehalf(t, "key-1")
	_, err := h.store.Confirm(ctx, a.UID, confirmation)
	require.NoError(t, err)
	_, err = h.store.MarkCancelled(ctx, a.UID)
	require.NoError(t, err)

	require.NoError(t, h.store.Erase(ctx, lfid, eventUID))

	_, _, err = h.r.StatusFor(ctx, registrar, a.UID)
	assert.ErrorIs(t, err, attempts.ErrNotFound)
}
