// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package config

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// Errors returned when an event cannot be registered for natively.
var (
	ErrRegistrationDisabled = errors.New("native registration is disabled")
	ErrEventNotConfigured   = errors.New("event is not configured for native registration")
	ErrEventNotEnabled      = errors.New("event is not enabled for native registration")
)

// Eligibility says who may register for an approved ticket.
type Eligibility string

const (
	// EligibilityPublic tickets may be offered to any signed-in user.
	EligibilityPublic Eligibility = "public"
	// EligibilityEntitled tickets need an approved, authoritative
	// entitlement verifier. None is approved yet, so they are never offered.
	EligibilityEntitled Eligibility = "entitled"
)

// Ticket is a ticket the operators approved for native registration on an
// event. Approval does not establish that the ticket is free or that a person
// is eligible for it; both are checked against Cvent when registering.
type Ticket struct {
	RegistrationTypeID string      `json:"registration_type_id"`
	AdmissionItemID    string      `json:"admission_item_id"`
	Eligibility        Eligibility `json:"eligibility"`
	// RegistrationURL is the Cvent page where the ticket is bought, when it
	// is paid; empty uses the event's FallbackURL. A paid ticket is never
	// registered for natively.
	RegistrationURL string `json:"registration_url,omitempty"`
}

// EventRegistration holds one event's native registration settings.
type EventRegistration struct {
	Enabled      bool     `json:"enabled"`
	CventEventID string   `json:"cvent_event_id"`
	Tickets      []Ticket `json:"tickets"`
	// FallbackURL is the operator-provided Cvent registration page offered when
	// the event cannot be registered for natively. It is never constructed.
	FallbackURL string `json:"fallback_url,omitempty"`
	// Questions says which of the event's Cvent questions must be answered,
	// since Cvent's API does not. Required when enabled; an empty object
	// means none.
	Questions *Questions `json:"questions,omitempty"`
	// AliasOf names the configured event this entry is another key of, such
	// as an event's slug kept beside its LFX event ID while clients move to
	// the ID. The alias still serves requests under its own key, but its
	// Cvent event belongs to the named event: webhooks and the daily sync
	// link Cvent registrations to that event, not to the alias.
	AliasOf string `json:"alias_of,omitempty"`
	// Restricted limits registering for the event to the principals in
	// REGISTRATION_ALLOWED_PRINCIPALS, as for a dry run or a soft launch;
	// everyone else is told no ticket is eligible, before Cvent is read.
	Restricted bool `json:"restricted,omitempty"`
	// ProjectUID is the LFX v2 project the event belongs to, for listing a
	// project's events. An alias belongs to the project of the event it
	// names: it may omit the value or repeat it.
	ProjectUID *string `json:"project_uid,omitempty"`
}

// Questions is an event's required-question configuration: an optional
// template, whose slots are mapped to this event's Cvent question IDs, plus
// event-specific required questions. Questions are named by Cvent ID, never
// by label, because labels differ between events.
type Questions struct {
	// Template names a template in QuestionTemplates; empty for none.
	Template string `json:"template,omitempty"`
	// Slots maps each template slot to the event's Cvent question ID.
	Slots map[string]string `json:"slots,omitempty"`
	// NotRequired lists the template slots this event does not require.
	NotRequired []string `json:"not_required,omitempty"`
	// Required lists the event's other required question IDs. A consent the
	// person must give, such as agreeing to the code of conduct, is listed
	// here: Cvent does not enforce a required consent for API registrations.
	Required []string `json:"required,omitempty"`
	// Links maps a question ID to an https page the question refers to, such
	// as the event's code of conduct. Cvent's API drops links from question
	// text, so the form returns this one with the question.
	Links map[string]string `json:"links,omitempty"`
	// Reusable lists the event's other question IDs whose current answer the
	// edit form may show back to the person. The template slots are
	// reusable. Every other question is treated as sensitive, such as an
	// accessibility, diversity or allergy question: its answer is never read
	// back or prefilled (#14).
	Reusable []string `json:"reusable,omitempty"`
	// Shown lists the question IDs Cvent's registration form asks. Cvent's
	// API does not say which of an event's questions are on that form (rather
	// than the cancellation form, or another registration type's), so only
	// the listed ones are asked, in Cvent's order. Leave out the questions the
	// contact details already answer, such as country. Absent means every
	// question of the event; an empty list means none. It must include every
	// required and linked question.
	Shown []string `json:"shown,omitempty"`
	// FromContact maps the ID of a question Cvent's form asks, but the
	// contact details already answer, to the contact detail that answers it:
	// country_code (sent as the country's name) or postal_code. It is not
	// asked; the service sends the answer when registering. It needs shown,
	// and the question cannot also be shown, required or linked.
	FromContact map[string]string `json:"from_contact,omitempty"`
}

// The contact details that can answer a question.
const (
	ContactCountry    = "country_code"
	ContactPostalCode = "postal_code"
)

// maxLinkLength bounds a question link, in bytes.
const maxLinkLength = 2000

// QuestionTemplates are the required-question templates, by name, listing
// their slots. Every slot is a choice question.
var QuestionTemplates = map[string][]string{
	// lf-standard holds the custom questions LF-run events require. Contact
	// details come from the LFX profile, not the form.
	"lf-standard": {"industry", "job_function", "areas_of_interest", "shirt_size"},
}

// RequiredQuestion is a question an event requires.
type RequiredQuestion struct {
	ID string
	// Slot is the template slot the question fills, or empty for an
	// event-specific question.
	Slot string
}

// RequiredQuestions resolves the event's required questions.
func (e EventRegistration) RequiredQuestions() []RequiredQuestion {
	q := e.Questions
	if q == nil {
		return nil
	}
	var out []RequiredQuestion
	for _, slot := range QuestionTemplates[q.Template] {
		if !slices.Contains(q.NotRequired, slot) {
			out = append(out, RequiredQuestion{ID: q.Slots[slot], Slot: slot})
		}
	}
	for _, id := range q.Required {
		out = append(out, RequiredQuestion{ID: id})
	}
	return out
}

func validateQuestions(q *Questions) error {
	slots, ok := QuestionTemplates[q.Template]
	if q.Template != "" && !ok {
		return fmt.Errorf("questions: unknown template %q", q.Template)
	}
	for slot := range q.Slots {
		if !slices.Contains(slots, slot) {
			return fmt.Errorf("questions: slot %q is not in the template", slot)
		}
	}
	for _, slot := range q.NotRequired {
		if !slices.Contains(slots, slot) {
			return fmt.Errorf("questions: not_required slot %q is not in the template", slot)
		}
	}
	seen := map[string]bool{}
	add := func(id string) error {
		if !cvent.IsID(id) {
			return fmt.Errorf("questions: %q is not a Cvent question ID", id)
		}
		key := strings.ToLower(id)
		if seen[key] {
			return fmt.Errorf("questions: question %s is listed twice", id)
		}
		seen[key] = true
		return nil
	}
	for _, slot := range slots {
		// An opted-out slot may be left unmapped, but a mapping given is
		// checked, so it is valid once the slot is required again.
		id, mapped := q.Slots[slot]
		if !mapped {
			if slices.Contains(q.NotRequired, slot) {
				continue
			}
			return fmt.Errorf("questions: slot %q needs a question ID", slot)
		}
		if err := add(id); err != nil {
			return err
		}
	}
	for _, id := range q.Required {
		if err := add(id); err != nil {
			return err
		}
	}
	reusable := map[string]bool{}
	for _, id := range q.Reusable {
		if !cvent.IsID(id) {
			return fmt.Errorf("questions: reusable: %q is not a Cvent question ID", id)
		}
		if reusable[strings.ToLower(id)] {
			return fmt.Errorf("questions: reusable: question %s is listed twice", id)
		}
		reusable[strings.ToLower(id)] = true
	}
	if err := validateFromContact(q); err != nil {
		return err
	}
	if q.Shown != nil {
		if err := validateShown(q); err != nil {
			return err
		}
	}
	// Two keys naming one question in different case are refused before
	// decoding, by checkDuplicateKeys.
	for id, link := range q.Links {
		if !cvent.IsID(id) {
			return fmt.Errorf("questions: links: %q is not a Cvent question ID", id)
		}
		if len(link) > maxLinkLength {
			return fmt.Errorf("questions: links: the link of question %s is longer than %d bytes", id, maxLinkLength)
		}
		if err := validateHTTPSURL(link); err != nil {
			return fmt.Errorf("questions: links: question %s: %w", id, err)
		}
	}
	return nil
}

// validateFromContact checks the questions answered from the contact. One
// that is asked, required or linked would be answered twice, or be required
// of a person who is not asked it.
func validateFromContact(q *Questions) error {
	if len(q.FromContact) == 0 {
		return nil
	}
	if q.Shown == nil {
		return errors.New("questions: from_contact needs shown")
	}
	asked := slices.Concat(q.Shown, q.Required, slices.Collect(maps.Keys(q.Links)), slices.Collect(maps.Values(q.Slots)))
	for _, id := range slices.Sorted(maps.Keys(q.FromContact)) {
		if !cvent.IsID(id) {
			return fmt.Errorf("questions: from_contact: %q is not a Cvent question ID", id)
		}
		if field := q.FromContact[id]; field != ContactCountry && field != ContactPostalCode {
			return fmt.Errorf("questions: from_contact: question %s: %q is not %s or %s",
				id, field, ContactCountry, ContactPostalCode)
		}
		if slices.ContainsFunc(asked, func(other string) bool { return strings.EqualFold(other, id) }) {
			return fmt.Errorf("questions: from_contact: question %s is also shown, required or linked", id)
		}
	}
	return nil
}

// validateShown checks the shown list, and that it hides no question that is
// required or linked: a person cannot answer a question they are not asked.
func validateShown(q *Questions) error {
	shown := map[string]bool{}
	for _, id := range q.Shown {
		if !cvent.IsID(id) {
			return fmt.Errorf("questions: shown: %q is not a Cvent question ID", id)
		}
		if shown[strings.ToLower(id)] {
			return fmt.Errorf("questions: shown: question %s is listed twice", id)
		}
		shown[strings.ToLower(id)] = true
	}
	event := EventRegistration{Questions: q}
	for _, r := range event.RequiredQuestions() {
		if !shown[strings.ToLower(r.ID)] {
			return fmt.Errorf("questions: shown: required question %s is not listed", r.ID)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(q.Links)) {
		if !shown[strings.ToLower(id)] {
			return fmt.Errorf("questions: shown: linked question %s is not listed", id)
		}
	}
	return nil
}

// ReusableQuestions returns the IDs of the questions whose current answer
// the edit form may show: the template's mapped slots and the listed
// reusable questions. Every other question is sensitive.
func (e EventRegistration) ReusableQuestions() []string {
	q := e.Questions
	if q == nil {
		return nil
	}
	var out []string
	for _, slot := range QuestionTemplates[q.Template] {
		if id, ok := q.Slots[slot]; ok {
			out = append(out, id)
		}
	}
	return append(out, q.Reusable...)
}

// ShownQuestions returns the IDs of the questions the form asks. ok is false
// when the event lists none, and so asks every question.
func (e EventRegistration) ShownQuestions() (ids []string, ok bool) {
	if e.Questions == nil || e.Questions.Shown == nil {
		return nil, false
	}
	return e.Questions.Shown, true
}

// ContactQuestions returns the questions answered from the contact details,
// by question ID as configured.
func (e EventRegistration) ContactQuestions() map[string]string {
	if e.Questions == nil {
		return nil
	}
	return e.Questions.FromContact
}

// QuestionLinks returns the event's question links, by question ID as
// configured.
func (e EventRegistration) QuestionLinks() map[string]string {
	if e.Questions == nil {
		return nil
	}
	return e.Questions.Links
}

// Registrations holds the native registration settings of every configured
// event, keyed by LFX event UID, behind the global switch.
type Registrations struct {
	enabled bool
	events  map[string]EventRegistration
	// allowed holds the principals that may register for a restricted
	// event. They are LFIDs, so the set is never logged (LogValue).
	allowed map[string]bool
	// onBehalf holds those who may register other people; the same applies.
	onBehalf map[string]bool
}

// LogValue keeps the allowed principals out of logs: only counts are shown.
func (r *Registrations) LogValue() slog.Value {
	return slog.GroupValue(slog.Bool("enabled", r.enabled), slog.Int("events", len(r.events)),
		slog.Int("allowed_principals", len(r.allowed)), slog.Int("on_behalf_principals", len(r.onBehalf)))
}

// ParseAllowedPrincipals reads the named variable, a list such as
// REGISTRATION_ALLOWED_PRINCIPALS: principals (LFID usernames) separated by
// commas, with spaces around them ignored. An empty string allows no one.
func ParseAllowedPrincipals(name, raw string) ([]string, error) {
	var out []string
	bad := fmt.Errorf("%s: a principal holds a space, control or format character", name)
	for _, p := range strings.Split(raw, ",") {
		// Checked before trimming, which would drop a line break or tab
		// around a principal without a word.
		if strings.IndexFunc(p, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) >= 0 {
			return nil, bad
		}
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.IndexFunc(p, unicode.IsSpace) >= 0 {
			return nil, bad
		}
		out = append(out, p)
	}
	return out, nil
}

// WithAllowedPrincipals sets the principals that may register for a
// restricted event, and returns r.
func (r *Registrations) WithAllowedPrincipals(principals []string) *Registrations {
	r.allowed = make(map[string]bool, len(principals))
	for _, p := range principals {
		r.allowed[p] = true
	}
	return r
}

// WithOnBehalfPrincipals sets the principals that may register other people,
// and returns r.
func (r *Registrations) WithOnBehalfPrincipals(principals []string) *Registrations {
	r.onBehalf = make(map[string]bool, len(principals))
	for _, p := range principals {
		r.onBehalf[p] = true
	}
	return r
}

// MayRegisterOthers reports whether the principal is on the list of those who
// may register other people. An empty list allows no one.
func (r *Registrations) MayRegisterOthers(principal string) bool {
	return r.onBehalf[principal]
}

// Admits reports whether the principal may use the event: always, unless
// its configured entry is restricted, and then only for a principal allowed
// by name (compared exactly, like a contact's sourceId). The restriction
// holds whether or not the key is enabled and native registration is on,
// since the registration read serves disabled keys too. An empty principal
// is never allowed, since the list skips empty entries.
func (r *Registrations) Admits(eventUID, principal string) bool {
	if !r.events[eventUID].Restricted {
		return true
	}
	return r.allowed[principal]
}

// ParseRegistrations validates the per-event settings. raw is a JSON object
// keyed by LFX event UID; an empty string means no events are configured.
func ParseRegistrations(enabled bool, raw string) (*Registrations, error) {
	events := map[string]EventRegistration{}
	if strings.TrimSpace(raw) != "" {
		// encoding/json keeps the last of two equal keys without an error,
		// so a key given twice would silently drop a setting.
		if err := checkDuplicateKeys(raw); err != nil {
			return nil, fmt.Errorf("invalid event registration config: %w", err)
		}
		dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&events); err != nil {
			return nil, fmt.Errorf("invalid event registration config: %w", err)
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return nil, errors.New("invalid event registration config: trailing data")
		}
	}
	for uid, event := range events {
		if err := validateEvent(uid, event); err != nil {
			return nil, err
		}
		if err := validateAlias(uid, event, events); err != nil {
			return nil, err
		}
	}
	if err := validateRestrictions(events); err != nil {
		return nil, err
	}
	return &Registrations{enabled: enabled, events: events}, nil
}

// validateRestrictions checks that every key of a Cvent event, alias or not,
// has the same restricted setting: otherwise an open key would be a way
// around the restriction, registering on the same Cvent event.
func validateRestrictions(events map[string]EventRegistration) error {
	uids := slices.Sorted(maps.Keys(events))
	restricted := map[string]string{}
	for _, uid := range uids {
		event := events[uid]
		id := strings.ToLower(strings.TrimSpace(event.CventEventID))
		if id == "" {
			continue
		}
		first, seen := restricted[id]
		if !seen {
			restricted[id] = uid
			continue
		}
		if events[first].Restricted != event.Restricted {
			return fmt.Errorf("events %s and %s: keys of one Cvent event need the same restricted setting", first, uid)
		}
	}
	return nil
}

// RestrictedWithNoOneAllowed returns the restricted events served natively
// while no principal is allowed, which admit no one.
func (r *Registrations) RestrictedWithNoOneAllowed() []string {
	if len(r.allowed) > 0 {
		return nil
	}
	var out []string
	for _, uid := range slices.Sorted(maps.Keys(r.events)) {
		if event, err := r.Native(uid); err == nil && event.Restricted {
			out = append(out, uid)
		}
	}
	return out
}

// AskingEveryQuestion returns the events served natively that list no shown
// questions, so their form asks every question of the Cvent event: one key
// per event. Each key has its own settings, so an alias is reported when it
// lists none and the event it names is not already reported.
func (r *Registrations) AskingEveryQuestion() []string {
	// found maps an event's own key to the key reported for it.
	found := map[string]string{}
	for _, uid := range slices.Sorted(maps.Keys(r.events)) {
		event, err := r.Native(uid)
		if err != nil {
			continue
		}
		if _, ok := event.ShownQuestions(); ok {
			continue
		}
		name := cmp.Or(event.AliasOf, uid)
		// The event's own key is preferred to an alias of it.
		if _, seen := found[name]; !seen || uid == name {
			found[name] = uid
		}
	}
	return slices.Sorted(maps.Values(found))
}

// validateAlias checks that an alias names another configured event, one
// that is not itself an alias, with the same Cvent event.
func validateAlias(uid string, event EventRegistration, events map[string]EventRegistration) error {
	if event.AliasOf == "" {
		return nil
	}
	if event.AliasOf == uid {
		return fmt.Errorf("event %s: alias_of names the event itself", uid)
	}
	target, ok := events[event.AliasOf]
	if !ok {
		return fmt.Errorf("event %s: alias_of names an event that is not configured", uid)
	}
	if target.AliasOf != "" {
		return fmt.Errorf("event %s: alias_of names another alias", uid)
	}
	if strings.TrimSpace(event.CventEventID) == "" || !strings.EqualFold(event.CventEventID, target.CventEventID) {
		return fmt.Errorf("event %s: an alias needs the cvent_event_id of the event it names", uid)
	}
	// A YAML merge (<<: *event) copies project_uid onto the alias, so the
	// same value is accepted.
	if event.ProjectUID != nil && (target.ProjectUID == nil || *event.ProjectUID != *target.ProjectUID) {
		return fmt.Errorf("event %s: an alias takes the project_uid of the event it names", uid)
	}
	return nil
}

func validateEvent(uid string, event EventRegistration) error {
	if strings.TrimSpace(uid) == "" {
		return errors.New("event registration config: empty event UID")
	}
	if p := event.ProjectUID; p != nil && (*p == "" || strings.TrimSpace(*p) != *p) {
		return fmt.Errorf("event %s: project_uid is empty or has surrounding spaces", uid)
	}
	if event.FallbackURL != "" {
		if err := validateHTTPSURL(event.FallbackURL); err != nil {
			return fmt.Errorf("event %s: fallback_url: %w", uid, err)
		}
	}
	if event.Questions != nil {
		if err := validateQuestions(event.Questions); err != nil {
			return fmt.Errorf("event %s: %w", uid, err)
		}
	}
	if !event.Enabled {
		return nil
	}
	if strings.TrimSpace(event.CventEventID) == "" {
		return fmt.Errorf("event %s: cvent_event_id is required when enabled", uid)
	}
	if len(event.Tickets) == 0 {
		return fmt.Errorf("event %s: at least one ticket is required when enabled", uid)
	}
	seen := map[[2]string]bool{}
	for _, ticket := range event.Tickets {
		if strings.TrimSpace(ticket.RegistrationTypeID) == "" || strings.TrimSpace(ticket.AdmissionItemID) == "" {
			return fmt.Errorf("event %s: tickets need registration_type_id and admission_item_id", uid)
		}
		if ticket.Eligibility != EligibilityPublic && ticket.Eligibility != EligibilityEntitled {
			return fmt.Errorf("event %s: ticket eligibility must be %q or %q", uid, EligibilityPublic, EligibilityEntitled)
		}
		if ticket.RegistrationURL != "" {
			if err := validateHTTPSURL(ticket.RegistrationURL); err != nil {
				return fmt.Errorf("event %s: ticket registration_url: %w", uid, err)
			}
		}
		key := [2]string{strings.ToLower(ticket.RegistrationTypeID), strings.ToLower(ticket.AdmissionItemID)}
		if seen[key] {
			return fmt.Errorf("event %s: duplicate ticket", uid)
		}
		seen[key] = true
	}
	if event.Questions == nil {
		return fmt.Errorf("event %s: questions is required when enabled; use {} for none", uid)
	}
	return nil
}

// Enabled reports whether the global native-registration switch is on.
func (r *Registrations) Enabled() bool {
	return r.enabled
}

// Native returns the settings of an event that may be registered for natively:
// the global switch is on and the event is configured and enabled.
func (r *Registrations) Native(eventUID string) (EventRegistration, error) {
	if !r.enabled {
		return EventRegistration{}, ErrRegistrationDisabled
	}
	event, ok := r.events[eventUID]
	if !ok {
		return EventRegistration{}, ErrEventNotConfigured
	}
	if !event.Enabled {
		return EventRegistration{}, ErrEventNotEnabled
	}
	event.Tickets = slices.Clone(event.Tickets)
	return event, nil
}

// Configured reports whether the event is in the configuration, enabled or
// not, whatever the global switch says.
func (r *Registrations) Configured(eventUID string) bool {
	_, ok := r.events[eventUID]
	return ok
}

// ServedAs returns the key an event is served under: the event an alias
// names, or the key itself when it is not an alias. It returns false when
// the key is not configured.
func (r *Registrations) ServedAs(key string) (string, bool) {
	event, ok := r.events[key]
	if !ok {
		return "", false
	}
	if event.AliasOf != "" {
		return event.AliasOf, true
	}
	return key, true
}

// Open returns the settings of the event a key is served under, when that
// event is open to the public: configured, enabled, not restricted and with a
// Cvent event. An alias is judged by the event it names.
func (r *Registrations) Open(key string) (string, EventRegistration, bool) {
	uid, ok := r.ServedAs(key)
	if !ok {
		return "", EventRegistration{}, false
	}
	event, ok := r.events[uid]
	if !ok || !event.Enabled || event.Restricted || event.CventEventID == "" {
		return "", EventRegistration{}, false
	}
	event.Tickets = slices.Clone(event.Tickets)
	return uid, event, true
}

// CventEventID returns the Cvent event of a configured event, whether or not
// native registration is on for it, so attempts already recorded can still be
// reconciled after it is switched off.
func (r *Registrations) CventEventID(eventUID string) (string, bool) {
	event, ok := r.events[eventUID]
	if !ok || event.CventEventID == "" {
		return "", false
	}
	return event.CventEventID, true
}

// CventEvent is an LFX event configured with a Cvent event.
type CventEvent struct {
	EventUID     string
	CventEventID string
}

// CventEvents returns every configured event that has a Cvent event, whether
// or not native registration is on for it, in LFX event UID order.
func (r *Registrations) CventEvents() []CventEvent {
	var out []CventEvent
	for uid, event := range r.events {
		if event.CventEventID != "" {
			out = append(out, CventEvent{EventUID: uid, CventEventID: event.CventEventID})
		}
	}
	slices.SortFunc(out, func(a, b CventEvent) int { return strings.Compare(a.EventUID, b.EventUID) })
	return out
}

// HasCventEvent reports whether an LFX event is configured with the Cvent
// event. Cvent writes its IDs in either case.
func (r *Registrations) HasCventEvent(cventEventID string) bool {
	for _, event := range r.events {
		if event.CventEventID != "" && strings.EqualFold(event.CventEventID, cventEventID) {
			return true
		}
	}
	return false
}

// EventForCvent returns the LFX event configured with the Cvent event,
// whether or not it is enabled. Aliases are not counted: their Cvent event
// belongs to the event they name. It returns false when none is, or when
// several are, which leaves the registration's event unknown.
func (r *Registrations) EventForCvent(cventEventID string) (string, bool) {
	found := ""
	for uid, event := range r.events {
		if event.AliasOf != "" || event.CventEventID == "" || !strings.EqualFold(event.CventEventID, cventEventID) {
			continue
		}
		if found != "" {
			return "", false
		}
		found = uid
	}
	return found, found != ""
}

// ListedEvent is an event as a project's event list names it.
type ListedEvent struct {
	EventUID     string
	CventEventID string
	// Keys are the aliases of the event, such as its slug.
	Keys []string
}

// ProjectEvents returns the project's enabled events, in LFX event UID
// order. Aliases are not events of their own: they are the keys of the event
// they name.
func (r *Registrations) ProjectEvents(projectUID string) []ListedEvent {
	keys := map[string][]string{}
	for uid, event := range r.events {
		if event.AliasOf != "" {
			keys[event.AliasOf] = append(keys[event.AliasOf], uid)
		}
	}
	var out []ListedEvent
	for _, uid := range slices.Sorted(maps.Keys(r.events)) {
		event := r.events[uid]
		if !event.Enabled || event.AliasOf != "" || event.ProjectUID == nil || *event.ProjectUID != projectUID {
			continue
		}
		slices.Sort(keys[uid])
		out = append(out, ListedEvent{EventUID: uid, CventEventID: event.CventEventID, Keys: keys[uid]})
	}
	return out
}

// FallbackURL returns the event's configured Cvent registration page, if any.
func (r *Registrations) FallbackURL(eventUID string) (string, bool) {
	event, ok := r.events[eventUID]
	if !ok || event.FallbackURL == "" {
		return "", false
	}
	return event.FallbackURL, true
}

func validateHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("must be an absolute http or https URL")
	}
	return nil
}

func validateHTTPSURL(raw string) error {
	// Only printable ASCII, so a URL shown to people cannot look like one
	// address and open another: no spaces, control or bidirectional
	// characters, and no look-alike letters in the host. An internationalized
	// host is written in punycode.
	if strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r >= 0x7f }) {
		return errors.New("must contain only printable ASCII characters (write an internationalized host in punycode)")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errors.New("must be an absolute https URL without credentials")
	}
	// url.Parse decodes a percent-encoded host, so the raw check above does
	// not cover it: the decoded host must be an IP address or a name of
	// ASCII letters, digits, dots and hyphens.
	if !validHost(u.Hostname()) {
		return errors.New("must name a host of ASCII letters, digits, dots and hyphens, or an IP address")
	}
	return nil
}

func validHost(host string) bool {
	if host == "" {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	for _, r := range host {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '.' && r != '-' {
			return false
		}
	}
	return true
}

// checkDuplicateKeys reports an object anywhere in the JSON document raw that
// has the same key twice. Keys are compared with strings.EqualFold, the
// Unicode simple case folding encoding/json uses to match field names:
// "enabled", "Enabled", and "queſtions" with a long s (U+017F) for
// "questions", each set one field, and the last would win. Map keys that differ only
// in case, such as two spellings of one event UID or question ID, name the
// same thing too.
func checkDuplicateKeys(raw string) error {
	dec := json.NewDecoder(strings.NewReader(raw))
	var walk func() error
	walk = func() error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch tok {
		case json.Delim('{'):
			var keys []string
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return err
				}
				key, _ := keyTok.(string)
				if slices.ContainsFunc(keys, func(k string) bool { return strings.EqualFold(k, key) }) {
					return fmt.Errorf("key %q is given twice in one object", key)
				}
				keys = append(keys, key)
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		case json.Delim('['):
			for dec.More() {
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		}
		return nil
	}
	return walk()
}
