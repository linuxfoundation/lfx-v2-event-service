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
	goahttp "goa.design/goa/v3/http"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
)

const readAttendeeID = "a7d3e0c2-1f4b-4c8e-9a6d-2b5f8e1c3d90"

type fakeMadeHere struct {
	attempt *attempts.Attempt
	err     error
	// principal, eventUID and attendeeID are what it was asked for.
	principal, eventUID, attendeeID string
}

func (f *fakeMadeHere) MadeHere(_ context.Context, principal, eventUID, attendeeID string) (*attempts.Attempt, error) {
	f.principal, f.eventUID, f.attendeeID = principal, eventUID, attendeeID
	return f.attempt, f.err
}

func uidReadHandler(m *fakeMadeHere, cancelOn bool) http.Handler {
	mux := goahttp.NewMuxer()
	s := NewService(fakeAuth{}, nil, nil)
	s.WithRegistrations(&fakeRegistrations{accepted: &registration.Accepted{AttendeeID: readAttendeeID,
		ConfirmationNumber: "CONF-1", Event: cvent.Event{Name: "Test Summit",
			StartDate: "2027-02-02T23:00:00.000Z", EndDate: "2027-02-03T03:00:00.000Z"}}})
	if m != nil {
		s.WithRegistrationUIDs(m)
	}
	if cancelOn {
		s.WithCancellation(&fakeCanceller{})
	}
	server := svcsvr.New(svc.NewEndpoints(s), mux, goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	svcsvr.Mount(mux, server)
	return mux
}

func TestARegistrationMadeHereIsReadWithItsUID(t *testing.T) {
	m := &fakeMadeHere{attempt: &attempts.Attempt{UID: "reg-1"}}

	rec, body := getRegistration(t, uidReadHandler(m, true), "good")

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "reg-1", body["registration_uid"])
	assert.Equal(t, true, body["can_cancel"])
	assert.Equal(t, "CONF-1", body["confirmation_number"])
	assert.Equal(t, "jdoe", m.principal, "the person comes from the token")
	assert.Equal(t, "lfx-event", m.eventUID)
	assert.Equal(t, readAttendeeID, m.attendeeID, "the attendee is the one Cvent showed")
}

func TestCancellingIsNotOfferedWhenItIsOffOrForARegistrationMadeInCvent(t *testing.T) {
	for name, tc := range map[string]struct {
		origin   string
		cancelOn bool
	}{
		"cancellation off":                {"", false},
		"made in Cvent and linked":        {attempts.OriginCvent, true},
		"made in Cvent, cancellation off": {attempts.OriginCvent, false},
		"cancellation already sent":       {"cancel-sent", true},
	} {
		t.Run(name, func(t *testing.T) {
			a := &attempts.Attempt{UID: "reg-1", Origin: tc.origin}
			if tc.origin == "cancel-sent" {
				a.Origin = ""
				a.Progress.CancelSentAt = time.Now()
			}
			m := &fakeMadeHere{attempt: a}

			rec, body := getRegistration(t, uidReadHandler(m, tc.cancelOn), "good")

			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, "reg-1", body["registration_uid"], "the uid still reads its status")
			assert.Equal(t, false, body["can_cancel"])
		})
	}
}

func TestARegistrationNotMadeHereIsReadWithoutAUID(t *testing.T) {
	for name, m := range map[string]*fakeMadeHere{
		"not made here":      {err: registration.ErrNotMadeHere},
		"state store failed": {attempt: &attempts.Attempt{UID: "reg-1"}, err: &registration.StateError{Err: errors.New("kv down")}},
		"no reader":          nil,
	} {
		t.Run(name, func(t *testing.T) {
			rec, body := getRegistration(t, uidReadHandler(m, true), "good")

			assert.Equal(t, http.StatusOK, rec.Code, "the registration is still read")
			assert.Equal(t, "CONF-1", body["confirmation_number"])
			assert.NotContains(t, body, "registration_uid")
			assert.NotContains(t, body, "can_cancel")
		})
	}
}

func TestARegistrationWithAnUnsettledDiscountIsNotReadAsConfirmed(t *testing.T) {
	m := &fakeMadeHere{err: registration.ErrDiscountUnsettled}

	rec, body := getRegistration(t, uidReadHandler(m, true), "good")

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.NotContains(t, body, "confirmation_number")
}
