// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package cvent

import (
	"errors"
	"fmt"
)

// Reason says why a Cvent call did not return data. Reasons are safe to log
// and to map to API errors: they never carry upstream bodies or personal data.
type Reason string

// Reasons a Cvent call can fail.
const (
	// ReasonUnauthorized means Cvent rejected the credentials or the token.
	ReasonUnauthorized Reason = "unauthorized"
	// ReasonForbidden means the credentials lack access to the resource.
	ReasonForbidden Reason = "forbidden"
	// ReasonNotFound means Cvent answered 404.
	ReasonNotFound Reason = "not_found"
	// ReasonRejected means Cvent refused the request with another 4xx, so it
	// was not processed.
	ReasonRejected Reason = "rejected"
	// ReasonRateLimited means Cvent answered 429 for the per-second rate,
	// after the retries for a read. The request was not processed.
	ReasonRateLimited Reason = "rate_limited"
	// ReasonQuotaExhausted means the account's daily quota is used up. Stop
	// nonessential calls until the quota resets at midnight UTC.
	ReasonQuotaExhausted Reason = "quota_exhausted"
	// ReasonServerError means a read failed with a 5xx after the retries, or
	// the token service answered with a token that cannot be read.
	ReasonServerError Reason = "server_error"
	// ReasonNetwork means a read or a token request did not complete, after
	// the retries.
	ReasonNetwork Reason = "network"
	// ReasonBadResponse means a read answered data this client cannot use,
	// including an incomplete paginated list. Token failures are never
	// reported with it.
	ReasonBadResponse Reason = "bad_response"
	// ReasonItemRejected means a multi-status write answered and its item
	// failed with a 4xx, so the item was not processed.
	ReasonItemRejected Reason = "item_rejected"
	// ReasonOutcomeUnknown means a write may or may not have taken effect: it
	// timed out, lost its response, answered 5xx or answered unreadably. Never
	// replay it; establish what happened by reading Cvent first.
	ReasonOutcomeUnknown Reason = "outcome_unknown"
	// ReasonInvalidInput means a value was refused before any call was made.
	ReasonInvalidInput Reason = "invalid_input"
)

// Error is returned by every Client method that fails.
type Error struct {
	Reason Reason
	// Status is the HTTP status, or the item status for ReasonItemRejected.
	// Zero when there was none.
	Status int
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("cvent: %s (status %d)", e.Reason, e.Status)
	}
	return "cvent: " + string(e.Reason)
}

// IsReason reports whether err is a Cvent Error with the given reason.
func IsReason(err error, reason Reason) bool {
	var e *Error
	return errors.As(err, &e) && e.Reason == reason
}

func fail(reason Reason, status int) error {
	return &Error{Reason: reason, Status: status}
}

// ReasonOf returns the safe reason of a Cvent failure, or ReasonNetwork for an
// error that is not one.
func ReasonOf(err error) Reason {
	var e *Error
	if errors.As(err, &e) {
		return e.Reason
	}
	return ReasonNetwork
}
