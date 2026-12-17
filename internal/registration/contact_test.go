// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/profile"
)

var submitted = ContactDetails{FirstName: "Janet", LastName: "Doe-Smith", Company: "Initech", JobTitle: "Director",
	Address1: "2 Elm St", Address2: "Suite 5", City: "Austin", RegionCode: "TX", PostalCode: "73301",
	CountryCode: "US"}

func TestPrefillComesFromTheProfileWithinCventsLimits(t *testing.T) {
	h := newHarness(t)
	p := fullProfile
	p.Address = "1 Main St\nFloor 2"
	p.Organization = strings.Repeat("a", 101)
	profiles := &fakeProfiles{profile: p}
	h.r.profiles = profiles

	d, err := h.r.Prefill(context.Background(), lfid)

	require.NoError(t, err)
	assert.Equal(t, ContactDetails{FirstName: "Jane", LastName: "Doe", JobTitle: "Engineer",
		Address1: "1 Main St", Address2: "Floor 2", City: "Springfield", RegionCode: "CA", PostalCode: "90210",
		CountryCode: "US"}, *d, "an over-long company is left out, so the prefill is valid as shown")
	assert.Equal(t, []string{lfid}, profiles.reads)
	_, err = CheckContact(*d)
	assert.NoError(t, err, "a prefill with names passes the submission check unchanged")
}

func TestPrefillFromAnyProfileAddressPassesTheCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		address            string
		address1, address2 string
	}{
		"three lines":         {"1 Main St\nFloor 2\nRoom 3", "1 Main St", "Floor 2, Room 3"},
		"windows line breaks": {"1 Main St\r\nFloor 2", "1 Main St", "Floor 2"},
		"blank lines":         {"\n1 Main St\n\n", "1 Main St", ""},
		"tab inside a line":   {"1 Main\tSt\nFloor 2", "", "Floor 2"},
		"joined lines too long": {"1 Main St\n" + strings.Repeat("a", 20) + "\n" + strings.Repeat("b", 20),
			"1 Main St", ""},
	} {
		t.Run(name, func(t *testing.T) {
			p := fullProfile
			p.Address = tc.address
			p.Organization = "Acme\tCorp"

			d := detailsFromProfile(p)

			assert.Equal(t, tc.address1, d.Address1)
			assert.Equal(t, tc.address2, d.Address2)
			assert.Empty(t, d.Company, "a value with a control character is left out")
			_, err := CheckContact(d)
			assert.NoError(t, err, "the prefill is valid as shown")
		})
	}
}

func TestPrefillFailsWithoutAReadableProfile(t *testing.T) {
	h := newHarness(t)
	h.r.profiles = &fakeProfiles{err: profile.ErrUnavailable}
	_, err := h.r.Prefill(context.Background(), lfid)
	assert.ErrorIs(t, err, profile.ErrUnavailable)

	h.r.profiles = nil
	_, err = h.r.Prefill(context.Background(), lfid)
	assert.ErrorIs(t, err, errNoProfiles)
}

func TestCheckContact(t *testing.T) {
	with := func(change func(*ContactDetails)) ContactDetails {
		d := submitted
		change(&d)
		return d
	}
	t.Run("valid, trimmed", func(t *testing.T) {
		d, err := CheckContact(with(func(d *ContactDetails) { d.FirstName, d.City = "  Janet ", "Austin  " }))
		require.NoError(t, err)
		assert.Equal(t, submitted, d)
	})
	t.Run("only names", func(t *testing.T) {
		_, err := CheckContact(ContactDetails{FirstName: "Janet", LastName: "Doe"})
		assert.NoError(t, err)
	})
	for name, tc := range map[string]struct {
		details ContactDetails
		message string
	}{
		"no first name":       {with(func(d *ContactDetails) { d.FirstName = " " }), "contact.first_name is required"},
		"non-breaking space":  {with(func(d *ContactDetails) { d.FirstName = "\u00a0" }), "contact.first_name is required"},
		"em space last name":  {with(func(d *ContactDetails) { d.LastName = "\u2003 " }), "contact.last_name is required"},
		"no last name":        {with(func(d *ContactDetails) { d.LastName = "" }), "contact.last_name is required"},
		"long first name":     {with(func(d *ContactDetails) { d.FirstName = strings.Repeat("é", 31) }), "contact.first_name is longer than Cvent accepts"},
		"long address":        {with(func(d *ContactDetails) { d.Address1 = strings.Repeat("a", 41) }), "contact.address1 is longer than Cvent accepts"},
		"long postal code":    {with(func(d *ContactDetails) { d.PostalCode = strings.Repeat("1", 26) }), "contact.postal_code is longer than Cvent accepts"},
		"line break":          {with(func(d *ContactDetails) { d.Address1 = "2 Elm St\nSuite 5" }), "contact.address1 must not contain control characters"},
		"trailing line break": {with(func(d *ContactDetails) { d.FirstName = "Janet\n" }), "contact.first_name must not contain control characters"},
		"leading tab":         {with(func(d *ContactDetails) { d.City = "\tAustin" }), "contact.city must not contain control characters"},
		"unknown country":     {with(func(d *ContactDetails) { d.CountryCode = "XX" }), "contact.country_code must be an ISO 3166-1 alpha-2 code"},
		"country name":        {with(func(d *ContactDetails) { d.CountryCode = "United States" }), "contact.country_code must be an ISO 3166-1 alpha-2 code"},
		"unknown state":       {with(func(d *ContactDetails) { d.RegionCode = "ZZ" }), "contact.region_code must be a US state code, with country_code US"},
		"region outside US":   {with(func(d *ContactDetails) { d.CountryCode = "CA" }), "contact.region_code must be a US state code, with country_code US"},
		"region, no country":  {with(func(d *ContactDetails) { d.CountryCode = "" }), "contact.region_code must be a US state code, with country_code US"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := CheckContact(tc.details)
			var invalid *InvalidRequestError
			require.ErrorAs(t, err, &invalid)
			assert.Equal(t, tc.message, invalid.Message, "the field is named, never its value")
		})
	}
}

func TestSubmittedContactDetailsCreateTheContact(t *testing.T) {
	h := newHarness(t)
	profiles := &fakeProfiles{profile: fullProfile}
	h.r.profiles = profiles
	req := h.request("key-1")
	d := submitted
	d.FirstName = " Janet "
	req.Contact = &d

	a, err := h.r.Register(context.Background(), who, req)

	require.NoError(t, err)
	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	require.Len(t, h.writer.contactCreates, 1)
	assert.Equal(t, cvent.NewContact{Email: email, SourceID: lfid, FirstName: "Janet", LastName: "Doe-Smith",
		Company: "Initech", Title: "Director", WorkAddress: cvent.Address{Address1: "2 Elm St", Address2: "Suite 5",
			City: "Austin", RegionCode: "TX", PostalCode: "73301", CountryCode: "US"}},
		h.writer.contactCreates[0], "the person's confirmed details, not the profile's")
	assert.Empty(t, profiles.reads, "the profile is not read when the person sent their details")
}

func TestSubmittedDetailsCanLeaveOptionalFieldsOut(t *testing.T) {
	h := newHarness(t)
	h.r.profiles = &fakeProfiles{profile: fullProfile}
	req := h.request("key-1")
	req.Contact = &ContactDetails{FirstName: "Janet", LastName: "Doe"}

	_, err := h.r.Register(context.Background(), who, req)

	require.NoError(t, err)
	require.Len(t, h.writer.contactCreates, 1)
	assert.Equal(t, cvent.NewContact{Email: email, SourceID: lfid, FirstName: "Janet", LastName: "Doe"},
		h.writer.contactCreates[0], "a field the person cleared is not filled back from the profile")
}

func TestInvalidContactDetailsStopBeforeAnythingIsRecorded(t *testing.T) {
	h := newHarness(t)
	req := h.request("key-1")
	req.Contact = &ContactDetails{FirstName: "Janet"}

	a, err := h.r.Register(context.Background(), who, req)

	var invalid *InvalidRequestError
	require.ErrorAs(t, err, &invalid)
	assert.Nil(t, a)
	assert.Zero(t, h.writer.calls.Load(), "nothing was sent to Cvent")

	// Nothing was recorded under the key, so a corrected submission is new
	// rather than a replay of a refused one.
	fixed := h.register(t, "key-1")
	assert.Equal(t, attempts.StateAwaitingConfirmation, fixed.State)
	assert.Len(t, h.writer.contactCreates, 1)
}

// prefilled is what the form shows for fullProfile.
var prefilled = ContactDetails{FirstName: "Jane", LastName: "Doe", Company: "Acme", JobTitle: "Engineer",
	Address1: "1 Main St", City: "Springfield", RegionCode: "CA", PostalCode: "90210", CountryCode: "US"}

// existing is a harness whose person has a named Cvent contact.
func existing(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.r.profiles = &fakeProfiles{profile: fullProfile}
	h.writer.contacts = []cvent.Contact{{ID: contactID, Email: email, SourceID: lfid, Named: true}}
	return h
}

func (h *harness) submit(t *testing.T, key string, d ContactDetails) *attempts.Attempt {
	t.Helper()
	req := h.request(key)
	req.Contact = &d
	a, err := h.r.Register(context.Background(), who, req)
	require.NoError(t, err)
	return a
}

func TestChangedDetailsUpdateTheExistingContact(t *testing.T) {
	h := existing(t)
	d := prefilled
	d.JobTitle, d.City = "Director", "Los Angeles"

	a := h.submit(t, "key-1", d)

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Equal(t, contactID, a.ContactID)
	assert.Empty(t, h.writer.contactCreates)
	assert.Equal(t, []cvent.ContactUpdate{{Title: "Director", WorkAddress: cvent.Address{Address1: "1 Main St",
		City: "Los Angeles", RegionCode: "CA", PostalCode: "90210", CountryCode: "US"}, ReplaceWorkAddress: true}},
		h.writer.contactUpdates, "only what the person changed, with the address written whole, as Cvent's may differ")
}

func TestUnchangedDetailsLeaveTheExistingContactAlone(t *testing.T) {
	h := existing(t)

	a := h.submit(t, "key-1", prefilled)

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Empty(t, h.writer.contactUpdates, "values from LFX never overwrite Cvent's")
}

func TestClearedDetailsAreNotClearedInCvent(t *testing.T) {
	h := existing(t)
	d := prefilled
	d.Company, d.Address1, d.JobTitle = "", "", "Director"

	h.submit(t, "key-1", d)

	assert.Equal(t, []cvent.ContactUpdate{{Title: "Director"}}, h.writer.contactUpdates)
}

func TestChangedAddressIsWrittenWhole(t *testing.T) {
	h := existing(t)
	d := prefilled
	d.CountryCode, d.RegionCode, d.City, d.PostalCode = "GB", "", "London", ""

	h.submit(t, "key-1", d)

	assert.Equal(t, []cvent.ContactUpdate{{WorkAddress: cvent.Address{Address1: "1 Main St", City: "London",
		CountryCode: "GB"}, ReplaceWorkAddress: true}}, h.writer.contactUpdates,
		"no part of Cvent's address, such as a region of the old country, is left behind")

	h = existing(t)
	h.r.profiles = &fakeProfiles{profile: profile.Profile{GivenName: "Jane", FamilyName: "Doe", Country: "United Kingdom"}}
	d = ContactDetails{FirstName: "Jane", LastName: "Doe", CountryCode: "GB", JobTitle: "Director"}
	h.submit(t, "key-1", d)
	assert.Equal(t, []cvent.ContactUpdate{{Title: "Director"}}, h.writer.contactUpdates,
		"an unchanged address is not written")
}

func TestClearedAddressLineDoesNotWriteTheAddress(t *testing.T) {
	h := existing(t)
	d := prefilled
	d.Address1, d.PostalCode = "", ""

	h.submit(t, "key-1", d)

	assert.Empty(t, h.writer.contactUpdates, "clearing is not a change to write")
}

func TestUnreadableProfileLeavesTheExistingContactAlone(t *testing.T) {
	h := existing(t)
	h.r.profiles = &fakeProfiles{err: profile.ErrUnavailable}

	a := h.submit(t, "key-1", submitted)

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State, "registration does not wait on the profile")
	assert.Empty(t, h.writer.contactUpdates, "without the prefill no change can be told")
}

func TestRefusedUpdateDoesNotBlockRegistration(t *testing.T) {
	refused := &cvent.Error{Reason: cvent.ReasonRejected, Status: 422}
	h := existing(t)
	h.writer.refuseUpdate = func(u cvent.ContactUpdate) error {
		if u.HasDetails() {
			return refused
		}
		return nil
	}
	d := prefilled
	d.FirstName, d.JobTitle = "Janet", strings.Repeat("x", 10)

	a := h.submit(t, "key-1", d)

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Equal(t, []cvent.ContactUpdate{{FirstName: "Janet"}}, h.writer.contactUpdates,
		"the names are written alone when the details are refused")

	h = existing(t)
	h.writer.refuseUpdate = func(cvent.ContactUpdate) error { return &cvent.Error{Reason: cvent.ReasonOutcomeUnknown} }
	a = h.submit(t, "key-1", d)
	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State, "an update is never required to register")
}

func TestSupersededAttemptDoesNotUpdateTheContact(t *testing.T) {
	h := existing(t)
	h.r.store = lostLease{h.store}
	d := prefilled
	d.JobTitle = "Director"

	a := h.submit(t, "key-1", d)

	assert.Equal(t, attempts.StateStarted, a.State, "the attempt is reported as it now is")
	assert.Empty(t, h.writer.contactUpdates, "a stale submission never overwrites newer edits")
	assert.Zero(t, h.writer.creates())
}

// supersededDuringProfileRead is the store with the attempt superseded while
// the profile was read.
type supersededDuringProfileRead struct {
	*attempts.Store
	profiles *fakeProfiles
}

func (s supersededDuringProfileRead) CheckLease(ctx context.Context, uid, token string) error {
	if len(s.profiles.reads) > 0 {
		return attempts.ErrLeaseLost
	}
	return s.Store.CheckLease(ctx, uid, token)
}

func TestAttemptSupersededDuringTheProfileReadDoesNotUpdateTheContact(t *testing.T) {
	h := existing(t)
	profiles := &fakeProfiles{profile: fullProfile}
	h.r.profiles = profiles
	h.r.store = supersededDuringProfileRead{Store: h.store, profiles: profiles}
	d := prefilled
	d.JobTitle = "Director"

	a := h.submit(t, "key-1", d)

	require.NotEmpty(t, profiles.reads)
	assert.Equal(t, attempts.StateStarted, a.State)
	assert.Empty(t, h.writer.contactUpdates, "the lease is checked after the profile read")
}

func TestContactUpdateEndsBeforeTheLease(t *testing.T) {
	h := existing(t)
	h.writer.refuseUpdate = func(u cvent.ContactUpdate) error {
		if u.HasDetails() {
			return &cvent.Error{Reason: cvent.ReasonRejected, Status: 422}
		}
		return nil
	}
	d := prefilled
	d.FirstName, d.JobTitle = "Janet", "Director"
	start := time.Now()

	h.submit(t, "key-1", d)

	require.Len(t, h.writer.updateDeadlines, 2, "the update, then the names alone")
	for _, deadline := range h.writer.updateDeadlines {
		assert.WithinRange(t, deadline, start.Add(attempts.DefaultLease-contactCreateMargin),
			time.Now().Add(attempts.DefaultLease-contactCreateMargin))
	}
}

func TestSubmittedNamesCompleteAnUnnamedContact(t *testing.T) {
	h := existing(t)
	h.writer.contacts[0].Named = false

	a := h.submit(t, "key-1", prefilled)

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Equal(t, contactID, a.ContactID)
	assert.Equal(t, []cvent.ContactUpdate{{FirstName: "Jane", LastName: "Doe"}}, h.writer.contactUpdates,
		"the names the person confirmed are written, though they match the profile")
}

func TestOnlyTheMissingNameIsWritten(t *testing.T) {
	for name, tc := range map[string]struct {
		hasFirst, hasLast bool
		want              cvent.ContactUpdate
	}{
		"last name missing":  {true, false, cvent.ContactUpdate{LastName: "Doe"}},
		"first name missing": {false, true, cvent.ContactUpdate{FirstName: "Jane"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := existing(t)
			c := &h.writer.contacts[0]
			c.Named, c.HasFirstName, c.HasLastName = false, tc.hasFirst, tc.hasLast

			a := h.submit(t, "key-1", prefilled)

			assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
			assert.Equal(t, []cvent.ContactUpdate{tc.want}, h.writer.contactUpdates,
				"the name Cvent holds is not overwritten")
		})
	}
}

func TestUnnamedContactThatCannotBeCompletedIsNotRegistered(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		code string
	}{
		"refused":     {&cvent.Error{Reason: cvent.ReasonRejected, Status: 400}, CodeContactIncomplete},
		"unavailable": {&cvent.Error{Reason: cvent.ReasonRateLimited, Status: 429}, CodeUpstreamUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			h := existing(t)
			h.writer.contacts[0].Named = false
			h.writer.refuseUpdate = func(cvent.ContactUpdate) error { return tc.err }

			a := h.submit(t, "key-1", prefilled)

			assert.Equal(t, attempts.StateRejected, a.State)
			assert.Equal(t, tc.code, a.ErrorCode)
			assert.Zero(t, h.writer.creates())
		})
	}
}

func TestContactUpdateLogsFieldsNeverValues(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	h := existing(t)
	d := prefilled
	d.JobTitle, d.PostalCode = "Chief Wizard", "73301"
	d.City = "Austin"

	h.submit(t, "key-1", d)

	require.Len(t, h.writer.contactUpdates, 1)
	assert.Contains(t, logs.String(), "fields=\"[job_title address1 address2 city region_code postal_code country_code]\"")
	for _, value := range []string{"Chief Wizard", "73301", "Austin", "1 Main St", "Jane"} {
		assert.NotContains(t, logs.String(), value)
	}
}

func TestSubmittedDetailsAreNeverLogged(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	h := newHarness(t)
	h.writer.refuseContact = func(c cvent.NewContact) error {
		if c.HasDetails() {
			return &cvent.Error{Reason: cvent.ReasonItemRejected, Status: 400}
		}
		return nil
	}
	req := h.request("key-1")
	req.Contact = &submitted
	a, err := h.r.Register(context.Background(), who, req)
	require.NoError(t, err)

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State, "refused details do not block the registration")
	require.Len(t, h.writer.contactCreates, 2)
	assert.Equal(t, cvent.NewContact{Email: email, SourceID: lfid, FirstName: "Janet", LastName: "Doe-Smith"},
		h.writer.contactCreates[1], "created again with the submitted names only")
	require.NotEmpty(t, logs.String())
	for _, value := range []string{"Janet", "Doe-Smith", "Initech", "Director", "2 Elm St", "Suite 5", "73301"} {
		assert.NotContains(t, logs.String(), value)
	}
}

func TestContactThisAttemptCreatedIsNotUpdated(t *testing.T) {
	h := newHarness(t)
	h.r.profiles = &fakeProfiles{profile: fullProfile}
	h.writer.createContactErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	h.writer.createdOnError = true

	a := h.submit(t, "key-1", submitted)

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Len(t, h.writer.contactCreates, 1)
	assert.Empty(t, h.writer.contactUpdates, "the contact found holds what the create sent")
}

// holding is a harness whose person's profile has names only, as LF's often
// do, and whose Cvent contact holds the details an earlier registration
// wrote.
func holding(t *testing.T, held cvent.Details) *harness {
	t.Helper()
	h := existing(t)
	h.r.profiles = &fakeProfiles{profile: profile.Profile{GivenName: "Jane", FamilyName: "Doe"}}
	h.writer.contacts[0].Details = held
	return h
}

// typedAgain is what the person types again into a form the profile left
// blank.
var typedAgain = ContactDetails{FirstName: "Jane", LastName: "Doe", Company: "Acme", JobTitle: "Director",
	Address1: "1 Main St", City: "Springfield", RegionCode: "CA", PostalCode: "90210", CountryCode: "US"}

// typedHeld is typedAgain as Cvent holds it.
var typedHeld = cvent.Details{FirstName: "Jane", LastName: "Doe", Company: "Acme", Title: "Director",
	WorkAddress: cvent.Address{Address1: "1 Main St", City: "Springfield", RegionCode: "CA", PostalCode: "90210",
		CountryCode: "US"}}

func TestDetailsCventHoldsAreNotWrittenAgain(t *testing.T) {
	h := holding(t, typedHeld)

	a := h.submit(t, "key-1", typedAgain)

	assert.Equal(t, attempts.StateAwaitingConfirmation, a.State)
	assert.Empty(t, h.writer.contactUpdates, "typed again as Cvent holds them: nothing to write")

	held := typedHeld
	held.Company, held.Title = " Acme ", "Director "
	held.WorkAddress.RegionCode, held.WorkAddress.CountryCode, held.WorkAddress.City = "ca", "us", " Springfield"
	h = holding(t, held)
	h.submit(t, "key-1", typedAgain)
	assert.Empty(t, h.writer.contactUpdates, "surrounding spaces, and the case of a region or country code, change nothing")
}

func TestOnlyWhatCventDoesNotHoldIsWritten(t *testing.T) {
	held := typedHeld
	held.Title = "Engineer"
	h := holding(t, held)

	h.submit(t, "key-1", typedAgain)

	assert.Equal(t, []cvent.ContactUpdate{{Title: "Director"}}, h.writer.contactUpdates,
		"the company and address Cvent holds are left out")

	held = typedHeld
	held.Company, held.Title = "Initech", ""
	h = holding(t, held)
	h.submit(t, "key-1", typedAgain)
	assert.Equal(t, []cvent.ContactUpdate{{Company: "Acme", Title: "Director"}}, h.writer.contactUpdates)
}

func TestAddressCventHoldsDifferentlyIsWrittenWhole(t *testing.T) {
	for name, change := range map[string]func(*cvent.Address){
		"another postal code":       func(a *cvent.Address) { a.PostalCode = "90211" },
		"a second line Cvent holds": func(a *cvent.Address) { a.Address2 = "Suite 5" },
		"no address":                func(a *cvent.Address) { *a = cvent.Address{} },
		"another region":            func(a *cvent.Address) { a.RegionCode = "NY" },
		"another country":           func(a *cvent.Address) { a.CountryCode = "GB" },
		"another first line":        func(a *cvent.Address) { a.Address1 = "2 Main St" },
		"another city":              func(a *cvent.Address) { a.City = "Shelbyville" },
		"no postal code":            func(a *cvent.Address) { a.PostalCode = "" },
	} {
		t.Run(name, func(t *testing.T) {
			held := typedHeld
			change(&held.WorkAddress)
			h := holding(t, held)

			h.submit(t, "key-1", typedAgain)

			assert.Equal(t, []cvent.ContactUpdate{{WorkAddress: cvent.Address{Address1: "1 Main St",
				City: "Springfield", RegionCode: "CA", PostalCode: "90210", CountryCode: "US"},
				ReplaceWorkAddress: true}}, h.writer.contactUpdates,
				"written whole as submitted, so no part Cvent holds is left behind")
		})
	}
}

func TestANameCventHoldsIsNotWrittenAgain(t *testing.T) {
	h := holding(t, typedHeld)
	h.r.profiles = &fakeProfiles{profile: profile.Profile{GivenName: "J", FamilyName: "D"}}

	h.submit(t, "key-1", typedAgain)

	assert.Empty(t, h.writer.contactUpdates, "names changed from the profile, but already Cvent's")

	h = holding(t, typedHeld)
	d := typedAgain
	d.FirstName = "Janet"
	h.submit(t, "key-1", d)
	assert.Equal(t, []cvent.ContactUpdate{{FirstName: "Janet"}}, h.writer.contactUpdates)
}
