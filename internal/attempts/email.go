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
	// noticePrefix marks an attempt whose registrar is still owed their
	// notice (#161).
	noticePrefix = "notice."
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

// The registrar's notice (#161).
//
// Someone who registered another person is told so, once, by email, after
// that person's confirmation email is sent: the notice says it was. The
// address comes from their token at submit, is sealed in the attempt and is
// cleared as soon as no notice can follow. notice.<uid> marks an attempt
// whose notice is owed. It is claimed, retried and finished like the
// confirmation email, on its own fields, so neither holds up or repeats the
// other. A replica older than the notice drops the address and these fields
// together when it rewrites a record, which leaves no notice to send.

// emailKind is one of the two emails an attempt can owe.
type emailKind int

const (
	confirmationEmail emailKind = iota
	registrarNotice
)

// emailState is one email's claim and outcome in an attempt's progress.
type emailState struct {
	token, result *string
	expires       *time.Time
	tries         *int
	unsure        *bool
}

func (k emailKind) state(p *Progress) emailState {
	if k == registrarNotice {
		return emailState{token: &p.NoticeToken, result: &p.NoticeResult, expires: &p.NoticeExpires,
			tries: &p.NoticeTries, unsure: &p.NoticeUnsure}
	}
	return emailState{token: &p.EmailToken, result: &p.EmailResult, expires: &p.EmailExpires,
		tries: &p.EmailTries, unsure: &p.EmailUnsure}
}

func (k emailKind) prefix() string {
	if k == registrarNotice {
		return noticePrefix
	}
	return emailPrefix
}

// owed reports whether the email is still to be sent.
func (k emailKind) owed(a *stored) bool {
	if k == registrarNotice {
		return toNotify(a)
	}
	return toEmail(a)
}

// toNotify reports whether the attempt's registrar is owed their notice.
func toNotify(a *stored) bool {
	return a.RegistrarEmail != "" && a.Progress.EmailResult == EmailSent && a.Progress.NoticeResult == "" &&
		a.State == StateConfirmed
}

func registrarEmailAAD(key, uid string) string { return key + "/" + uid + "/registrar-email" }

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

// markNotice writes the attempt's mark when a change made its registrar's
// notice owed. Failures are left to the retention scan.
func (s *Store) markNotice(ctx context.Context, key, uid string, a *stored, before stored) {
	if s.emails && toNotify(a) && !toNotify(&before) {
		_, _ = s.kv.Put(ctx, noticePrefix+uid, []byte(key))
	}
}

// ensureEmailMarks writes the missing marks of the record's attempts whose
// email is owed, such as one lost to a crash.
func (s *Store) ensureEmailMarks(ctx context.Context, key string, rec *record) error {
	if !s.emails {
		return nil
	}
	for i := range rec.Attempts {
		a := &rec.Attempts[i]
		for _, k := range []emailKind{confirmationEmail, registrarNotice} {
			if !k.owed(a) {
				continue
			}
			_, err := s.kv.Create(ctx, k.prefix()+a.UID, []byte(key))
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

// ToNotify returns the UIDs of the attempts marked for their registrar's
// notice.
func (s *Store) ToNotify(ctx context.Context) ([]string, error) {
	return s.listKeys(ctx, noticePrefix)
}

// EmailClaim is a claimed send of one of an attempt's emails.
type EmailClaim struct {
	s     *Store
	kind  emailKind
	token string
	// Attempt is the attempt, as read when claimed.
	Attempt *Attempt
	// Tries counts the claims of this email, this one included.
	Tries int
	// Unsure is whether an earlier send may have reached its recipient.
	Unsure bool
	// To is the registrar's address for their notice; empty for the
	// confirmation email, whose address is read from Cvent. Protect it like
	// identity: never log it.
	To string
}

// ClaimEmail claims the send of the attempt's confirmation email. It
// returns false, removing the mark, when no email is owed or the attempt is
// gone; and false, keeping it, while another claim holds the attempt or a
// released one waits for its retry. A claim records that the email may be
// sent (EmailUnsure) before it is, so a send cut short is never repeated.
// A claim is bookkeeping: it does not postpone reconciliation.
func (s *Store) ClaimEmail(ctx context.Context, uid string) (*EmailClaim, bool, error) {
	return s.claim(ctx, uid, confirmationEmail)
}

// ClaimNotice is ClaimEmail for the registrar's notice.
func (s *Store) ClaimNotice(ctx context.Context, uid string) (*EmailClaim, bool, error) {
	return s.claim(ctx, uid, registrarNotice)
}

func (s *Store) claim(ctx context.Context, uid string, k emailKind) (*EmailClaim, bool, error) {
	c := &EmailClaim{s: s, kind: k, token: uuid.NewString()}
	var waiting bool
	var sealed, key string
	rev := s.markRevision(ctx, k.prefix()+uid)
	a, err := s.updateWithKey(keepSchedule(ctx), uid, &key, func(a *stored, now time.Time) error {
		st := k.state(&a.Progress)
		switch {
		case !k.owed(a):
			return errNotDue
		case now.Before(*st.expires):
			waiting = true
			return errNotDue
		}
		c.Unsure = *st.unsure
		*st.token, *st.expires = c.token, now.Add(EmailLease)
		*st.tries++
		*st.unsure = true
		c.Tries = *st.tries
		if k == registrarNotice {
			sealed = a.RegistrarEmail
		}
		return nil
	})
	switch {
	case waiting:
		return nil, false, nil
	case errors.Is(err, errNotDue), errors.Is(err, ErrNotFound):
		// Only the mark read before: a change since may have written it anew.
		_ = s.forgetRevision(ctx, k.prefix()+uid, rev)
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	c.Attempt = a
	if sealed != "" {
		// An address that cannot be opened leaves To empty, and the sender
		// gives the notice up.
		c.To, _ = s.p.open(sealed, registrarEmailAAD(key, uid))
	}
	return c, true, nil
}

// Check reads the attempt again just before the send: ErrEmailNotOwed when
// the email is no longer owed, as after a cancellation recorded while it was
// prepared; ErrEmailClaimLost when the claim was taken again;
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
	st := c.kind.state(&p)
	switch {
	case *st.token != c.token:
		return ErrEmailClaimLost
	case !c.s.now().Before(*st.expires):
		return ErrEmailLeaseOver
	case p.EmailDueSince.IsZero() || *st.result != "" || a.State != StateConfirmed:
		return ErrEmailNotOwed
	}
	return nil
}

// Finish records how the email ended, releases the claim and removes the
// mark: it is not sent for the attempt again. The registrar's address is
// cleared once their notice ends, or once the confirmation email ends in any
// way but sent, after which there is no notice.
func (c *EmailClaim) Finish(ctx context.Context, result string) error {
	mark := c.kind.prefix() + c.Attempt.UID
	rev := c.s.markRevision(ctx, mark)
	_, err := c.s.update(keepSchedule(ctx), c.Attempt.UID, func(a *stored, _ time.Time) error {
		st := c.kind.state(&a.Progress)
		if *st.token != c.token {
			return ErrEmailClaimLost
		}
		*st.token, *st.expires = "", time.Time{}
		*st.result = result
		if c.kind == registrarNotice || result != EmailSent {
			a.RegistrarEmail = ""
		}
		return nil
	})
	if err != nil {
		return err
	}
	return c.s.forgetRevision(ctx, mark, rev)
}

// Retry releases the claim of an email known not to have been sent, keeping
// the mark, so it is claimed again from at.
func (c *EmailClaim) Retry(ctx context.Context, at time.Time) error {
	_, err := c.s.update(keepSchedule(ctx), c.Attempt.UID, func(a *stored, _ time.Time) error {
		st := c.kind.state(&a.Progress)
		if *st.token != c.token {
			return ErrEmailClaimLost
		}
		*st.token, *st.expires = "", at.UTC()
		*st.unsure = false
		return nil
	})
	return err
}
