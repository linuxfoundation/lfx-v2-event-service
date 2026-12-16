// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"bytes"
	"log/slog"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

// onlyAudience admits the named principals to every event.
type onlyAudience []string

func (a onlyAudience) Admits(_, principal string) bool {
	for _, p := range a {
		if p == principal {
			return true
		}
	}
	return false
}

func audienceHandler(forms Forms, r Registrar, a Audience) http.Handler {
	mux := goahttp.NewMuxer()
	server := svcsvr.New(svc.NewEndpoints(NewService(fakeAuth{}, forms, r).WithAudience(a)), mux,
		goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	svcsvr.Mount(mux, server)
	return mux
}

func TestARestrictedEventsFormIsRefusedWithoutReadingCvent(t *testing.T) {
	forms := &fakeForms{form: &registration.Form{Revision: "rev-1"}, fallback: "https://cvent.example.com/register"}
	h := audienceHandler(forms, nil, onlyAudience{"asmith"})
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	rec, body := get(t, h, "good")

	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "registration_unavailable", body["code"])
	assert.Equal(t, "no_eligible_ticket", body["reason"])
	assert.NotContains(t, body, "fallback_url", "the event's Cvent page is not offered to everyone either")
	assert.Zero(t, forms.calls, "a refused principal spends no Cvent read")
	assert.Contains(t, logs.String(), "the event is restricted to named principals")
	assert.NotContains(t, logs.String(), "jdoe", "the principal is not logged")

	rec, _ = get(t, h, "other")
	assert.Equal(t, http.StatusOK, rec.Code, "an allowed principal gets the form")
	assert.Equal(t, 1, forms.calls)
}

func TestARestrictedEventRefusesASubmissionBeforeRegistering(t *testing.T) {
	r := &fakeRegistrar{attempt: &attempts.Attempt{UID: "uid-1", State: attempts.StateAwaitingConfirmation},
		fallback: "https://cvent.example.com/register"}
	h := audienceHandler(nil, r, onlyAudience{"asmith"})

	rec, body := post(t, h, "good", "key-1", createBody)

	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "registration_unavailable", body["code"])
	assert.Equal(t, "no_eligible_ticket", body["reason"])
	assert.NotContains(t, body, "fallback_url", "the event's Cvent page is not offered to everyone either")

	rec, _ = post(t, h, "other", "key-2", createBody)
	assert.Equal(t, http.StatusAccepted, rec.Code, "an allowed principal registers")
	assert.Equal(t, "asmith", r.who.Principal)
}

func TestARestrictedEventsRegistrationReadIsNotFoundWithoutReadingCvent(t *testing.T) {
	regs := &fakeRegistrations{accepted: &registration.Accepted{ConfirmationNumber: "ABC123"}}
	mux := goahttp.NewMuxer()
	s := NewService(fakeAuth{}, nil, nil).WithAudience(onlyAudience{"asmith"})
	s.WithRegistrations(regs)
	svcsvr.Mount(mux, svcsvr.New(svc.NewEndpoints(s), mux, goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter))

	rec, body := getRegistration(t, mux, "good")

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "not_found", body["code"])
	assert.Zero(t, regs.calls, "a refused principal spends no Cvent read")

	rec, _ = getRegistration(t, mux, "other")
	assert.Equal(t, http.StatusOK, rec.Code, "an allowed principal reads their registration")
}

func TestADisabledRestrictedAliasRefusesTheRegistrationRead(t *testing.T) {
	regs, err := config.ParseRegistrations(true, `{
		"lfx-event-id": {"enabled": true, "cvent_event_id": "c", "restricted": true, "questions": {},
			"tickets": [{"registration_type_id": "t", "admission_item_id": "i", "eligibility": "public"}]},
		"lfx-event": {"enabled": false, "cvent_event_id": "c", "restricted": true, "alias_of": "lfx-event-id"}}`)
	require.NoError(t, err)
	regs.WithAllowedPrincipals([]string{"asmith"})
	lookup := &fakeRegistrations{accepted: &registration.Accepted{ConfirmationNumber: "ABC123"}}
	mux := goahttp.NewMuxer()
	s := NewService(fakeAuth{}, nil, nil).WithAudience(regs)
	s.WithRegistrations(lookup)
	svcsvr.Mount(mux, svcsvr.New(svc.NewEndpoints(s), mux, goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter))

	rec, _ := getRegistration(t, mux, "good") // GET /events/lfx-event/registration: the disabled alias

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Zero(t, lookup.calls, "a refused principal spends no Cvent read")
	rec, _ = getRegistration(t, mux, "other")
	assert.Equal(t, http.StatusOK, rec.Code, "an allowed principal reads their registration")
}
