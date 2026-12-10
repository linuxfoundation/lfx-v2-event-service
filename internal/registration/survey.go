// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

// Survey is one read of a Cvent event, judged by the rules the form applies,
// for writing the event's configuration. It reads only.
type Survey struct {
	Event *cvent.Event
	// Problem is why the whole event cannot be offered natively right now,
	// such as a closed event or an unsupported question; empty when none.
	Problem Reason
	// Tickets are every registration type with every admission item, in
	// Cvent's order. Cvent's API does not say which items a type may take,
	// so neither the form nor the survey checks that.
	Tickets   []SurveyTicket
	Questions []SurveyQuestion
}

// SurveyTicket is one registration type with one admission item.
type SurveyTicket struct {
	RegistrationType cvent.RegistrationType
	AdmissionItem    cvent.AdmissionItem
	// Reason is why the form would not offer the ticket; empty when it would.
	Reason Reason
	// Fee is the ticket's zero fee when it would be offered.
	Fee Fee
	// Paid are the active fees that apply to a ticket that is not free.
	Paid []cvent.FeeItem
}

// SurveyQuestion is a question on the event's form.
type SurveyQuestion struct {
	cvent.Question
	// Supported is whether the form can present and answer it.
	Supported bool
}

// SurveyEvent reads a Cvent event once and judges every ticket and question
// as the form would. Nothing is written to Cvent.
func SurveyEvent(ctx context.Context, reader Reader, cventEventID string) (*Survey, error) {
	d, err := (&Tickets{cvent: reader}).read(ctx, cventEventID)
	if err != nil {
		return nil, err
	}
	s := &Survey{Event: d.event}
	if err := d.check(); err != nil {
		s.Problem, _ = UnavailableReason(err)
	}
	for _, rt := range d.types {
		for _, item := range d.items {
			ticket, reason := d.evaluate(ticketOf(rt, item))
			st := SurveyTicket{RegistrationType: rt, AdmissionItem: item, Reason: reason, Fee: ticket.Fee}
			if reason == ReasonNotFree {
				st.Paid = paidFees(d.fees, item.ID, rt.ID)
			}
			s.Tickets = append(s.Tickets, st)
		}
	}
	for _, q := range d.questions {
		needsChoices, ok := supportedQuestionTypes[q.Type]
		supported := ok && (!needsChoices || (!q.ChoicesNotFound && len(q.Choices) > 0))
		s.Questions = append(s.Questions, SurveyQuestion{Question: q, Supported: supported})
	}
	return s, nil
}

// paidFees are the active, non-zero fees of an admission item that apply to
// the registration type, by the rule freeFee applies.
func paidFees(fees []cvent.FeeItem, admissionItemID, registrationTypeID string) []cvent.FeeItem {
	var out []cvent.FeeItem
	for _, fee := range fees {
		if !strings.EqualFold(fee.ProductID, admissionItemID) || fee.Active == nil || !*fee.Active || fee.Amount == 0 {
			continue
		}
		if len(fee.RegistrationTypeIDs) > 0 && !slices.ContainsFunc(fee.RegistrationTypeIDs,
			func(id string) bool { return cvent.SameID(id, registrationTypeID) }) {
			continue
		}
		out = append(out, fee)
	}
	return out
}

func ticketOf(rt cvent.RegistrationType, item cvent.AdmissionItem) config.Ticket {
	return config.Ticket{RegistrationTypeID: rt.ID, AdmissionItemID: item.ID, Eligibility: config.EligibilityPublic}
}
