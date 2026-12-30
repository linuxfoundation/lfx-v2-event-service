// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/config"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/project"
)

const (
	publicType    = "50221cf5-5496-4c34-9ec0-3b52b1bf1204"
	publicSponsor = "d72be681-6c46-43f9-92c2-523a71656f46"
	publicItem    = "b293b391-7fa0-46b9-bd66-01d3e0b2814d"
	publicProject = "451efe4e-9322-4b58-97f5-c8e57b5b99f4"
)

// publicReader answers the three reads, counting every call.
type publicReader struct {
	event  cvent.Event
	types  []cvent.RegistrationType
	fees   []cvent.FeeItem
	err    error
	feeErr error
	calls  int
}

func (f *publicReader) GetEvent(context.Context, string) (*cvent.Event, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	e := f.event
	return &e, nil
}

func (f *publicReader) ListRegistrationTypes(context.Context, string) ([]cvent.RegistrationType, error) {
	f.calls++
	return f.types, nil
}

func (f *publicReader) ListFeeItems(context.Context, string) ([]cvent.FeeItem, error) {
	f.calls++
	return f.fees, f.feeErr
}

type hostReader struct{ ok bool }

func (h hostReader) Host(context.Context, string) (project.Host, bool) {
	return project.Host{Name: "Test Project"}, h.ok
}

func fee(amount float64, currency string, types ...string) cvent.FeeItem {
	active := true
	return cvent.FeeItem{Amount: amount, Currency: currency, ProductID: publicItem, Active: &active, RegistrationTypeIDs: types}
}

func fullReader() *publicReader {
	return &publicReader{
		event: cvent.Event{Name: "Event", StartDate: "s", EndDate: "e", Timezone: "UTC", Status: "Active",
			Description:        "<p>Hello &amp; welcome</p><script>alert(1)</script><ul><li>One</li></ul>",
			RegistrationCloses: "c", SummaryURL: "https://web.cvent.com/event/x/summary",
			Venue: cvent.Venue{Name: "Hall", Address1: "1 Main St", City: "Oslo", PostalCode: "0150", Country: "Norway"}},
		types: []cvent.RegistrationType{{ID: publicType, OpenForRegistration: true},
			{ID: publicSponsor, OpenForRegistration: true}},
		fees: []cvent.FeeItem{fee(0, "USD"), fee(10, "USD", publicSponsor)},
	}
}

func publicResolver(t *testing.T, reader PublicReader, hosts HostReader, extra string) (*Resolver, *time.Time) {
	t.Helper()
	tickets := `"tickets": [
		{"registration_type_id": "` + publicType + `", "admission_item_id": "` + publicItem + `", "eligibility": "public"},
		{"registration_type_id": "` + publicSponsor + `", "admission_item_id": "` + publicItem + `", "eligibility": "public",
		 "registration_url": "https://register.linuxfoundation.org/d/5czt8h/4W"}]`
	regs, err := config.ParseRegistrations(true, `{
		"event": {"enabled": true, "cvent_event_id": "`+resolveA+`", "project_uid": "`+publicProject+`", "questions": {}, `+tickets+extra+`},
		"slug": {"enabled": true, "cvent_event_id": "`+resolveA+`", "alias_of": "event", "questions": {}, `+tickets+extra+`}
	}`)
	require.NoError(t, err)
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	r := NewResolver(regs, nil).ReadPublicWith(reader, hosts)
	r.now = func() time.Time { return now }
	return r, &now
}

func TestPublicEventIsServedFromTheCache(t *testing.T) {
	reader := fullReader()
	r, now := publicResolver(t, reader, hostReader{ok: true}, "")
	_, err := r.Public("slug")
	assert.ErrorIs(t, err, ErrPublicNotRead)
	assert.Zero(t, reader.calls, "a request never calls Cvent")

	r.refreshPublic(context.Background())
	assert.Equal(t, 3, reader.calls, "one read for the event and its alias")
	got, err := r.Public("slug")
	require.NoError(t, err)
	assert.Equal(t, PublicEvent{Name: "Event", Start: "s", End: "e", Timezone: "UTC", City: "Oslo", Country: "Norway",
		VenueName: "Hall", VenueAddress: "1 Main St, Oslo, 0150, Norway", Description: "Hello & welcome\n\nOne",
		RegistrationCloses: "c", WebsiteURL: "https://web.cvent.com/event/x/summary",
		Price: &Fee{AmountMinor: 0, Currency: "USD"}, Host: &project.Host{Name: "Test Project"}}, got)
	assert.Equal(t, 3, reader.calls)

	*now = now.Add(publicTTL - time.Second)
	r.refreshPublic(context.Background())
	assert.Equal(t, 3, reader.calls, "not due")
	*now = now.Add(time.Second)
	r.refreshPublic(context.Background())
	assert.Equal(t, 6, reader.calls)
}

func TestPublicEventOmitsWhatCventDoesNotGive(t *testing.T) {
	reader := &publicReader{event: cvent.Event{Name: "Event", Status: "Active",
		SummaryURL: "http://insecure.example", Venue: cvent.Venue{City: "Oslo"}}}
	r, _ := publicResolver(t, reader, hostReader{ok: false}, "")
	r.refreshPublic(context.Background())
	got, err := r.Public("event")
	require.NoError(t, err)
	assert.Equal(t, PublicEvent{Name: "Event", City: "Oslo"}, got, "no price without an open type, no private host")
}

func TestPublicEventNotServed(t *testing.T) {
	for name, extra := range map[string]string{"restricted": `, "restricted": true`} {
		t.Run(name, func(t *testing.T) {
			reader := fullReader()
			r, _ := publicResolver(t, reader, nil, extra)
			r.refreshPublic(context.Background())
			_, err := r.Public("slug")
			assert.ErrorIs(t, err, ErrEventNotServed)
			assert.Zero(t, reader.calls)
		})
	}
	t.Run("disabled", func(t *testing.T) {
		regs, err := config.ParseRegistrations(true, `{"off": {"enabled": false, "cvent_event_id": "`+resolveA+`"}}`)
		require.NoError(t, err)
		_, err = NewResolver(regs, nil).Public("off")
		assert.ErrorIs(t, err, ErrEventNotServed)
	})
	t.Run("unknown", func(t *testing.T) {
		r, _ := publicResolver(t, fullReader(), nil, "")
		_, err := r.Public("nope")
		assert.ErrorIs(t, err, ErrEventNotServed)
	})
	t.Run("cancelled, then gone from cvent", func(t *testing.T) {
		reader := fullReader()
		r, now := publicResolver(t, reader, nil, "")
		r.refreshPublic(context.Background())
		reader.event.Status = "Cancelled"
		*now = now.Add(publicTTL)
		r.refreshPublic(context.Background())
		_, err := r.Public("slug")
		assert.ErrorIs(t, err, ErrEventNotServed)
	})
}

func TestPublicEventKeepsContentThroughFailures(t *testing.T) {
	reader := fullReader()
	r, now := publicResolver(t, reader, nil, "")
	r.refreshPublic(context.Background())
	reader.err = errors.New("cvent is down")
	*now = now.Add(publicTTL)
	r.refreshPublic(context.Background())
	got, err := r.Public("slug")
	require.NoError(t, err)
	assert.Equal(t, "Event", got.Name)
}

func TestPublicPrice(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*publicReader)
		want   *Fee
	}{
		"free beside paid":    {func(*publicReader) {}, &Fee{AmountMinor: 0, Currency: "USD"}},
		"only the paid open":  {func(f *publicReader) { f.types[0].OpenForRegistration = false }, &Fee{AmountMinor: 1000, Currency: "USD"}},
		"none open":           {func(f *publicReader) { f.types = nil }, nil},
		"a price unknown":     {func(f *publicReader) { f.fees = []cvent.FeeItem{fee(10, "USD", publicSponsor)} }, nil},
		"two currencies":      {func(f *publicReader) { f.fees = []cvent.FeeItem{fee(0, "EUR"), fee(10, "USD", publicSponsor)} }, nil},
		"fees cannot be read": {func(f *publicReader) { f.feeErr = errors.New("denied") }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			reader := fullReader()
			tc.change(reader)
			r, _ := publicResolver(t, reader, nil, "")
			r.refreshPublic(context.Background())
			got, err := r.Public("slug")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Price)
		})
	}
}

// A Cvent outage does not keep a host that is no longer public, and content
// is not served for ever.
func TestPublicEventThroughALongOutage(t *testing.T) {
	reader := fullReader()
	hosts := &switchHost{ok: true}
	r, now := publicResolver(t, reader, hosts, "")
	r.refreshPublic(context.Background())
	reader.err, hosts.ok = errors.New("cvent is down"), false
	*now = now.Add(publicTTL)
	r.refreshPublic(context.Background())
	got, err := r.Public("slug")
	require.NoError(t, err)
	assert.Nil(t, got.Host)
	assert.NotNil(t, got.Price)

	*now = now.Add(publicMaxAge)
	_, err = r.Public("slug")
	assert.ErrorIs(t, err, ErrPublicNotRead)
}

func TestPublicPriceFailureKeepsThePriceReadBefore(t *testing.T) {
	reader := fullReader()
	r, now := publicResolver(t, reader, nil, "")
	r.refreshPublic(context.Background())
	reader.feeErr = &cvent.Error{Reason: cvent.ReasonForbidden}
	*now = now.Add(publicTTL)
	r.refreshPublic(context.Background())
	got, err := r.Public("slug")
	require.NoError(t, err)
	assert.Equal(t, &Fee{Currency: "USD"}, got.Price)

	calls := reader.calls
	*now = now.Add(linkCodeRetry)
	r.refreshPublic(context.Background())
	assert.Equal(t, calls, reader.calls, "a refusal is not asked again every minute")

	*now = now.Add(publicMaxAge)
	r.refreshPublic(context.Background())
	got, err = r.Public("slug")
	require.NoError(t, err, "the event itself is still read")
	assert.Nil(t, got.Price, "a price not read for a day is not shown")
}

func TestPublicFailedReadsBackOff(t *testing.T) {
	reader := fullReader()
	reader.err = errors.New("cvent is down")
	r, now := publicResolver(t, reader, nil, "")
	r.refreshPublic(context.Background())
	for _, wait := range []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, publicTTL, publicTTL} {
		calls := reader.calls
		*now = now.Add(wait - time.Second)
		r.refreshPublic(context.Background())
		assert.Equal(t, calls, reader.calls, "not due before %s", wait)
		*now = now.Add(time.Second)
		r.refreshPublic(context.Background())
		assert.Equal(t, calls+1, reader.calls, "due after %s", wait)
	}
}

func TestDescriptionIsNotKeptWithTheFormRead(t *testing.T) {
	event := &cvent.Event{ID: resolveA, Description: "<p>long</p>"}
	raw, err := encodeForm(&cventData{event: event})
	require.NoError(t, err)
	kept, err := decodeForm(raw)
	require.NoError(t, err)
	assert.Empty(t, kept.event.Description)
	assert.NotEmpty(t, event.Description, "the read itself is unchanged")
}

type switchHost struct{ ok bool }

func (h *switchHost) Host(context.Context, string) (project.Host, bool) {
	return project.Host{Name: "Test Project"}, h.ok
}
