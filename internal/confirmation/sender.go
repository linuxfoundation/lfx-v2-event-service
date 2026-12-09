// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package confirmation sends the LFX confirmation email of a registration
// made here once Cvent confirms it (#17), through lfx-v2-email-service.
// Cvent sends none: attendees are created with sendEmail false.
//
// Each email is sent once: a send is claimed in the registration state
// first, and the email service records it under the registration's UID, so
// a send whose reply was lost is looked up before it is repeated. The
// recipient's address is read from the Cvent contact when sending and never
// stored or logged.
package confirmation

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

const (
	// Interval is how often the emails owed are looked at.
	Interval = 30 * time.Second
	// MaxAge is how long after its confirmation a registration's email is
	// still sent. One older, such as one confirmed before emails were turned
	// on, is not: a late confirmation would mislead more than it helps.
	MaxAge = 24 * time.Hour
	// maxTries bounds the claims of one email; then it is given up.
	maxTries = 12
	// firstRetry is the wait after the first failed try; it doubles with
	// each try, up to maxRetryWait. It outlasts a send's timeout, so the
	// email service has finished a send before it is looked up.
	firstRetry   = time.Minute
	maxRetryWait = time.Hour
	// readBudget bounds the Cvent reads of one email, so the send starts
	// well within the claim.
	readBudget = 60 * time.Second
	// acceptedStatus is the attendee status of a registration in place.
	acceptedStatus = "Accepted"
)

// MetricEmails counts confirmation emails by outcome: sent, suppressed,
// retried, stale, failed, unknown.
const MetricEmails = "registration.confirmation_emails"

// Store is the attempt store's email bookkeeping.
type Store interface {
	ToEmail(ctx context.Context) ([]string, error)
	ClaimEmail(ctx context.Context, uid string) (*attempts.EmailClaim, bool, error)
}

// Cvent is what the sender reads from Cvent.
type Cvent interface {
	GetEvent(ctx context.Context, eventID string) (*cvent.Event, error)
	GetContact(ctx context.Context, contactID string) (*cvent.Contact, error)
	GetAttendee(ctx context.Context, attendeeID string) (*cvent.Attendee, error)
}

// Config is the email's sender and link.
type Config struct {
	// From and FromName are the sender's address and display name; empty
	// for the email service's default.
	From, FromName string
	// ReplyTo is the Reply-To address; empty for none.
	ReplyTo string
	// MyEventsURL is the link to the person's registrations.
	MyEventsURL string
}

// Sender sends the confirmation emails the store marks.
type Sender struct {
	store  Store
	cvent  Cvent
	mailer Mailer
	cfg    Config
	now    func() time.Time
	emails metric.Int64Counter
}

// Option configures a Sender.
type Option func(*Sender)

// WithMeterProvider sends the sender's metrics to mp instead of the global
// provider.
func WithMeterProvider(mp metric.MeterProvider) Option {
	return func(s *Sender) { s.emails = counter(mp) }
}

// WithClock makes the sender read the time from now.
func WithClock(now func() time.Time) Option {
	return func(s *Sender) { s.now = now }
}

func counter(mp metric.MeterProvider) metric.Int64Counter {
	// Creation only fails on an invalid name, which this constant is not.
	c, _ := mp.Meter("github.com/linuxfoundation/lfx-v2-event-service/confirmation").Int64Counter(MetricEmails,
		metric.WithDescription("Registration confirmation emails, by outcome. Alert on failed and unknown."))
	return c
}

// New returns a sender.
func New(store Store, cv Cvent, mailer Mailer, cfg Config, opts ...Option) *Sender {
	s := &Sender{store: store, cvent: cv, mailer: mailer, cfg: cfg, now: time.Now,
		emails: counter(otel.GetMeterProvider())}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Run sends every Interval until ctx ends. Every replica may run it: an
// email is claimed by one.
func (s *Sender) Run(ctx context.Context) {
	ticker := time.NewTicker(Interval)
	defer ticker.Stop()
	for {
		if err := s.SendPending(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "confirmation emails incomplete", log.ErrKey, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// SendPending sends the emails owed. An attempt that cannot be claimed, such
// as one whose record cannot be read, is reported and does not hold up the
// others.
func (s *Sender) SendPending(ctx context.Context) error {
	uids, err := s.store.ToEmail(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, uid := range uids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		claim, ok, err := s.store.ClaimEmail(ctx, uid)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if ok {
			s.send(ctx, claim)
		}
	}
	return errors.Join(errs...)
}

// send sends the claimed email and records the outcome. The bookkeeping
// outlives a shutdown that cut the send short.
func (s *Sender) send(ctx context.Context, c *attempts.EmailClaim) {
	a := c.Attempt
	tries := a.Progress.EmailTries
	logger := slog.With("registration_uid", a.UID, "event_uid", a.EventUID, "try", tries)
	bctx := context.WithoutCancel(ctx)
	late := s.now().Sub(a.Progress.EmailDueSince) > MaxAge || tries > maxTries

	if c.Unsure {
		sent, err := s.mailer.Sent(ctx, a.UID)
		switch {
		case err == nil && sent:
			s.finish(bctx, logger, c, attempts.EmailSent)
			return
		case err != nil && late:
			s.finish(bctx, logger, c, attempts.EmailUnknown, log.ErrKey, err)
			return
		case err != nil:
			// Sending again could send it twice.
			s.retry(bctx, logger, c, true, err)
			return
		}
	}
	if late {
		result := attempts.EmailFailed
		if tries == 1 {
			result = attempts.EmailStale
		}
		s.finish(bctx, logger, c, result)
		return
	}

	msg, err := s.message(ctx, a)
	if err != nil {
		s.retry(bctx, logger, c, false, err)
		return
	}
	id, err := s.mailer.Send(ctx, msg)
	switch {
	case err == nil && id != "":
		s.finish(bctx, logger, c, attempts.EmailSent)
	case err == nil:
		s.finish(bctx, logger, c, attempts.EmailSuppressed)
	case errors.Is(err, ErrRefused), errors.Is(err, ErrNotDelivered):
		s.retry(bctx, logger, c, false, err)
	default:
		s.retry(bctx, logger, c, true, err)
	}
}

// message reads the registration from Cvent and renders its email.
func (s *Sender) message(ctx context.Context, a *attempts.Attempt) (Message, error) {
	ctx, cancel := context.WithTimeout(ctx, readBudget)
	defer cancel()
	attendee, err := s.cvent.GetAttendee(ctx, a.AttendeeID)
	if err != nil {
		return Message{}, err
	}
	switch {
	case !cvent.SameID(attendee.ID, a.AttendeeID):
		// An attendee without its contact or event fails the reads below.
		return Message{}, errors.New("cvent attendee does not match the registration")
	case attendee.Status != acceptedStatus:
		// Reconciliation records a cancellation, which ends the email.
		return Message{}, errors.New("cvent attendee is not accepted")
	}
	contact, err := s.cvent.GetContact(ctx, attendee.ContactID)
	if err != nil {
		return Message{}, err
	}
	if contact.Email == "" {
		return Message{}, errors.New("cvent contact has no email address")
	}
	event, err := s.cvent.GetEvent(ctx, attendee.EventID)
	if err != nil {
		return Message{}, err
	}
	d := newDetails(event, attendee, a.ConfirmationNumber, s.cfg.MyEventsURL)
	text, html, err := d.render()
	if err != nil {
		return Message{}, err
	}
	return Message{To: contact.Email, Subject: d.subject(), HTML: html, Text: text,
		From: s.cfg.From, FromName: s.cfg.FromName, ReplyTo: s.cfg.ReplyTo, GroupID: a.UID}, nil
}

func (s *Sender) finish(ctx context.Context, logger *slog.Logger, c *attempts.EmailClaim, result string, args ...any) {
	s.count(ctx, result)
	args = append(args, "result", result)
	switch result {
	case attempts.EmailSent:
		logger.InfoContext(ctx, "confirmation email sent", args...)
	case attempts.EmailStale:
		logger.InfoContext(ctx, "confirmation email not sent: confirmed too long ago", args...)
	case attempts.EmailSuppressed:
		logger.WarnContext(ctx, "confirmation email suppressed by the email service", args...)
	default:
		logger.ErrorContext(ctx, "confirmation email given up; needs attention", args...)
	}
	if err := c.Finish(ctx, result); err != nil {
		// The claim expires; the next one looks the email up first.
		logger.WarnContext(ctx, "confirmation email outcome not recorded", log.ErrKey, err)
	}
}

func (s *Sender) retry(ctx context.Context, logger *slog.Logger, c *attempts.EmailClaim, unsure bool, cause error) {
	s.count(ctx, "retried")
	wait := firstRetry << min(c.Attempt.Progress.EmailTries-1, 6)
	wait = min(wait, maxRetryWait)
	logger.WarnContext(ctx, "confirmation email not sent; retrying later", "unsure", unsure,
		"retry_in", wait.String(), log.ErrKey, cause)
	if err := c.Retry(ctx, unsure, s.now().Add(wait)); err != nil {
		logger.WarnContext(ctx, "confirmation email retry not recorded", log.ErrKey, err)
	}
}

func (s *Sender) count(ctx context.Context, outcome string) {
	s.emails.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}
