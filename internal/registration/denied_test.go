// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// captureLogs sends the default logger to a buffer for the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

// alerted reports whether an ERROR line carries the code operators alert on.
func alerted(logs *bytes.Buffer) bool {
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, "level=ERROR") && strings.Contains(line, "error_code="+CodeCventAccessDenied) {
			return true
		}
	}
	return false
}

// refusals are a refusal of the service's credentials, for the request or
// its item, and one of the values, which operators are not alerted to.
var refusals = map[string]struct {
	err    error
	denied bool
}{
	"request 403": {&cvent.Error{Reason: cvent.ReasonForbidden, Status: 403}, true},
	"item 401":    {&cvent.Error{Reason: cvent.ReasonItemRejected, Status: 401}, true},
	"item 403":    {&cvent.Error{Reason: cvent.ReasonItemRejected, Status: 403}, true},
	"values":      {&cvent.Error{Reason: cvent.ReasonRejected, Status: 400}, false},
}

func TestWriteRefusalsOfTheCredentialsCarryTheAlertCode(t *testing.T) {
	for name, tc := range refusals {
		t.Run("attendee create/"+name, func(t *testing.T) {
			logs := captureLogs(t)
			h := newHarness(t)
			h.writer.attendeeErr = tc.err

			h.register(t, "key-1")

			assert.Equal(t, tc.denied, alerted(logs), logs.String())
		})
		t.Run("edit/"+name, func(t *testing.T) {
			logs := captureLogs(t)
			h, a := newEditHarness(t)
			h.writer.updateErr = tc.err

			_, err := h.edit(t, a.UID, cvent.Answer{QuestionID: dietQ, Values: []string{"None"}})

			var ee *EditError
			require.ErrorAs(t, err, &ee, "the person is still sent to Cvent")
			assert.Equal(t, tc.denied, alerted(logs), logs.String())
		})
		t.Run("cancel/"+name, func(t *testing.T) {
			logs := captureLogs(t)
			h := newHarness(t)
			a := h.confirmedRegistration(t)
			h.writer.cancelErr = tc.err

			_, err := h.cancel(t, a.UID)

			var ce *CancelError
			require.ErrorAs(t, err, &ce, "the person is still sent to Cvent")
			assert.Equal(t, tc.denied, alerted(logs), logs.String())
		})
	}
}

func TestAnEditReadBackCventRefusesStopsAndAlerts(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		denied bool
	}{
		"credentials refused": {&cvent.Error{Reason: cvent.ReasonUnauthorized, Status: 401}, true},
		"cvent down":          {&cvent.Error{Reason: cvent.ReasonServerError, Status: 503}, false},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			h, a := newEditHarness(t)
			fastReadBack(t, 3)
			h.writer.onAnswerRead = func(f *fakeWriter) {
				if len(f.answerUpdates) > 0 {
					f.answersErr = tc.err
				}
			}

			_, err := h.r.Edit(context.Background(), lfid, a.UID, Edit{FormRevision: h.revision(),
				Answers: []cvent.Answer{{QuestionID: dietQ, Values: []string{"None"}}}})

			require.ErrorIs(t, err, ErrEditUnconfirmed, "the result is unchanged")
			assert.Equal(t, tc.denied, alerted(logs), logs.String())
			if tc.denied {
				assert.Equal(t, 2, h.writer.answerReads, "read before, then once: no later read can succeed")
			} else {
				assert.Equal(t, 1+editReadBack.tries, h.writer.answerReads, "read before, then each try")
			}
		})
	}
}
