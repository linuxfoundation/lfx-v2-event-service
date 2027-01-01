// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package confirmation sends the LFX confirmation email of a registration
// made here once Cvent confirms it (#17), through lfx-v2-email-service.
// Cvent sends none: attendees are created with sendEmail false. Someone who
// registered another person also gets a notice, once that person's email is
// sent (#161).
//
// Each email is sent at most once: a send is claimed in the registration
// state first, and recorded as one that may have gone before it is sent. An
// email known not to have been sent is tried again; one that may have been
// (a lost reply, a delivery error, a send cut short) is given up as unknown
// and alerted on, since the email service cannot tell whether it went. The
// recipient's address is read from the Cvent contact when sending and never
// stored or logged. A registrar's address comes from their token, is stored
// sealed until their notice ends, and is never logged.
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
	"github.com/linuxfoundation/lfx-v2-event-service/internal/registration"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

const (
	// Interval is how often the emails owed are looked at.
	Interval = 30 * time.Second
	// maxTries bounds the claims of one email; then it is given up, about 7
	// hours after its first try. Only tries count, not the time since the
	// confirmation, so an email whose mark was found late is still sent.
	maxTries = 12
	// firstRetry is the wait after the first failed try; it doubles with
	// each try, up to maxRetryWait.
	firstRetry   = time.Minute
	maxRetryWait = time.Hour
	// readBudget bounds the Cvent reads of one email, so the send starts
	// well within the claim.
	readBudget = 60 * time.Second
	// acceptedStatus is the attendee status of a registration in place.
	acceptedStatus = "Accepted"
)

// MetricEmails counts the emails by outcome (sent, suppressed, retried,
// failed, unknown) and by email: confirmation or registrar_notice.
const MetricEmails = "registration.confirmation_emails"

// Store is the attempt store's email bookkeeping.
type Store interface {
	ToEmail(ctx context.Context) ([]string, error)
	ClaimEmail(ctx context.Context, uid string) (*attempts.EmailClaim, bool, error)
	ToNotify(ctx context.Context) ([]string, error)
	ClaimNotice(ctx context.Context, uid string) (*attempts.EmailClaim, bool, error)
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

// PublicEvents reads an event's public page, from the copy kept in the
// background: it calls nothing.
type PublicEvents interface {
	Public(key string) (registration.PublicEvent, error)
}

// Sender sends the confirmation emails the store marks.
type Sender struct {
	store  Store
	cvent  Cvent
	mailer Mailer
	cfg    Config
	public PublicEvents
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

// WithPublicEvents gives the emails their event's images, colour and page,
// as its public page has them. Without it they look the same for every event.
func WithPublicEvents(p PublicEvents) Option {
	return func(s *Sender) { s.public = p }
}

// WithClock makes the sender read the time from now.
func WithClock(now func() time.Time) Option {
	return func(s *Sender) { s.now = now }
}

func counter(mp metric.MeterProvider) metric.Int64Counter {
	// Creation only fails on an invalid name, which this constant is not.
	c, _ := mp.Meter("github.com/linuxfoundation/lfx-v2-event-service/confirmation").Int64Counter(MetricEmails,
		metric.WithDescription("Registration confirmation emails and registrar notices, by outcome. Alert on failed and unknown."))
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

// email is one of the two the sender sends.
type email struct {
	// name is how logs call it, attr its metric attribute.
	name, attr string
	list       func(context.Context) ([]string, error)
	claim      func(context.Context, string) (*attempts.EmailClaim, bool, error)
	message    func(context.Context, *attempts.EmailClaim) (Message, error)
}

// SendPending sends the emails owed: the confirmations first, then the
// registrars' notices, which a sent confirmation makes owed. An attempt that
// cannot be claimed, such as one whose record cannot be read, is reported and
// does not hold up the others.
func (s *Sender) SendPending(ctx context.Context) error {
	var errs []error
	for _, e := range []email{
		{"confirmation email", "confirmation", s.store.ToEmail, s.store.ClaimEmail, s.confirmation},
		{"registrar notice", "registrar_notice", s.store.ToNotify, s.store.ClaimNotice, s.notice},
	} {
		uids, err := e.list(ctx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, uid := range uids {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			claim, ok, err := e.claim(ctx, uid)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if ok {
				s.send(ctx, e, claim)
			}
		}
	}
	return errors.Join(errs...)
}

// send sends the claimed email and records the outcome. The bookkeeping
// outlives a shutdown that cut the send short.
func (s *Sender) send(ctx context.Context, e email, c *attempts.EmailClaim) {
	a := c.Attempt
	logger := slog.With("registration_uid", a.UID, "event_uid", a.EventUID, "try", c.Tries)
	bctx := context.WithoutCancel(ctx)
	late := c.Tries > maxTries

	if c.Unsure {
		// An earlier send may have reached the person, and the email
		// service cannot tell: it is never sent twice.
		s.finish(bctx, logger, e, c, attempts.EmailUnknown)
		return
	}
	if late {
		s.finish(bctx, logger, e, c, attempts.EmailFailed)
		return
	}

	msg, err := e.message(ctx, c)
	if err != nil {
		s.retry(bctx, logger, e, c, err)
		return
	}
	// A cancellation recorded while the email was prepared stops it.
	switch err := c.Check(ctx); {
	case errors.Is(err, attempts.ErrEmailNotOwed):
		// Released, so the next pass removes its mark.
		logger.InfoContext(ctx, e.name+" not sent: no longer owed")
		if err := c.Retry(bctx, s.now()); err != nil {
			logger.WarnContext(ctx, e.name+" release not recorded", log.ErrKey, err)
		}
		return
	case errors.Is(err, attempts.ErrEmailClaimLost):
		logger.WarnContext(ctx, e.name+" not sent: its claim was lost", log.ErrKey, err)
		return
	case err != nil:
		s.retry(bctx, logger, e, c, err)
		return
	}
	id, err := s.mailer.Send(ctx, msg)
	switch {
	case err == nil && id != "":
		s.finish(bctx, logger, e, c, attempts.EmailSent, "email_id", id)
	case err == nil:
		s.finish(bctx, logger, e, c, attempts.EmailSuppressed)
	case errors.Is(err, ErrRefused), errors.Is(err, ErrNotDelivered):
		s.retry(bctx, logger, e, c, err)
	default:
		// It may have been sent: given up now, never sent twice.
		s.finish(bctx, logger, e, c, attempts.EmailUnknown, log.ErrKey, err)
	}
}

// attendee reads the registration's attendee from Cvent, refusing one that is
// no longer the registration's, or not accepted.
func (s *Sender) attendee(ctx context.Context, a *attempts.Attempt) (*cvent.Attendee, error) {
	attendee, err := s.cvent.GetAttendee(ctx, a.AttendeeID)
	if err != nil {
		return nil, err
	}
	switch {
	case !cvent.SameID(attendee.ID, a.AttendeeID):
		// An attendee without its event fails the read below.
		return nil, errors.New("cvent attendee does not match the registration")
	case !cvent.SameID(attendee.ContactID, a.ContactID):
		// Cvent moved the attendee to another person: reconciliation records
		// the registration cancelled, which ends the email. The new person
		// is never sent this registration's email.
		return nil, errors.New("cvent attendee belongs to another contact")
	case attendee.Status != acceptedStatus:
		// Reconciliation records a cancellation, which ends the email.
		return nil, errors.New("cvent attendee is not accepted")
	}
	return attendee, nil
}

// confirmation reads the registration from Cvent and renders its email.
func (s *Sender) confirmation(ctx context.Context, c *attempts.EmailClaim) (Message, error) {
	ctx, cancel := context.WithTimeout(ctx, readBudget)
	defer cancel()
	a := c.Attempt
	attendee, err := s.attendee(ctx, a)
	if err != nil {
		return Message{}, err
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
	d.OnBehalf = a.RegisteredByHash != ""
	s.dress(&d, a.EventUID, event, true)
	text, html, err := d.render()
	if err != nil {
		return Message{}, err
	}
	return s.from(Message{To: contact.Email, Subject: d.subject(), HTML: html, Text: text}), nil
}

// notice renders the registrar's notice. The attendee's contact is not read:
// the notice does not use their address.
func (s *Sender) notice(ctx context.Context, c *attempts.EmailClaim) (Message, error) {
	ctx, cancel := context.WithTimeout(ctx, readBudget)
	defer cancel()
	if c.To == "" {
		return Message{}, errors.New("registrar address is unreadable")
	}
	attendee, err := s.attendee(ctx, c.Attempt)
	if err != nil {
		return Message{}, err
	}
	event, err := s.cvent.GetEvent(ctx, attendee.EventID)
	if err != nil {
		return Message{}, err
	}
	d := noticeDetails(event, attendee)
	s.dress(&d, c.Attempt.EventUID, event, false)
	text, html, err := d.renderNotice()
	if err != nil {
		return Message{}, err
	}
	return s.from(Message{To: c.To, Subject: d.noticeSubject(), HTML: html, Text: text}), nil
}

// from fills in the configured sender.
func (s *Sender) from(m Message) Message {
	m.From, m.FromName, m.ReplyTo = s.cfg.From, s.cfg.FromName, s.cfg.ReplyTo
	return m
}

func (s *Sender) finish(ctx context.Context, logger *slog.Logger, e email, c *attempts.EmailClaim,
	result string, args ...any) {
	s.count(ctx, e, result)
	args = append(args, "result", result)
	switch result {
	case attempts.EmailSent:
		logger.InfoContext(ctx, e.name+" sent", args...)
	case attempts.EmailSuppressed:
		logger.WarnContext(ctx, e.name+" suppressed by the email service", args...)
	default:
		logger.ErrorContext(ctx, e.name+" given up; needs attention", args...)
	}
	if err := c.Finish(ctx, result); err != nil {
		// The claim expires, and the next one gives the email up as
		// unknown rather than send it again.
		logger.WarnContext(ctx, e.name+" outcome not recorded", log.ErrKey, err)
	}
}

// retry releases the claim of an email known not to have been sent, for
// another try after a growing wait.
func (s *Sender) retry(ctx context.Context, logger *slog.Logger, e email, c *attempts.EmailClaim, cause error) {
	s.count(ctx, e, "retried")
	wait := firstRetry << min(c.Tries-1, 6)
	wait = min(wait, maxRetryWait)
	logger.WarnContext(ctx, e.name+" not sent; retrying later", "retry_in", wait.String(), log.ErrKey, cause)
	if err := c.Retry(ctx, s.now().Add(wait)); err != nil {
		logger.WarnContext(ctx, e.name+" retry not recorded", log.ErrKey, err)
	}
}

func (s *Sender) count(ctx context.Context, e email, outcome string) {
	s.emails.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome),
		attribute.String("email", e.attr)))
}
