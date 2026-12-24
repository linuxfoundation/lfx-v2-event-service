// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package confirmation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
)

const (
	registrar        = "lfx-registrar"
	registrarAddress = "rita.canary@example.com"
)

func (h *harness) onBehalf(t *testing.T) *attempts.Attempt {
	t.Helper()
	return h.register(t, registrar, registrarAddress)
}

func (h *harness) sentTo(address string) []Message {
	var out []Message
	for _, m := range h.mailer.sent() {
		if m.To == address {
			out = append(out, m)
		}
	}
	return out
}

// records returns the stored reservation records.
func (h *harness) records(t *testing.T) map[string][]byte {
	t.Helper()
	ctx := context.Background()
	keys, err := h.kv.Keys(ctx)
	require.NoError(t, err)
	out := map[string][]byte{}
	for _, k := range keys {
		if strings.HasPrefix(k, "reservations.") {
			e, err := h.kv.Get(ctx, k)
			require.NoError(t, err)
			out[k] = e.Value()
		}
	}
	return out
}

func (h *harness) holdsAddress(t *testing.T) bool {
	t.Helper()
	for _, v := range h.records(t) {
		assert.NotContains(t, string(v), registrarAddress, "sealed, never in the clear")
		if strings.Contains(string(v), `"registrar_email"`) {
			return true
		}
	}
	return false
}

// rewriteAsOlderReplica saves every record as a replica older than the
// registrar's notice would: without the fields it does not know.
func (h *harness) rewriteAsOlderReplica(t *testing.T) {
	t.Helper()
	for key, value := range h.records(t) {
		var rec map[string]any
		require.NoError(t, json.Unmarshal(value, &rec))
		for _, a := range rec["attempts"].([]any) {
			attempt := a.(map[string]any)
			delete(attempt, "registrar_email")
			progress, _ := attempt["progress"].(map[string]any)
			for k := range progress {
				if strings.HasPrefix(k, "notice_") {
					delete(progress, k)
				}
			}
		}
		data, err := json.Marshal(rec)
		require.NoError(t, err)
		_, err = h.kv.Put(context.Background(), key, data)
		require.NoError(t, err)
	}
}

func (h *harness) notices(t *testing.T) []string {
	t.Helper()
	uids, err := h.store.ToNotify(context.Background())
	require.NoError(t, err)
	return uids
}

func TestTheSelfRegistrationEmailIsUnchanged(t *testing.T) {
	h := newHarness(t)
	h.confirmed(t)

	h.run(t)
	h.run(t)

	require.Len(t, h.mailer.sent(), 1, "one email")
	m := h.mailer.sent()[0]
	want, err := os.ReadFile("testdata/self.golden")
	require.NoError(t, err)
	assert.Equal(t, string(want), "Subject: "+m.Subject+"\n--- text\n"+m.Text+"--- html\n"+m.HTML)
	assert.Empty(t, h.notices(t))
}

func TestAnOnBehalfRegistrationEmailsBothPeople(t *testing.T) {
	h := newHarness(t)
	logs := captureLogs(t)
	a := h.onBehalf(t)
	require.True(t, h.holdsAddress(t))

	h.run(t)
	h.run(t)

	require.Len(t, h.mailer.sent(), 2, "each once")
	attendee := h.sentTo(address)
	require.Len(t, attendee, 1)
	assert.Equal(t, "You've been registered for Open Source Summit", attendee[0].Subject)
	assert.Contains(t, attendee[0].Text, "You've been registered for Open Source Summit.")
	assert.Contains(t, attendee[0].HTML, "You've been registered for <strong>Open Source Summit</strong>.")
	for _, body := range []string{attendee[0].Text, attendee[0].HTML} {
		assert.Contains(t, body, "someone registered you for this event on LFX. If you weren't expecting this, contact the event team.")
		assert.NotContains(t, body, "you registered for this event")
		assert.NotContains(t, body, "Thank you for registering")
		assert.Contains(t, body, confirmation)
		assert.Contains(t, body, myEvents)
	}

	notice := h.sentTo(registrarAddress)
	require.Len(t, notice, 1)
	n := notice[0]
	assert.Equal(t, "You registered someone for Open Source Summit", n.Subject)
	assert.Equal(t, "events@lfx.example.org", n.From)
	assert.Contains(t, n.Text, "You registered "+firstName+" for Open Source Summit. We've emailed them their confirmation.")
	assert.Contains(t, n.HTML, "You registered "+firstName+" for <strong>Open Source Summit</strong>. We've emailed them their confirmation.")
	for _, body := range []string{n.Subject, n.Text, n.HTML} {
		assert.NotContains(t, body, confirmation)
		assert.NotContains(t, body, address)
		assert.NotContains(t, body, myEvents)
		assert.NotContains(t, body, "href=")
	}
	for _, body := range []string{n.Text, n.HTML} {
		for _, want := range []string{"February 2, 2027", "Convention Center", "Attendee"} {
			assert.Contains(t, body, want)
		}
	}

	assert.False(t, h.holdsAddress(t), "cleared once sent")
	assert.Equal(t, attempts.EmailSent, h.progress(t, a.UID).NoticeResult)
	assert.Empty(t, h.notices(t))
	assert.Equal(t, map[string]int64{"sent": 2}, h.counts(t))
	for _, secret := range []string{address, registrarAddress, registrar, firstName, confirmation} {
		assert.NotContains(t, logs.String(), secret)
	}
}

func TestARefusedNoticeIsRetriedWithoutResendingTheConfirmation(t *testing.T) {
	h := newHarness(t)
	a := h.onBehalf(t)
	h.mailer.errs = []error{nil, ErrNotDelivered}

	h.run(t)
	assert.Equal(t, attempts.EmailSent, h.progress(t, a.UID).EmailResult)
	assert.True(t, h.holdsAddress(t), "kept for the retry")

	h.advance(firstRetry)
	h.run(t)

	assert.Len(t, h.sentTo(address), 1)
	assert.Len(t, h.sentTo(registrarAddress), 2)
	assert.Equal(t, attempts.EmailSent, h.progress(t, a.UID).NoticeResult)
	assert.False(t, h.holdsAddress(t))
}

func TestANoticeThatMayHaveBeenSentIsNeverSentAgain(t *testing.T) {
	h := newHarness(t)
	a := h.onBehalf(t)
	h.mailer.errs = []error{nil, errors.New("send email: email delivery failed")}

	h.run(t)
	h.advance(maxRetryWait)
	h.run(t)

	assert.Len(t, h.mailer.sent(), 2)
	p := h.progress(t, a.UID)
	assert.Equal(t, attempts.EmailSent, p.EmailResult)
	assert.Equal(t, attempts.EmailUnknown, p.NoticeResult)
	assert.False(t, h.holdsAddress(t))
}

func TestNoNoticeUnlessTheConfirmationWasSent(t *testing.T) {
	for name, tt := range map[string]struct {
		err error
		id  string
	}{
		"suppressed": {id: ""},
		"unknown":    {id: "x", err: context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.onBehalf(t)
			h.mailer.ids = []string{tt.id}
			if tt.err != nil {
				h.mailer.errs = []error{tt.err}
			}

			h.run(t)
			h.advance(maxRetryWait)
			h.run(t)

			assert.Empty(t, h.sentTo(registrarAddress), "it would say the attendee was emailed")
			assert.False(t, h.holdsAddress(t))
		})
	}
}

func TestACancelledRegistrationKeepsNoRegistrarAddress(t *testing.T) {
	h := newHarness(t)
	a := h.onBehalf(t)
	_, err := h.store.MarkCancelled(context.Background(), a.UID)
	require.NoError(t, err)

	h.run(t)

	assert.Empty(t, h.mailer.sent())
	assert.False(t, h.holdsAddress(t))
}

func TestARejectedOrAbandonedAttemptKeepsNoRegistrarAddress(t *testing.T) {
	ctx := context.Background()
	for name, end := range map[string]func(h *harness, c *attempts.Claim, req attempts.Request){
		"rejected": func(h *harness, c *attempts.Claim, _ attempts.Request) {
			_, err := h.store.Reject(ctx, c.Attempt.UID, "cvent_rejected")
			require.NoError(t, err)
		},
		"abandoned": func(h *harness, _ *attempts.Claim, req attempts.Request) {
			h.advance(attempts.DefaultLease + time.Second)
			req.IdempotencyKey = "key-2"
			req.RegisteredBy, req.RegistrarEmail = "", ""
			_, err := h.store.Claim(ctx, req)
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			req := attempts.Request{Principal: "jdoe", RegisteredBy: registrar, RegistrarEmail: registrarAddress,
				EventUID: eventUID, IdempotencyKey: "key-1", RegistrationTypeID: "type-1", AdmissionItemID: "item-1",
				FormRevision: "rev-1"}
			c, err := h.store.Claim(ctx, req)
			require.NoError(t, err)
			require.True(t, h.holdsAddress(t))

			end(h, c, req)

			assert.False(t, h.holdsAddress(t))
		})
	}
}

func TestARecordRewrittenByAnOlderReplicaSendsNoNotice(t *testing.T) {
	t.Run("before the confirmation is sent", func(t *testing.T) {
		h := newHarness(t)
		a := h.onBehalf(t)
		h.rewriteAsOlderReplica(t)

		h.run(t)
		h.run(t)

		require.Len(t, h.mailer.sent(), 1)
		assert.Equal(t, address, h.mailer.sent()[0].To)
		assert.Equal(t, attempts.EmailSent, h.progress(t, a.UID).EmailResult)
		assert.Empty(t, h.notices(t))
	})
	for name, err := range map[string]error{"claimed": nil, "refused": fmt.Errorf("%w: sending throttled", ErrRefused)} {
		t.Run("once the notice is "+name, func(t *testing.T) {
			h := newHarness(t)
			a := h.onBehalf(t)
			// The confirmation goes; the notice is claimed by hand, or refused.
			if err == nil {
				c, ok, cerr := h.store.ClaimEmail(context.Background(), a.UID)
				require.NoError(t, cerr)
				require.True(t, ok)
				require.NoError(t, c.Finish(context.Background(), attempts.EmailSent))
				_, ok, cerr = h.store.ClaimNotice(context.Background(), a.UID)
				require.NoError(t, cerr)
				require.True(t, ok)
			} else {
				h.mailer.errs = []error{nil, err}
				h.run(t)
			}
			before := len(h.mailer.sent())
			h.rewriteAsOlderReplica(t)

			h.advance(maxRetryWait)
			h.run(t)

			assert.Len(t, h.mailer.sent(), before, "no notice, and nothing resent")
			assert.Empty(t, h.notices(t), "its mark is removed")
		})
	}
}

func TestNoNoticeWithoutARegistrarAddress(t *testing.T) {
	h := newHarness(t)
	h.register(t, registrar, "")

	h.run(t)

	require.Len(t, h.mailer.sent(), 1)
	assert.Contains(t, h.mailer.sent()[0].Text, "You've been registered")
	assert.Empty(t, h.notices(t))
}
