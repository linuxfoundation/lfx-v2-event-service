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
	"github.com/linuxfoundation/lfx-v2-event-service/internal/middleware"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/webhook"
)

const (
	webhookToken = "0123456789abcdef0123456789abcdef-token"
	attendeeID   = "8F4C1E7A-2B3D-4E5F-8A9B-0C1D2E3F4A5B"
	cventEventID = "3D0F49A2-A362-4405-9B47-BCC00C1CEF0B"
	messageID    = "61B429DC-5A38-4837-B165-F804FA53FEB5"
)

type publisher struct {
	items []webhook.Item
	err   error
}

func (p *publisher) PublishAll(_ context.Context, items []webhook.Item) error {
	if p.err != nil {
		return p.err
	}
	p.items = append(p.items, items...)
	return nil
}

// webhookHandler serves the API with the given webhooks, behind the body
// limit the server applies.
func webhookHandler(w Webhooks) http.Handler {
	s := NewService(fakeAuth{}, nil, nil)
	if w != nil {
		s.WithWebhooks(w)
	}
	mux := goahttp.NewMuxer()
	server := svcsvr.New(svc.NewEndpoints(s), mux, goahttp.RequestDecoder, ResponseEncoder, nil, ErrorFormatter)
	svcsvr.Mount(mux, server)
	return middleware.BodyLimitMiddleware(middleware.MaxRequestBodyBytes)(mux)
}

func webhookBody(invitee string) string {
	return `{"eventType":"InviteeOrGuestAccepted","messageStub":"` + messageID + `","message":[{` +
		`"email":"jdoe@example.com","questionTags":{"q":"Katana"},"inviteeStub":"` + invitee +
		`","eventStub":"` + cventEventID + `"}]}`
}

func send(t *testing.T, h http.Handler, method, path, token, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	if rec.Body.Len() > 0 {
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	}
	assert.NotContains(t, rec.Body.String(), "jdoe@example.com", "nothing submitted is echoed")
	assert.NotContains(t, rec.Body.String(), "Katana")
	return rec.Code, out
}

const deliveryPath = "/webhooks/cvent/InviteeOrGuestAccepted/" + messageID

// deliveryPaths are where Cvent may post: LF's live account posts to the
// configured URL itself; Cvent's docs append the type and message ID.
var deliveryPaths = []string{"/webhooks/cvent", deliveryPath}

func TestCventValidatesTheEndpointWithItsToken(t *testing.T) {
	h := webhookHandler(webhook.NewReceiver(webhookToken, &publisher{}))

	code, _ := send(t, h, http.MethodGet, "/webhooks/cvent", webhookToken, "")
	assert.Equal(t, http.StatusOK, code)

	for _, token := range []string{"", "wrong", "Bearer " + webhookToken} {
		code, body := send(t, h, http.MethodGet, "/webhooks/cvent", token, "")
		assert.Equal(t, http.StatusUnauthorized, code, "%q", token)
		assert.Equal(t, "unauthorized", body["code"])
	}
}

func TestADeliveryIsAcknowledgedOnceQueued(t *testing.T) {
	for _, path := range deliveryPaths {
		p := &publisher{}
		h := webhookHandler(webhook.NewReceiver(webhookToken, p))

		code, body := send(t, h, http.MethodPost, path, webhookToken, webhookBody(attendeeID))

		assert.Equal(t, http.StatusOK, code, path)
		assert.Nil(t, body, path)
		require.Len(t, p.items, 1, path)
		assert.Equal(t, strings.ToLower(attendeeID), p.items[0].AttendeeID, path)
	}
}

func TestADeliveryIsRefusedWithoutTheToken(t *testing.T) {
	p := &publisher{}
	h := webhookHandler(webhook.NewReceiver(webhookToken, p))

	for _, path := range deliveryPaths {
		for _, token := range []string{"", "wrong"} {
			code, body := send(t, h, http.MethodPost, path, token, webhookBody(attendeeID))
			assert.Equal(t, http.StatusUnauthorized, code, "%s %q", path, token)
			assert.Equal(t, "unauthorized", body["code"])
		}
	}
	assert.Empty(t, p.items, "nothing is read or queued")
}

func TestAnotherMessageTypeIsAcknowledged(t *testing.T) {
	p := &publisher{}
	h := webhookHandler(webhook.NewReceiver(webhookToken, p))

	code, _ := send(t, h, http.MethodPost, "/webhooks/cvent/EventModified/"+messageID, webhookToken,
		`{"eventType":"EventModified","messageStub":"`+messageID+`","message":[{"eventStub":"`+cventEventID+`"}]}`)

	assert.Equal(t, http.StatusOK, code, "Cvent sees success, so it raises no failure")
	assert.Empty(t, p.items)
}

func TestAFailedDeliveryIsNotAcknowledged(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		queue  error
		status int
		code   string
	}{
		"malformed":          {`{"eventType":`, nil, http.StatusBadRequest, "invalid_request"},
		"missing identifier": {webhookBody(""), nil, http.StatusUnprocessableEntity, "missing_identifier"},
		"too large": {`{"eventType":"InviteeOrGuestAccepted","x":"` +
			strings.Repeat("a", middleware.MaxRequestBodyBytes) + `"}`, nil,
			http.StatusRequestEntityTooLarge, "payload_too_large"},
		"queue down": {webhookBody(attendeeID), errors.New("nats: timeout"), http.StatusServiceUnavailable,
			"upstream_unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, path := range deliveryPaths {
				p := &publisher{err: tc.queue}
				h := webhookHandler(webhook.NewReceiver(webhookToken, p))

				code, body := send(t, h, http.MethodPost, path, webhookToken, tc.body)

				assert.Equal(t, tc.status, code, path)
				assert.Equal(t, tc.code, body["code"], path)
				assert.Empty(t, p.items, path)
			}
		})
	}
}

func TestWebhooksAreOffWithoutAToken(t *testing.T) {
	h := webhookHandler(nil)

	code, body := send(t, h, http.MethodGet, "/webhooks/cvent", webhookToken, "")
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, "not_found", body["code"])

	for _, path := range deliveryPaths {
		code, _ = send(t, h, http.MethodPost, path, webhookToken, webhookBody(attendeeID))
		assert.Equal(t, http.StatusNotFound, code, path)
	}
}
