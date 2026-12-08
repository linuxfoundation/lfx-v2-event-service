// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goahttp "goa.design/goa/v3/http"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

type fakePrefiller struct {
	details *registration.ContactDetails
	err     error
	reads   []string
}

func (f *fakePrefiller) Prefill(_ context.Context, principal string) (*registration.ContactDetails, error) {
	f.reads = append(f.reads, principal)
	return f.details, f.err
}

func prefillHandler(forms Forms, p Prefiller) http.Handler {
	mux := goahttp.NewMuxer()
	server := svcsvr.New(svc.NewEndpoints(NewService(fakeAuth{}, forms, nil).WithPrefill(p)), mux,
		goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	svcsvr.Mount(mux, server)
	return mux
}

func simpleForm() *fakeForms {
	return &fakeForms{form: &registration.Form{Revision: "rev-1"}}
}

func TestFormCarriesThePersonsContactDetails(t *testing.T) {
	p := &fakePrefiller{details: &registration.ContactDetails{FirstName: "Jane", LastName: "Doe",
		City: "Austin", RegionCode: "TX", CountryCode: "US"}}

	rec, body := get(t, prefillHandler(simpleForm(), p), "good")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, map[string]any{"first_name": "Jane", "last_name": "Doe", "city": "Austin",
		"region_code": "TX", "country_code": "US"}, body["contact"], "empty fields are left out")
	assert.Equal(t, []string{"jdoe"}, p.reads, "the person comes from the token")
}

func TestFormOpensWithoutContactDetailsWhenTheProfileIsUnreadable(t *testing.T) {
	rec, body := get(t, prefillHandler(simpleForm(), &fakePrefiller{err: errors.New("auth service down")}), "good")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, body, "contact")
	assert.Equal(t, "rev-1", body["form_revision"])

	rec, body = get(t, handler(simpleForm()), "good")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, body, "contact", "no prefill without a profile reader")
}

func TestEmptyProfileSendsNoContact(t *testing.T) {
	rec, body := get(t, prefillHandler(simpleForm(), &fakePrefiller{details: &registration.ContactDetails{}}), "good")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, body, "contact")
}

// gatedForms answers only once the profile read has started, so a form
// read that waited for the profile, or the other way round, never ends.
type gatedForms struct {
	*fakeForms
	started chan struct{}
}

func (g gatedForms) Form(ctx context.Context, eventUID string) (*registration.Form, error) {
	select {
	case <-g.started:
	case <-time.After(2 * time.Second):
		return nil, errors.New("the profile was not read alongside the form")
	}
	return g.fakeForms.Form(ctx, eventUID)
}

type signallingPrefiller struct {
	fakePrefiller
	started chan struct{}
}

func (s *signallingPrefiller) Prefill(ctx context.Context, principal string) (*registration.ContactDetails, error) {
	close(s.started)
	return s.fakePrefiller.Prefill(ctx, principal)
}

func TestProfileIsReadAlongsideTheForm(t *testing.T) {
	started := make(chan struct{})
	p := &signallingPrefiller{started: started,
		fakePrefiller: fakePrefiller{details: &registration.ContactDetails{FirstName: "Jane"}}}

	rec, body := get(t, prefillHandler(gatedForms{fakeForms: simpleForm(), started: started}, p), "good")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, map[string]any{"first_name": "Jane"}, body["contact"])
}

func TestSubmittedContactReachesTheRegistrar(t *testing.T) {
	r := &fakeRegistrar{attempt: &attempts.Attempt{UID: "uid-1", State: attempts.StateAwaitingConfirmation}}
	body := `{"registration_type_id": "type-1", "admission_item_id": "item-1", "form_revision": "rev-1",
		"answers": [], "contact": {"first_name": "Janet", "last_name": "Doe", "country_code": "US"}}`

	rec, _ := post(t, createHandler(r), "good", "key-1", body)

	require.Equal(t, http.StatusAccepted, rec.Code)
	assert.Equal(t, &registration.ContactDetails{FirstName: "Janet", LastName: "Doe", CountryCode: "US"},
		r.req.Contact)

	rec, _ = post(t, createHandler(r), "good", "key-2", createBody)
	require.Equal(t, http.StatusAccepted, rec.Code)
	assert.Nil(t, r.req.Contact, "no contact sent, none passed on")
}

func TestInvalidContactIsABadRequestNamingTheField(t *testing.T) {
	_, err := registration.CheckContact(registration.ContactDetails{LastName: "Doe"})
	r := &fakeRegistrar{err: err}
	body := `{"registration_type_id": "type-1", "admission_item_id": "item-1", "form_revision": "rev-1",
		"answers": [], "contact": {"last_name": "Doe"}}`

	rec, out := post(t, createHandler(r), "good", "key-1", body)

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_request", out["code"])
	assert.Equal(t, "contact.first_name is required", out["message"])
}
