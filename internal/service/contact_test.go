// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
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

// stalledPrefiller never answers until its read is cancelled.
type stalledPrefiller struct{ cancelled chan struct{} }

func (s stalledPrefiller) Prefill(ctx context.Context, _ string) (*registration.ContactDetails, error) {
	<-ctx.Done()
	close(s.cancelled)
	return nil, ctx.Err()
}

func TestStalledProfileDoesNotHoldAReadyForm(t *testing.T) {
	p := stalledPrefiller{cancelled: make(chan struct{})}
	service := NewService(fakeAuth{}, simpleForm(), nil).WithPrefill(p)
	service.prefillWait = 50 * time.Millisecond
	mux := goahttp.NewMuxer()
	svcsvr.Mount(mux, svcsvr.New(svc.NewEndpoints(service), mux,
		goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter))

	start := time.Now()
	rec, body := get(t, mux, "good")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Less(t, time.Since(start), time.Second, "the form waited only the prefill budget")
	assert.NotContains(t, body, "contact")
	select {
	case <-p.cancelled:
	case <-time.After(time.Second):
		t.Fatal("the abandoned profile read was not cancelled")
	}
}

// checkingRegistrar runs the real contact check, as the registrar does
// before anything is recorded.
type checkingRegistrar struct{ *fakeRegistrar }

func (c checkingRegistrar) Register(ctx context.Context, who registration.Registrant, req registration.CreateRequest) (*attempts.Attempt, error) {
	if req.Contact != nil {
		if _, err := registration.CheckContact(*req.Contact); err != nil {
			return nil, err
		}
	}
	return c.fakeRegistrar.Register(ctx, who, req)
}

func TestOverlongContactValuesAreRefusedByFieldOverHTTP(t *testing.T) {
	for field, value := range map[string]string{
		"first_name":   strings.Repeat("a", 201),
		"address1":     strings.Repeat("b", 500),
		"country_code": strings.Repeat("C", 50),
	} {
		t.Run(field, func(t *testing.T) {
			contact := map[string]string{"first_name": "Janet", "last_name": "Doe", field: value}
			raw, err := json.Marshal(map[string]any{"registration_type_id": "type-1", "admission_item_id": "item-1",
				"form_revision": "rev-1", "answers": []any{}, "contact": contact})
			require.NoError(t, err)

			rec, out := post(t, createHandler(checkingRegistrar{&fakeRegistrar{}}), "good", "key-1", string(raw))

			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Equal(t, "invalid_request", out["code"])
			assert.Contains(t, out["message"], "contact."+field, "the field is named")
			assert.NotContains(t, out["message"], value, "never its value")
		})
	}
}
