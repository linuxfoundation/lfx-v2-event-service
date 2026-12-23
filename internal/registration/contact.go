// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"log/slog"
	"strings"
	"unicode"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/profile"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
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
	// address is whether the field is part of the work address.
	address bool
}

func (d *ContactDetails) fields() []field {
	return []field{
		{"first_name", &d.FirstName, false}, {"last_name", &d.LastName, false}, {"company", &d.Company, false},
		{"job_title", &d.JobTitle, false}, {"address1", &d.Address1, true}, {"address2", &d.Address2, true},
		{"city", &d.City, true}, {"region_code", &d.RegionCode, true}, {"postal_code", &d.PostalCode, true},
		{"country_code", &d.CountryCode, true},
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

// useContact uses the person's existing Cvent contact. When the person
// submitted contact details, those they changed are written to it first
// (#47): a confirmed edit by the person, never an overwrite from LFX. A
// contact without a first or last name ends the attempt unless the person
// submitted names to complete it: Cvent would refuse to register it. A
// contact this attempt created, found after a create whose outcome was
// unknown, already holds what was sent and is not updated.
func (c *create) useContact(ctx context.Context, contact cvent.Contact) (string, *attempts.Attempt, bool, error) {
	c.found = true
	if c.details == nil || c.createSent {
		if !contact.Named {
			id, a, err := c.stop(ctx, CodeContactIncomplete, nil)
			return id, a, true, err
		}
		return contact.ID, nil, true, nil
	}
	update := c.changes(ctx, contact)
	if update.IsZero() {
		return contact.ID, nil, true, nil
	}
	// The attempt may have been superseded while it looked up the contact
	// and read the profile: a stale submission must not overwrite the edits
	// of the one that replaced it. The update ends before the lease does.
	if err := c.r.store.CheckLease(ctx, c.uid, c.lease); err != nil {
		a, err := c.leaseOrStateError(ctx, err)
		return "", a, true, err
	}
	updateCtx, cancel := context.WithDeadline(ctx, c.leaseExpires.Add(-contactCreateMargin))
	defer cancel()
	err := c.updateContact(updateCtx, contact.ID, update)
	if err == nil || contact.Named {
		// Details are not needed to register: a failed update of a named
		// contact is logged and the registration goes on.
		return contact.ID, nil, true, nil
	}
	code := CodeUpstreamUnavailable
	if valuesRefused(err) {
		code = CodeContactIncomplete
	}
	id, a, err := c.stop(ctx, code, err)
	return id, a, true, err
}

// changes returns what to write to the person's existing contact: each
// submitted detail that differs from their LFX profile, which the form
// prefills, so a value the person left as prefilled never overwrites Cvent's.
// A detail the person cleared is not cleared in Cvent, which may hold a value
// they were never shown. The work address is one unit: Cvent merges a partial
// address into the stored one, which may differ from the prefill, so if any
// part of it changed, the address is written whole as submitted. A contact
// missing a name gets the submitted one, which the person confirmed. Without
// a readable profile no change can be told, and only missing names are
// written. A change Cvent already holds is left out: a detail the profile
// lacks, typed in again at each registration, is written once (see held).
func (c *create) changes(ctx context.Context, contact cvent.Contact) cvent.ContactUpdate {
	var changed ContactDetails
	submitted := *c.details
	if c.who.RegisteredBy != "" {
		// A registrar never saw what the attendee's contact holds, so
		// nothing on it is changed; only a missing name is filled.
	} else if shown, err := c.shown(ctx); err != nil {
		slog.WarnContext(ctx, "contact details not compared: profile unreadable", "registration_uid", c.uid,
			log.ErrKey, err)
	} else {
		sf, pf, cf := submitted.fields(), shown.fields(), changed.fields()
		for i := range sf {
			// A blank value is left out of the update, so a detail the
			// person cleared stays as Cvent has it.
			if *sf[i].value != *pf[i].value {
				*cf[i].value = *sf[i].value
			}
		}
	}
	if !contact.Named && !contact.HasFirstName {
		changed.FirstName = submitted.FirstName
	}
	if !contact.Named && !contact.HasLastName {
		changed.LastName = submitted.LastName
	}
	update := held(changed.update(), contact.Details)
	if update.WorkAddress != (cvent.Address{}) {
		update.WorkAddress = submitted.update().WorkAddress
		update.ReplaceWorkAddress = true
	}
	if update.ReplaceWorkAddress && sameAddress(update.WorkAddress, contact.Details.WorkAddress) {
		update.WorkAddress, update.ReplaceWorkAddress = cvent.Address{}, false
	}
	return update
}

// held returns the update without the names, company and title the contact
// already holds, compared without surrounding spaces. The address is compared
// whole by the caller, since it is written whole.
func held(u cvent.ContactUpdate, d cvent.Details) cvent.ContactUpdate {
	for _, f := range []struct {
		update *string
		held   string
	}{
		{&u.FirstName, d.FirstName}, {&u.LastName, d.LastName}, {&u.Company, d.Company}, {&u.Title, d.Title},
	} {
		if *f.update == strings.TrimSpace(f.held) {
			*f.update = ""
		}
	}
	return u
}

// sameAddress reports whether writing the address whole would leave the held
// one as it is: every field equal without surrounding spaces, the region and
// country codes in any case, and a blank field blank in both.
func sameAddress(a, held cvent.Address) bool {
	same := func(x, y string) bool { return x == strings.TrimSpace(y) }
	code := func(x, y string) bool { return strings.EqualFold(x, strings.TrimSpace(y)) }
	return same(a.Address1, held.Address1) && same(a.Address2, held.Address2) && same(a.City, held.City) &&
		code(a.RegionCode, held.RegionCode) && same(a.PostalCode, held.PostalCode) &&
		code(a.CountryCode, held.CountryCode)
}

// shown returns the contact details the form prefilled from the profile.
func (c *create) shown(ctx context.Context) (ContactDetails, error) {
	if c.r.profiles == nil {
		return ContactDetails{}, errNoProfiles
	}
	read := c.profile
	if read == nil {
		read = func() (profile.Profile, error) { return c.r.profiles.Profile(ctx, c.who.Principal) }
	}
	p, err := read()
	if err != nil {
		return ContactDetails{}, err
	}
	return detailsFromProfile(p), nil
}

// updateContact writes the update. If Cvent refuses the company, title or
// address, the names alone are written, when there are any. It logs which
// fields changed, never their values.
func (c *create) updateContact(ctx context.Context, id string, update cvent.ContactUpdate) error {
	err := c.r.cvent.UpdateContact(ctx, id, update)
	if valuesRefused(err) && update.HasDetails() && !update.Names().IsZero() {
		slog.WarnContext(ctx, "cvent refused the contact's details; updating the names only",
			"registration_uid", c.uid, log.ErrKey, err)
		update = update.Names()
		err = c.r.cvent.UpdateContact(ctx, id, update)
	}
	if err != nil {
		slog.WarnContext(ctx, "existing contact not updated", "registration_uid", c.uid,
			"fields", updatedFields(update), log.ErrKey, err)
		return err
	}
	slog.InfoContext(ctx, "existing contact updated with the person's changes", "registration_uid", c.uid,
		"fields", updatedFields(update))
	return nil
}

// update is the contact update setting these details.
func (d ContactDetails) update() cvent.ContactUpdate {
	n := d.contact("", "")
	return cvent.ContactUpdate{FirstName: n.FirstName, LastName: n.LastName, Company: n.Company, Title: n.Title,
		WorkAddress: n.WorkAddress}
}

// updatedFields names the fields an update writes, as the API names them.
func updatedFields(u cvent.ContactUpdate) []string {
	d := detailsFromContact(cvent.NewContact{FirstName: u.FirstName, LastName: u.LastName, Company: u.Company,
		Title: u.Title, WorkAddress: u.WorkAddress})
	var names []string
	for _, f := range d.fields() {
		if *f.value != "" || (u.ReplaceWorkAddress && f.address) {
			names = append(names, f.name)
		}
	}
	return names
}
