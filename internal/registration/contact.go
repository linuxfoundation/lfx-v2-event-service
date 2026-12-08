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

// detailsFromProfile maps an LFX profile to contact details that pass
// CheckContact apart from the required names: a value longer than Cvent
// accepts, or holding a control character, is left out. The profile keeps
// the address in one value, a line per line; lines after the first are
// joined into the second address line.
func detailsFromProfile(p profile.Profile) ContactDetails {
	var lines []string
	for _, line := range strings.Split(strings.ReplaceAll(p.Address, "\r\n", "\n"), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	var address1, address2 string
	if len(lines) > 0 {
		address1, address2 = lines[0], strings.Join(lines[1:], ", ")
	}
	d := detailsFromContact(ContactDetails{
		FirstName: p.GivenName, LastName: p.FamilyName, Company: p.Organization, JobTitle: p.JobTitle,
		Address1: address1, Address2: address2, City: p.City,
		RegionCode: p.RegionCode(), PostalCode: p.PostalCode, CountryCode: p.CountryCode(),
	}.contact("", "").WithinLimits())
	for _, f := range d.fields() {
		*f.value = strings.TrimSpace(*f.value)
		if strings.ContainsFunc(*f.value, unicode.IsControl) {
			*f.value = ""
		}
	}
	return d
}

// field is one contact detail, by the name the API gives it.
type field struct {
	name  string
	value *string
}

func (d *ContactDetails) fields() []field {
	return []field{
		{"first_name", &d.FirstName}, {"last_name", &d.LastName}, {"company", &d.Company},
		{"job_title", &d.JobTitle}, {"address1", &d.Address1}, {"address2", &d.Address2},
		{"city", &d.City}, {"region_code", &d.RegionCode}, {"postal_code", &d.PostalCode},
		{"country_code", &d.CountryCode},
	}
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
	for _, f := range d.fields() {
		// Checked before trimming, which would remove a line break or tab
		// at either end rather than refuse it. Trimming then removes any
		// Unicode space, so a name of only non-breaking spaces is blank.
		if strings.ContainsFunc(*f.value, unicode.IsControl) {
			return d, invalid("contact.%s must not contain control characters", f.name)
		}
		*f.value = strings.TrimSpace(*f.value)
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
