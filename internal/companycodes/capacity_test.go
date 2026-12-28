// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

func raise(uid, key string, capacity int) CapacityRequest {
	return CapacityRequest{EventUID: event, UID: uid, IdempotencyKey: key, Principal: "issuer-lfid", Capacity: capacity}
}

func TestRaiseCapacityWritesCventThenTheRecord(t *testing.T) {
	f := newFixture(t)
	req := request("k1")
	req.AdmissionItemIDs = []string{itemA}
	code := f.create(t, req)
	f.cvent.linked = nil

	raised, err := f.codes.RaiseCapacity(context.Background(), raise(code.UID, "r1", 9))

	require.NoError(t, err)
	assert.Equal(t, 9, raised.Capacity)
	assert.Equal(t, code.Code, raised.Code)
	require.Len(t, f.cvent.raised, 1)
	want := f.cvent.created[0]
	want.Capacity = 9
	assert.Equal(t, want, f.cvent.raised[0], "everything but the capacity is as created")
	assert.Equal(t, []string{itemA}, f.cvent.linked)

	// The same request again writes nothing.
	again, err := f.codes.RaiseCapacity(context.Background(), raise(code.UID, "r1", 9))
	require.NoError(t, err)
	assert.Equal(t, 9, again.Capacity)
	assert.Len(t, f.cvent.raised, 1)

	_, err = f.codes.RaiseCapacity(context.Background(), raise(code.UID, "r1", 12))
	assert.ErrorIs(t, err, ErrConflict)
	f.noLeak(t, code.Code)
}

func TestRaiseCapacityRefusals(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	code := f.create(t, request("k1"))
	key := f.codes.store.recordKey(event, code.UID)
	// Three used and two addresses held: five of five are taken.
	_, err := f.codes.store.update(ctx, key, func(r *record) bool {
		r.Used, r.SharedTo = 3, []string{"a", "b"}
		return true
	})
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		req  CapacityRequest
		want error
	}{
		"below used and held": {raise(code.UID, "r1", 4), ErrBelowInUse},
		"not increased":       {raise(code.UID, "r2", 5), ErrNotIncreased},
		"too many":            {raise(code.UID, "r3", cvent.MaxDiscountCapacity+1), ErrInvalid},
		"none":                {raise(code.UID, "r4", 0), ErrInvalid},
		"no such code":        {raise("00000000-0000-4000-8000-000000000000", "r5", 9), ErrNotFound},
		"not a uid":           {raise("nope", "r6", 9), ErrNotFound},
	} {
		_, err := f.codes.RaiseCapacity(ctx, tc.req)
		assert.ErrorIs(t, err, tc.want, name)
	}

	f.now = f.now.AddDate(1, 0, 0)
	_, err = f.codes.RaiseCapacity(ctx, raise(code.UID, "r7", 9))
	assert.ErrorIs(t, err, ErrExpired)
	assert.Empty(t, f.cvent.raised)
}

func TestRaiseCapacityCventFailures(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	code := f.create(t, request("k1"))

	f.cvent.raiseErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	_, err := f.codes.RaiseCapacity(ctx, raise(code.UID, "r1", 9))
	assert.ErrorIs(t, err, ErrUnavailable)
	read, err := f.codes.Get(ctx, event, company, code.UID)
	require.NoError(t, err)
	assert.Equal(t, 5, read.Capacity, "the record waits for Cvent")

	// The same request again finishes it, and the claim was released.
	f.cvent.raiseErr = nil
	raised, err := f.codes.RaiseCapacity(ctx, raise(code.UID, "r1", 9))
	require.NoError(t, err)
	assert.Equal(t, 9, raised.Capacity)

	f.cvent.raiseErr = &cvent.Error{Reason: cvent.ReasonRejected}
	_, err = f.codes.RaiseCapacity(ctx, raise(code.UID, "r2", 12))
	assert.ErrorIs(t, err, ErrInvalid)

	f.cvent.raiseErr = errors.New("boom")
	_, err = f.codes.RaiseCapacity(ctx, raise(code.UID, "r3", 12))
	assert.ErrorIs(t, err, ErrUnavailable)
}

func TestRaiseCapacityOneAtATime(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	code := f.create(t, request("k1"))

	var overlapping error
	f.cvent.onRaise = func() {
		f.cvent.onRaise = nil
		_, overlapping = f.codes.RaiseCapacity(ctx, raise(code.UID, "r2", 20))
	}
	raised, err := f.codes.RaiseCapacity(ctx, raise(code.UID, "r1", 9))

	require.NoError(t, err)
	assert.Equal(t, 9, raised.Capacity)
	assert.ErrorIs(t, overlapping, ErrUnavailable)
	assert.Len(t, f.cvent.raised, 1)
}

func TestRaiseCapacityDefinitiveCventRefusals(t *testing.T) {
	f := newFixture(t)
	req := request("k1")
	req.AdmissionItemIDs = []string{itemA}
	code := f.create(t, req)

	f.cvent.raiseErr = &cvent.Error{Reason: cvent.ReasonNotFound}
	_, err := f.codes.RaiseCapacity(context.Background(), raise(code.UID, "r1", 9))
	assert.ErrorIs(t, err, ErrNotFound)

	// Raised in Cvent with a link it will never accept: the record follows.
	f.cvent.raiseErr, f.cvent.linkErr = nil, &cvent.Error{Reason: cvent.ReasonRejected}
	raised, err := f.codes.RaiseCapacity(context.Background(), raise(code.UID, "r2", 9))
	require.NoError(t, err)
	assert.Equal(t, 9, raised.Capacity)
}

func TestAnUnfinishedRaiseIsRefusedOnceTheCodeExpired(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	code := f.create(t, request("k1"))
	f.cvent.raiseErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	_, err := f.codes.RaiseCapacity(ctx, raise(code.UID, "r1", 9))
	require.ErrorIs(t, err, ErrUnavailable)

	f.cvent.raiseErr, f.cvent.raised = nil, nil
	f.now = f.now.AddDate(1, 0, 0)
	_, err = f.codes.RaiseCapacity(ctx, raise(code.UID, "r1", 9))

	assert.ErrorIs(t, err, ErrExpired)
	assert.Empty(t, f.cvent.raised)
}

func TestNoUsesAddedAfterARemapOrAClose(t *testing.T) {
	for name, change := range map[string]func(*platformFixture){
		"removed":  func(f *platformFixture) { f.cvent.eventErr = &cvent.Error{Reason: cvent.ReasonNotFound} },
		"remapped": func(f *platformFixture) { f.codes.platform = remapped(open2ID) },
		"closed":   func(f *platformFixture) { f.cvent.status = "Completed" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPlatformFixture(t)
			f.load(t)
			code, err := f.codes.Create(context.Background(), requestFor("lfOpen", "k1"))
			require.NoError(t, err)
			change(f)

			_, err = f.codes.RaiseCapacity(context.Background(), CapacityRequest{EventUID: "lfOpen", UID: code.UID,
				IdempotencyKey: "r1", Principal: "issuer-lfid", Capacity: 9})

			assert.ErrorIs(t, err, ErrNotAvailable)
			assert.Empty(t, f.cvent.raised)
		})
	}
}
