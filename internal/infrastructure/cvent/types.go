// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"encoding/json"
	"strings"
	"unicode/utf16"
)

// The types below carry only the fields registration needs. Field names follow
// the live responses recorded in linuxfoundation/lfx-self-serve#6525 and
// linuxfoundation/lfx-self-serve#6565. Staff fields such as createdBy are never read.

// Event is a Cvent event.
type Event struct {
	ID   string
	Name string
	// Code is Cvent's event code, such as 24N4XTGWC62; it is not the code
	// in the event's web links (LinkCode).
	Code string
	// LinkCode is the code in the event's Cvent web links, the <code> of
	// https://register.linuxfoundation.org/d/<code>; empty when Cvent
	// returns no such link.
	LinkCode  string
	StartDate string
	EndDate   string
	Status    string
	// Timezone is the event's time zone as Cvent returns it, often an IANA
	// name; empty when it has none.
	Timezone string
	// Venue is the event's first venue, when Cvent lists one. Virtual events
	// have none.
	Venue Venue
	// Description is the planner's description, which may hold HTML.
	Description string
	// RegistrationCloses is when Cvent closes registration, ISO 8601.
	RegistrationCloses string
	// SummaryURL is the event's Cvent summary page.
	SummaryURL string
	// EventStatus is where the event is in time, or that it was cancelled or
	// deleted, such as "Upcoming"; Status is its registration status.
	EventStatus string
	// SecurityLevel is who may register: "Public", "Private" or
	// "Public and Private".
	SecurityLevel string
	// TestMode says Cvent holds the event in test mode.
	TestMode bool
}

// EventStatusActive is the only event status observed for an event that takes
// registrations.
const EventStatusActive = "Active"

// EventListing is an event as the account's event list gives it, for
// finding an event no one configured.
type EventListing struct {
	ID     string
	Status string
	// LinkCode is the code in the event's Cvent web links, as on Event.
	LinkCode string
	// RegistrationURL is the event's Cvent registration page, empty when
	// Cvent returns no such web link.
	RegistrationURL string
	// Test says the Event team marked the event a test event, with its
	// "Test Event" custom field set to "Yes".
	Test bool
	// Page holds what the event's public page shows, as the list gives it;
	// nil when the item has no title or its fields cannot be read.
	Page *Event
}

// Venue is where an event takes place.
type Venue struct {
	Name       string
	City       string
	Address1   string
	Address2   string
	RegionCode string
	PostalCode string
	// Country is Cvent's country name, or the ISO 3166 code when it gives
	// no name.
	Country string
}

// RegistrationType is a kind of registrant on an event. Every event has a
// default type with the all-zero id, which is never offered.
type RegistrationType struct {
	ID                  string
	Name                string
	Code                string
	PathID              string
	OpenForRegistration bool
}

// DefaultRegistrationTypeID is the id Cvent gives every event's default type.
const DefaultRegistrationTypeID = "00000000-0000-0000-0000-000000000000"

// AdmissionItem is what a registrant is admitted with.
type AdmissionItem struct {
	ID   string
	Name string
}

// FeeItem is the price of a product, such as an admission item. Fields Cvent
// did not return stay unknown rather than defaulted.
type FeeItem struct {
	ID     string
	Name   string
	Amount float64
	// Currency is empty when Cvent did not return one; it is never assumed.
	Currency  string
	ProductID string
	// Active is nil when Cvent did not say whether the fee applies.
	Active    *bool
	IsDefault bool
	// RegistrationTypeIDs are the registration types the fee applies to.
	// Empty means every type: Cvent leaves the list out for such a fee.
	RegistrationTypeIDs []string
}

// Question is a registration question with its choices.
type Question struct {
	ID string
	// Code is optional in Cvent and inconsistent between events.
	Code string
	// Tag is the observed tag, if any. Tags are not an approved source of
	// requiredness or applicability.
	Tag     string
	Text    string
	Type    string
	Choices []Choice
	// ChoicesNotFound is set when Cvent answered 404 for the choices. That
	// may mean the type has no choices, but no list of such types has been
	// verified: a question of a choice type with ChoicesNotFound must not be
	// offered as if it were complete.
	ChoicesNotFound bool
}

// Choice is one choice of a choice question. The "Other" choice has no id.
type Choice struct {
	ID   string
	Text string
}

// Contact is a Cvent person record. Several contacts can share one email.
type Contact struct {
	ID           string
	Email        string
	SourceID     string
	LastModified string
	// Named is whether the contact has a first and a last name, without
	// which Cvent refuses to register it.
	Named bool
	// HasFirstName and HasLastName say which names the contact has.
	HasFirstName bool
	HasLastName  bool
	// Deleted is set on a contact deleted in Cvent, which still reads it.
	Deleted bool
	// Details are the names, company, title and work address Cvent holds,
	// so a registration leaves out a submitted value that changes nothing.
	// They are personal data: held for the request only, never logged or
	// stored.
	Details Details
}

// Details are a contact's names, company, title and work address as Cvent
// holds them. They are personal data: logged, printed or marshalled, alone or
// in a Contact, they read "[redacted]"; slog writes them with MarshalJSON or
// String.
type Details struct {
	FirstName   string
	LastName    string
	Company     string
	Title       string
	WorkAddress Address
}

const redacted = "[redacted]"

// String keeps the details out of printed values.
func (Details) String() string { return redacted }

// GoString keeps the details out of values printed with %#v.
func (Details) GoString() string { return redacted }

// MarshalJSON keeps the details out of JSON, as a logged Contact is written.
func (Details) MarshalJSON() ([]byte, error) { return json.Marshal(redacted) }

// NewContact is a contact to create.
type NewContact struct {
	Email     string
	FirstName string
	LastName  string
	// SourceID is the approved LFID reference. Setting it on create has not
	// been proven on the test event yet.
	SourceID string
	Company  string
	Title    string
	// WorkAddress is sent only when one of its fields is set.
	WorkAddress Address
}

// ContactUpdate is a change to an existing contact: only the fields set are
// written, and a blank one is left as it is. Email and source ID are never
// changed.
type ContactUpdate struct {
	FirstName   string
	LastName    string
	Company     string
	Title       string
	WorkAddress Address
	// ReplaceWorkAddress writes the work address whole: its blank fields are
	// cleared, so no part of the stored address is merged with it.
	ReplaceWorkAddress bool
}

// IsZero reports whether the update changes nothing.
func (u ContactUpdate) IsZero() bool { return u == ContactUpdate{} }

// HasDetails reports whether the update changes a company, title or work
// address: the details a contact can do without.
func (u ContactUpdate) HasDetails() bool {
	return u.Company != "" || u.Title != "" || u.WorkAddress != Address{} || u.ReplaceWorkAddress
}

// Names returns the update's name changes alone.
func (u ContactUpdate) Names() ContactUpdate {
	return ContactUpdate{FirstName: u.FirstName, LastName: u.LastName}
}

func (u ContactUpdate) contact() NewContact {
	return NewContact{FirstName: u.FirstName, LastName: u.LastName, Company: u.Company, Title: u.Title,
		WorkAddress: u.WorkAddress}
}

// HasDetails reports whether the contact carries a company, title or work
// address: the details it can be created without.
func (c NewContact) HasDetails() bool {
	return c.Company != "" || c.Title != "" || c.WorkAddress != Address{}
}

// Field limits Cvent enforces on a new contact, observed in the sandbox
// (Dec 7). Cvent refuses a longer value rather than truncating it.
const (
	maxFirstName  = 30
	maxLastName   = 50
	maxCompany    = 100
	maxTitle      = 100
	maxAddress    = 40
	maxCity       = 40
	maxPostalCode = 25
)

// Overlong returns the name of the first field longer than Cvent accepts,
// as the API names it, or "" when every field fits. Email and source ID are
// not checked.
func (c NewContact) Overlong() string {
	for _, f := range []struct {
		name  string
		value string
		max   int
	}{
		{"first_name", c.FirstName, maxFirstName},
		{"last_name", c.LastName, maxLastName},
		{"company", c.Company, maxCompany},
		{"job_title", c.Title, maxTitle},
		{"address1", c.WorkAddress.Address1, maxAddress},
		{"address2", c.WorkAddress.Address2, maxAddress},
		{"city", c.WorkAddress.City, maxCity},
		{"postal_code", c.WorkAddress.PostalCode, maxPostalCode},
	} {
		if tooLong(f.value, f.max) {
			return f.name
		}
	}
	return ""
}

// tooLong reports whether s is longer than max in UTF-16 units, which Cvent
// measures and which are never fewer than characters.
func tooLong(s string, max int) bool {
	return len(utf16.Encode([]rune(s))) > max
}

// WithinLimits returns the contact with each optional detail longer than
// Cvent allows left out, so one long value does not get the contact refused.
// Values are never truncated. Email and source ID are left as they are.
func (c NewContact) WithinLimits() NewContact {
	fit := func(s *string, max int) {
		if tooLong(*s, max) {
			*s = ""
		}
	}
	fit(&c.FirstName, maxFirstName)
	fit(&c.LastName, maxLastName)
	fit(&c.Company, maxCompany)
	fit(&c.Title, maxTitle)
	fit(&c.WorkAddress.Address1, maxAddress)
	fit(&c.WorkAddress.Address2, maxAddress)
	fit(&c.WorkAddress.City, maxCity)
	fit(&c.WorkAddress.PostalCode, maxPostalCode)
	return c
}

// Address is a contact address. CountryCode is an ISO 3166-1 alpha-2 code and
// RegionCode the state, province or region abbreviation, as Cvent requires.
type Address struct {
	Address1    string
	Address2    string
	City        string
	RegionCode  string
	PostalCode  string
	CountryCode string
}

// Attendee is a registration of one contact for one event.
type Attendee struct {
	ID                 string
	ConfirmationNumber string
	EventID            string
	ContactID          string
	ReferenceID        string
	Status             string
	// AdmissionItemID and RegistrationTypeID are the ticket's admission item
	// and registration type, when Cvent returns them.
	AdmissionItemID    string
	RegistrationTypeID string
	// AdmissionItemName and RegistrationTypeName name the ticket, when Cvent
	// returns them; TicketName picks the one shown.
	AdmissionItemName    string
	RegistrationTypeName string
	// FirstName and LastName are the registered contact's, when Cvent returns
	// them. They are personal data: never logged or stored.
	FirstName string
	LastName  string
	// ContactSourceID is the registered contact's sourceId, when Cvent
	// returns the contact with the attendee, as in an event's attendee list.
	// It only says which attendees may be worth reading: a link reads the
	// contact again.
	ContactSourceID string
	// Guest is set on a guest: an attendee registered by another attendee,
	// its primary. Cvent leaves the sourceId out of a guest's contact when
	// it returns the contact with the attendee.
	Guest bool
}

// TicketName is the name of the ticket the person picked: the registration
// type, which the registration form names each ticket by, or the admission
// item when Cvent returns no registration type name. Several tickets can
// share one admission item, such as "Event Registration", so it is only the
// fallback.
func (a Attendee) TicketName() string {
	if name := strings.TrimSpace(a.RegistrationTypeName); name != "" {
		return name
	}
	return strings.TrimSpace(a.AdmissionItemName)
}

// Cancellation names the attendee to cancel. Cvent requires its event,
// contact and admission item with the new status.
type Cancellation struct {
	AttendeeID      string
	EventID         string
	ContactID       string
	AdmissionItemID string
}

// Reacceptance registers a cancelled attendee again, with a ticket and
// answers, since Cvent holds one attendee per contact and event and refuses a
// second.
type Reacceptance struct {
	AttendeeID         string
	EventID            string
	ContactID          string
	AdmissionItemID    string
	RegistrationTypeID string
	Answers            []Answer
}

// AnswerUpdate changes an accepted attendee's answers. Cvent requires the
// attendee's event, contact, admission item and registration type with them,
// and refuses its registration path. Answers merge into the attendee's: a
// question left out keeps its answer, and one with no values is cleared.
type AnswerUpdate struct {
	AttendeeID         string
	EventID            string
	ContactID          string
	AdmissionItemID    string
	RegistrationTypeID string
	Answers            []Answer
}

// NewAttendee is an attendee to create, with status Accepted.
type NewAttendee struct {
	EventID            string
	ContactID          string
	AdmissionItemID    string
	RegistrationTypeID string
	RegistrationPathID string
	Answers            []Answer
	// SendEmail decides whether Cvent sends its confirmation email. The caller
	// sets it; this client has no default.
	SendEmail bool
	// ReferenceID carries compact marketing attribution, at most
	// MaxReferenceIDLength characters.
	ReferenceID string
}

// MaxReferenceIDLength is Cvent's limit on an attendee's referenceId.
const MaxReferenceIDLength = 100

// Answer is the answer to one question. Choice answers carry the choice's
// text, not its id: Cvent matches choices by text and rejects ids.
type Answer struct {
	QuestionID string
	Values     []string
}

// Order is what an attendee was charged, and what is still owed.
type Order struct {
	ID            string
	AttendeeID    string
	AmountOrdered float64
	AmountPaid    float64
	AmountDue     float64
	Cancelled     bool
}
