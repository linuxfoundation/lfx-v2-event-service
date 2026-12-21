// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func discountRequest(key, code, send string) Request {
	r := request(key)
	r.DiscountCode, r.DiscountSend = code, send
	return r
}

func TestADiscountCodeIsSealedAndPartOfWhatAReplayRepeats(t *testing.T) {
	ctx := context.Background()
	b := newBucket(t)()
	s := newStore(t, b, nil)

	first := claimNew(t, s, discountRequest("key-1", "LFXTEST100", "LFXTest100"))

	assert.Equal(t, "LFXTest100", first.Attempt.DiscountCode, "the code the event spells is what is kept")
	assert.Equal(t, DiscountPlanned, first.Attempt.Progress.Discount.Step)
	keys, err := b.Keys(ctx)
	require.NoError(t, err)
	for _, k := range keys {
		entry, err := b.Get(ctx, k)
		require.NoError(t, err)
		assert.NotContains(t, string(entry.Value()), "LFXTest100", "sealed in KV")
		assert.NotContains(t, string(entry.Value()), "LFXTEST100")
	}

	replay, err := s.Claim(ctx, discountRequest("key-1", "LFXTEST100", ""))
	require.NoError(t, err)
	assert.False(t, replay.New)
	assert.Equal(t, first.Attempt.UID, replay.Attempt.UID)

	_, err = s.Claim(ctx, discountRequest("key-1", "OTHER", ""))
	assert.ErrorIs(t, err, ErrIdempotencyConflict, "another code is another submission")
	_, err = s.Claim(ctx, request("key-1"))
	assert.ErrorIs(t, err, ErrIdempotencyConflict, "so is none")
}

func TestAnAttemptWithoutACodeKeepsItsFingerprintAndHasNoDiscount(t *testing.T) {
	s := newStore(t, newBucket(t)(), nil)
	plain := request("key-1")
	before := s.fingerprint(plain)

	assert.Equal(t, before, s.fingerprint(discountRequest("key-1", "", "")), "no code, no change to the fingerprint")
	assert.NotEqual(t, before, s.fingerprint(discountRequest("key-1", "A", "")))

	// A code typed on a free ticket is part of the replay but applies nothing.
	claim := claimNew(t, s, discountRequest("key-2", "A", ""))
	assert.Empty(t, claim.Attempt.Progress.Discount.Step)
	assert.Empty(t, claim.Attempt.DiscountCode)
}

func TestTheDiscountStepNeverMovesBackAndIsDroppedOnConfirm(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, newBucket(t)(), nil)
	claim := claimNew(t, s, discountRequest("key-1", "A", "A"))
	uid := claim.Attempt.UID

	a, err := s.RecordDiscount(ctx, uid, DiscountApplying, "item-1", true)
	require.NoError(t, err)
	assert.Equal(t, 1, a.Progress.Discount.Tries)
	assert.False(t, a.Progress.Discount.SentAt.IsZero())

	a, err = s.RecordDiscount(ctx, uid, DiscountApplying, "", true)
	require.NoError(t, err)
	assert.Equal(t, 2, a.Progress.Discount.Tries, "a second send of the same step is counted")
	assert.Equal(t, "item-1", a.Progress.Discount.ItemID)

	a, err = s.ClearDiscountSend(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, 1, a.Progress.Discount.Tries)
	assert.True(t, a.Progress.Discount.SentAt.IsZero(), "a send Cvent did not process is forgotten")

	_, err = s.RecordDiscount(ctx, uid, DiscountApplied, "", false)
	require.NoError(t, err)
	_, err = s.RecordDiscount(ctx, uid, DiscountPlanned, "", false)
	assert.ErrorIs(t, err, ErrInvalidTransition)
	_, err = s.RecordDiscount(ctx, uid, DiscountStep("later"), "", false)
	assert.ErrorIs(t, err, ErrInvalidRequest)

	other := request("key-2")
	other.Principal = "someone-else"
	plain := claimNew(t, s, other)
	_, err = s.RecordDiscount(ctx, plain.Attempt.UID, DiscountApplying, "", true)
	assert.ErrorIs(t, err, ErrInvalidTransition, "an attempt without a code has no discount to record")

	_, err = s.MarkCreating(ctx, uid, claim.LeaseToken)
	require.NoError(t, err)
	_, err = s.MarkAwaiting(ctx, uid, "attendee-1")
	require.NoError(t, err)
	a, err = s.Confirm(ctx, uid, "CONF-1")
	require.NoError(t, err)
	assert.Empty(t, a.DiscountCode, "the code is dropped once confirmed")
}

func TestDiscountStepsOrder(t *testing.T) {
	assert.True(t, DiscountRefunded.AtLeast(DiscountApplied))
	assert.True(t, DiscountApplied.AtLeast(DiscountApplied))
	assert.False(t, DiscountApplying.AtLeast(DiscountApplied))
	assert.False(t, DiscountStep("").AtLeast(DiscountPlanned))
}
