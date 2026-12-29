// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

func extend(uid, key, date string) ExpiryRequest {
	return ExpiryRequest{EventUID: event, UID: uid, IdempotencyKey: key, Principal: "issuer-lfid", ExpiresOn: date}
}

// expiring is a fixture with an event that ends on 2027-06-30 and one code,
// which expires on 2027-03-31.
func expiring(t *testing.T) (*fixture, *Code) {
	t.Helper()
	f := newFixture(t)
	f.cvent.endDate = "2027-06-30T17:00:00Z"
	req := request("k1")
	req.AdmissionItemIDs = []string{itemA}
	code := f.create(t, req)
	f.cvent.linked = nil
	return f, code
}

func TestExtendExpiryWritesCventThenTheRecord(t *testing.T) {
	f, code := expiring(t)
	ctx := context.Background()

	got, err := f.codes.ExtendExpiry(ctx, extend(code.UID, "e1", "2027-06-30"))

	require.NoError(t, err)
	assert.Equal(t, "2027-06-30", got.ExpiresOn)
	assert.Equal(t, code.Code, got.Code)
	assert.Equal(t, code.Capacity, got.Capacity)
	require.Len(t, f.cvent.extended, 1)
	want := f.cvent.created[0]
	want.EffectiveTo = "2027-06-30"
	assert.Equal(t, want, f.cvent.extended[0])
	assert.Equal(t, []string{itemA}, f.cvent.linked)

	// The same request again writes nothing, and its key is for no other.
	again, err := f.codes.ExtendExpiry(ctx, extend(code.UID, "e1", "2027-06-30"))
	require.NoError(t, err)
	assert.Equal(t, "2027-06-30", again.ExpiresOn)
	assert.Len(t, f.cvent.extended, 1)
	_, err = f.codes.ExtendExpiry(ctx, extend(code.UID, "e1", "2027-05-31"))
	assert.ErrorIs(t, err, ErrConflict)
	f.noLeak(t, code.Code)
}

func TestExtendExpiryBringsBackAnExpiredCode(t *testing.T) {
	f, code := expiring(t)
	ctx := context.Background()
	f.now = f.now.AddDate(0, 3, 0)
	require.NoError(t, f.codes.Count(ctx))
	expired, err := f.codes.Get(ctx, event, company, code.UID)
	require.NoError(t, err)
	require.False(t, expired.Active)

	got, err := f.codes.ExtendExpiry(ctx, extend(code.UID, "e1", "2027-06-30"))

	require.NoError(t, err)
	assert.True(t, got.Active)
	_, err = f.codes.RaiseCapacity(ctx, raise(code.UID, "r1", 9))
	assert.NoError(t, err, "uses can be added again")
}

func TestExtendExpiryRefusals(t *testing.T) {
	f, code := expiring(t)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		req  ExpiryRequest
		want error
	}{
		"earlier":       {extend(code.UID, "e1", "2027-03-30"), ErrNotLater},
		"the same day":  {extend(code.UID, "e2", "2027-03-31"), ErrNotLater},
		"after the end": {extend(code.UID, "e3", "2027-07-01"), ErrAfterEventEnd},
		"not a date":    {extend(code.UID, "e4", "June"), ErrInvalid},
		"no key":        {extend(code.UID, "", "2027-05-31"), ErrInvalid},
		"no such code":  {extend("00000000-0000-4000-8000-000000000000", "e5", "2027-05-31"), ErrNotFound},
		"not a uid":     {extend("nope", "e6", "2027-05-31"), ErrNotFound},
		"no such event": {ExpiryRequest{EventUID: "another", UID: code.UID, IdempotencyKey: "e7", Principal: "p", ExpiresOn: "2027-05-31"}, ErrNotFound},
	} {
		_, err := f.codes.ExtendExpiry(ctx, tc.req)
		assert.ErrorIs(t, err, tc.want, name)
	}
	f.now = f.now.AddDate(0, 4, 0)
	_, err := f.codes.ExtendExpiry(ctx, extend(code.UID, "e8", "2027-04-30"))
	assert.ErrorIs(t, err, ErrInvalid, "a date already past")
	assert.Empty(t, f.cvent.extended)
}

func TestExtendExpiryUsesTheEventsDay(t *testing.T) {
	f, code := expiring(t)
	// 02:00 UTC on 1 July is still 30 June in Los Angeles.
	f.cvent.timezone, f.cvent.endDate = "America/Los_Angeles", "2027-07-01T02:00:00Z"
	_, err := f.codes.ExtendExpiry(context.Background(), extend(code.UID, "e1", "2027-07-01"))
	assert.ErrorIs(t, err, ErrAfterEventEnd)
	_, err = f.codes.ExtendExpiry(context.Background(), extend(code.UID, "e2", "2027-06-30"))
	assert.NoError(t, err)
}

func TestExtendExpiryCventFailures(t *testing.T) {
	f, code := expiring(t)
	ctx := context.Background()

	for name, tc := range map[string]struct {
		set  func()
		want error
	}{
		"event unreadable": {func() { f.cvent.eventErr = &cvent.Error{Reason: cvent.ReasonRateLimited} }, ErrUnavailable},
		"no end date":      {func() { f.cvent.endDate = "" }, ErrUnavailable},
		"refused":          {func() { f.cvent.extendErr = &cvent.Error{Reason: cvent.ReasonRejected} }, ErrInvalid},
		"gone":             {func() { f.cvent.extendErr = &cvent.Error{Reason: cvent.ReasonNotFound} }, ErrNotFound},
		"unknown":          {func() { f.cvent.extendErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown} }, ErrUnavailable},
	} {
		f.cvent.eventErr, f.cvent.extendErr, f.cvent.endDate = nil, nil, "2027-06-30T17:00:00Z"
		tc.set()
		_, err := f.codes.ExtendExpiry(ctx, extend(code.UID, name, "2027-05-31"))
		assert.ErrorIs(t, err, tc.want, name)
		got, err := f.codes.Get(ctx, event, company, code.UID)
		require.NoError(t, err)
		assert.Equal(t, "2027-03-31", got.ExpiresOn, "%s: the record waits for Cvent", name)
	}

	// The unfinished request may be sent again with its key.
	f.cvent.eventErr, f.cvent.extendErr, f.cvent.endDate = nil, nil, "2027-06-30T17:00:00Z"
	got, err := f.codes.ExtendExpiry(ctx, extend(code.UID, "unknown", "2027-05-31"))
	require.NoError(t, err)
	assert.Equal(t, "2027-05-31", got.ExpiresOn)
	f.noLeak(t, code.Code)
}

func TestCreateRefusesASecondLiveCode(t *testing.T) {
	f, code := expiring(t)
	ctx := context.Background()

	_, err := f.codes.Create(ctx, request("k2"))
	var exists *ExistsError
	require.ErrorAs(t, err, &exists)
	assert.Equal(t, code.UID, exists.UID)
	assert.ErrorIs(t, err, ErrExists)
	assert.Len(t, f.cvent.created, 1, "nothing reached Cvent")

	other2 := request("k3")
	other2.CompanyUID = other
	f.create(t, other2)

	// Once it has expired another may be issued, and it cannot then come back.
	f.now = f.now.AddDate(0, 3, 0)
	require.NoError(t, f.codes.Count(ctx))
	next := request("k4")
	next.ExpiresOn = "2027-05-31"
	second := f.create(t, next)
	_, err = f.codes.ExtendExpiry(ctx, extend(code.UID, "e1", "2027-06-30"))
	require.ErrorAs(t, err, &exists)
	assert.Equal(t, second.UID, exists.UID)
	assert.Empty(t, f.cvent.extended)
}

func TestAPendingCodeBlocksAnother(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.cvent.createErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	_, err := f.codes.Create(ctx, request("k1"))
	require.ErrorIs(t, err, ErrUnavailable)
	f.cvent.createErr = nil
	_, err = f.codes.Create(ctx, request("k2"))
	assert.ErrorIs(t, err, ErrExists)

	// Given up, it no longer does.
	f.now = f.now.Add(giveUpAfter + 1)
	_, err = f.codes.Create(ctx, request("k1"))
	require.ErrorIs(t, err, ErrUnavailable)
	f.create(t, request("k2"))
}

func TestConcurrentCreatesMakeOneCode(t *testing.T) {
	f := newFixture(t)
	errs := make([]error, 4)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = f.codes.Create(context.Background(), request(string(rune('a'+i))))
		}()
	}
	wg.Wait()
	made := 0
	for _, err := range errs {
		if err == nil {
			made++
			continue
		}
		assert.True(t, errors.Is(err, ErrExists) || errors.Is(err, ErrUnavailable), err.Error())
	}
	assert.Equal(t, 1, made)
	assert.Len(t, f.cvent.created, 1)
}

func TestACountInProgressDoesNotUndoAnExtension(t *testing.T) {
	f, code := expiring(t)
	ctx := context.Background()
	f.now = f.now.AddDate(0, 3, 0)
	f.cvent.onLines = func() {
		f.cvent.onLines = nil
		_, err := f.codes.ExtendExpiry(ctx, extend(code.UID, "e1", "2027-06-30"))
		require.NoError(t, err)
	}

	require.NoError(t, f.codes.Count(ctx))

	got, err := f.codes.Get(ctx, event, company, code.UID)
	require.NoError(t, err)
	assert.True(t, got.Active)
	_, err = f.codes.Create(ctx, withExpiry(request("k2"), "2027-05-31"))
	assert.ErrorIs(t, err, ErrExists)
}

func TestAnUnfinishedExtensionStillHoldsTheCompany(t *testing.T) {
	f, code := expiring(t)
	ctx := context.Background()
	f.now = f.now.AddDate(0, 3, 0)
	require.NoError(t, f.codes.Count(ctx))
	f.cvent.extendErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	_, err := f.codes.ExtendExpiry(ctx, extend(code.UID, "e1", "2027-06-30"))
	require.ErrorIs(t, err, ErrUnavailable)

	next := withExpiry(request("k2"), "2027-05-31")
	_, err = f.codes.Create(ctx, next)
	assert.ErrorIs(t, err, ErrExists)

	// Sent again and refused, it still does: the first sending may have landed.
	f.cvent.extendErr = &cvent.Error{Reason: cvent.ReasonRejected}
	_, err = f.codes.ExtendExpiry(ctx, extend(code.UID, "e1", "2027-06-30"))
	require.ErrorIs(t, err, ErrInvalid)
	_, err = f.codes.Create(ctx, next)
	assert.ErrorIs(t, err, ErrExists)
}

func TestARefusedExtensionHoldsNothing(t *testing.T) {
	f, code := expiring(t)
	ctx := context.Background()
	f.now = f.now.AddDate(0, 3, 0)
	require.NoError(t, f.codes.Count(ctx))
	f.cvent.extendErr = &cvent.Error{Reason: cvent.ReasonRejected}

	// Refused twice with one key: each is a first sending.
	for range 2 {
		_, err := f.codes.ExtendExpiry(ctx, extend(code.UID, "e1", "2027-06-30"))
		require.ErrorIs(t, err, ErrInvalid)
	}
	f.create(t, withExpiry(request("k2"), "2027-05-31"))
}

func TestAnUnfinishedExtensionIsNotRecordedShorter(t *testing.T) {
	f, code := expiring(t)
	ctx := context.Background()
	f.cvent.extendErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	_, err := f.codes.ExtendExpiry(ctx, extend(code.UID, "june", "2027-06-15"))
	require.ErrorIs(t, err, ErrUnavailable)

	// Cvent may work until 15 June: another request cannot record less.
	f.cvent.extendErr = nil
	_, err = f.codes.ExtendExpiry(ctx, extend(code.UID, "may", "2027-05-31"))
	assert.ErrorIs(t, err, ErrNotLater)

	// A later one that is refused for good leaves 15 June unfinished.
	f.cvent.extendErr = &cvent.Error{Reason: cvent.ReasonRejected}
	_, err = f.codes.ExtendExpiry(ctx, extend(code.UID, "late", "2027-06-30"))
	require.ErrorIs(t, err, ErrInvalid)
	f.cvent.extendErr = nil
	_, err = f.codes.ExtendExpiry(ctx, extend(code.UID, "may", "2027-05-31"))
	assert.ErrorIs(t, err, ErrNotLater)

	got, err := f.codes.ExtendExpiry(ctx, extend(code.UID, "june", "2027-06-15"))
	require.NoError(t, err)
	assert.Equal(t, "2027-06-15", got.ExpiresOn)
}

func TestALiveCodeIsExtendedThoughTheCompanyHasAnother(t *testing.T) {
	f, code := expiring(t)
	ctx := context.Background()
	// A second code from before one per company was enforced.
	r, _, err := f.codes.store.get(ctx, f.codes.store.recordKey(event, code.UID))
	require.NoError(t, err)
	r.UID = "00000000-0000-8000-a000-000000000001"
	require.NoError(t, f.codes.store.create(ctx, r))

	_, err = f.codes.ExtendExpiry(ctx, extend(code.UID, "e1", "2027-06-30"))
	assert.NoError(t, err)
}

func TestARecordThatCannotBeReadStopsAnotherCode(t *testing.T) {
	f := newFixture(t)
	_, err := f.kv.Put(context.Background(), f.codes.store.recordKey(event, "broken"), []byte("{"))
	require.NoError(t, err)
	_, err = f.codes.Create(context.Background(), request("k1"))
	assert.ErrorIs(t, err, ErrUnavailable)
	assert.Empty(t, f.cvent.created)
}

func withExpiry(req Request, date string) Request {
	req.ExpiresOn = date
	return req
}
