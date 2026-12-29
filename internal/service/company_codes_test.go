// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/companycodes"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/profile"
)

type fakeCompanyCodes struct {
	err   error
	calls int
	req   companycodes.Request

	raised         companycodes.CapacityRequest
	extended       companycodes.ExpiryRequest
	shared         companycodes.ShareRequest
	eventShared    companycodes.EventShareRequest
	historyCompany string
	sharedWith     []string
}

func (f *fakeCompanyCodes) code() *companycodes.Code {
	at := time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC)
	return &companycodes.Code{UID: "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b", EventUID: "lfx-event",
		CompanyUID: "0014100000Te2QKAAZ", Method: "percent", Value: 100, Capacity: 5, ExpiresOn: "2027-03-31",
		Active: true, CodeHint: "MPLE", CreatedAt: at, UpdatedAt: at, Code: "LFX-EXAMPLE",
		IssuedBy: "issuer", IssuedByName: "Issuer Person"}
}

func (f *fakeCompanyCodes) Create(_ context.Context, req companycodes.Request) (*companycodes.Code, error) {
	f.calls++
	f.req = req
	if f.err != nil {
		return nil, f.err
	}
	return f.code(), nil
}

func (f *fakeCompanyCodes) List(context.Context, string) ([]*companycodes.Code, error) {
	f.calls++
	return []*companycodes.Code{f.code()}, f.err
}

func (f *fakeCompanyCodes) Get(context.Context, string, string, string) (*companycodes.Code, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.code(), nil
}

func (f *fakeCompanyCodes) RaiseCapacity(_ context.Context, req companycodes.CapacityRequest) (*companycodes.Code, error) {
	f.calls++
	f.raised = req
	if f.err != nil {
		return nil, f.err
	}
	return f.code(), nil
}

func (f *fakeCompanyCodes) ShareEvent(_ context.Context, req companycodes.EventShareRequest) (*companycodes.ShareResult, error) {
	f.calls++
	f.eventShared = req
	return &companycodes.ShareResult{Sent: req.Emails, Refused: []companycodes.Refusal{}}, f.err
}

func (f *fakeCompanyCodes) EventHistory(_ context.Context, _, company string) ([]*companycodes.Share, error) {
	f.calls++
	f.historyCompany = company
	return []*companycodes.Share{{Email: "a@example.com", SentByName: "Admin"}}, f.err
}

func (f *fakeCompanyCodes) CompanyEventShares(context.Context, string) ([]companycodes.EventShareCount, error) {
	f.calls++
	return []companycodes.EventShareCount{{EventUID: "lfx-event", SharedCount: 2}}, f.err
}

func (f *fakeCompanyCodes) ExtendExpiry(_ context.Context, req companycodes.ExpiryRequest) (*companycodes.Code, error) {
	f.calls++
	f.extended = req
	if f.err != nil {
		return nil, f.err
	}
	return f.code(), nil
}

func codesHandler(c CompanyCodes) http.Handler {
	mux := goahttp.NewMuxer()
	s := NewService(fakeAuth{}, nil, nil)
	if c != nil {
		s.WithCompanyCodes(c)
		if f, ok := c.(*fakeCompanyCodes); ok {
			s.WithCompanyCodeSharing(f, f)
		}
	}
	server := svcsvr.New(svc.NewEndpoints(s), mux, goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	svcsvr.Mount(mux, server)
	return mux
}

const companyCodeBody = `{"company_uid": "0014100000Te2QKAAZ", "company_name": "Example Corp", "event_slug": "summit",
"event_name": "Summit", "method": "percent", "value": 100, "capacity": 5, "expires_on": "2027-03-31"}`

func (f *fakeCompanyCodes) Share(_ context.Context, req companycodes.ShareRequest) (*companycodes.ShareResult, error) {
	f.calls++
	f.shared = req
	return &companycodes.ShareResult{Sent: req.Emails, Refused: []companycodes.Refusal{}}, f.err
}

func (f *fakeCompanyCodes) History(_ context.Context, _, company, _ string) ([]*companycodes.Share, error) {
	f.calls++
	f.historyCompany = company
	return []*companycodes.Share{{Email: "a@example.com", SentByName: "Admin", Registered: true}}, f.err
}

func (f *fakeCompanyCodes) SharedWith(_ context.Context, emails []string) ([]*companycodes.SharedCode, error) {
	f.calls++
	f.sharedWith = emails
	return []*companycodes.SharedCode{{EventUID: "lfx-event", Method: "percent", Value: 100}}, f.err
}

func (f *fakeCompanyCodes) Profile(context.Context, string) (profile.Profile, error) {
	return profile.Profile{GivenName: "Jane", FamilyName: "Doe"}, nil
}

func (f *fakeCompanyCodes) VerifiedEmails(context.Context, string) ([]string, error) {
	return []string{"linked@example.com"}, nil
}

const sharesPath = "/events/lfx-event/companies/0014100000Te2QKAAZ/company-codes/0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b/shares"

const (
	capacityPath    = "/events/lfx-event/company-codes/0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b/capacity"
	eventSharesPath = "/events/lfx-event/companies/0014100000Te2QKAAZ/shares"
)

var companyCodeRequests = map[string][3]string{
	"extend": {http.MethodPost, "/events/lfx-event/company-codes/0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b/expiry",
		`{"expires_on": "2027-04-30"}`},
	"add uses":      {http.MethodPost, capacityPath, `{"capacity": 9}`},
	"share event":   {http.MethodPost, eventSharesPath, `{"emails": ["a@example.com"], "event_slug": "summit"}`},
	"event shares":  {http.MethodGet, eventSharesPath, ""},
	"share summary": {http.MethodGet, "/events/company-shares/0014100000Te2QKAAZ", ""},
	"share":         {http.MethodPost, sharesPath, `{"emails": ["a@example.com"], "message": "hi"}`},
	"shares":        {http.MethodGet, sharesPath, ""},
	"staff shares":  {http.MethodGet, "/events/lfx-event/company-codes/0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b/shares", ""},
	"mine":          {http.MethodGet, "/me/company-codes", ""},
	"create":        {http.MethodPost, "/events/lfx-event/company-codes", companyCodeBody},
	"list":          {http.MethodGet, "/events/lfx-event/company-codes", ""},
	"reveal":        {http.MethodGet, "/events/lfx-event/companies/0014100000Te2QKAAZ/company-codes/0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b", ""},
}

func callCodes(t *testing.T, h http.Handler, name, token string) (int, map[string]any) {
	t.Helper()
	r := companyCodeRequests[name]
	req := httptest.NewRequest(r[0], r[1], strings.NewReader(r[2]))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", "key-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return rec.Code, out
}

func TestCompanyCodeRoutes(t *testing.T) {
	f := &fakeCompanyCodes{}
	h := codesHandler(f)

	status, body := callCodes(t, h, "create", "good")
	assert.Equal(t, http.StatusCreated, status)
	assert.Equal(t, "LFX-EXAMPLE", body["code"])
	assert.Equal(t, "jdoe", f.req.CreatedBy, "the issuer comes from the token")
	assert.Equal(t, "key-1", f.req.IdempotencyKey)

	assert.Equal(t, "Jane Doe", f.req.CreatedByName)
	issuedBy := map[string]any{"username": "issuer", "name": "Issuer Person"}
	assert.Equal(t, issuedBy, body["issued_by"])

	status, body = callCodes(t, h, "list", "good")
	assert.Equal(t, http.StatusOK, status)
	require.Len(t, body["codes"], 1)
	assert.Equal(t, issuedBy, body["codes"].([]any)[0].(map[string]any)["issued_by"])

	status, body = callCodes(t, h, "reveal", "good")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "LFX-EXAMPLE", body["code"])
	assert.NotContains(t, body, "issued_by", "the company's routes never say who issued it")

	status, body = callCodes(t, h, "share", "good")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []any{"a@example.com"}, body["sent"])
	assert.Equal(t, "Jane Doe", f.shared.SenderName)

	status, body = callCodes(t, h, "shares", "good")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "registered", body["shares"].([]any)[0].(map[string]any)["status"])
	assert.Equal(t, "0014100000Te2QKAAZ", f.historyCompany)

	status, _ = callCodes(t, h, "staff shares", "good")
	assert.Equal(t, http.StatusOK, status)
	assert.Empty(t, f.historyCompany)

	status, body = callCodes(t, h, "mine", "good")
	assert.Equal(t, http.StatusOK, status)
	assert.Len(t, body["codes"], 1)
	assert.Contains(t, f.sharedWith, "linked@example.com")
}

func TestCompanyCodeRoutesRefuse(t *testing.T) {
	for name := range companyCodeRequests {
		t.Run(name, func(t *testing.T) {
			f := &fakeCompanyCodes{}
			status, body := callCodes(t, codesHandler(f), name, "impersonated")
			assert.Equal(t, http.StatusForbidden, status)
			assert.Equal(t, "impersonation_not_allowed", body["code"])
			assert.Zero(t, f.calls)

			status, _ = callCodes(t, codesHandler(nil), name, "good")
			assert.Equal(t, http.StatusNotFound, status, "switched off")
		})
	}
}

func TestCompanyCodeErrors(t *testing.T) {
	for err, want := range map[error]struct {
		status int
		code   string
	}{
		companycodes.ErrNotAvailable: {http.StatusNotFound, "not_found"},
		companycodes.ErrNotFound:     {http.StatusNotFound, "not_found"},
		companycodes.ErrInvalid:      {http.StatusBadRequest, "invalid_request"},
		companycodes.ErrConflict:     {http.StatusConflict, "idempotency_conflict"},
		companycodes.ErrUnavailable:  {http.StatusServiceUnavailable, "upstream_unavailable"},
	} {
		status, body := callCodes(t, codesHandler(&fakeCompanyCodes{err: err}), "create", "good")
		assert.Equal(t, want.status, status, err.Error())
		assert.Equal(t, want.code, body["code"], err.Error())
	}
}

func TestCreatingASecondCodeNamesTheFirst(t *testing.T) {
	err := &companycodes.ExistsError{UID: "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b"}
	status, body := callCodes(t, codesHandler(&fakeCompanyCodes{err: err}), "create", "good")
	assert.Equal(t, http.StatusConflict, status)
	assert.Equal(t, "company_code_exists", body["code"])
	assert.Equal(t, err.UID, body["uid"])
}

func TestCompanyCodeCreatesAreRateLimited(t *testing.T) {
	h := codesHandler(&fakeCompanyCodes{})
	for range companyCodeBurst {
		callCodes(t, h, "create", "good")
	}
	status, _ := callCodes(t, h, "create", "good")
	assert.Equal(t, http.StatusTooManyRequests, status)
}

func TestAddUsesAndEventShareRoutes(t *testing.T) {
	f := &fakeCompanyCodes{}
	h := codesHandler(f)

	status, body := callCodes(t, h, "add uses", "good")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, true, body["adds_uses"])
	assert.Equal(t, companycodes.CapacityRequest{EventUID: "lfx-event", UID: "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b",
		IdempotencyKey: "key-1", Principal: "jdoe", Capacity: 9}, f.raised)
	assert.Equal(t, true, body["extends_expiry"])
	_, body = callCodes(t, h, "reveal", "good")
	assert.NotContains(t, body, "adds_uses", "only the issuer routes say")
	assert.NotContains(t, body, "extends_expiry", "only the issuer routes say")

	status, body = callCodes(t, h, "extend", "good")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, true, body["extends_expiry"])
	assert.Equal(t, companycodes.ExpiryRequest{EventUID: "lfx-event", UID: "0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b",
		IdempotencyKey: "key-1", Principal: "jdoe", ExpiresOn: "2027-04-30"}, f.extended)

	status, body = callCodes(t, h, "share event", "good")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []any{"a@example.com"}, body["sent"])
	assert.Equal(t, "Jane Doe", f.eventShared.SenderName)
	assert.Equal(t, "summit", f.eventShared.EventSlug)

	status, body = callCodes(t, h, "event shares", "good")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "sent", body["shares"].([]any)[0].(map[string]any)["status"])
	assert.Equal(t, "0014100000Te2QKAAZ", f.historyCompany)

	status, body = callCodes(t, h, "share summary", "good")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, []any{map[string]any{"event_uid": "lfx-event", "shared_count": float64(2)}}, body["events"])
}

func TestAddUsesAndEventShareErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		route  string
		err    error
		status int
		code   string
	}{
		"below in use":     {"add uses", companycodes.ErrBelowInUse, http.StatusConflict, "capacity_below_in_use"},
		"not increased":    {"add uses", companycodes.ErrNotIncreased, http.StatusConflict, "capacity_not_increased"},
		"expired":          {"add uses", companycodes.ErrExpired, http.StatusConflict, "code_expired"},
		"key reused":       {"add uses", companycodes.ErrConflict, http.StatusConflict, "idempotency_conflict"},
		"no such code":     {"add uses", companycodes.ErrNotFound, http.StatusNotFound, "not_found"},
		"cvent failed":     {"add uses", companycodes.ErrUnavailable, http.StatusServiceUnavailable, "upstream_unavailable"},
		"cvent refused":    {"add uses", companycodes.ErrInvalid, http.StatusBadRequest, "invalid_request"},
		"expiry not later": {"extend", companycodes.ErrNotLater, http.StatusConflict, "expiry_not_later"},
		"past event end":   {"extend", companycodes.ErrAfterEventEnd, http.StatusConflict, "expiry_after_event_end"},
		"another code":     {"extend", &companycodes.ExistsError{UID: "x"}, http.StatusConflict, "company_code_exists"},
		"date invalid":     {"extend", companycodes.ErrInvalid, http.StatusBadRequest, "invalid_request"},
		"extend key":       {"extend", companycodes.ErrConflict, http.StatusConflict, "idempotency_conflict"},
		"extend missing":   {"extend", companycodes.ErrNotFound, http.StatusNotFound, "not_found"},
		"extend failed":    {"extend", companycodes.ErrUnavailable, http.StatusServiceUnavailable, "upstream_unavailable"},
		"share invalid":    {"share event", companycodes.ErrInvalid, http.StatusBadRequest, "invalid_request"},
		"no such event":    {"share event", companycodes.ErrNotAvailable, http.StatusNotFound, "not_found"},
		"share conflict":   {"share event", companycodes.ErrConflict, http.StatusConflict, "idempotency_conflict"},
		"nothing to share": {"share summary", companycodes.ErrNotAvailable, http.StatusNotFound, "not_found"},
	} {
		status, body := callCodes(t, codesHandler(&fakeCompanyCodes{err: tc.err}), tc.route, "good")
		assert.Equal(t, tc.status, status, name)
		assert.Equal(t, tc.code, body["code"], name)
	}
}

func TestEventShareRefusesTooManyRecipients(t *testing.T) {
	f := &fakeCompanyCodes{}
	emails := strings.Repeat(`"a@example.com",`, 20) + `"b@example.com"`
	req := httptest.NewRequest(http.MethodPost, eventSharesPath, strings.NewReader(`{"emails": [`+emails+`]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer good")
	req.Header.Set("Idempotency-Key", "key-1")
	rec := httptest.NewRecorder()
	codesHandler(f).ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Zero(t, f.calls)
}
