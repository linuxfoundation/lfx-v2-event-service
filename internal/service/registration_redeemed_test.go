// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	goahttp "goa.design/goa/v3/http"

	svcsvr "github.com/linuxfoundation/lfx-v2-event-service/gen/http/lfx_v2_event_service/server"
	svc "github.com/linuxfoundation/lfx-v2-event-service/gen/lfx_v2_event_service"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
)

type redemption struct {
	event, code, email, uid string
	confirmed               bool
}

type fakeRedemptions []redemption

func (f *fakeRedemptions) Redeemed(_ context.Context, event, code, email, uid string, confirmed bool) error {
	*f = append(*f, redemption{event, code, email, uid, confirmed})
	return nil
}

func TestARegistrationWithACodeIsReportedWithTheAttendeesEmail(t *testing.T) {
	for state, want := range map[attempts.State]*bool{
		attempts.StateConfirmed:            new(true),
		attempts.StateAwaitingConfirmation: new(false),
		attempts.StateRejected:             nil,
		attempts.StateCancelled:            nil,
	} {
		t.Run(string(state), func(t *testing.T) {
			r := &fakeRegistrar{code: " CODE1 ", attempt: &attempts.Attempt{UID: "uid-1", EventUID: "lfx-event", State: state}}
			expect := func(email string) fakeRedemptions {
				if want == nil {
					return nil
				}
				return fakeRedemptions{{"lfx-event", "CODE1", email, "uid-1", *want}}
			}

			var own fakeRedemptions
			post(t, redeemingHandler(r, &own), "verified", "key-1", createBody)
			assert.Equal(t, expect("jdoe@example.com"), own)

			var other fakeRedemptions
			s := NewService(fakeAuth{}, nil, r).WithRegistrars(allowed{"jdoe"}).
				WithDirectory(&fakeDirectory{username: "asmith"}).WithRedemptions(&other)
			onBehalf(t, onBehalfHandler(s), "verified", attendeeEmail)
			assert.Equal(t, expect(attendeeEmail), other)
		})
	}
}

func redeemingHandler(r Registrar, redemptions Redemptions) http.Handler {
	mux := goahttp.NewMuxer()
	s := NewService(fakeAuth{}, nil, r).WithRedemptions(redemptions)
	server := svcsvr.New(svc.NewEndpoints(s), mux, goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	svcsvr.Mount(mux, server)
	return mux
}
