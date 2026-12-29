// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/confirmation"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

type fakeDomains struct {
	name    string
	domains []string
	err     error
}

func (f *fakeDomains) Company(context.Context, string) (string, []string, error) {
	return f.name, f.domains, f.err
}

type fakeMailer struct {
	sent []confirmation.Message
	err  error
}

func (f *fakeMailer) Send(_ context.Context, m confirmation.Message) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	f.sent = append(f.sent, m)
	return "email-id", nil
}

type fakeStates struct{ confirmed, over bool }

func (f *fakeStates) RegistrationState(context.Context, string) (bool, bool, error) {
	return f.confirmed, f.over, nil
}

type sharing struct {
	*fixture
	*Sharing
	mailer  *fakeMailer
	domains *fakeDomains
	code    *Code
}

func newSharing(t *testing.T, capacity int) *sharing {
	t.Helper()
	f := newFixture(t)
	req := request("k1")
	req.Capacity, req.CreatedByName = capacity, "Issuer Person"
	s := &sharing{fixture: f, mailer: &fakeMailer{}, domains: &fakeDomains{domains: []string{"example.com"}},
		code: f.create(t, req)}
	s.Sharing = NewSharing(f.codes, s.domains, s.mailer, ShareConfig{RegisterBaseURL: "https://app.example.org/"})
	return s
}

func (s *sharing) request(key string, emails ...string) ShareRequest {
	return ShareRequest{EventUID: event, CompanyUID: company, UID: s.code.UID, IdempotencyKey: key,
		Principal: "admin-lfid", SenderName: "Admin Person", Message: "private note", Emails: emails}
}

func (s *sharing) share(t *testing.T, key string, emails ...string) *ShareResult {
	t.Helper()
	result, err := s.Share(context.Background(), s.request(key, emails...))
	require.NoError(t, err)
	return result
}

func (s *sharing) count(t *testing.T) int {
	t.Helper()
	code, err := s.fixture.codes.Get(context.Background(), event, company, s.code.UID)
	require.NoError(t, err)
	return code.SharedCount
}

func TestShareSendsToCompanyAddressesUpToTheUsesLeft(t *testing.T) {
	s := newSharing(t, 3)

	result := s.share(t, "s1", "a@example.com", " A@Example.com ", "x@gmail.com", "not-an-address",
		"b@sub.example.com", "b@example.com", "c@example.com")

	assert.Equal(t, []string{"a@example.com", "b@example.com", "c@example.com"}, result.Sent)
	assert.Equal(t, []Refusal{{"x@gmail.com", ReasonNotCompanyDomain}, {"not-an-address", ReasonInvalidEmail},
		{"b@sub.example.com", ReasonNotCompanyDomain}}, result.Refused)
	require.Len(t, s.mailer.sent, 3)
	mail := s.mailer.sent[0]
	assert.Equal(t, "a@example.com", mail.To)
	for _, want := range []string{s.code.Code, "Admin Person", "private note", "100% off", "2027-03-31",
		"https://app.example.org/events/summit/register?code=" + s.code.Code,
		"Sign in with your LFID, or create one with this address."} {
		assert.Contains(t, mail.Text, want)
	}
	assert.Equal(t, 3, s.count(t))

	// A fourth is over capacity; an address already shared is not.
	result = s.share(t, "s2", "d@example.com", "a@example.com")
	assert.Equal(t, []string{"a@example.com"}, result.Sent)
	assert.Equal(t, []Refusal{{"d@example.com", ReasonOverCapacity}}, result.Refused)
	assert.Equal(t, 3, s.count(t))

	history, err := s.History(context.Background(), event, company, s.code.UID)
	require.NoError(t, err)
	require.Len(t, history, 3)
	assert.Equal(t, "Admin Person", history[0].SentByName)
	assert.False(t, history[0].Registered)

	s.noLeak(t, s.code.Code)
	for _, private := range []string{"a@example.com", "x@gmail.com", "private note", "Admin Person", "issuer-lfid", "Issuer Person"} {
		assert.NotContains(t, s.stored(t), private)
		assert.NotContains(t, s.logs.String(), private)
	}
}

func TestShareGmailIsRefusedEvenWhenTheRecordNamesIt(t *testing.T) {
	s := newSharing(t, 3)
	s.domains.domains = []string{"gmail.com"}

	result := s.share(t, "s1", "x@gmail.com")

	assert.Empty(t, result.Sent)
	assert.Equal(t, []Refusal{{"x@gmail.com", ReasonNotCompanyDomain}}, result.Refused)
}

func TestShareReplaySendsNothingTwice(t *testing.T) {
	s := newSharing(t, 3)
	first := s.share(t, "s1", "a@example.com", "x@other.org")

	assert.Equal(t, first, s.share(t, "s1", "a@example.com", "x@other.org"))
	assert.Len(t, s.mailer.sent, 1)

	_, err := s.Share(context.Background(), s.request("s1", "b@example.com"))
	assert.ErrorIs(t, err, ErrConflict)
}

func TestShareNotSentIsRetriedAndHoldsNoUse(t *testing.T) {
	s := newSharing(t, 1)
	s.mailer.err = confirmation.ErrNotDelivered

	_, err := s.Share(context.Background(), s.request("s1", "a@example.com"))
	assert.ErrorIs(t, err, ErrUnavailable)
	assert.Zero(t, s.count(t))
	history, err := s.History(context.Background(), event, "", s.code.UID)
	require.NoError(t, err)
	assert.Empty(t, history)

	s.mailer.err = nil
	assert.Equal(t, []string{"a@example.com"}, s.share(t, "s1", "a@example.com").Sent)
	assert.Equal(t, 1, s.count(t))
}

func TestShareOfUnknownOutcomeIsNotSentAgain(t *testing.T) {
	s := newSharing(t, 3)
	s.mailer.err = errors.New("lost reply")
	assert.Equal(t, []string{"a@example.com"}, s.share(t, "s1", "a@example.com").Sent)

	s.mailer.err = nil
	s.share(t, "s1", "a@example.com")
	assert.Empty(t, s.mailer.sent)
	assert.Equal(t, 1, s.count(t))
}

func TestShareRefusals(t *testing.T) {
	s := newSharing(t, 3)
	ctx := context.Background()

	req := s.request("s1", "a@example.com")
	req.CompanyUID = other
	_, err := s.Share(ctx, req)
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = s.History(ctx, event, other, s.code.UID)
	assert.ErrorIs(t, err, ErrNotFound)

	req = s.request("s1", "a@example.com")
	req.Message = strings.Repeat("é", MaxMessageRunes+1)
	_, err = s.Share(ctx, req)
	assert.ErrorIs(t, err, ErrInvalid)

	s.domains.domains = nil
	_, err = s.Share(ctx, s.request("s1", "a@example.com"))
	assert.ErrorIs(t, err, ErrUnavailable, "no domains: nothing is sent")

	s.now = s.now.AddDate(1, 0, 0)
	_, err = s.Share(ctx, s.request("s2", "a@example.com"))
	assert.ErrorIs(t, err, ErrNotShareable)
	assert.Empty(t, s.mailer.sent)
}

func TestSharedWith(t *testing.T) {
	s := newSharing(t, 3)
	ctx := context.Background()
	s.share(t, "s1", "a@example.com")

	codes, err := s.SharedWith(ctx, []string{"other@example.com", " A@example.com", "a@example.com"})
	require.NoError(t, err)
	require.Len(t, codes, 1)
	assert.Equal(t, "https://app.example.org/events/summit/register?code="+s.code.Code, codes[0].RegisterURL)
	assert.Equal(t, "Example Corp", codes[0].CompanyName)

	codes, err = s.SharedWith(ctx, []string{"other@example.com"})
	require.NoError(t, err)
	assert.Empty(t, codes)

	// Used up, then expired.
	key := s.fixture.codes.store.recordKey(event, s.code.UID)
	_, err = s.fixture.codes.store.update(ctx, key, func(r *record) bool { r.Used = r.Capacity; return true })
	require.NoError(t, err)
	codes, err = s.SharedWith(ctx, []string{"a@example.com"})
	require.NoError(t, err)
	assert.Empty(t, codes)

	_, err = s.fixture.codes.store.update(ctx, key, func(r *record) bool { r.Used = 0; return true })
	require.NoError(t, err)
	s.now = s.now.AddDate(1, 0, 0)
	codes, err = s.SharedWith(ctx, []string{"a@example.com"})
	require.NoError(t, err)
	assert.Empty(t, codes)
}

func TestRedeemedMarksTheShareRegistered(t *testing.T) {
	s := newSharing(t, 3)
	ctx := context.Background()
	s.share(t, "s1", "a@example.com", "b@example.com")
	registered := func() map[string]bool {
		history, err := s.History(ctx, event, company, s.code.UID)
		require.NoError(t, err)
		out := map[string]bool{}
		for _, share := range history {
			out[share.Email] = share.Registered
		}
		return out
	}

	require.NoError(t, s.fixture.codes.Redeemed(ctx, event, "LFX-ANOTHER", "a@example.com", "reg-0", true))
	assert.False(t, registered()["a@example.com"])

	require.NoError(t, s.fixture.codes.Redeemed(ctx, event, strings.ToLower(s.code.Code), "A@example.com", "reg-1", true))
	assert.Equal(t, map[string]bool{"a@example.com": true, "b@example.com": false}, registered())

	// One not yet confirmed is settled by the use count.
	states := &fakeStates{}
	s.fixture.codes.WithRegistrationStates(states)
	require.NoError(t, s.fixture.codes.Redeemed(ctx, event, s.code.Code, "b@example.com", "reg-2", false))
	require.NoError(t, s.fixture.codes.Count(ctx))
	assert.False(t, registered()["b@example.com"])
	states.confirmed = true
	s.cvent.lines = []cvent.DiscountedItem{}
	require.NoError(t, s.fixture.codes.Count(ctx))
	assert.True(t, registered()["b@example.com"])
}

func TestIssuedByIsKeptSealed(t *testing.T) {
	s := newSharing(t, 3)
	assert.Equal(t, "issuer-lfid", s.code.IssuedBy)
	assert.Equal(t, "Issuer Person", s.code.IssuedByName)
}

func TestIndexDocumentHoldsOnlyTheShareCount(t *testing.T) {
	s := newSharing(t, 3)
	s.share(t, "s1", "a@example.com")
	r, _, err := s.fixture.codes.store.get(context.Background(), s.fixture.codes.store.recordKey(event, s.code.UID))
	require.NoError(t, err)

	doc := document(r)

	assert.Equal(t, 1, doc["shared_count"])
	for key := range doc {
		assert.NotContains(t, []string{"issued_by", "shared_to", "registered_to", "code"}, key)
	}
}

// A registration not yet in the use count still takes its use.
func TestShareCountsRegistrationsNotYetCounted(t *testing.T) {
	s := newSharing(t, 2)
	ctx := context.Background()
	s.share(t, "s1", "a@example.com", "b@example.com")
	for _, email := range []string{"a@example.com", "b@example.com"} {
		require.NoError(t, s.fixture.codes.Redeemed(ctx, event, s.code.Code, email, "reg", true))
	}

	result := s.share(t, "s2", "c@example.com", "a@example.com")

	assert.Empty(t, result.Sent)
	assert.Equal(t, []Refusal{{"c@example.com", ReasonOverCapacity}, {"a@example.com", ReasonOverCapacity}},
		result.Refused, "a used-up code is not sent again either")
	assert.Len(t, s.mailer.sent, 2)
}

// hookMailer runs before answering each send.
type hookMailer func() error

func (h hookMailer) Send(context.Context, confirmation.Message) (string, error) { return "id", h() }

func TestShareWithdrawalKeepsAnotherRequestsShare(t *testing.T) {
	s := newSharing(t, 1)
	other := NewSharing(s.fixture.codes, s.domains, s.mailer, ShareConfig{RegisterBaseURL: "https://app.example.org"})
	// While the first send is failing, another request sends the same address.
	s.Sharing = NewSharing(s.fixture.codes, s.domains, hookMailer(func() error {
		_, err := other.Share(context.Background(), s.request("s2", "a@example.com"))
		require.NoError(t, err)
		return confirmation.ErrNotDelivered
	}), ShareConfig{RegisterBaseURL: "https://app.example.org"})

	_, err := s.Share(context.Background(), s.request("s1", "a@example.com"))

	assert.ErrorIs(t, err, ErrUnavailable)
	assert.Equal(t, 1, s.count(t))
	history, err := s.History(context.Background(), event, company, s.code.UID)
	require.NoError(t, err)
	assert.Len(t, history, 1)
}

func TestShareSuppressedEmailIsRefusedAndNotCounted(t *testing.T) {
	s := newSharing(t, 1)
	s.Sharing = NewSharing(s.fixture.codes, s.domains, suppressedMailer{}, ShareConfig{RegisterBaseURL: "https://app.example.org"})

	result := s.share(t, "s1", "a@example.com")

	assert.Empty(t, result.Sent)
	assert.Equal(t, []Refusal{{"a@example.com", ReasonInvalidEmail}}, result.Refused)
	assert.Zero(t, s.count(t))
}

// suppressedMailer takes the email and sends nothing.
type suppressedMailer struct{}

func (suppressedMailer) Send(context.Context, confirmation.Message) (string, error) { return "", nil }

// A send that fails leaves the use held by another send of the same address.
func TestShareFailedSendKeepsTheUseAnotherSendHolds(t *testing.T) {
	s := newSharing(t, 1)
	other := NewSharing(s.fixture.codes, s.domains, &fakeMailer{}, ShareConfig{RegisterBaseURL: "https://app.example.org"})
	var third *ShareResult
	s.Sharing = NewSharing(s.fixture.codes, s.domains, hookMailer(func() error {
		inner := NewSharing(s.fixture.codes, s.domains, hookMailer(func() error {
			// Both sends of a@ are in flight: the one use is taken.
			result, err := other.Share(context.Background(), s.request("s3", "b@example.com"))
			require.NoError(t, err)
			third = result
			return nil
		}), ShareConfig{RegisterBaseURL: "https://app.example.org"})
		_, err := inner.Share(context.Background(), s.request("s2", "a@example.com"))
		require.NoError(t, err)
		return confirmation.ErrNotDelivered
	}), ShareConfig{RegisterBaseURL: "https://app.example.org"})

	_, err := s.Share(context.Background(), s.request("s1", "a@example.com"))

	assert.ErrorIs(t, err, ErrUnavailable)
	require.NotNil(t, third)
	assert.Equal(t, []Refusal{{"b@example.com", ReasonOverCapacity}}, third.Refused)
	assert.Equal(t, 1, s.count(t))
}

func TestShareAbandonedHoldsLapse(t *testing.T) {
	for name, going := range map[string]bool{"before the send": false, "as it was sent": true} {
		t.Run(name, func(t *testing.T) {
			s := newSharing(t, 1)
			ctx := context.Background()
			store := s.fixture.codes.store
			gone := store.emailKey("gone@example.com")
			_, err := store.update(ctx, store.recordKey(event, s.code.UID), func(r *record) bool {
				r.Sending = map[string][]hold{gone: {{ID: "h", Until: s.now.Add(holdTTL), Going: going}}}
				return true
			})
			require.NoError(t, err)
			assert.Equal(t, []Refusal{{"a@example.com", ReasonOverCapacity}}, s.share(t, "s1", "a@example.com").Refused)

			s.now = s.now.Add(holdTTL)
			result := s.share(t, "s2", "a@example.com")

			// An email that may have gone keeps its use.
			assert.Equal(t, !going, len(result.Sent) == 1)
			assert.Equal(t, 1, s.count(t))
		})
	}
}

func TestShareOverlongLocalPartIsInvalid(t *testing.T) {
	s := newSharing(t, 3)
	long := strings.Repeat("a", 65) + "@example.com"

	result := s.share(t, "s1", long, "b@example.com")

	assert.Equal(t, []Refusal{{long, ReasonInvalidEmail}}, result.Refused)
	assert.Equal(t, []string{"b@example.com"}, result.Sent)
}

func TestShareReleaseAfterTheHoldLapsed(t *testing.T) {
	s := newSharing(t, 1)
	ctx := context.Background()
	store := s.fixture.codes.store
	key, address := store.recordKey(event, s.code.UID), store.emailKey("a@example.com")

	require.NoError(t, s.release(ctx, key, address, "lapsed", true))

	assert.Equal(t, 1, s.count(t))
}

// A registration whose send then failed holds nothing for another address.
func TestShareRegisteredButUnsentAddressFreesNoUse(t *testing.T) {
	s := newSharing(t, 2)
	ctx := context.Background()
	store := s.fixture.codes.store
	_, err := store.update(ctx, store.recordKey(event, s.code.UID), func(r *record) bool {
		r.Used, r.Counted, r.RegisteredTo = 1, 1, []string{store.emailKey("a@example.com")}
		return true
	})
	require.NoError(t, err)

	result := s.share(t, "s1", "b@example.com", "c@example.com")

	assert.Equal(t, []string{"b@example.com"}, result.Sent)
	assert.Equal(t, []Refusal{{"c@example.com", ReasonOverCapacity}}, result.Refused)
}

func TestShareIsHiddenUntilItsEmailIsAboutToGo(t *testing.T) {
	s := newSharing(t, 1)
	ctx := context.Background()
	key := s.fixture.codes.store.shareKey(s.fixture.codes.store.emailKey("a@example.com"), event, s.code.UID)
	require.NoError(t, s.startShare(ctx, key, &shareRecord{Version: 1, CodeUID: s.code.UID, EventUID: event}))

	history, err := s.History(ctx, event, company, s.code.UID)

	require.NoError(t, err)
	assert.Empty(t, history)
}

func TestShareStopsWhenTheCodeIsDeactivatedMidRequest(t *testing.T) {
	s := newSharing(t, 3)
	ctx := context.Background()
	store := s.fixture.codes.store
	sends := 0
	s.Sharing = NewSharing(s.fixture.codes, s.domains, hookMailer(func() error {
		sends++
		_, err := store.update(ctx, store.recordKey(event, s.code.UID), func(r *record) bool {
			r.Active = false
			return true
		})
		return err
	}), ShareConfig{RegisterBaseURL: "https://app.example.org"})

	_, err := s.Share(ctx, s.request("s1", "a@example.com", "b@example.com"))

	assert.ErrorIs(t, err, ErrNotShareable)
	assert.Equal(t, 1, sends)
}
