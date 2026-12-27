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

	shared         companycodes.ShareRequest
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

var companyCodeRequests = map[string][3]string{
	"share":        {http.MethodPost, sharesPath, `{"emails": ["a@example.com"], "message": "hi"}`},
	"shares":       {http.MethodGet, sharesPath, ""},
	"staff shares": {http.MethodGet, "/events/lfx-event/company-codes/0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b/shares", ""},
	"mine":         {http.MethodGet, "/me/company-codes", ""},
	"create":       {http.MethodPost, "/events/lfx-event/company-codes", companyCodeBody},
	"list":         {http.MethodGet, "/events/lfx-event/company-codes", ""},
	"reveal":       {http.MethodGet, "/events/lfx-event/companies/0014100000Te2QKAAZ/company-codes/0b5a9f3e-2c4d-4e6f-8a1b-3c5d7e9f1a2b", ""},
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

func TestCompanyCodeCreatesAreRateLimited(t *testing.T) {
	h := codesHandler(&fakeCompanyCodes{})
	for range companyCodeBurst {
		callCodes(t, h, "create", "good")
	}
	status, _ := callCodes(t, h, "create", "good")
	assert.Equal(t, http.StatusTooManyRequests, status)
}
