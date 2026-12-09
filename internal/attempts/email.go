// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package attempts

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go/jetstream"
)

// Confirmation emails (#17).
//
// A registration made here and confirmed owes its registrant one LFX
// confirmation email: Cvent sends none (sendEmail false). email.<uid> marks
// an attempt whose email is still owed; the value is its record key. Marks
// are written only while the store sends emails (WithConfirmationEmails),
// and name no person. A mark lost between saving the attempt and writing it
// is written again by the retention scan.
const (
	emailPrefix = "email."
	// EmailLease is how long a claimed send holds the attempt. It must
	// outlast the Cvent reads and the send's own timeout, so two replicas
	// never send the same email at once.
	EmailLease = 3 * time.Minute
)

// Results recorded when an attempt's email is finished.
const (
	// EmailSent means the email service accepted the email.
	EmailSent = "sent"
	// EmailSuppressed means the email service accepted the request but sent
	// nothing, as it does for a recipient outside its allowlist.
	EmailSuppressed = "suppressed"
	// EmailFailed means sending was given up. It needs attention.
	EmailFailed = "failed"
	// EmailUnknown means sending was given up after a send whose outcome is
	// not known, never repeated since the email service cannot tell whether
	// it went: the email may have been sent. It needs attention.
	EmailUnknown = "unknown"
)

var (
	// ErrEmailClaimLost means the claim expired and was taken again, or the
	// email was finished, before its outcome was recorded.
	ErrEmailClaimLost = errors.New("confirmation email claim lost")
	// ErrEmailNotOwed means the email is no longer owed, as for a
	// registration cancelled since its email was claimed.
	ErrEmailNotOwed = errors.New("confirmation email no longer owed")
	// ErrEmailLeaseOver means the claim's lease ran out before the send.
	ErrEmailLeaseOver = errors.New("confirmation email claim lease over")
)

// toEmail reports whether the attempt's confirmation email is owed and not
// finished. A registration cancelled before it was sent is not emailed.
func toEmail(a *stored) bool {
	return !a.Progress.EmailDueSince.IsZero() && a.Progress.EmailResult == "" && a.State == StateConfirmed
}

// WithConfirmationEmails makes the store mark confirmed registrations made
// here for their confirmation email.
func WithConfirmationEmails() Option {
	return func(s *Store) { s.emails = true }
}

// markEmail writes the attempt's mark after a change that left its email
// owed. Failures are left to the retention scan.
func (s *Store) markEmail(ctx context.Context, key, uid string, a *stored, from State) {
	if s.emails && a.State != from && toEmail(a) {
		_, _ = s.kv.Put(ctx, emailPrefix+uid, []byte(key))
	}
}

// ensureEmailMarks writes the missing marks of the record's attempts whose
// email is owed, such as one lost to a crash.
func (s *Store) ensureEmailMarks(ctx context.Context, key string, rec *record) error {
	if !s.emails {
		return nil
	}
	for i := range rec.Attempts {
		if a := &rec.Attempts[i]; toEmail(a) {
			_, err := s.kv.Create(ctx, emailPrefix+a.UID, []byte(key))
			if err != nil && !errors.Is(err, jetstream.ErrKeyExists) {
				return err
			}
		}
	}
	return nil
}

// ToEmail returns the UIDs of the attempts marked for their confirmation
// email.
func (s *Store) ToEmail(ctx context.Context) ([]string, error) {
	return s.listKeys(ctx, emailPrefix)
}

// EmailClaim is a claimed send of one attempt's confirmation email.
type EmailClaim struct {
	s     *Store
	token string
	// Attempt is the attempt, as read when claimed. Its Progress.EmailTries
	// counts this claim.
	Attempt *Attempt
	// Unsure is whether an earlier send may have reached the registrant.
	Unsure bool
}

// ClaimEmail claims the send of the attempt's confirmation email. It
// returns false, removing the mark, when no email is owed or the attempt is
// gone; and false, keeping it, while another claim holds the attempt or a
// released one waits for its retry. A claim records that the email may be
// sent (EmailUnsure) before it is, so a send cut short is never repeated.
// A claim is bookkeeping: it does not postpone reconciliation.
func (s *Store) ClaimEmail(ctx context.Context, uid string) (*EmailClaim, bool, error) {
	token := uuid.NewString()
	var unsure, waiting bool
	rev := s.markRevision(ctx, emailPrefix+uid)
	a, err := s.update(keepSchedule(ctx), uid, func(a *stored, now time.Time) error {
		switch {
		case !toEmail(a):
			return errNotDue
		case now.Before(a.Progress.EmailExpires):
			waiting = true
			return errNotDue
		}
		unsure = a.Progress.EmailUnsure
		a.Progress.EmailToken, a.Progress.EmailExpires = token, now.Add(EmailLease)
		a.Progress.EmailTries++
		a.Progress.EmailUnsure = true
		return nil
	})
	switch {
	case waiting:
		return nil, false, nil
	case errors.Is(err, errNotDue), errors.Is(err, ErrNotFound):
		// Only the mark read before: a change since may have written it anew.
		_ = s.forgetRevision(ctx, emailPrefix+uid, rev)
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	return &EmailClaim{s: s, token: token, Attempt: a, Unsure: unsure}, true, nil
}

// Check reads the attempt again just before the send: ErrEmailNotOwed when
// its email is no longer owed, as after a cancellation recorded while the
// email was prepared; ErrEmailClaimLost when the claim was taken again;
// ErrEmailLeaseOver when it is still held but its lease ran out, so another
// replica may take it at any moment: the email is not sent, and Retry
// releases it as not sent.
func (c *EmailClaim) Check(ctx context.Context) error {
	a, err := c.s.Get(ctx, c.Attempt.UID)
	if errors.Is(err, ErrNotFound) {
		return ErrEmailNotOwed
	}
	if err != nil {
		return err
	}
	p := a.Progress
	switch {
	case p.EmailToken != c.token:
		return ErrEmailClaimLost
	case !c.s.now().Before(p.EmailExpires):
		return ErrEmailLeaseOver
	case p.EmailDueSince.IsZero() || p.EmailResult != "" || a.State != StateConfirmed:
		return ErrEmailNotOwed
	}
	return nil
}

// Finish records how the email ended, releases the claim and removes the
// mark: no email is sent for the attempt again.
func (c *EmailClaim) Finish(ctx context.Context, result string) error {
	rev := c.s.markRevision(ctx, emailPrefix+c.Attempt.UID)
	_, err := c.s.update(keepSchedule(ctx), c.Attempt.UID, func(a *stored, _ time.Time) error {
		if a.Progress.EmailToken != c.token {
			return ErrEmailClaimLost
		}
		a.Progress.EmailToken, a.Progress.EmailExpires = "", time.Time{}
		a.Progress.EmailResult = result
		return nil
	})
	if err != nil {
		return err
	}
	return c.s.forgetRevision(ctx, emailPrefix+c.Attempt.UID, rev)
}

// Retry releases the claim of an email known not to have been sent, keeping
// the mark, so it is claimed again from at.
func (c *EmailClaim) Retry(ctx context.Context, at time.Time) error {
	_, err := c.s.update(keepSchedule(ctx), c.Attempt.UID, func(a *stored, _ time.Time) error {
		if a.Progress.EmailToken != c.token {
			return ErrEmailClaimLost
		}
		a.Progress.EmailToken, a.Progress.EmailExpires = "", at.UTC()
		a.Progress.EmailUnsure = false
		return nil
	})
	return err
}
