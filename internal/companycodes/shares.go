// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/confirmation"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// Company codes are shared by email (#168). A share is kept under a keyed
// hash of its recipient's address, so a person's codes are found from their
// verified addresses without keeping the address readable.
const (
	sharePrefix   = "share."
	shareOpPrefix = "shareop."
	// pendingPrefix marks the shares a registration may still confirm, so
	// settling them does not read every share.
	pendingPrefix = "pending."

	// MaxRecipients and MaxMessageRunes bound one share request.
	MaxRecipients   = 20
	MaxMessageRunes = 500
	maxEmailBytes   = 254
	maxLocalBytes   = 64
	// maxSharedAddresses keeps a code's record, which names each address it
	// was shared with, inside the bucket's value limit (512 KiB in the chart).
	maxSharedAddresses = 5000
	maxSenderRunes     = 100

	// shareBudget bounds one request's sends, inside the server's write
	// timeout: recipients left over are sent by the same request again.
	shareBudget = 50 * time.Second

	// holdTTL is how long a send holds a use before it is taken to have been
	// abandoned by a replica that stopped. It is well past shareBudget.
	holdTTL = 5 * time.Minute
)

// publicMailDomains are never a company's own, whatever its record says: the
// domains on it are not verified, and its admins can change the primary one.
var publicMailDomains = map[string]bool{
	"aol.com": true, "gmail.com": true, "gmx.com": true, "googlemail.com": true, "hotmail.com": true,
	"icloud.com": true, "live.com": true, "mail.com": true, "me.com": true, "msn.com": true,
	"outlook.com": true, "proton.me": true, "protonmail.com": true, "qq.com": true, "163.com": true,
	"yahoo.com": true, "yandex.com": true, "zoho.com": true,
}

// Reasons a recipient is refused.
const (
	ReasonNotCompanyDomain = "not_company_domain"
	ReasonOverCapacity     = "over_capacity"
	ReasonInvalidEmail     = "invalid"
)

// States of one recipient of a share request.
const (
	itemNew = "new"
	// itemSending means the email may have gone: it is never sent again.
	itemSending = "sending"
	itemSent    = "sent"
	itemRefused = "refused"
)

// ErrNotShareable means the code is inactive or has expired.
var ErrNotShareable = errors.New("the company code can no longer be shared")

// Domains reads a company's name, which may be empty, and email domains.
type Domains interface {
	Company(ctx context.Context, companyUID string) (name string, domains []string, err error)
}

// ShareConfig is the share email's sender and link.
type ShareConfig struct {
	From, FromName, ReplyTo string
	// RegisterBaseURL is the site the registration pages are on. Empty turns
	// sharing off.
	RegisterBaseURL string
}

// Sharing shares company codes by email and reads who they were shared with.
type Sharing struct {
	codes   *Codes
	domains Domains
	mailer  confirmation.Mailer
	cfg     ShareConfig
}

// NewSharing returns a Sharing of codes' records.
func NewSharing(codes *Codes, domains Domains, mailer confirmation.Mailer, cfg ShareConfig) *Sharing {
	cfg.RegisterBaseURL = strings.TrimSuffix(cfg.RegisterBaseURL, "/")
	return &Sharing{codes: codes, domains: domains, mailer: mailer, cfg: cfg}
}

// ShareRequest is a code to share. Principal is the sharer's, from their
// token, and SenderName their name.
type ShareRequest struct {
	EventUID, CompanyUID, UID             string
	IdempotencyKey, Principal, SenderName string
	Emails                                []string
	Message                               string
}

// Refusal is a recipient not sent to, and why.
type Refusal struct{ Email, Reason string }

// ShareResult is what became of each recipient.
type ShareResult struct {
	Sent    []string
	Refused []Refusal
}

// Share is one recipient a code was shared with.
type Share struct {
	Email, SentByName string
	SentAt            time.Time
	Registered        bool
}

// SharedCode is a code as someone it was shared with reads it.
type SharedCode struct {
	EventUID, EventName, Start, End string
	Method                          string
	Value                           float64
	Currency, ExpiresOn             string
	CompanyName                     string
	// RegisterURL carries the code: never log it.
	RegisterURL string
}

// shareRecord is one recipient of one code. Email, SentByName and Message are
// sealed.
type shareRecord struct {
	Version    int       `json:"v"`
	CodeUID    string    `json:"code_uid"`
	EventUID   string    `json:"event_uid"`
	Email      string    `json:"email"`
	SentByName string    `json:"sent_by_name"`
	Message    string    `json:"message,omitempty"`
	SentAt     time.Time `json:"sent_at"`
	// Delivered says an email has gone, or may have; Trying counts the sends
	// in flight. A record with neither was never sent and is not shown.
	Delivered bool `json:"delivered,omitempty"`
	Trying    int  `json:"trying,omitempty"`
	// CventEventID is set on an event share, which has no code record to say
	// it (#170).
	CventEventID string `json:"cvent_event_id,omitempty"`
	// Start and End are the event's, as Cvent gave them when shared.
	Start string `json:"start,omitempty"`
	End   string `json:"end,omitempty"`
	// RegistrationUID is a registration made here with the code and this
	// address that is not confirmed yet.
	RegistrationUID string    `json:"registration_uid,omitempty"`
	RegisteredAt    time.Time `json:"registered_at,omitzero"`
}

// shareOp is one share request, so that the same request again sends nothing
// twice.
type shareOp struct {
	// CodeUID and EventUID say when retention ends.
	CodeUID     string      `json:"code_uid"`
	EventUID    string      `json:"event_uid"`
	Fingerprint string      `json:"fingerprint"`
	Items       []shareItem `json:"items"`
	// CventEventID, End and CreatedAt say when retention ends for an event
	// share (#170).
	CventEventID string    `json:"cvent_event_id,omitempty"`
	End          string    `json:"end,omitempty"`
	CreatedAt    time.Time `json:"created_at,omitzero"`
	// CompanyName is the company's name as the member service gave it, for an
	// event share's email; empty when it gave none.
	CompanyName string `json:"company_name,omitempty"`
}

// hold is one send's claim on a use of a code.
type hold struct {
	ID    string    `json:"id"`
	Until time.Time `json:"until"`
	// Going says the email was about to be sent, so it may have gone.
	Going bool `json:"going,omitempty"`
}

type shareItem struct {
	// Email is sealed.
	Email  string `json:"email"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

func normalizeEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

// emailDomain returns the domain of a bare address, or "" when it is not one.
func emailDomain(email string) string {
	if len(email) > maxEmailBytes {
		return ""
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email {
		return ""
	}
	at := strings.LastIndexByte(email, '@')
	// The email service refuses a longer local part, on every retry.
	if at > maxLocalBytes {
		return ""
	}
	return email[at+1:]
}

func cleanMessage(message string) (string, bool) {
	message = strings.TrimSpace(strings.ReplaceAll(message, "\r\n", "\n"))
	ok := utf8.ValidString(message) && utf8.RuneCountInString(message) <= MaxMessageRunes &&
		!strings.ContainsFunc(message, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' })
	return message, ok
}

func (s *Store) emailKey(email string) string {
	return s.sealer.Hash("share_email", normalizeEmail(email))[:32]
}

func (s *Store) shareKey(emailKey, eventUID, codeUID string) string {
	return sharePrefix + emailKey + "." + s.eventKey(eventUID) + "." + codeUID
}

// getJSON reads a key into v, and reports whether it is there.
func (s *Store) getJSON(ctx context.Context, key string, v any) (uint64, bool, error) {
	entry, err := s.kv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if err := json.Unmarshal(entry.Value(), v); err != nil {
		return 0, false, errors.New("company code share record cannot be read")
	}
	return entry.Revision(), true, nil
}

// updateJSON applies change to the value at key, retrying a lost race. change
// returns false to leave it. A key that is gone is left gone.
func updateJSON[T any](ctx context.Context, s *Store, key string, change func(*T) bool) error {
	for range casRetries {
		v := new(T)
		rev, ok, err := s.getJSON(ctx, key, v)
		if err != nil || !ok || !change(v) {
			return err
		}
		value, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if _, err = s.kv.Update(ctx, key, value, rev); !conflict(err) {
			return err
		}
	}
	return errors.New("company code share record kept changing")
}

// createJSON stores v at a new key, and reports false when the key is taken.
func (s *Store) createJSON(ctx context.Context, key string, v any) (bool, error) {
	value, err := json.Marshal(v)
	if err != nil {
		return false, err
	}
	_, err = s.kv.Create(ctx, key, value)
	if conflict(err) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) keys(ctx context.Context, filter string) ([]string, error) {
	lister, err := s.kv.ListKeysFiltered(ctx, filter)
	if err != nil {
		return nil, err
	}
	var keys []string
	for key := range lister.Keys() {
		keys = append(keys, key)
	}
	return keys, ctx.Err()
}

// shareable is the record of a company's ready code. An empty company is any.
func (s *Sharing) shareable(ctx context.Context, eventKey, company, uid string) (*record, string, error) {
	eventUID, _, err := s.codes.recordsOf(eventKey)
	if err != nil {
		return nil, "", err
	}
	if !cvent.IsID(uid) {
		return nil, "", ErrNotFound
	}
	key := s.codes.store.recordKey(eventUID, strings.ToLower(uid))
	r, _, err := s.codes.store.get(ctx, key)
	if err != nil {
		return nil, "", unavailable(ctx, "company code not read", uid, err)
	}
	if r == nil || r.State != stateReady || (company != "" && r.CompanyUID != company) {
		return nil, "", ErrNotFound
	}
	return r, key, nil
}

func (s *Sharing) live(r *record) bool {
	return r.Active && r.ExpiresOn >= today(s.codes.now(), r.Timezone)
}

// Share emails a code to each recipient on the company's domains, while the
// code has uses left for them. The same Idempotency-Key and request send
// nothing twice. It answers the same whether or not an address has an LFX
// account: none is looked up.
func (s *Sharing) Share(ctx context.Context, req ShareRequest) (*ShareResult, error) {
	r, key, err := s.shareable(ctx, req.EventUID, req.CompanyUID, req.UID)
	if err != nil {
		return nil, err
	}
	message, ok := cleanMessage(req.Message)
	if !ok || req.IdempotencyKey == "" || req.Principal == "" || len(req.Emails) == 0 || len(req.Emails) > MaxRecipients {
		return nil, ErrInvalid
	}
	if s.cfg.RegisterBaseURL == "" {
		slog.ErrorContext(ctx, "company code not shared: no registration site is configured", "code_uid", r.UID)
		return nil, ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shareBudget)
	defer cancel()

	emails := distinctEmails(req.Emails)
	store := s.codes.store
	body, err := json.Marshal([]any{emails, message})
	if err != nil {
		return nil, err
	}
	fingerprint := store.sealer.Hash("share_request", string(body))
	opKey := shareOpPrefix + store.sealer.Hash("share_op", r.EventUID, r.UID, req.Principal, req.IdempotencyKey)[:32]

	op := &shareOp{}
	_, found, err := store.getJSON(ctx, opKey, op)
	if err != nil {
		return nil, unavailable(ctx, "company code share not read", r.UID, err)
	}
	if !found {
		if !s.live(r) {
			return nil, ErrNotShareable
		}
		if op, err = s.newOp(ctx, r, fingerprint, emails); err != nil {
			return nil, err
		}
		created, err := store.createJSON(ctx, opKey, op)
		if err != nil {
			return nil, unavailable(ctx, "company code share not recorded", r.UID, err)
		}
		if !created {
			// Another request with this key got there first.
			op = &shareOp{}
			if _, found, err = store.getJSON(ctx, opKey, op); err != nil || !found {
				return nil, unavailable(ctx, "company code share not read", r.UID, err)
			}
		}
	}
	if op.Fingerprint != fingerprint {
		return nil, ErrConflict
	}
	if slices.ContainsFunc(op.Items, func(i shareItem) bool { return i.State == itemNew }) {
		if !s.live(r) {
			return nil, ErrNotShareable
		}
		if err := s.send(ctx, r, key, opKey, op, req.SenderName, message); err != nil {
			return nil, err
		}
		op = &shareOp{}
		if _, found, err = store.getJSON(ctx, opKey, op); err != nil || !found {
			return nil, unavailable(ctx, "company code share not read", r.UID, err)
		}
	}
	return s.result(ctx, r.UID, r.UID+"/recipient", op)
}

// newOp sorts the recipients into those to send to and those refused.
func (s *Sharing) newOp(ctx context.Context, r *record, fingerprint string, emails []string) (*shareOp, error) {
	_, items, err := s.recipients(ctx, r.CompanyUID, r.UID, r.UID+"/recipient", emails)
	if err != nil {
		return nil, err
	}
	return &shareOp{CodeUID: r.UID, EventUID: r.EventUID, Fingerprint: fingerprint, Items: items}, nil
}

func distinctEmails(all []string) []string {
	var emails []string
	for _, email := range all {
		if email = normalizeEmail(email); !slices.Contains(emails, email) {
			emails = append(emails, email)
		}
	}
	return emails
}

// recipients refuses the addresses not on the company's domains. Each address
// is sealed as sealAs; uid is what a failure is logged under.
func (s *Sharing) recipients(ctx context.Context, companyUID, uid, sealAs string, emails []string) (string, []shareItem, error) {
	name, domains, err := s.domains.Company(ctx, companyUID)
	if err != nil {
		return "", nil, unavailable(ctx, "company domains not read", uid, err)
	}
	if len(domains) == 0 {
		return "", nil, unavailable(ctx, "company has no email domains", uid, errors.New("none returned"))
	}
	var items []shareItem
	for _, email := range emails {
		sealed, err := s.codes.store.sealer.Seal(email, sealAs)
		if err != nil {
			return "", nil, unavailable(ctx, "company code share not sealed", uid, err)
		}
		item := shareItem{Email: sealed, State: itemNew}
		switch domain := emailDomain(email); {
		case domain == "":
			item.State, item.Reason = itemRefused, ReasonInvalidEmail
		case publicMailDomains[domain] || !slices.Contains(domains, domain):
			item.State, item.Reason = itemRefused, ReasonNotCompanyDomain
		}
		items = append(items, item)
	}
	return name, items, nil
}

// send sends the request's unsent recipients one at a time, claiming each.
func (s *Sharing) send(ctx context.Context, r *record, key, opKey string, op *shareOp, sender, message string) error {
	store := s.codes.store
	event, err := s.codes.cvent.GetEvent(ctx, r.CventEventID)
	if err != nil {
		logCvent(ctx, "company code event not read", r.UID, err)
		return ErrUnavailable
	}
	code, err := store.sealer.Open(r.Code, r.UID+"/code")
	if err != nil {
		return unavailable(ctx, "company code cannot be opened", r.UID, err)
	}
	if sender = truncate(strings.Join(strings.Fields(sender), " "), maxSenderRunes); sender == "" {
		sender = "A colleague"
	}
	mailMessage, err := confirmation.ShareMessage(event, confirmation.Share{
		CompanyName: r.CompanyName, SenderName: sender, Message: message, Discount: discountWords(r),
		ExpiresOn: r.ExpiresOn, Code: code, RegisterURL: s.registerURL(r.EventSlug, code),
	})
	if err != nil {
		return unavailable(ctx, "company code email not rendered", r.UID, err)
	}
	mailMessage.From, mailMessage.FromName, mailMessage.ReplyTo = s.cfg.From, s.cfg.FromName, s.cfg.ReplyTo

	for i, item := range op.Items {
		if item.State != itemNew {
			continue
		}
		email, err := store.sealer.Open(item.Email, r.UID+"/recipient")
		if err != nil {
			return unavailable(ctx, "company code share cannot be opened", r.UID, err)
		}
		emailKey := store.emailKey(email)
		held, room, err := s.reserve(ctx, key, emailKey)
		if errors.Is(err, ErrNotShareable) {
			return err
		}
		if err != nil {
			return unavailable(ctx, "company code share not recorded", r.UID, err)
		}
		if !room {
			// Another request with this key may have sent it meanwhile.
			if err := updateJSON(context.WithoutCancel(ctx), store, opKey, func(op *shareOp) bool {
				if op.Items[i].State != itemNew {
					return false
				}
				op.Items[i].State, op.Items[i].Reason = itemRefused, ReasonOverCapacity
				return true
			}); err != nil {
				return unavailable(ctx, "company code share not recorded", r.UID, err)
			}
			continue
		}
		shareKey := store.shareKey(emailKey, r.EventUID, r.UID)
		share, err := s.newShare(r, email, sender, message, event)
		if err == nil {
			err = s.startShare(ctx, shareKey, share)
		}
		if err != nil {
			return errors.Join(unavailable(ctx, "company code share not recorded", r.UID, err),
				s.release(context.WithoutCancel(ctx), key, emailKey, held, false))
		}
		// Marked before the claim: a claimed recipient is never sent again, so
		// nothing but the send may follow it.
		if err := s.going(ctx, key, emailKey, held); err != nil {
			return errors.Join(unavailable(ctx, "company code share not recorded", r.UID, err),
				s.release(context.WithoutCancel(ctx), key, emailKey, held, false))
		}
		if err := s.markSending(ctx, shareKey); err != nil {
			return errors.Join(unavailable(ctx, "company code share not recorded", r.UID, err),
				s.release(context.WithoutCancel(ctx), key, emailKey, held, false))
		}
		// finish records how the send ended. delivered says the email has
		// gone, or may have.
		finish := func(delivered bool) {
			ctx := context.WithoutCancel(ctx)
			if err := errors.Join(s.finishShare(ctx, shareKey, share, delivered),
				s.release(ctx, key, emailKey, held, delivered)); err != nil {
				slog.WarnContext(ctx, "company code share outcome not recorded", "code_uid", r.UID, log.ErrKey, err)
			}
		}
		mailMessage.To = email
		if err := s.sendClaimed(ctx, r.UID, opKey, i, mailMessage, finish); err != nil {
			return err
		}
	}
	return nil
}

// sendClaimed claims recipient i of a share request, emails it and records the
// outcome. finish is called with whether the email has gone, or may have. uid
// is what a failure is logged under.
func (s *Sharing) sendClaimed(ctx context.Context, uid, opKey string, i int, mail confirmation.Message,
	finish func(delivered bool)) error {
	store := s.codes.store
	set := func(state, reason string) error {
		return updateJSON(context.WithoutCancel(ctx), store, opKey, func(op *shareOp) bool {
			op.Items[i].State, op.Items[i].Reason = state, reason
			return true
		})
	}
	// Claimed last: a request that stops before this has sent nothing, and the
	// same one again sends it.
	claimed := false
	if err := updateJSON(ctx, store, opKey, func(op *shareOp) bool {
		claimed = op.Items[i].State == itemNew
		if claimed {
			op.Items[i].State = itemSending
		}
		return claimed
	}); err != nil {
		finish(false)
		return unavailable(ctx, "company code share not recorded", uid, err)
	}
	if !claimed {
		finish(false)
		return nil
	}
	state, reason := itemSent, ""
	id, err := s.mailer.Send(ctx, mail)
	switch {
	case errors.Is(err, confirmation.ErrRefused), errors.Is(err, confirmation.ErrNotDelivered):
		// Certainly not sent: the same request may send it later.
		slog.WarnContext(ctx, "company code email not sent", "code_uid", uid, log.ErrKey, err)
		finish(false)
		return errors.Join(ErrUnavailable, set(itemNew, ""))
	case err != nil:
		slog.ErrorContext(ctx, "company code email outcome unknown; not sent again", "code_uid", uid, log.ErrKey, err)
		finish(true)
	case id == "":
		// The email service accepted it and sends nothing to this address.
		slog.WarnContext(ctx, "company code email suppressed by the email service", "code_uid", uid)
		state, reason = itemRefused, ReasonInvalidEmail
		finish(false)
	default:
		finish(true)
	}
	if err := set(state, reason); err != nil {
		// It stays claimed, which also never sends it again.
		slog.WarnContext(ctx, "company code share outcome not recorded", "code_uid", uid, log.ErrKey, err)
	}
	if ctx.Err() != nil {
		return ErrUnavailable
	}
	return nil
}

// usesLeft is the code's uses not yet taken. Registrations since the last
// count are taken, though not yet in Used.
func usesLeft(r *record) int {
	return r.Capacity - r.Used - max(0, len(r.RegisteredTo)-r.Counted)
}

// heldAddresses are the addresses the code was shared with or is being sent to.
func heldAddresses(r *record) map[string]bool {
	held := map[string]bool{}
	for _, k := range r.SharedTo {
		held[k] = true
	}
	for k := range r.Sending {
		held[k] = true
	}
	return held
}

// outstanding is how many uses are held for addresses that have not
// registered.
func outstanding(r *record) int {
	n := 0
	for k := range heldAddresses(r) {
		if !slices.Contains(r.RegisteredTo, k) {
			n++
		}
	}
	return n
}

// reserve holds one of the code's uses left for a send to the address, and
// reports false when none is left. An address already held needs no other,
// while the code has a use at all.
func (s *Sharing) reserve(ctx context.Context, key, emailKey string) (string, bool, error) {
	id, room, dead := rand.Text(), false, false
	_, err := s.codes.store.update(ctx, key, func(r *record) bool {
		now := s.codes.now().UTC()
		lapsed := lapse(r, now)
		// The code may have been deactivated, or expired, during the request.
		if dead = !s.live(r); dead {
			return lapsed
		}
		held := heldAddresses(r)
		if held[emailKey] {
			room = usesLeft(r) > 0
		} else {
			room = outstanding(r) < usesLeft(r) && len(held) < maxSharedAddresses
		}
		if !room {
			return lapsed
		}
		if r.Sending == nil {
			r.Sending = map[string][]hold{}
		}
		r.Sending[emailKey] = append(r.Sending[emailKey], hold{ID: id, Until: now.Add(holdTTL)})
		return true
	})
	if err == nil && dead {
		err = ErrNotShareable
	}
	return id, room, err
}

// lapse ends the holds of sends that were abandoned: one that was about to send
// counts the address as shared with, any other frees its use.
func lapse(r *record, now time.Time) bool {
	changed := false
	for emailKey, holds := range r.Sending {
		kept := slices.DeleteFunc(slices.Clone(holds), func(h hold) bool {
			if now.Before(h.Until) {
				return false
			}
			if h.Going {
				shareWith(r, emailKey, now)
			}
			return true
		})
		if len(kept) == len(holds) {
			continue
		}
		changed = true
		if len(kept) == 0 {
			delete(r.Sending, emailKey)
		} else {
			r.Sending[emailKey] = kept
		}
	}
	return changed
}

func shareWith(r *record, emailKey string, now time.Time) {
	if !slices.Contains(r.SharedTo, emailKey) {
		r.SharedTo = append(r.SharedTo, emailKey)
		r.UpdatedAt = now
		r.Revision++
	}
}

// going marks a hold as one whose email may go from here on.
func (s *Sharing) going(ctx context.Context, key, emailKey, id string) error {
	_, err := s.codes.store.update(ctx, key, func(r *record) bool {
		i := slices.IndexFunc(r.Sending[emailKey], func(h hold) bool { return h.ID == id })
		if i < 0 {
			return false
		}
		r.Sending[emailKey][i].Going = true
		return true
	})
	return err
}

// release ends one send's hold, and counts the address as shared with when the
// email has gone, or may have.
func (s *Sharing) release(ctx context.Context, key, emailKey, id string, delivered bool) error {
	_, err := s.codes.store.update(ctx, key, func(r *record) bool {
		// A lapsed hold is gone, and the map with it.
		if holds, ok := r.Sending[emailKey]; ok {
			r.Sending[emailKey] = slices.DeleteFunc(holds, func(h hold) bool { return h.ID == id })
			if len(r.Sending[emailKey]) == 0 {
				delete(r.Sending, emailKey)
			}
		}
		if delivered {
			shareWith(r, emailKey, s.codes.now().UTC())
		}
		return true
	})
	return err
}

func (s *Sharing) newShare(r *record, email, sender, message string, event *cvent.Event) (*shareRecord, error) {
	store := s.codes.store
	sealedEmail, err := store.sealer.Seal(email, r.UID+"/share/email")
	if err != nil {
		return nil, err
	}
	sealedSender, err := store.sealer.Seal(sender, r.UID+"/share/sender")
	if err != nil {
		return nil, err
	}
	sealedMessage := ""
	if message != "" {
		if sealedMessage, err = store.sealer.Seal(message, r.UID+"/share/message"); err != nil {
			return nil, err
		}
	}
	return &shareRecord{Version: 1, CodeUID: r.UID, EventUID: r.EventUID, Email: sealedEmail,
		SentByName: sealedSender, Message: sealedMessage, SentAt: s.codes.now().UTC(),
		Start: event.StartDate, End: event.EndDate}, nil
}

// startShare records the share before its email is made, hidden until
// markSending. What an earlier email said is left until this one goes.
func (s *Sharing) startShare(ctx context.Context, shareKey string, share *shareRecord) error {
	created, err := s.codes.store.createJSON(ctx, shareKey, share)
	if err != nil || created {
		return err
	}
	return updateJSON(ctx, s.codes.store, shareKey, func(current *shareRecord) bool {
		if !current.Delivered {
			replaceShare(current, share)
		}
		return true
	})
}

// markSending shows the share before its email is sent, so history never
// misses one that may have gone.
func (s *Sharing) markSending(ctx context.Context, shareKey string) error {
	err := updateJSON(ctx, s.codes.store, shareKey, func(current *shareRecord) bool {
		current.Trying++
		return true
	})
	if err == nil {
		s.codes.store.countShare(ctx, shareKey)
	}
	return err
}

func (s *Sharing) finishShare(ctx context.Context, shareKey string, share *shareRecord, delivered bool) error {
	err := updateJSON(ctx, s.codes.store, shareKey, func(current *shareRecord) bool {
		if delivered {
			replaceShare(current, share)
			current.Delivered = true
		}
		current.Trying = max(0, current.Trying-1)
		return true
	})
	if err == nil {
		s.codes.store.countShare(ctx, shareKey)
	}
	return err
}

// replaceShare sets what the email said, keeping what became of the share.
func replaceShare(current, share *shareRecord) {
	next := *share
	next.Delivered, next.Trying = current.Delivered, current.Trying
	next.RegistrationUID, next.RegisteredAt = current.RegistrationUID, current.RegisteredAt
	*current = next
}

// shown says an email has gone, may have, or is being sent.
func (share *shareRecord) shown() bool { return share.Delivered || share.Trying > 0 }

func (s *Sharing) result(ctx context.Context, uid, sealAs string, op *shareOp) (*ShareResult, error) {
	out := &ShareResult{Sent: []string{}, Refused: []Refusal{}}
	for _, item := range op.Items {
		email, err := s.codes.store.sealer.Open(item.Email, sealAs)
		if err != nil {
			return nil, unavailable(ctx, "company code share cannot be opened", uid, err)
		}
		switch item.State {
		case itemRefused:
			out.Refused = append(out.Refused, Refusal{Email: email, Reason: item.Reason})
		case itemNew:
			return nil, ErrUnavailable
		default:
			out.Sent = append(out.Sent, email)
		}
	}
	return out, nil
}

// History lists who a code was shared with, newest first. An empty company is
// any, for staff.
func (s *Sharing) History(ctx context.Context, eventKey, company, uid string) ([]*Share, error) {
	r, _, err := s.shareable(ctx, eventKey, company, uid)
	if err != nil {
		return nil, err
	}
	store := s.codes.store
	keys, err := store.keys(ctx, sharePrefix+"*."+store.eventKey(r.EventUID)+"."+r.UID)
	if err != nil {
		return nil, unavailable(ctx, "company code shares not listed", r.UID, err)
	}
	out := []*Share{}
	for _, key := range keys {
		var share shareRecord
		_, found, err := store.getJSON(ctx, key, &share)
		if err != nil {
			return nil, unavailable(ctx, "company code share not read", r.UID, err)
		}
		if !found || !share.shown() {
			continue
		}
		email, emailErr := store.sealer.Open(share.Email, r.UID+"/share/email")
		sender, senderErr := store.sealer.Open(share.SentByName, r.UID+"/share/sender")
		if emailErr != nil || senderErr != nil {
			slog.ErrorContext(ctx, "company code share cannot be opened", "code_uid", r.UID)
			continue
		}
		out = append(out, &Share{Email: email, SentByName: sender, SentAt: share.SentAt,
			Registered: !share.RegisteredAt.IsZero()})
	}
	slices.SortFunc(out, func(a, b *Share) int { return b.SentAt.Compare(a.SentAt) })
	return out, nil
}

// SharedWith returns the active codes with uses left shared with any of the
// addresses, which the caller has verified to be the reader's own.
func (s *Sharing) SharedWith(ctx context.Context, emails []string) ([]*SharedCode, error) {
	if s.cfg.RegisterBaseURL == "" {
		return nil, ErrUnavailable
	}
	store := s.codes.store
	seen := map[string]bool{}
	out := []*SharedCode{}
	for _, email := range emails {
		if normalizeEmail(email) == "" {
			continue
		}
		keys, err := store.keys(ctx, sharePrefix+store.emailKey(email)+".>")
		if err != nil {
			return nil, unavailable(ctx, "shared company codes not listed", "", err)
		}
		for _, key := range keys {
			var share shareRecord
			_, found, err := store.getJSON(ctx, key, &share)
			if err != nil {
				return nil, unavailable(ctx, "company code share not read", "", err)
			}
			if !found || !share.shown() || seen[share.CodeUID] {
				continue
			}
			seen[share.CodeUID] = true
			r, _, err := store.get(ctx, store.recordKey(share.EventUID, share.CodeUID))
			if err != nil {
				return nil, unavailable(ctx, "company code not read", share.CodeUID, err)
			}
			if r == nil || r.State != stateReady || !s.live(r) || usesLeft(r) <= 0 {
				continue
			}
			code, err := store.sealer.Open(r.Code, r.UID+"/code")
			if err != nil {
				slog.ErrorContext(ctx, "company code cannot be opened", "code_uid", r.UID)
				continue
			}
			out = append(out, &SharedCode{EventUID: r.EventUID, EventName: r.EventName, Start: share.Start,
				End: share.End, Method: r.Method, Value: r.Value, Currency: r.Currency, ExpiresOn: r.ExpiresOn,
				CompanyName: r.CompanyName, RegisterURL: s.registerURL(r.EventSlug, code)})
		}
	}
	slices.SortFunc(out, func(a, b *SharedCode) int { return strings.Compare(a.ExpiresOn, b.ExpiresOn) })
	return out, nil
}

func (s *Sharing) registerURL(slug, code string) string {
	return s.cfg.RegisterBaseURL + "/events/" + url.PathEscape(slug) + "/register?code=" + url.QueryEscape(code)
}

func discountWords(r *record) string {
	value := strconv.FormatFloat(r.Value, 'f', -1, 64)
	if r.Method == MethodPercent {
		return value + "% off"
	}
	return fmt.Sprintf("%s %s off", r.Currency, value)
}
