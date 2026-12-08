// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"strings"
	"unicode"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/profile"
)

// ContactDetails are a person's contact details as the form prefills them
// and the person confirms or edits them. CountryCode is an ISO 3166-1
// alpha-2 code and RegionCode a US state code. They are personal data: never
// stored or logged.
type ContactDetails struct {
	FirstName   string
	LastName    string
	Company     string
	JobTitle    string
	Address1    string
	Address2    string
	City        string
	RegionCode  string
	PostalCode  string
	CountryCode string
}

// Prefill returns the person's contact details from their LFX profile, for
// the form to show. A value Cvent would refuse is left out, so the prefill is
// valid as shown.
func (r *Registrar) Prefill(ctx context.Context, principal string) (*ContactDetails, error) {
	if r.profiles == nil {
		return nil, errNoProfiles
	}
	p, err := r.profiles.Profile(ctx, principal)
	if err != nil {
		return nil, err
	}
	d := detailsFromProfile(p)
	return &d, nil
}

// detailsFromProfile maps an LFX profile to contact details, leaving out any
// value longer than Cvent accepts. The profile keeps both address lines in
// one value, separated by a line break.
func detailsFromProfile(p profile.Profile) ContactDetails {
	address1, address2, _ := strings.Cut(p.Address, "\n")
	return detailsFromContact(ContactDetails{
		FirstName: p.GivenName, LastName: p.FamilyName, Company: p.Organization, JobTitle: p.JobTitle,
		Address1: strings.TrimSpace(address1), Address2: strings.TrimSpace(address2), City: p.City,
		RegionCode: p.RegionCode(), PostalCode: p.PostalCode, CountryCode: p.CountryCode(),
	}.contact("", "").WithinLimits())
}

func detailsFromContact(c cvent.NewContact) ContactDetails {
	return ContactDetails{
		FirstName: c.FirstName, LastName: c.LastName, Company: c.Company, JobTitle: c.Title,
		Address1: c.WorkAddress.Address1, Address2: c.WorkAddress.Address2, City: c.WorkAddress.City,
		RegionCode: c.WorkAddress.RegionCode, PostalCode: c.WorkAddress.PostalCode,
		CountryCode: c.WorkAddress.CountryCode,
	}
}

// contact is the Cvent contact these details describe for the person with
// the given email and LFID.
func (d ContactDetails) contact(email, lfid string) cvent.NewContact {
	return cvent.NewContact{
		Email: email, SourceID: lfid, FirstName: d.FirstName, LastName: d.LastName,
		Company: d.Company, Title: d.JobTitle,
		WorkAddress: cvent.Address{
			Address1: d.Address1, Address2: d.Address2, City: d.City,
			RegionCode: d.RegionCode, PostalCode: d.PostalCode, CountryCode: d.CountryCode,
		},
	}
}

// CheckContact returns the submitted details with surrounding spaces removed,
// or an *InvalidRequestError naming the first field Cvent would refuse. Names
// are required: Cvent registers no contact without them. Errors name the
// field, never its value.
func CheckContact(d ContactDetails) (ContactDetails, error) {
	fields := []*string{&d.FirstName, &d.LastName, &d.Company, &d.JobTitle, &d.Address1, &d.Address2,
		&d.City, &d.RegionCode, &d.PostalCode, &d.CountryCode}
	for _, f := range fields {
		*f = strings.TrimSpace(*f)
		if strings.ContainsFunc(*f, unicode.IsControl) {
			return d, invalid("contact details must not contain control characters")
		}
	}
	switch {
	case d.FirstName == "":
		return d, invalid("contact.first_name is required")
	case d.LastName == "":
		return d, invalid("contact.last_name is required")
	}
	if field := d.contact("", "").Overlong(); field != "" {
		return d, invalid("contact.%s is longer than Cvent accepts", field)
	}
	if d.CountryCode != "" && !profile.IsCountryCode(d.CountryCode) {
		return d, invalid("contact.country_code must be an ISO 3166-1 alpha-2 code")
	}
	if d.RegionCode != "" && (d.CountryCode != "US" || !profile.IsUSStateCode(d.RegionCode)) {
		return d, invalid("contact.region_code must be a US state code, with country_code US")
	}
	return d, nil
}
