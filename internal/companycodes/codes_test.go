// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/infrastructure/cvent"
)

const (
	event   = "lfx-event"
	cventID = "6b0e14bf-42c2-4621-a35c-9d0b3eeb8042"
	itemA   = "b293b391-7fa0-46b9-bd66-01d3e0b2814d"
	company = "0014100000Te2QKAAZ"
	other   = "0014100000Te2QLAAZ"
)

type fakeEvents struct{}

func (fakeEvents) ServedAs(key string) (string, bool) {
	switch key {
	case event, "slug-alias":
		return event, true
	}
	return "", false
}

func (fakeEvents) CventEventID(string) (string, bool) { return cventID, true }

// fakeCvent holds the discounts created, as Cvent would.
type fakeCvent struct {
	// timezone and status are the event's.
	timezone  string
	status    string
	endDate   string
	mu        sync.Mutex
	created   []cvent.NewDiscount
	states    []cvent.DiscountState
	lines     []cvent.DiscountedItem
	linked    []string
	createErr error
	raised    []cvent.NewDiscount
	raiseErr  error
	onRaise   func()
	extended  []cvent.NewDiscount
	extendErr error
	// lost makes a create with an unknown outcome still land.
	landed   bool
	linkErr  error
	eventErr error
	// onLink and onLines run while those calls are in flight.
	onLink, onLines, onStates func()
}

func (f *fakeCvent) CreateDiscount(_ context.Context, d cvent.NewDiscount) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, d)
	id := "00000000-0000-4000-8000-00000000000" + strconv.Itoa(len(f.created))
	if f.createErr == nil || f.landed {
		active := true
		f.states = append(f.states, cvent.DiscountState{ID: id, Code: strings.ToLower(d.Code), Active: &active})
	}
	if f.createErr != nil {
		return "", f.createErr
	}
	return id, nil
}

func (f *fakeCvent) RaiseDiscountCapacity(_ context.Context, _ string, d cvent.NewDiscount) error {
	f.raised = append(f.raised, d)
	if f.onRaise != nil {
		f.onRaise()
	}
	return f.raiseErr
}

func (f *fakeCvent) ExtendDiscountExpiry(_ context.Context, _ string, d cvent.NewDiscount) (*bool, error) {
	f.extended = append(f.extended, d)
	return nil, f.extendErr
}

func (f *fakeCvent) LinkDiscountItem(_ context.Context, _, _, item string) error {
	f.linked = append(f.linked, item)
	if f.onLink != nil {
		f.onLink()
	}
	return f.linkErr
}

func (f *fakeCvent) GetEvent(context.Context, string) (*cvent.Event, error) {
	if f.eventErr != nil {
		return nil, f.eventErr
	}
	return &cvent.Event{Timezone: f.timezone, Status: f.status, EndDate: f.endDate}, nil
}

func (f *fakeCvent) ListDiscountStates(context.Context, string) ([]cvent.DiscountState, error) {
	if f.onStates != nil {
		f.onStates()
	}
	return f.states, nil
}

func (f *fakeCvent) ListDiscountedItems(context.Context, string) ([]cvent.DiscountedItem, error) {
	if f.onLines != nil {
		f.onLines()
	}
	return f.lines, nil
}

func (f *fakeCvent) ListAdmissionItems(context.Context, string) ([]cvent.AdmissionItem, error) {
	return []cvent.AdmissionItem{{ID: itemA}}, nil
}

func (f *fakeCvent) ListFeeItems(context.Context, string) ([]cvent.FeeItem, error) {
	return []cvent.FeeItem{{Currency: "USD"}, {}}, nil
}

type fixture struct {
	codes *Codes
	cvent *fakeCvent
	kv    jetstream.KeyValue
	now   time.Time
	logs  *bytes.Buffer
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true,
		JetStream: true, StoreDir: t.TempDir()})
	require.NoError(t, err)
	go srv.Start()
	require.True(t, srv.ReadyForConnections(5*time.Second))
	t.Cleanup(srv.Shutdown)
	nc, err := nats.Connect(srv.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	require.NoError(t, err)
	kv, err := js.CreateOrUpdateKeyValue(context.Background(), jetstream.KeyValueConfig{Bucket: "codes"})
	require.NoError(t, err)
	store, err := Open(context.Background(), js, "codes", bytes.Repeat([]byte{7}, 32))
	require.NoError(t, err)

	f := &fixture{cvent: &fakeCvent{}, kv: kv, logs: &bytes.Buffer{},
		now: time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC)}
	f.codes = New(store, fakeEvents{}, f.cvent)
	f.codes.now = func() time.Time { return f.now }
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return f
}

func request(key string) Request {
	return Request{EventUID: event, IdempotencyKey: key, CreatedBy: "issuer-lfid", CompanyUID: company,
		CompanyName: "Example Corp", EventSlug: "summit", EventName: "Summit", Method: MethodPercent,
		Value: 100, Capacity: 5, ExpiresOn: "2027-03-31"}
}

func (f *fixture) create(t *testing.T, req Request) *Code {
	t.Helper()
	code, err := f.codes.Create(context.Background(), req)
	require.NoError(t, err)
	return code
}

// stored returns every value in the bucket.
func (f *fixture) stored(t *testing.T) string {
	t.Helper()
	lister, err := f.kv.ListKeys(context.Background())
	require.NoError(t, err)
	var all strings.Builder
	for key := range lister.Keys() {
		entry, err := f.kv.Get(context.Background(), key)
		require.NoError(t, err)
		all.WriteString(key + " " + string(entry.Value()) + "\n")
	}
	return all.String()
}

// noLeak checks the code is neither logged nor stored in the clear.
func (f *fixture) noLeak(t *testing.T, code string) {
	t.Helper()
	for name, sink := range map[string]string{"logs": f.logs.String(), "bucket": f.stored(t)} {
		assert.NotContains(t, strings.ToUpper(sink), code, name)
		assert.NotContains(t, strings.ToUpper(sink), code[len(codePrefix):], name)
	}
}

func TestCreatePercentAndAmountCodes(t *testing.T) {
	f := newFixture(t)

	percent := f.create(t, request("k1"))
	// The reveal route validates the uid as a UUID of a known version.
	assert.Regexp(t, "^[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-a[0-9a-f]{3}-[0-9a-f]{12}$", percent.UID)
	assert.Regexp(t, "^LFX-["+codeAlphabet+"]{14}$", percent.Code)
	assert.Equal(t, percent.Code[len(percent.Code)-4:], percent.CodeHint)
	assert.Empty(t, percent.Currency)
	assert.True(t, percent.Active)
	sent := f.cvent.created[0]
	assert.Equal(t, cvent.NewDiscount{EventID: cventID, Name: "LFX Example Corp " + percent.CodeHint, Code: percent.Code,
		Note: "Issued in LFX to Example Corp (" + company + ")", Kind: cvent.DiscountPercent, Value: 100, Capacity: 5,
		EffectiveTo: "2027-03-31"}, sent)
	assert.Empty(t, f.cvent.linked)

	req := request("k2")
	req.CompanyUID = other
	req.Method, req.Value, req.AdmissionItemIDs = MethodAmount, 25.5, []string{itemA}
	amount := f.create(t, req)
	assert.Equal(t, "USD", amount.Currency)
	assert.True(t, f.cvent.created[1].ForAgendaItems)
	assert.Equal(t, []string{itemA}, f.cvent.linked)
	assert.NotEqual(t, percent.Code, amount.Code)
	f.noLeak(t, percent.Code)
	f.noLeak(t, amount.Code)
}

func TestCreateRefusesWhatCannotBeACode(t *testing.T) {
	f := newFixture(t)
	for name, change := range map[string]func(*Request){
		"percent over 100": func(r *Request) { r.Value = 101 },
		"zero":             func(r *Request) { r.Value = 0 },
		"sub-cent":         func(r *Request) { r.Method, r.Value = MethodAmount, 1.001 },
		"no capacity":      func(r *Request) { r.Capacity = 0 },
		"past":             func(r *Request) { r.ExpiresOn = "2027-01-01" },
		"company uid":      func(r *Request) { r.CompanyUID = "team:events#member" },
		"unknown item":     func(r *Request) { r.AdmissionItemIDs = []string{cventID} },
		"control":          func(r *Request) { r.CompanyName = "a\nb" },
	} {
		req := request(name)
		change(&req)
		_, err := f.codes.Create(context.Background(), req)
		assert.ErrorIs(t, err, ErrInvalid, name)
	}
	req := request("k")
	req.EventUID = "another"
	_, err := f.codes.Create(context.Background(), req)
	assert.ErrorIs(t, err, ErrNotAvailable)
	assert.Empty(t, f.cvent.created, "nothing reached Cvent")
}

func TestAReplayReturnsTheSameCodeAndAnotherRequestConflicts(t *testing.T) {
	f := newFixture(t)
	first := f.create(t, request("k1"))

	again := f.create(t, request("k1"))
	assert.Equal(t, first.UID, again.UID)
	assert.Equal(t, first.Code, again.Code)

	changed := request("k1")
	changed.Capacity = 6
	_, err := f.codes.Create(context.Background(), changed)
	assert.ErrorIs(t, err, ErrConflict)
	assert.Len(t, f.cvent.created, 1)

	alias := request("k1")
	alias.EventUID = "slug-alias"
	assert.Equal(t, first.UID, f.create(t, alias).UID, "an alias is the same event")
}

func TestAnUnknownCreateIsMatchedByCodeAndNeverSentAgain(t *testing.T) {
	f := newFixture(t)
	f.cvent.createErr, f.cvent.landed = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}, true

	code := f.create(t, request("k1"))

	assert.Len(t, f.cvent.created, 1)
	assert.Equal(t, f.cvent.created[0].Code, code.Code)
	f.noLeak(t, code.Code)
}

func TestAnUnknownCreateCventDoesNotShowStaysPendingThenIsGivenUp(t *testing.T) {
	f := newFixture(t)
	f.cvent.createErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	ctx := context.Background()

	_, err := f.codes.Create(ctx, request("k1"))
	assert.ErrorIs(t, err, ErrUnavailable)
	_, err = f.codes.Create(ctx, request("k1"))
	assert.ErrorIs(t, err, ErrUnavailable)
	codes, err := f.codes.List(ctx, event)
	require.NoError(t, err)
	assert.Empty(t, codes, "a pending code is not listed")

	f.now = f.now.Add(giveUpAfter + time.Second)
	_, err = f.codes.Create(ctx, request("k1"))
	assert.ErrorIs(t, err, ErrUnavailable)
	assert.Contains(t, f.stored(t), `"state":"failed"`)
	assert.Len(t, f.cvent.created, 1, "never sent again")
}

func TestARefusedCreateFreesTheKey(t *testing.T) {
	for reason, want := range map[cvent.Reason]error{
		cvent.ReasonRejected:    ErrInvalid,
		cvent.ReasonForbidden:   ErrUnavailable,
		cvent.ReasonRateLimited: ErrUnavailable,
	} {
		t.Run(string(reason), func(t *testing.T) {
			f := newFixture(t)
			f.cvent.createErr = &cvent.Error{Reason: reason}
			_, err := f.codes.Create(context.Background(), request("k1"))
			assert.ErrorIs(t, err, want)

			f.cvent.createErr = nil
			f.create(t, request("k1"))
			assert.Len(t, f.cvent.created, 2)
		})
	}
}

func TestACodeIsNotReturnedUntilItsItemsAreLinked(t *testing.T) {
	f := newFixture(t)
	f.cvent.linkErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	req := request("k1")
	req.AdmissionItemIDs = []string{itemA}

	_, err := f.codes.Create(context.Background(), req)
	assert.ErrorIs(t, err, ErrUnavailable)

	f.cvent.linkErr = nil
	f.create(t, req)
	assert.Len(t, f.cvent.created, 1)
	assert.Equal(t, []string{itemA, itemA}, f.cvent.linked)
}

func TestAFinisherThatLosesTheRaceFollowsTheStoredState(t *testing.T) {
	for name, tc := range map[string]struct {
		state   string
		linkErr error
		want    error
	}{
		"ready elsewhere, refused here":   {stateReady, &cvent.Error{Reason: cvent.ReasonRejected}, nil},
		"given up elsewhere, linked here": {stateFailed, nil, ErrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			req := request("k1")
			req.AdmissionItemIDs = []string{itemA}
			key := f.codes.store.recordKey(event, f.codes.store.uid(event, req.CreatedBy, req.IdempotencyKey))
			f.cvent.linkErr = tc.linkErr
			f.cvent.onLink = func() {
				_, err := f.codes.store.update(context.Background(), key, func(r *record) bool {
					r.State = tc.state
					return true
				})
				require.NoError(t, err)
			}

			code, err := f.codes.Create(context.Background(), req)

			assert.ErrorIs(t, err, tc.want)
			assert.Equal(t, tc.want == nil, code != nil)
			r, _, err := f.codes.store.get(context.Background(), key)
			require.NoError(t, err)
			assert.Equal(t, tc.state, r.State)
		})
	}
}

func TestAStalePublisherLeavesANewerClaimAlone(t *testing.T) {
	f := newFixture(t)
	code := f.create(t, request("k1"))
	key := f.codes.store.recordKey(event, code.UID)
	newer := f.now.Add(time.Hour)
	p := NewPublisher(f.codes.store, func(ctx context.Context, _ string, _ types.IndexRequest) (types.Outcome, error) {
		// Another replica claims the record while this send is delayed.
		_, err := f.codes.store.update(ctx, key, func(r *record) bool { r.PublishLease = newer; return true })
		require.NoError(t, err)
		return types.Success, nil
	})
	p.now = func() time.Time { return f.now }

	require.NoError(t, p.PublishPending(context.Background()))

	r, _, err := f.codes.store.get(context.Background(), key)
	require.NoError(t, err)
	assert.True(t, r.PublishLease.Equal(newer))
	assert.Zero(t, r.Published)
}

func TestAnExpiredCodeIsMarkedInactiveWithoutCvent(t *testing.T) {
	f := newFixture(t)
	code := f.create(t, request("k1"))
	f.cvent.states, f.cvent.lines = nil, nil
	// Long past the days a code is still counted.
	f.now = time.Date(2027, 8, 1, 0, 0, 0, 0, time.UTC)

	require.NoError(t, f.codes.Count(context.Background()))

	r, _, err := f.codes.store.get(context.Background(), f.codes.store.recordKey(event, code.UID))
	require.NoError(t, err)
	assert.False(t, r.Active)
	assert.Equal(t, uint64(2), r.Revision, "published again")
}

func TestTheIssuerIsNotStored(t *testing.T) {
	f := newFixture(t)
	f.create(t, request("k1"))

	assert.NotContains(t, f.stored(t), "issuer-lfid")
	assert.Contains(t, f.stored(t), f.codes.store.sealer.Hash("created_by", "issuer-lfid"))
}

func TestACountThatLostItsLeaseSavesNothing(t *testing.T) {
	f := newFixture(t)
	code := f.create(t, request("k1"))
	f.cvent.lines = []cvent.DiscountedItem{{Active: true, Discounts: []cvent.ItemDiscount{{ID: f.cvent.states[0].ID}}}}
	f.cvent.onLines = func() {
		// The read outlasts the lease and another replica claims the event.
		later := f.now.Add(countLease + time.Second)
		claim, err := f.codes.store.claimCount(context.Background(), event, later, later.Add(countLease))
		require.NoError(t, err)
		require.NotNil(t, claim)
	}

	assert.Error(t, f.codes.Count(context.Background()))

	got, err := f.codes.Get(context.Background(), event, company, code.UID)
	require.NoError(t, err)
	assert.Zero(t, got.Used)
}

func TestAStaleLookupDoesNotGiveUpACodeFoundElsewhere(t *testing.T) {
	f := newFixture(t)
	f.cvent.createErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	req := request("k1")
	_, err := f.codes.Create(context.Background(), req)
	require.ErrorIs(t, err, ErrUnavailable)
	key := f.codes.store.recordKey(event, f.codes.store.uid(event, req.CreatedBy, req.IdempotencyKey))
	f.now = f.now.Add(giveUpAfter + time.Second)
	// Another request finds the code while this lookup, which misses it, is
	// in flight.
	f.cvent.onStates = func() {
		_, err := f.codes.store.update(context.Background(), key, func(r *record) bool {
			r.DiscountID = itemA
			return true
		})
		require.NoError(t, err)
	}

	_, err = f.codes.Create(context.Background(), req)

	require.ErrorIs(t, err, ErrUnavailable)
	r, _, err := f.codes.store.get(context.Background(), key)
	require.NoError(t, err)
	assert.Equal(t, statePending, r.State)
}

func TestExpiryFollowsTheEventsTimeZone(t *testing.T) {
	for zone, expired := range map[string]bool{"UTC": true, "Asia/Tokyo": true, "America/Los_Angeles": false} {
		t.Run(zone, func(t *testing.T) {
			f := newFixture(t)
			f.cvent.timezone = zone
			code := f.create(t, request("k1"))
			// The code's last day is March 31.
			f.now = time.Date(2027, 4, 1, 6, 0, 0, 0, time.UTC)

			got, err := f.codes.Get(context.Background(), event, company, code.UID)
			require.NoError(t, err)
			assert.Equal(t, !expired, got.Active)

			_, err = f.codes.Create(context.Background(), request("k2"))
			assert.Equal(t, expired, errors.Is(err, ErrInvalid))
		})
	}
}

func TestRevealIsForTheCodesCompanyOnly(t *testing.T) {
	f := newFixture(t)
	code := f.create(t, request("k1"))
	ctx := context.Background()

	got, err := f.codes.Get(ctx, event, company, code.UID)
	require.NoError(t, err)
	assert.Equal(t, code.Code, got.Code)

	_, err = f.codes.Get(ctx, event, other, code.UID)
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = f.codes.Get(ctx, event, company, itemA)
	assert.ErrorIs(t, err, ErrNotFound)

	listed, err := f.codes.List(ctx, "slug-alias")
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, code.Code, listed[0].Code)
}

func TestCountingUses(t *testing.T) {
	f := newFixture(t)
	code := f.create(t, request("k1"))
	id := f.cvent.states[0].ID
	line := func(active, deleted bool, discounts ...cvent.ItemDiscount) cvent.DiscountedItem {
		return cvent.DiscountedItem{Active: active, Deleted: deleted, Discounts: discounts}
	}
	byID, byCode := cvent.ItemDiscount{ID: id}, cvent.ItemDiscount{Code: strings.ToLower(code.Code)}
	f.cvent.lines = []cvent.DiscountedItem{
		line(true, false, byID),         // registered in LFX
		line(true, false, byCode),       // a guest's line, registered on Cvent
		line(true, false, byID, byCode), // one line, counted once
		line(false, false, byID),        // inactive
		line(true, true, byCode),        // deleted
		line(true, false, cvent.ItemDiscount{ID: itemA, Code: "OTHER"}),
	}
	five := 5
	f.cvent.states[0].Used = &five

	require.NoError(t, f.codes.Count(context.Background()))

	got, err := f.codes.Get(context.Background(), event, company, code.UID)
	require.NoError(t, err)
	assert.Equal(t, 3, got.Used)
	assert.Contains(t, f.logs.String(), "company code use counts differ")
	assert.Contains(t, f.logs.String(), `"counted":3,"cvent_used":5`)
	f.noLeak(t, code.Code)

	// Another replica does not count the event again within the interval.
	f.cvent.lines = nil
	require.NoError(t, f.codes.Count(context.Background()))
	got, _ = f.codes.Get(context.Background(), event, company, code.UID)
	assert.Equal(t, 3, got.Used)
}

func TestCountingFinishesAPendingCodeAndExpiresOne(t *testing.T) {
	f := newFixture(t)
	f.cvent.createErr = &cvent.Error{Reason: cvent.ReasonOutcomeUnknown}
	_, err := f.codes.Create(context.Background(), request("k1"))
	require.ErrorIs(t, err, ErrUnavailable)
	// Cvent shows it later.
	active := true
	f.cvent.states = []cvent.DiscountState{{ID: itemA, Code: f.cvent.created[0].Code, Active: &active}}

	require.NoError(t, f.codes.Count(context.Background()))
	codes, err := f.codes.List(context.Background(), event)
	require.NoError(t, err)
	require.Len(t, codes, 1)

	f.now = time.Date(2027, 4, 2, 0, 0, 0, 0, time.UTC)
	require.NoError(t, f.codes.Count(context.Background()))
	codes, err = f.codes.List(context.Background(), event)
	require.NoError(t, err)
	assert.False(t, codes[0].Active)
}

func TestPublishingSendsTheRecordWithoutTheCode(t *testing.T) {
	f := newFixture(t)
	code := f.create(t, request("k1"))
	var sent []types.IndexRequest
	outcome := types.Success
	p := NewPublisher(f.codes.store, func(_ context.Context, objectType string, req types.IndexRequest) (types.Outcome, error) {
		assert.Equal(t, "company_event_code", objectType)
		sent = append(sent, req)
		return outcome, nil
	})
	p.now = func() time.Time { return f.now }
	ctx := context.Background()

	require.NoError(t, p.PublishPending(ctx))
	require.NoError(t, p.PublishPending(ctx))
	require.Len(t, sent, 1, "published once")

	req := sent[0]
	assert.Empty(t, req.FGA, "member-service owns b2b_org")
	cfg := req.IndexingConfig
	assert.False(t, *cfg.Public)
	assert.Equal(t, "b2b_org:"+company, cfg.AccessCheckObject)
	assert.Equal(t, "auditor", cfg.AccessCheckRelation)
	assert.Equal(t, "b2b_org:"+company, cfg.HistoryCheckObject)
	assert.Equal(t, "auditor", cfg.HistoryCheckRelation)
	assert.Equal(t, []string{"b2b_org:" + company}, cfg.ParentRefs)
	assert.Equal(t, []string{"b2b_org_uid:" + company, "event_uid:" + event}, cfg.Tags)
	assert.EqualValues(t, "created", req.Action)
	wire, err := json.Marshal(req)
	require.NoError(t, err)
	assert.NotContains(t, string(wire), code.Code)
	assert.NotContains(t, string(wire), code.Code[len(codePrefix):])
	assert.NotContains(t, string(wire), "issuer-lfid")

	// A change is published again; one the indexer could not apply waits for
	// its claim to expire.
	id := f.cvent.states[0].ID
	f.cvent.lines = []cvent.DiscountedItem{{Active: true, Discounts: []cvent.ItemDiscount{{ID: id}}}}
	require.NoError(t, f.codes.Count(ctx))
	outcome = types.Retry
	require.NoError(t, p.PublishPending(ctx))
	require.NoError(t, p.PublishPending(ctx))
	require.Len(t, sent, 2)
	assert.EqualValues(t, "updated", sent[1].Action)
	outcome = types.Success
	f.now = f.now.Add(publishLease + time.Second)
	require.NoError(t, p.PublishPending(ctx))
	require.Len(t, sent, 3)
	assert.Equal(t, 1, sent[2].Data.(map[string]any)["used"])
	f.noLeak(t, code.Code)
}

// noEvents names no event as configured.
type noEvents struct{ fakeEvents }

func (noEvents) ServedAs(string) (string, bool) { return "", false }

// Codes of an event no longer issued for that cannot be opened are left out of
// its list, which still answers (lfx-self-serve#7893).
func TestAListLeavesOutACodeItCannotOpen(t *testing.T) {
	f := newFixture(t)
	code := f.create(t, request("k1"))
	_, err := f.codes.store.update(context.Background(), f.codes.store.recordKey(event, code.UID), func(r *record) bool {
		r.Code = "not sealed"
		return true
	})
	require.NoError(t, err)

	codes, err := New(f.codes.store, noEvents{}, f.cvent).List(context.Background(), event)
	require.NoError(t, err)
	assert.Empty(t, codes)
	assert.Contains(t, f.logs.String(), "company code cannot be opened")
}

func TestANotFoundSaysWhy(t *testing.T) {
	f := newFixture(t)

	_, err := f.codes.Get(context.Background(), event, company, "00000000-0000-4000-8000-000000000001")
	assert.ErrorIs(t, err, ErrNotFound)
	assert.Contains(t, f.logs.String(), `"reason":"no record"`)

	_, err = New(f.codes.store, noEvents{}, f.cvent).List(context.Background(), "another")
	assert.ErrorIs(t, err, ErrNotAvailable)
	assert.Contains(t, f.logs.String(), "codes are not issued for the event and it has none")
}
