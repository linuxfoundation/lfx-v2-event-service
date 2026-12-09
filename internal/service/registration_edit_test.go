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
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

const (
	editQ1 = "a1111111-1111-4111-8111-111111111111"
	editQ2 = "b2222222-2222-4222-8222-222222222222"
)

type fakeEditor struct {
	fakeRegistrar
	form  *registration.EditForm
	edit  registration.Edit
	calls int
}

func (f *fakeEditor) EditForm(_ context.Context, principal, uid string) (*registration.EditForm, error) {
	f.calls++
	f.who, f.uid = registration.Registrant{Principal: principal}, uid
	return f.form, f.err
}

func (f *fakeEditor) Edit(_ context.Context, principal, uid string, edit registration.Edit) (*attempts.Attempt, error) {
	f.calls++
	f.who, f.uid, f.edit = registration.Registrant{Principal: principal}, uid, edit
	return f.attempt, f.err
}

func editHandler(e *fakeEditor, on bool) http.Handler {
	mux := goahttp.NewMuxer()
	s := NewService(fakeAuth{}, nil, &e.fakeRegistrar)
	if on {
		s.WithEditing(e)
	}
	server := svcsvr.New(svc.NewEndpoints(s), mux, goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	svcsvr.Mount(mux, server)
	return mux
}

func editRequest(t *testing.T, h http.Handler, method, token, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return rec, out
}

func getEditForm(t *testing.T, h http.Handler, token string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	return editRequest(t, h, http.MethodGet, token, "/registrations/"+statusUID+"/form", "")
}

const editBody = `{"form_revision": "rev-1", "answers": [
	{"question_id": "` + editQ1 + `", "values": ["Acme"]},
	{"question_id": "` + editQ2 + `", "values": []}
]}`

func putEdit(t *testing.T, h http.Handler, token, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	return editRequest(t, h, http.MethodPut, token, "/registrations/"+statusUID, body)
}

var editedAttempt = &attempts.Attempt{UID: statusUID, EventUID: "lfx-event", State: attempts.StateConfirmed,
	ConfirmationNumber: "ABC123"}

func TestTheEditFormShowsReusableAnswersAndListsHiddenOnes(t *testing.T) {
	e := &fakeEditor{form: &registration.EditForm{
		Attempt:  editedAttempt,
		Revision: "rev-1",
		Questions: []cvent.Question{
			{ID: editQ1, Text: "Company", Type: "OpenEndedTextOneLine"},
			{ID: editQ2, Text: "Accessibility", Type: "SingleChoice", Choices: []cvent.Choice{{Text: "Yes"}}},
		},
		Required:  []string{editQ1},
		Links:     map[string]string{editQ2: "https://example.com/a11y"},
		Answers:   []cvent.Answer{{QuestionID: editQ1, Values: []string{"Acme"}}},
		Sensitive: []string{editQ2},
	}}

	rec, body := getEditForm(t, editHandler(e, true), "good")

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, map[string]any{
		"registration_uid": statusUID,
		"event_uid":        "lfx-event",
		"form_revision":    "rev-1",
		"questions": []any{
			map[string]any{"id": editQ1, "text": "Company", "type": "OpenEndedTextOneLine", "choices": []any{},
				"required": true},
			map[string]any{"id": editQ2, "text": "Accessibility", "type": "SingleChoice",
				"choices": []any{map[string]any{"text": "Yes"}}, "required": false, "link": "https://example.com/a11y"},
		},
		"answers":        []any{map[string]any{"question_id": editQ1, "values": []any{"Acme"}}},
		"hidden_answers": []any{editQ2},
	}, body, "no confirmation number")
	assert.Equal(t, "jdoe", e.who.Principal)
	assert.Equal(t, statusUID, e.uid)
}

func TestAnEditFormWithNothingToShowStillListsBoth(t *testing.T) {
	e := &fakeEditor{form: &registration.EditForm{Attempt: editedAttempt, Revision: "rev-1"}}

	rec, body := getEditForm(t, editHandler(e, true), "good")

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, []any{}, body["answers"])
	assert.Equal(t, []any{}, body["hidden_answers"])
}

func TestAnEditAnswers200OnceCventShowsIt(t *testing.T) {
	e := &fakeEditor{fakeRegistrar: fakeRegistrar{attempt: editedAttempt}}

	rec, body := putEdit(t, editHandler(e, true), "good", editBody)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, map[string]any{"registration_uid": statusUID, "event_uid": "lfx-event",
		"status": "confirmed", "next_action": "none"}, body, "no confirmation number")
	assert.Equal(t, "jdoe", e.who.Principal)
	assert.Equal(t, statusUID, e.uid)
	assert.Equal(t, registration.Edit{FormRevision: "rev-1", Answers: []cvent.Answer{
		{QuestionID: editQ1, Values: []string{"Acme"}},
		{QuestionID: editQ2, Values: []string{}},
	}}, e.edit, "an empty values list clears the question")
}

func TestAMalformedEditIsRefusedWithoutEchoingIt(t *testing.T) {
	for name, body := range map[string]string{
		"no answers":      `{"form_revision": "rev-1", "answers": []}`,
		"no revision":     `{"answers": [{"question_id": "` + editQ1 + `", "values": ["secret-canary"]}]}`,
		"no values":       `{"form_revision": "rev-1", "answers": [{"question_id": "` + editQ1 + `"}]}`,
		"empty question":  `{"form_revision": "rev-1", "answers": [{"question_id": "", "values": ["secret-canary"]}]}`,
		"too many values": `{"form_revision": "rev-1", "answers": [{"question_id": "` + editQ1 + `", "values": [` + strings.Repeat(`"secret-canary",`, 100) + `"x"]}]}`,
		"not json":        `secret-canary`,
	} {
		t.Run(name, func(t *testing.T) {
			e := &fakeEditor{fakeRegistrar: fakeRegistrar{attempt: editedAttempt}}

			rec, out := putEdit(t, editHandler(e, true), "good", body)

			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Equal(t, "invalid_request", out["code"])
			assert.NotContains(t, rec.Body.String(), "secret-canary")
			assert.Zero(t, e.calls)
		})
	}
}

func TestEditErrors(t *testing.T) {
	unavailable := map[string]any{"code": "upstream_unavailable", "message": "Registration is temporarily unavailable. Try again."}
	for name, tc := range map[string]struct {
		err      error
		fallback string
		status   int
		body     map[string]any
	}{
		"not found": {attempts.ErrNotFound, "", http.StatusNotFound,
			map[string]any{"code": "not_found", "message": "The registration was not found."}},
		"someone else's": {registration.ErrNotOwner, "", http.StatusForbidden,
			map[string]any{"code": "forbidden", "message": "This registration is not yours."}},
		"not confirmed": {&registration.EditError{Code: registration.CodeNotEditable}, "", http.StatusConflict,
			map[string]any{"code": "not_editable", "message": "Only a confirmed registration can be changed."}},
		"made in Cvent": {&registration.EditError{Code: registration.CodeEditInCvent, EventUID: "lfx-event"},
			"https://cvent.me/example", http.StatusConflict,
			map[string]any{"code": "edit_in_cvent", "message": "This registration is changed through Cvent.",
				"fallback_url": "https://cvent.me/example"}},
		"made in Cvent, no fallback": {&registration.EditError{Code: registration.CodeEditInCvent, EventUID: "lfx-event"},
			"", http.StatusConflict,
			map[string]any{"code": "edit_in_cvent", "message": "This registration is changed through Cvent."}},
		"edit in flight": {attempts.ErrEditInProgress, "", http.StatusConflict,
			map[string]any{"code": "edit_in_progress", "message": "A change to this registration is in progress. Try again in a few minutes."}},
		"form changed": {registration.ErrFormChanged, "", http.StatusConflict,
			map[string]any{"code": "form_changed", "message": "The registration form changed. Reload it and try again."}},
		"invalid": {&registration.InvalidRequestError{Message: "question " + editQ1 + " is required and cannot be cleared"},
			"", http.StatusBadRequest,
			map[string]any{"code": "invalid_request", "message": "question " + editQ1 + " is required and cannot be cleared"}},
		"registration unconfirmed": {registration.ErrRegistrationUnconfirmed, "", http.StatusServiceUnavailable,
			map[string]any{"code": "registration_unconfirmed", "message": "Cvent could not confirm the registration. Try again later."}},
		"edit unconfirmed": {registration.ErrEditUnconfirmed, "", http.StatusServiceUnavailable,
			map[string]any{"code": "edit_unconfirmed",
				"message": "The change could not be confirmed yet. Reload the form, or send the same change again."}},
		"state store":   {&registration.StateError{Err: errors.New("nats down")}, "", http.StatusServiceUnavailable, unavailable},
		"form unread":   {&registration.UpstreamError{Err: errors.New("cvent down")}, "", http.StatusServiceUnavailable, unavailable},
		"cvent outage":  {&cvent.Error{Reason: cvent.ReasonServerError, Status: 503}, "", http.StatusServiceUnavailable, unavailable},
		"rate limited ": {&cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}, "", http.StatusServiceUnavailable, unavailable},
	} {
		t.Run(name, func(t *testing.T) {
			for _, send := range []func(*testing.T, http.Handler) (*httptest.ResponseRecorder, map[string]any){
				func(t *testing.T, h http.Handler) (*httptest.ResponseRecorder, map[string]any) {
					return getEditForm(t, h, "good")
				},
				func(t *testing.T, h http.Handler) (*httptest.ResponseRecorder, map[string]any) {
					return putEdit(t, h, "good", editBody)
				},
			} {
				e := &fakeEditor{fakeRegistrar: fakeRegistrar{err: tc.err, fallback: tc.fallback}}

				rec, body := send(t, editHandler(e, true))

				assert.Equal(t, tc.status, rec.Code)
				assert.Equal(t, tc.body, body)
			}
		})
	}
}

func TestEditingIsRefusedWhenOffImpersonatedOrUnauthenticated(t *testing.T) {
	for name, tc := range map[string]struct {
		token  string
		on     bool
		status int
		code   string
	}{
		"off":          {"good", false, http.StatusNotFound, "not_found"},
		"impersonated": {"impersonated", true, http.StatusForbidden, "impersonation_not_allowed"},
		"no token":     {"", true, http.StatusUnauthorized, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := &fakeEditor{fakeRegistrar: fakeRegistrar{attempt: editedAttempt},
				form: &registration.EditForm{Attempt: editedAttempt}}
			h := editHandler(e, tc.on)

			formRec, formBody := getEditForm(t, h, tc.token)
			editRec, editBody := putEdit(t, h, tc.token, editBody)

			assert.Equal(t, tc.status, formRec.Code)
			assert.Equal(t, tc.status, editRec.Code)
			if tc.code != "" {
				assert.Equal(t, tc.code, formBody["code"])
				assert.Equal(t, tc.code, editBody["code"])
			}
			assert.Zero(t, e.calls, "nothing is read or edited")
		})
	}
}

func TestEditsShareTheSubmissionLimitAndFormsTheReadLimit(t *testing.T) {
	e := &fakeEditor{fakeRegistrar: fakeRegistrar{attempt: editedAttempt},
		form: &registration.EditForm{Attempt: editedAttempt}}
	h := editHandler(e, true)

	var rec *httptest.ResponseRecorder
	for range submissionBurst + 1 {
		rec, _ = putEdit(t, h, "good", editBody)
	}
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
	assert.Equal(t, submissionBurst, e.calls)

	e.calls = 0
	for range formReadBurst + 1 {
		rec, _ = getEditForm(t, h, "good")
	}
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, formReadBurst, e.calls, "the form reads have their own limit")
}
