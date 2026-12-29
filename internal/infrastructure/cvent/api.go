// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import "context"

// API is the Cvent adapter used by the registration service. Its types are
// this package's models, not Cvent transport payloads and not the LFX API.
//
// Every method fails with an *Error. Reads are retried internally where safe.
// Creates are sent exactly once: on ReasonOutcomeUnknown the caller must look
// the record up before deciding anything, and never replays the create.
type API interface {
	GetEvent(ctx context.Context, eventID string) (*Event, error)
	ListEvents(ctx context.Context) ([]EventListing, error)
	ListRegistrationTypes(ctx context.Context, eventID string) ([]RegistrationType, error)
	ListAdmissionItems(ctx context.Context, eventID string) ([]AdmissionItem, error)
	ListFeeItems(ctx context.Context, eventID string) ([]FeeItem, error)
	ListQuestions(ctx context.Context, eventID string) ([]Question, error)

	ListContactsByEmail(ctx context.Context, email string) ([]Contact, error)
	ListContactsBySourceID(ctx context.Context, sourceID string) ([]Contact, error)
	ListContactsByEmailOrSourceID(ctx context.Context, email, sourceID string) ([]Contact, error)
	GetContact(ctx context.Context, contactID string) (*Contact, error)
	CreateContact(ctx context.Context, contact NewContact) (string, error)
	UpdateContact(ctx context.Context, id string, update ContactUpdate) error

	CreateAttendee(ctx context.Context, attendee NewAttendee) (string, error)
	ReacceptAttendee(ctx context.Context, reacceptance Reacceptance) error
	GetAttendee(ctx context.Context, attendeeID string) (*Attendee, error)
	CancelAttendee(ctx context.Context, cancellation Cancellation) error
	UpdateAttendeeAnswers(ctx context.Context, update AnswerUpdate) error
	GetAttendeeAnswers(ctx context.Context, attendeeID string) (*Attendee, []Answer, error)
	ListAttendeesForContact(ctx context.Context, eventID, contactID string) ([]Attendee, error)
	ListOrdersForAttendee(ctx context.Context, eventID, attendeeID string) ([]Order, error)
	ListEventAttendees(ctx context.Context, eventID string) ([]Attendee, error)

	ListDiscounts(ctx context.Context, eventID string) ([]Discount, error)
	ListOrderItems(ctx context.Context, eventID, orderID string) ([]OrderItem, error)
	ApplyDiscount(ctx context.Context, application DiscountApplication) error
	CreateDiscount(ctx context.Context, discount NewDiscount) (string, error)
	RaiseDiscountCapacity(ctx context.Context, discountID string, discount NewDiscount) error
	ExtendDiscountExpiry(ctx context.Context, discountID string, discount NewDiscount) (*bool, error)
	LinkDiscountItem(ctx context.Context, eventID, discountID, admissionItemID string) error
	ListDiscountStates(ctx context.Context, eventID string) ([]DiscountState, error)
	ListDiscountedItems(ctx context.Context, eventID string) ([]DiscountedItem, error)
	RefundOverpayment(ctx context.Context, refund Refund) error
}
