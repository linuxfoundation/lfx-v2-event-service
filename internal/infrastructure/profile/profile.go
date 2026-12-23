// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package profile reads a person's LFX profile from the platform auth service.
// The details are personal data: callers use them for the request at hand
// only, never store or log them.
package profile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/linuxfoundation/lfx-v2-event-service/pkg/constants"
)

// readTimeout bounds one profile read.
const readTimeout = 5 * time.Second

// ErrUnavailable means the profile could not be read: the auth service did
// not answer, or answered unreadably. It is not the same as an empty profile.
var ErrUnavailable = errors.New("lfx profile unavailable")

// Profile is what the LFX profile holds about a person, as they entered it.
// Any field may be empty.
type Profile struct {
	GivenName     string
	FamilyName    string
	JobTitle      string
	Organization  string
	Address       string
	City          string
	StateProvince string
	PostalCode    string
	Country       string
}

// CountryCode returns the profile's country as an ISO 3166-1 alpha-2 code, or
// "" when it is not one the LFX profile form offers.
func (p Profile) CountryCode() string {
	country := strings.TrimSpace(p.Country)
	if code, ok := countryCodes[country]; ok {
		return code
	}
	upper := strings.ToUpper(country)
	for _, code := range countryCodes {
		if code == upper {
			return code
		}
	}
	return ""
}

// CountryNames returns the names the LFX profile form uses for an ISO 3166-1
// alpha-2 code, in alphabetical order.
func CountryNames(code string) []string {
	var out []string
	for name, c := range countryCodes {
		if c == code {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// IsCountryCode reports whether code is one of the ISO 3166-1 alpha-2 codes
// the LFX profile form offers.
func IsCountryCode(code string) bool {
	for _, c := range countryCodes {
		if c == code {
			return true
		}
	}
	return false
}

// IsUSStateCode reports whether code is one of the US state codes the LFX
// profile form offers.
func IsUSStateCode(code string) bool {
	for _, c := range usStateCodes {
		if c == code {
			return true
		}
	}
	return false
}

// RegionCode returns the profile's state as a two-letter code, which the LFX
// profile form only offers for the United States, or "".
func (p Profile) RegionCode() string {
	if p.CountryCode() != "US" {
		return ""
	}
	state := strings.TrimSpace(p.StateProvince)
	if code, ok := usStateCodes[state]; ok {
		return code
	}
	upper := strings.ToUpper(state)
	for _, code := range usStateCodes {
		if code == upper {
			return code
		}
	}
	return ""
}

// Requester sends a NATS request and waits for its reply.
type Requester interface {
	RequestWithContext(ctx context.Context, subject string, data []byte) (*nats.Msg, error)
}

// Reader reads profiles from the auth service over NATS.
type Reader struct {
	nc Requester
}

// NewReader returns a Reader that sends its requests on nc.
func NewReader(nc Requester) *Reader {
	return &Reader{nc: nc}
}

// reply is the auth service's user_metadata.read reply.
type reply struct {
	Success *bool  `json:"success"`
	Error   string `json:"error,omitempty"`
	Data    struct {
		GivenName     string `json:"given_name"`
		FamilyName    string `json:"family_name"`
		JobTitle      string `json:"job_title"`
		Organization  string `json:"organization"`
		Address       string `json:"address"`
		City          string `json:"city"`
		StateProvince string `json:"state_province"`
		PostalCode    string `json:"postal_code"`
		Country       string `json:"country"`
	} `json:"data"`
}

// ErrNoAccount means no account holds the email.
var ErrNoAccount = errors.New("no lfx account holds the email")

// Username returns the username (LFID) of the account that holds the email as
// its verified primary or linked address. It fails with ErrNoAccount when none
// does and ErrUnavailable when the auth service cannot say. The email is never
// part of an error.
func (r *Reader) Username(ctx context.Context, email string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	msg, err := r.nc.RequestWithContext(ctx, constants.AuthEmailToUsernameSubject, []byte(email))
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	// A found username is plain text; a failure is a JSON object.
	answer := strings.TrimSpace(string(msg.Data))
	if strings.HasPrefix(answer, "{") {
		var rep reply
		if err := json.Unmarshal(msg.Data, &rep); err == nil && rep.Success != nil && !*rep.Success &&
			strings.Contains(strings.ToLower(rep.Error), "not found") {
			return "", ErrNoAccount
		}
		// The auth service's own error text may name the user; it is not kept.
		return "", fmt.Errorf("%w: auth service refused the lookup", ErrUnavailable)
	}
	// The LFID becomes the registration's FGA owner, which these characters
	// would change the meaning of.
	if answer == "" || strings.ContainsAny(answer, "*:# \t\r\n") {
		return "", fmt.Errorf("%w: unreadable reply", ErrUnavailable)
	}
	return answer, nil
}

// Profile returns the person's profile, read by username. A person the auth
// service does not find has an empty profile. It fails with ErrUnavailable
// when the profile cannot be read.
func (r *Reader) Profile(ctx context.Context, username string) (Profile, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return Profile{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	msg, err := r.nc.RequestWithContext(ctx, constants.AuthUserMetadataSubject, []byte(username))
	if err != nil {
		return Profile{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	var rep reply
	if err := json.Unmarshal(msg.Data, &rep); err != nil || rep.Success == nil {
		return Profile{}, fmt.Errorf("%w: unreadable reply", ErrUnavailable)
	}
	if !*rep.Success {
		if strings.Contains(strings.ToLower(rep.Error), "not found") {
			return Profile{}, nil
		}
		// The auth service's own error text may name the user; it is not kept.
		return Profile{}, fmt.Errorf("%w: auth service refused the read", ErrUnavailable)
	}
	d := rep.Data
	return Profile{
		GivenName: strings.TrimSpace(d.GivenName), FamilyName: strings.TrimSpace(d.FamilyName),
		JobTitle: strings.TrimSpace(d.JobTitle), Organization: strings.TrimSpace(d.Organization),
		Address: strings.TrimSpace(d.Address), City: strings.TrimSpace(d.City),
		StateProvince: strings.TrimSpace(d.StateProvince), PostalCode: strings.TrimSpace(d.PostalCode),
		Country: strings.TrimSpace(d.Country),
	}, nil
}
