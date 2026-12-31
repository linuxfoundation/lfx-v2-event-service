// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
)

// The calls below are the ones proven against the Cvent test event in
// linuxfoundation/lfx-self-serve#6525 and
// linuxfoundation/lfx-self-serve#6565. A response missing a field a
// call depends on is reported as ReasonBadResponse rather than guessed at;
// in particular a price is never assumed to be free.

// rawEvent is an event as Cvent gives it, alone or in the event list.
type rawEvent struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Code     string `json:"code"`
	Start    string `json:"start"`
	End      string `json:"end"`
	Status   string `json:"status"`
	Timezone string `json:"timezone"`
	// Description and CloseAfter are named as in Cvent's published
	// Events API schema; either may be absent.
	Description string `json:"description"`
	CloseAfter  string `json:"closeAfter"`
	Venues      []struct {
		Name    string `json:"name"`
		Address struct {
			Address1    string `json:"address1"`
			Address2    string `json:"address2"`
			City        string `json:"city"`
			RegionCode  string `json:"regionCode"`
			PostalCode  string `json:"postalCode"`
			Country     string `json:"country"`
			CountryCode string `json:"countryCode"`
		} `json:"address"`
	} `json:"venues"`
	// EventStatus, SecurityLevel and TestMode are named as in the same
	// schema; an absent one is read as empty.
	EventStatus   string `json:"eventStatus"`
	SecurityLevel string `json:"registrationSecurityLevel"`
	TestMode      bool   `json:"testMode"`
	Links         map[string]struct {
		Href string `json:"href"`
	} `json:"_links"`
}

func (raw *rawEvent) event() *Event {
	e := &Event{ID: raw.ID, Name: raw.Title, Code: raw.Code, StartDate: raw.Start, EndDate: raw.End, Status: raw.Status,
		Timezone: raw.Timezone, Description: raw.Description, RegistrationCloses: raw.CloseAfter,
		SummaryURL:  raw.Links["summary"].Href,
		EventStatus: raw.EventStatus, SecurityLevel: raw.SecurityLevel, TestMode: raw.TestMode}
	e.LinkCode = eventLinkCode(raw.Links)
	if len(raw.Venues) > 0 {
		v := raw.Venues[0]
		country := v.Address.Country
		if country == "" {
			country = v.Address.CountryCode
		}
		e.Venue = Venue{Name: v.Name, City: v.Address.City, Address1: v.Address.Address1, Address2: v.Address.Address2,
			RegionCode: v.Address.RegionCode, PostalCode: v.Address.PostalCode, Country: country}
	}
	return e
}

// GetEvent reads an event.
func (c *Client) GetEvent(ctx context.Context, eventID string) (*Event, error) {
	if !IsID(eventID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	var raw rawEvent
	if err := c.get(ctx, "/events/"+url.PathEscape(eventID), &raw); err != nil {
		return nil, err
	}
	if raw.ID == "" || raw.Title == "" {
		return nil, fail(ReasonBadResponse, 0)
	}
	return raw.event(), nil
}

// eventListPageSize is the page size of the event list, Cvent's largest.
const eventListPageSize = "200"

// testEventField is the event custom field the Event team marks test events
// with; its value "Yes" makes an event a test event.
const testEventField = "Test Event"

// ListEvents reads every event of the account, from the event list. Items
// without an event ID are skipped; an event whose fields cannot be read
// fails the list, as a partial list is never returned as complete.
func (c *Client) ListEvents(ctx context.Context) ([]EventListing, error) {
	items, err := c.list(ctx, "/events", [][2]string{{"limit", eventListPageSize}})
	if err != nil {
		return nil, err
	}
	events := make([]EventListing, 0, len(items))
	for _, item := range items {
		var raw struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Links  map[string]struct {
				Href string `json:"href"`
			} `json:"_links"`
			CustomFields []struct {
				Name  string          `json:"name"`
				Value json.RawMessage `json:"value"`
			} `json:"customFields"`
		}
		var id struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(item, &id) != nil || !IsID(id.ID) {
			continue
		}
		// An event that cannot be read whole fails the list: dropping it
		// could hide its link code from a clash, or the event itself.
		if err := json.Unmarshal(item, &raw); err != nil {
			slog.WarnContext(ctx, "cvent event list item unreadable", "cvent_event_id", id.ID)
			return nil, fail(ReasonBadResponse, 0)
		}
		e := EventListing{ID: raw.ID, Status: raw.Status, LinkCode: eventLinkCode(raw.Links)}
		if href := raw.Links["registration"].Href; linkCode(href) != "" {
			e.RegistrationURL = href
		}
		for _, f := range raw.CustomFields {
			if strings.EqualFold(strings.TrimSpace(f.Name), testEventField) && hasYes(f.Value) {
				e.Test = true
			}
		}
		// Read apart, so a field only the page needs never fails the list.
		var page rawEvent
		if json.Unmarshal(item, &page) == nil && page.Title != "" {
			e.Page = page.event()
		}
		events = append(events, e)
	}
	return events, nil
}

// hasYes reports whether a custom field's value, a list of selections or a
// single one, holds "Yes".
func hasYes(value json.RawMessage) bool {
	var values []string
	if err := json.Unmarshal(value, &values); err != nil {
		var one string
		if json.Unmarshal(value, &one) != nil {
			return false
		}
		values = []string{one}
	}
	for _, v := range values {
		if strings.EqualFold(strings.TrimSpace(v), "Yes") {
			return true
		}
	}
	return false
}

// eventLinkCode returns the code of the first of an event's web links that
// has one: its summary, registration or invitation page.
func eventLinkCode(links map[string]struct {
	Href string `json:"href"`
}) string {
	for _, rel := range []string{"summary", "registration", "invitation"} {
		if code := linkCode(links[rel].Href); code != "" {
			return code
		}
	}
	return ""
}

// maxLinkCodeLength bounds a link code, in bytes.
const maxLinkCodeLength = 32

// linkCode returns the code of an event's Cvent web link, the <code> of
// https://<host>/d/<code>[/<page>], or empty when href is not such a link.
// The host differs between Cvent accounts (register.linuxfoundation.org on
// LF's, www-eur.cvent.com on the sandbox), so only the path is read.
func linkCode(href string) string {
	u, err := url.Parse(href)
	if err != nil || u.Scheme != "https" {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] != "d" || !IsLinkCode(parts[1]) {
		return ""
	}
	return parts[1]
}

// IsLinkCode reports whether s has the shape of a Cvent web link code:
// letters and digits only, at most 32.
func IsLinkCode(s string) bool {
	if s == "" || len(s) > maxLinkCodeLength {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// ListRegistrationTypes reads an event's registration types, including the
// default type with the all-zero id, which callers skip.
func (c *Client) ListRegistrationTypes(ctx context.Context, eventID string) ([]RegistrationType, error) {
	if !IsID(eventID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	items, err := c.list(ctx, "/events/"+url.PathEscape(eventID)+"/registration-types", [][2]string{{"limit", "100"}})
	if err != nil {
		return nil, err
	}
	return mapAll(items, func(raw struct {
		ID                  string `json:"id"`
		Name                string `json:"name"`
		Code                string `json:"code"`
		OpenForRegistration bool   `json:"openForRegistration"`
		RegistrationPath    *struct {
			ID string `json:"id"`
		} `json:"registrationPath"`
	}) (RegistrationType, bool) {
		t := RegistrationType{ID: raw.ID, Name: raw.Name, Code: raw.Code, OpenForRegistration: raw.OpenForRegistration}
		if raw.RegistrationPath != nil {
			t.PathID = raw.RegistrationPath.ID
		}
		return t, raw.ID != ""
	})
}

// ListAdmissionItems reads an event's admission items. Cvent refuses the
// per-event path, so this filters the top-level list by event.
func (c *Client) ListAdmissionItems(ctx context.Context, eventID string) ([]AdmissionItem, error) {
	if !IsID(eventID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	items, err := c.list(ctx, "/admission-items", [][2]string{{"filter", "event.id eq " + Quote(eventID)}})
	if err != nil {
		return nil, err
	}
	return mapAll(items, func(raw struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}) (AdmissionItem, bool) {
		return AdmissionItem{ID: raw.ID, Name: raw.Name}, raw.ID != "" && raw.Name != ""
	})
}

// ListFeeItems reads the prices of an event's products. There is no cache:
// every call reads Cvent. A fee without a readable amount, or whose
// registration types cannot be read, fails the read, so a missing price is
// never taken for zero and a fee is never taken to apply to fewer types than
// it does.
func (c *Client) ListFeeItems(ctx context.Context, eventID string) ([]FeeItem, error) {
	if !IsID(eventID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	items, err := c.list(ctx, "/events/"+url.PathEscape(eventID)+"/fee-items", nil)
	if err != nil {
		return nil, err
	}
	return mapAll(items, func(raw struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Amount   *float64 `json:"amount"`
		Currency string   `json:"currency"`
		Active   *bool    `json:"active"`
		Default  bool     `json:"default"`
		Product  *struct {
			ID string `json:"id"`
		} `json:"product"`
		RegistrationTypes json.RawMessage `json:"registrationTypes"`
	}) (FeeItem, bool) {
		if raw.ID == "" || raw.Name == "" || raw.Product == nil || raw.Product.ID == "" ||
			raw.Amount == nil || *raw.Amount < 0 || math.IsInf(*raw.Amount, 0) || math.IsNaN(*raw.Amount) {
			return FeeItem{}, false
		}
		types, ok := feeRegistrationTypes(raw.RegistrationTypes)
		if !ok {
			return FeeItem{}, false
		}
		return FeeItem{
			ID:        raw.ID,
			Name:      raw.Name,
			Amount:    *raw.Amount,
			Currency:  raw.Currency,
			ProductID: raw.Product.ID,
			Active:    raw.Active,
			IsDefault: raw.Default,

			RegistrationTypeIDs: types,
		}, true
	})
}

// feeRegistrationTypes reads the registration types a fee applies to: a list
// of IDs, absent or empty for every type. Anything else cannot be read.
func feeRegistrationTypes(raw json.RawMessage) ([]string, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil, false
	}
	for _, id := range ids {
		if !IsID(id) {
			return nil, false
		}
	}
	return ids, true
}

// textQuestionTypes are the question types whose answers are free text,
// which have no choices to read.
var textQuestionTypes = map[string]bool{"OpenEndedTextOneLine": true, "OpenEndedTextCommentBox": true}

// ListQuestions reads an event's registration questions and the choices of
// each question that is not a text question (textQuestionTypes). A question
// whose choices answer 404 on the first page is returned with
// ChoicesNotFound set rather than failing the read, because a type without
// choices may answer that way; which types that is has not been verified,
// so the caller decides. A failure on a later page fails the read.
func (c *Client) ListQuestions(ctx context.Context, eventID string) ([]Question, error) {
	if !IsID(eventID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	items, err := c.list(ctx, "/event-questions", [][2]string{{"filter", "event.id eq " + Quote(eventID)}})
	if err != nil {
		return nil, err
	}
	questions, err := mapAll(items, func(raw struct {
		ID   string          `json:"id"`
		Code string          `json:"code"`
		Tag  json.RawMessage `json:"tag"`
		Text string          `json:"text"`
		Type string          `json:"type"`
	}) (Question, bool) {
		q := Question{ID: raw.ID, Code: raw.Code, Tag: stringOrEmpty(raw.Tag), Text: raw.Text, Type: raw.Type}
		return q, raw.ID != "" && raw.Text != "" && raw.Type != ""
	})
	if err != nil {
		return nil, err
	}
	for i := range questions {
		if !IsID(questions[i].ID) {
			return nil, fail(ReasonBadResponse, 0)
		}
		if textQuestionTypes[questions[i].Type] {
			// A text question has no choices: reading them spends a Cvent
			// call for an empty list (LF's account, Dec 16).
			continue
		}
		choices, err := c.list(ctx, "/event-questions/"+url.PathEscape(questions[i].ID)+"/choices", nil)
		if IsReason(err, ReasonNotFound) {
			questions[i].ChoicesNotFound = true
			continue
		}
		if err != nil {
			return nil, err
		}
		questions[i].Choices, err = mapAll(choices, func(raw struct {
			ID   string `json:"id"`
			Text string `json:"text"`
		}) (Choice, bool) {
			return Choice{ID: raw.ID, Text: raw.Text}, raw.Text != ""
		})
		if err != nil {
			return nil, err
		}
	}
	return questions, nil
}

// ListContactsByEmail returns every contact with this email. Several contacts
// can share one email, so callers must not take the first.
func (c *Client) ListContactsByEmail(ctx context.Context, email string) ([]Contact, error) {
	if email == "" || hasControlCharacter(email) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	return c.listContacts(ctx, "email eq "+Quote(email), func(contact Contact) (bool, bool) {
		return strings.EqualFold(contact.Email, email), contact.Email != ""
	})
}

// ListContactsBySourceID returns every contact whose sourceId is exactly this
// one, whatever its email.
func (c *Client) ListContactsBySourceID(ctx context.Context, sourceID string) ([]Contact, error) {
	if sourceID == "" || hasControlCharacter(sourceID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	return c.listContacts(ctx, "sourceId eq "+Quote(sourceID), func(contact Contact) (bool, bool) {
		return contact.SourceID == sourceID, contact.SourceID != ""
	})
}

// ListContactsByEmailOrSourceID returns, in one request, every contact with
// this email or whose sourceId is exactly this one: what ListContactsByEmail
// and ListContactsBySourceID return together, each contact once. Cvent's
// filter takes "or" (LF's account, Dec 17). A returned contact matching
// neither fails the lookup unless it has both fields, since one missing
// could be how it matched.
func (c *Client) ListContactsByEmailOrSourceID(ctx context.Context, email, sourceID string) ([]Contact, error) {
	if email == "" || hasControlCharacter(email) || sourceID == "" || hasControlCharacter(sourceID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	return c.listContacts(ctx, "email eq "+Quote(email)+" or sourceId eq "+Quote(sourceID),
		func(contact Contact) (bool, bool) {
			if strings.EqualFold(contact.Email, email) || contact.SourceID == sourceID {
				return true, true
			}
			return false, contact.Email != "" && contact.SourceID != ""
		})
}

// listContacts lists the contacts matching filter. match re-checks each one,
// so a filter Cvent ignored cannot return someone else; complete is false for
// a record missing the filtered field. Deleted contacts are left out: Cvent
// lists them, flagged, but one can be neither registered nor reused.
func (c *Client) listContacts(ctx context.Context, filter string,
	match func(Contact) (matches, complete bool)) ([]Contact, error) {
	items, err := c.list(ctx, "/contacts", [][2]string{{"filter", filter}})
	if err != nil {
		return nil, err
	}
	var contacts []Contact
	for _, item := range items {
		// A record without its identity cannot be ruled out as a match, so it
		// fails the lookup rather than making it look empty.
		contact, ok := mapContact(item)
		if !ok {
			return nil, fail(ReasonBadResponse, 0)
		}
		matches, complete := match(contact)
		if !complete {
			return nil, fail(ReasonBadResponse, 0)
		}
		if matches && !contact.Deleted {
			contacts = append(contacts, contact)
		}
	}
	return contacts, nil
}

// CancelAttendee cancels an attendee: a PUT of the attendee with status
// Cancelled, which is how Cvent's API cancels one. Verified in the sandbox
// (Dec 8): it answers 200; the attendee keeps its confirmation number and
// loses its answers and admission item; cancelling a cancelled attendee
// answers 200 again and changes nothing; without the admission item it is
// refused (400); and the cancellation shows in a read only seconds later.
// Cvent sends whatever cancellation email the event is set up to send.
//
// A PUT replaces the attendee, so it is sent only to cancel. On
// ReasonOutcomeUnknown Cvent may have cancelled it: read the attendee back
// before sending it again.
func (c *Client) CancelAttendee(ctx context.Context, x Cancellation) error {
	if !IsID(x.AttendeeID) || !IsID(x.EventID) || !IsID(x.ContactID) || !IsID(x.AdmissionItemID) {
		return fail(ReasonInvalidInput, 0)
	}
	body := map[string]any{
		"event":         map[string]string{"id": x.EventID},
		"contact":       map[string]string{"id": x.ContactID},
		"admissionItem": map[string]string{"id": x.AdmissionItemID},
		"status":        "Cancelled",
	}
	return c.write(ctx, http.MethodPut, "/attendees/"+url.PathEscape(x.AttendeeID), body, nil)
}

// ReacceptAttendee registers a cancelled attendee again: a PUT of the
// attendee with status Accepted, its event and contact, and the ticket's
// admission item and registration type, which a cancellation removed, with
// the answers. Cvent holds one attendee per contact and event: creating
// another for a contact whose attendee is cancelled is refused (400, checked
// on LF's account, Dec 15). This PUT, without answers, was checked there the
// same day: it answers 200 and the attendee reads Accepted seconds later, not
// at once. The registration path is left out, as in UpdateAttendeeAnswers,
// which Cvent refuses it in. Cvent sends whatever email the event is set up
// to send: a PUT carries no sendEmail.
//
// On ReasonOutcomeUnknown Cvent may have applied it: read the attendee back.
// Sending it again sets the same values.
func (c *Client) ReacceptAttendee(ctx context.Context, x Reacceptance) error {
	for _, id := range []string{x.AttendeeID, x.EventID, x.ContactID, x.AdmissionItemID, x.RegistrationTypeID} {
		if !IsID(id) {
			return fail(ReasonInvalidInput, 0)
		}
	}
	type ref struct {
		ID string `json:"id"`
	}
	type answer struct {
		Question ref      `json:"question"`
		Value    []string `json:"value"`
	}
	answers := make([]answer, 0, len(x.Answers))
	for _, a := range x.Answers {
		if !IsID(a.QuestionID) {
			return fail(ReasonInvalidInput, 0)
		}
		answers = append(answers, answer{Question: ref{a.QuestionID}, Value: append([]string{}, a.Values...)})
	}
	body := struct {
		Event            ref      `json:"event"`
		Contact          ref      `json:"contact"`
		Status           string   `json:"status"`
		AdmissionItem    ref      `json:"admissionItem"`
		RegistrationType ref      `json:"registrationType"`
		Answers          []answer `json:"answers,omitempty"`
	}{ref{x.EventID}, ref{x.ContactID}, "Accepted", ref{x.AdmissionItemID}, ref{x.RegistrationTypeID}, answers}
	return c.write(ctx, http.MethodPut, "/attendees/"+url.PathEscape(x.AttendeeID), body, nil)
}

// UpdateAttendeeAnswers changes an accepted attendee's answers: a PUT of the
// attendee, still Accepted, with its event, contact, admission item and
// registration type, and the answers. Verified in the sandbox (Dec 9): it
// answers 200; answers merge, so a question left out keeps its answer and one
// sent with no values is cleared; the confirmation number and status are
// kept; sending the same update again changes nothing; the registration path
// is refused (400); and the change shows in GetAttendeeAnswers seconds later.
// Cvent has no PATCH of an attendee.
//
// On ReasonOutcomeUnknown Cvent may have applied it: read the answers back.
// Sending the same update again is safe, since it sets the same values.
func (c *Client) UpdateAttendeeAnswers(ctx context.Context, u AnswerUpdate) error {
	for _, id := range []string{u.AttendeeID, u.EventID, u.ContactID, u.AdmissionItemID, u.RegistrationTypeID} {
		if !IsID(id) {
			return fail(ReasonInvalidInput, 0)
		}
	}
	if len(u.Answers) == 0 {
		return fail(ReasonInvalidInput, 0)
	}
	type ref struct {
		ID string `json:"id"`
	}
	type answer struct {
		Question ref      `json:"question"`
		Value    []string `json:"value"`
	}
	answers := make([]answer, 0, len(u.Answers))
	for _, a := range u.Answers {
		if !IsID(a.QuestionID) {
			return fail(ReasonInvalidInput, 0)
		}
		// An empty list, never null: it clears the answer.
		answers = append(answers, answer{Question: ref{a.QuestionID}, Value: append([]string{}, a.Values...)})
	}
	body := struct {
		Event            ref      `json:"event"`
		Contact          ref      `json:"contact"`
		Status           string   `json:"status"`
		AdmissionItem    ref      `json:"admissionItem"`
		RegistrationType ref      `json:"registrationType"`
		Answers          []answer `json:"answers"`
	}{ref{u.EventID}, ref{u.ContactID}, "Accepted", ref{u.AdmissionItemID}, ref{u.RegistrationTypeID}, answers}
	return c.write(ctx, http.MethodPut, "/attendees/"+url.PathEscape(u.AttendeeID), body, nil)
}

// GetAttendeeAnswers reads an attendee with its answers, which a plain read
// leaves out in the sandbox (LF's account returns them in a plain read too,
// except for a cancelled attendee, whose answers no read shows). Answers are
// personal data: the caller never logs or stores them.
func (c *Client) GetAttendeeAnswers(ctx context.Context, attendeeID string) (*Attendee, []Answer, error) {
	if !IsID(attendeeID) {
		return nil, nil, fail(ReasonInvalidInput, 0)
	}
	var raw json.RawMessage
	if err := c.get(ctx, "/attendees/"+url.PathEscape(attendeeID)+"?expand=answers.question", &raw); err != nil {
		return nil, nil, err
	}
	a, ok := mapAttendee(raw)
	if !ok || !SameID(a.ID, attendeeID) {
		return nil, nil, fail(ReasonBadResponse, 0)
	}
	var v struct {
		Answers []struct {
			Question *struct {
				ID string `json:"id"`
			} `json:"question"`
			Value []string `json:"value"`
		} `json:"answers"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, nil, fail(ReasonBadResponse, 0)
	}
	answers := make([]Answer, 0, len(v.Answers))
	for _, x := range v.Answers {
		if x.Question == nil || !IsID(x.Question.ID) {
			return nil, nil, fail(ReasonBadResponse, 0)
		}
		answers = append(answers, Answer{QuestionID: x.Question.ID, Values: x.Value})
	}
	return &a, answers, nil
}

// GetContact reads a contact by id, with the details it holds.
func (c *Client) GetContact(ctx context.Context, contactID string) (*Contact, error) {
	if !IsID(contactID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	var raw json.RawMessage
	if err := c.get(ctx, "/contacts/"+url.PathEscape(contactID), &raw); err != nil {
		return nil, err
	}
	contact, ok := mapContact(raw)
	if !ok || !strings.EqualFold(contact.ID, contactID) {
		return nil, fail(ReasonBadResponse, 0)
	}
	return &contact, nil
}

func mapContact(raw json.RawMessage) (Contact, bool) {
	var v struct {
		ID           string `json:"id"`
		Email        string `json:"email"`
		SourceID     string `json:"sourceId"`
		LastModified string `json:"lastModified"`
		FirstName    string `json:"firstName"`
		LastName     string `json:"lastName"`
		Company      string `json:"company"`
		Title        string `json:"title"`
		Deleted      bool   `json:"deleted"`
		WorkAddress  *struct {
			Address1    string `json:"address1"`
			Address2    string `json:"address2"`
			City        string `json:"city"`
			RegionCode  string `json:"regionCode"`
			PostalCode  string `json:"postalCode"`
			CountryCode string `json:"countryCode"`
		} `json:"workAddress"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || v.ID == "" {
		return Contact{}, false
	}
	contact := Contact{ID: v.ID, Email: v.Email, SourceID: v.SourceID, LastModified: v.LastModified,
		HasFirstName: strings.TrimSpace(v.FirstName) != "", HasLastName: strings.TrimSpace(v.LastName) != "",
		Deleted: v.Deleted,
		Details: Details{FirstName: v.FirstName, LastName: v.LastName, Company: v.Company, Title: v.Title}}
	if a := v.WorkAddress; a != nil {
		contact.Details.WorkAddress = Address{Address1: a.Address1, Address2: a.Address2, City: a.City,
			RegionCode: a.RegionCode, PostalCode: a.PostalCode, CountryCode: a.CountryCode}
	}
	contact.Named = contact.HasFirstName && contact.HasLastName
	return contact, true
}

// CreateContact creates a contact and returns its id.
//
// The create is sent once. On ReasonOutcomeUnknown Cvent may have created the
// contact: callers list contacts again before any other write.
func (c *Client) CreateContact(ctx context.Context, contact NewContact) (string, error) {
	if contact.Email == "" || hasControlCharacter(contact.Email) {
		return "", fail(ReasonInvalidInput, 0)
	}
	// Optional fields are left out when empty rather than sent blank: Cvent
	// may treat a blank name differently from a missing one.
	body := map[string]any{"email": contact.Email}
	setPresent(body, map[string]string{
		"firstName": contact.FirstName, "lastName": contact.LastName, "sourceId": contact.SourceID,
		"company": contact.Company, "title": contact.Title,
	})
	a := contact.WorkAddress
	address := map[string]any{}
	setPresent(address, map[string]string{
		"address1": a.Address1, "address2": a.Address2, "city": a.City, "regionCode": a.RegionCode,
		"postalCode": a.PostalCode, "countryCode": a.CountryCode,
	})
	if len(address) > 0 {
		body["workAddress"] = address
	}
	return c.createOne(ctx, "/contacts", body)
}

// UpdateContact writes the fields set in u to the contact, and only those,
// with a PATCH. Cvent merges a partial work address into the stored one and
// leaves a field sent blank as it is; null clears a field, so a work address
// written whole sends null for its blank fields. A PUT, single or
// bulk, replaces the whole contact instead, erasing every field it leaves
// out, email and source ID included (sandbox, Dec 8), so it is never used.
//
// Sending the same update again changes nothing, so it can be retried.
func (c *Client) UpdateContact(ctx context.Context, id string, u ContactUpdate) error {
	n := u.contact()
	if !IsID(id) || u.IsZero() || n.Overlong() != "" {
		return fail(ReasonInvalidInput, 0)
	}
	a := u.WorkAddress
	for _, v := range []string{u.FirstName, u.LastName, u.Company, u.Title, a.Address1, a.Address2, a.City,
		a.RegionCode, a.PostalCode, a.CountryCode} {
		if hasControlCharacter(v) {
			return fail(ReasonInvalidInput, 0)
		}
	}
	// Replacing an address with a blank one would clear it.
	if u.ReplaceWorkAddress && a == (Address{}) {
		return fail(ReasonInvalidInput, 0)
	}
	// Cvent requires the id in the body as well as the path.
	body := map[string]any{"id": id}
	setPresent(body, map[string]string{
		"firstName": u.FirstName, "lastName": u.LastName, "company": u.Company, "title": u.Title,
	})
	fields := map[string]string{
		"address1": a.Address1, "address2": a.Address2, "city": a.City, "regionCode": a.RegionCode,
		"postalCode": a.PostalCode, "countryCode": a.CountryCode,
	}
	address := map[string]any{}
	setPresent(address, fields)
	if u.ReplaceWorkAddress {
		for key, value := range fields {
			if value == "" {
				address[key] = nil
			}
		}
	}
	if len(address) > 0 {
		body["workAddress"] = address
	}
	return c.write(ctx, http.MethodPatch, "/contacts/"+id, body, nil)
}

// CreateAttendee creates an attendee with status Accepted and returns its id.
// The create answers with the id only; the confirmation number comes from
// GetAttendee.
//
// The create is sent once. On ReasonOutcomeUnknown Cvent may have created the
// attendee: callers look it up and never replay the create.
func (c *Client) CreateAttendee(ctx context.Context, a NewAttendee) (string, error) {
	for _, id := range []string{a.EventID, a.ContactID, a.AdmissionItemID, a.RegistrationTypeID, a.RegistrationPathID} {
		if !IsID(id) {
			return "", fail(ReasonInvalidInput, 0)
		}
	}
	if len([]rune(a.ReferenceID)) > MaxReferenceIDLength || hasControlCharacter(a.ReferenceID) {
		return "", fail(ReasonInvalidInput, 0)
	}
	for _, ans := range a.Answers {
		if !IsID(ans.QuestionID) {
			return "", fail(ReasonInvalidInput, 0)
		}
	}

	type ref struct {
		ID string `json:"id"`
	}
	type answer struct {
		Question ref      `json:"question"`
		Value    []string `json:"value"`
	}
	answers := make([]answer, 0, len(a.Answers))
	for _, ans := range a.Answers {
		answers = append(answers, answer{Question: ref{ID: ans.QuestionID}, Value: ans.Values})
	}
	body := struct {
		Event            ref      `json:"event"`
		Contact          ref      `json:"contact"`
		Status           string   `json:"status"`
		AdmissionItem    ref      `json:"admissionItem"`
		RegistrationType ref      `json:"registrationType"`
		RegistrationPath ref      `json:"registrationPath"`
		Answers          []answer `json:"answers"`
		SendEmail        bool     `json:"sendEmail"`
		ReferenceID      string   `json:"referenceId,omitempty"`
	}{
		Event:            ref{a.EventID},
		Contact:          ref{a.ContactID},
		Status:           "Accepted",
		AdmissionItem:    ref{a.AdmissionItemID},
		RegistrationType: ref{a.RegistrationTypeID},
		RegistrationPath: ref{a.RegistrationPathID},
		Answers:          answers,
		SendEmail:        a.SendEmail,
		ReferenceID:      a.ReferenceID,
	}
	return c.createOne(ctx, "/attendees", body)
}

// GetAttendee reads an attendee. Right after a create it can answer
// ReasonNotFound for a few seconds; callers poll, then fall back to
// ListAttendeesForContact.
func (c *Client) GetAttendee(ctx context.Context, attendeeID string) (*Attendee, error) {
	if !IsID(attendeeID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	var raw json.RawMessage
	if err := c.get(ctx, "/attendees/"+url.PathEscape(attendeeID), &raw); err != nil {
		return nil, err
	}
	a, ok := mapAttendee(raw)
	if !ok {
		return nil, fail(ReasonBadResponse, 0)
	}
	return &a, nil
}

// ListAttendeesForContact returns the contact's attendees on the event. The
// event and contact are compared again here, so a filter Cvent ignored cannot
// return someone else's registration or one for another event. An attendee
// without either id fails the read, because it cannot be ruled out.
func (c *Client) ListAttendeesForContact(ctx context.Context, eventID, contactID string) ([]Attendee, error) {
	if !IsID(eventID) || !IsID(contactID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	items, err := c.list(ctx, "/attendees", [][2]string{
		{"filter", "event.id eq " + Quote(eventID) + " and contact.id eq " + Quote(contactID)},
	})
	if err != nil {
		return nil, err
	}
	var attendees []Attendee
	for _, item := range items {
		a, ok := mapAttendee(item)
		if !ok || a.ContactID == "" || a.EventID == "" {
			return nil, fail(ReasonBadResponse, 0)
		}
		if SameID(a.EventID, eventID) && SameID(a.ContactID, contactID) {
			attendees = append(attendees, a)
		}
	}
	return attendees, nil
}

// eventAttendeePageSize is the page size of an event's attendee list: the
// largest Cvent accepts was found to be 200 (1000 is refused), so the page
// bound allows 20,000 accepted attendees.
const eventAttendeePageSize = "200"

// ListEventAttendees returns the event's Accepted attendees. Cvent filters
// by event and status; both are compared again here, so a filter Cvent
// ignored cannot return another event's attendees, and an attendee without
// an ID, event or status is a bad response.
func (c *Client) ListEventAttendees(ctx context.Context, eventID string) ([]Attendee, error) {
	if !IsID(eventID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	items, err := c.list(ctx, "/attendees", [][2]string{
		{"filter", "event.id eq " + Quote(eventID) + " and status eq " + Quote(acceptedStatus)},
		{"limit", eventAttendeePageSize},
	})
	if err != nil {
		return nil, err
	}
	var attendees []Attendee
	for _, item := range items {
		a, ok := mapAttendee(item)
		if !ok || a.EventID == "" || a.Status == "" {
			return nil, fail(ReasonBadResponse, 0)
		}
		if SameID(a.EventID, eventID) && strings.EqualFold(a.Status, acceptedStatus) {
			attendees = append(attendees, a)
		}
	}
	return attendees, nil
}

// acceptedStatus is an attendee's status once registered.
const acceptedStatus = "Accepted"

// ListOrdersForAttendee returns the attendee's orders on the event. The
// request is the one lfx-cvent-tools uses in production. The attendee is
// compared again here, so a filter Cvent ignored cannot return someone else's
// order, and an order without readable amounts is a bad response, never a $0
// balance.
func (c *Client) ListOrdersForAttendee(ctx context.Context, eventID, attendeeID string) ([]Order, error) {
	if !IsID(eventID) || !IsID(attendeeID) {
		return nil, fail(ReasonInvalidInput, 0)
	}
	items, err := c.list(ctx, "/events/"+url.PathEscape(eventID)+"/orders", [][2]string{
		{"filter", "attendee.id eq " + Quote(attendeeID)},
	})
	if err != nil {
		return nil, err
	}
	var orders []Order
	for _, item := range items {
		var raw struct {
			ID            string   `json:"id"`
			Cancelled     bool     `json:"cancelled"`
			AmountOrdered *float64 `json:"amountOrdered"`
			AmountPaid    *float64 `json:"amountPaid"`
			AmountDue     *float64 `json:"amountDue"`
			Attendee      *struct {
				ID string `json:"id"`
			} `json:"attendee"`
		}
		if err := json.Unmarshal(item, &raw); err != nil || raw.ID == "" || raw.Attendee == nil || raw.Attendee.ID == "" ||
			!finite(raw.AmountDue) || !finite(raw.AmountOrdered) || !finite(raw.AmountPaid) {
			return nil, fail(ReasonBadResponse, 0)
		}
		if !SameID(raw.Attendee.ID, attendeeID) {
			continue
		}
		orders = append(orders, Order{
			ID:            raw.ID,
			AttendeeID:    raw.Attendee.ID,
			AmountOrdered: *raw.AmountOrdered,
			AmountPaid:    *raw.AmountPaid,
			AmountDue:     *raw.AmountDue,
			Cancelled:     raw.Cancelled,
		})
	}
	return orders, nil
}

// setPresent copies the non-empty values into body.
func setPresent(body map[string]any, values map[string]string) {
	for key, value := range values {
		if value != "" {
			body[key] = value
		}
	}
}

// stringOrEmpty returns a JSON string value, or "" for any other shape.
func stringOrEmpty(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

func finite(v *float64) bool {
	return v != nil && !math.IsInf(*v, 0) && !math.IsNaN(*v)
}

func mapAttendee(raw json.RawMessage) (Attendee, bool) {
	var v struct {
		ID                 string `json:"id"`
		ConfirmationNumber string `json:"confirmationNumber"`
		ReferenceID        string `json:"referenceId"`
		Status             string `json:"status"`
		Guest              bool   `json:"guest"`
		Event              *struct {
			ID string `json:"id"`
		} `json:"event"`
		Contact *struct {
			ID        string `json:"id"`
			FirstName string `json:"firstName"`
			LastName  string `json:"lastName"`
			SourceID  string `json:"sourceId"`
		} `json:"contact"`
		AdmissionItem *struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"admissionItem"`
		RegistrationType *struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"registrationType"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || v.ID == "" {
		return Attendee{}, false
	}
	a := Attendee{ID: v.ID, ConfirmationNumber: v.ConfirmationNumber, ReferenceID: v.ReferenceID, Status: v.Status,
		Guest: v.Guest}
	if v.AdmissionItem != nil {
		a.AdmissionItemID, a.AdmissionItemName = v.AdmissionItem.ID, v.AdmissionItem.Name
	}
	if v.RegistrationType != nil {
		a.RegistrationTypeID, a.RegistrationTypeName = v.RegistrationType.ID, v.RegistrationType.Name
	}
	if v.Event != nil {
		a.EventID = v.Event.ID
	}
	if v.Contact != nil {
		a.ContactID, a.FirstName, a.LastName = v.Contact.ID, v.Contact.FirstName, v.Contact.LastName
		a.ContactSourceID = v.Contact.SourceID
	}
	return a, true
}

// mapAll decodes each item into R and maps it, failing the whole list on the
// first item that is unreadable or missing a required field.
func mapAll[R, T any](items []json.RawMessage, convert func(R) (T, bool)) ([]T, error) {
	out := make([]T, 0, len(items))
	for _, item := range items {
		var raw R
		if err := json.Unmarshal(item, &raw); err != nil {
			return nil, fail(ReasonBadResponse, 0)
		}
		v, ok := convert(raw)
		if !ok {
			return nil, fail(ReasonBadResponse, 0)
		}
		out = append(out, v)
	}
	return out, nil
}
