// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

func TestASubmissionLooksUpContactsOnce(t *testing.T) {
	h := newHarness(t)
	h.writer.contacts = []cvent.Contact{{ID: contactID, Email: "old@example.org", SourceID: lfid, Named: true}}

	a := h.register(t, "key-1")

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Equal(t, 1, h.writer.contactLists, "the email and the LFID in one Cvent request")
	assert.Equal(t, contactID, a.ContactID, "a contact found by LFID under an older email is used")
}

func TestContactsWithTheEmailAreScreenedFirst(t *testing.T) {
	h := newHarness(t)
	byLFID := cvent.Contact{ID: contactID, Email: "old@example.org", SourceID: lfid, Named: true}
	byEmail := cvent.Contact{ID: otherID, Email: email, SourceID: "someone-else", Named: true}
	h.writer.contacts = []cvent.Contact{byLFID, byEmail}

	got, err := (&create{r: h.r, who: who}).lookup(context.Background())

	require.NoError(t, err)
	assert.Equal(t, []cvent.Contact{byEmail, byLFID}, got)
}

func TestTheLookupBeforeACreateFindsAContactTheCombinedOneMissed(t *testing.T) {
	h := newHarness(t)
	h.writer.contacts = []cvent.Contact{{ID: contactID, Email: "old@example.org", SourceID: lfid, Named: true}}
	h.writer.orIgnoresSourceID = true

	a := h.register(t, "key-1")

	assert.Empty(t, h.writer.contactCreates, "the person's contact under an older email gets no twin")
	assert.Equal(t, contactID, a.ContactID)
	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
}
