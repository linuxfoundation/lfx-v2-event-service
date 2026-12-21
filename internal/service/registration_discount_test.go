// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

type fakeDiscounts struct {
	check *registration.DiscountCheck
	err   error
	calls int
	code  string
}

func (f *fakeDiscounts) CheckDiscount(_ context.Context, _, _, _, code string) (*registration.DiscountCheck, error) {
	f.calls++
	f.code = code
	return f.check, f.err
}

func discountHandler(d DiscountChecker) http.Handler {
	mux := goahttp.NewMuxer()
	s := NewService(fakeAuth{}, nil, &fakeRegistrar{attempt: &attempts.Attempt{}})
	if d != nil {
		s.WithDiscounts(d)
	}
	server := svcsvr.New(svc.NewEndpoints(s), mux, goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	svcsvr.Mount(mux, server)
	return mux
}

const discountBody = `{"registration_type_id": "type-1", "admission_item_id": "item-1", "discount_code": "lfxtest100"}`

func postDiscount(t *testing.T, h http.Handler, token, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/events/lfx-event/registration-discount-check", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return rec, out
}

func TestADiscountCheckAnswersNativeWhenThePriceIsZero(t *testing.T) {
	d := &fakeDiscounts{check: &registration.DiscountCheck{Valid: true, Code: "LFXTEST100", Currency: "USD",
		PriceBeforeMinor: 1000, PriceAfterMinor: 0, Native: true, FallbackURL: "https://cvent.me/example"}}

	rec, body := postDiscount(t, discountHandler(d), "good", discountBody)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, map[string]any{"valid": true, "route": "native",
		"price_before": map[string]any{"amount_minor": float64(1000), "currency": "USD"},
		"price_after":  map[string]any{"amount_minor": float64(0), "currency": "USD"}}, body,
		"a native result carries no Cvent link and no code to copy")
	assert.Equal(t, "lfxtest100", d.code, "the registration layer normalizes it")
}

func TestADiscountCheckSendsAPriceAboveZeroToCvent(t *testing.T) {
	d := &fakeDiscounts{check: &registration.DiscountCheck{Valid: true, Code: "LFXMEMBER20", Currency: "USD",
		PriceBeforeMinor: 1000, PriceAfterMinor: 800, FallbackURL: "https://cvent.me/example"}}

	rec, body := postDiscount(t, discountHandler(d), "good", discountBody)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "cvent", body["route"])
	assert.Equal(t, "https://cvent.me/example", body["fallback_url"])
	assert.Equal(t, "LFXMEMBER20", body["fallback_code"], "the code to enter on Cvent")
	assert.Equal(t, float64(800), body["price_after"].(map[string]any)["amount_minor"])
}

func TestADiscountCheckOfACodeThatDoesNotApplyReturnsTheReasonAndNoCode(t *testing.T) {
	d := &fakeDiscounts{check: &registration.DiscountCheck{Reason: registration.DiscountInactive, Currency: "USD",
		PriceBeforeMinor: 1000, PriceAfterMinor: 1000, FallbackURL: "https://cvent.me/example"}}

	rec, body := postDiscount(t, discountHandler(d), "good", discountBody)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, false, body["valid"])
	assert.Equal(t, "inactive", body["reason"])
	assert.NotContains(t, body, "fallback_code")
	assert.Equal(t, "cvent", body["route"])
}

func TestADiscountCheckOfAFreeTicketKeepsTheNativeRoute(t *testing.T) {
	d := &fakeDiscounts{check: &registration.DiscountCheck{Reason: registration.DiscountNotNeeded, Currency: "USD",
		Native: true}}

	rec, body := postDiscount(t, discountHandler(d), "good", discountBody)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, false, body["valid"])
	assert.Equal(t, "not_needed", body["reason"])
	assert.Equal(t, "native", body["route"], "a code typed on a free ticket does not send the person to Cvent")
}

func TestADiscountCheckIsOffUnlessTurnedOn(t *testing.T) {
	rec, body := postDiscount(t, discountHandler(nil), "good", discountBody)

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "not_found", body["code"])
}

func TestADiscountCheckIsRefusedForAnImpersonatedSession(t *testing.T) {
	d := &fakeDiscounts{}

	rec, body := postDiscount(t, discountHandler(d), "impersonated", discountBody)

	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, "impersonation_not_allowed", body["code"])
	assert.Zero(t, d.calls)
}

func TestDiscountChecksAreRateLimitedPerPrincipal(t *testing.T) {
	d := &fakeDiscounts{check: &registration.DiscountCheck{Currency: "USD", Reason: registration.DiscountUnknown}}
	h := discountHandler(d)

	for range discountCheckBurst {
		rec, _ := postDiscount(t, h, "good", discountBody)
		require.Equal(t, http.StatusOK, rec.Code)
	}
	rec, body := postDiscount(t, h, "good", discountBody)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code, "codes are guessable")
	assert.Equal(t, "rate_limited", body["code"])
	assert.Equal(t, discountCheckBurst, d.calls)
}

func TestDiscountCheckErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"malformed code":   {&registration.InvalidRequestError{Message: "discount_code is not a valid code"}, http.StatusBadRequest, "invalid_request"},
		"unavailable":      {&registration.UnavailableError{Reason: registration.ReasonDiscountsOff}, http.StatusConflict, "registration_unavailable"},
		"ticket":           {registration.ErrTicketNotOffered, http.StatusForbidden, "forbidden"},
		"cvent unreadable": {&registration.UpstreamError{Err: errors.New("down")}, http.StatusServiceUnavailable, "upstream_unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			rec, body := postDiscount(t, discountHandler(&fakeDiscounts{err: tc.err}), "good", discountBody)

			assert.Equal(t, tc.status, rec.Code)
			assert.Equal(t, tc.code, body["code"])
		})
	}
}

func TestCreateCarriesTheDiscountCodeToTheRegistrar(t *testing.T) {
	r := &fakeRegistrar{attempt: &attempts.Attempt{UID: "uid-1", State: attempts.StateAwaitingConfirmation}}
	body := strings.Replace(createBody, `"form_revision": "rev-1",`, `"form_revision": "rev-1", "discount_code": "LFXTEST100",`, 1)

	rec, _ := post(t, createHandler(r), "good", "key-1", body)

	assert.Equal(t, http.StatusAccepted, rec.Code)
	assert.Equal(t, "LFXTEST100", r.req.Submission.DiscountCode)
}
