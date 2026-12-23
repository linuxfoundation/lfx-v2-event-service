// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package indexing publishes registrations to the LFX index and their access
// to FGA (#12), through the indexer's request/reply subject, which applies
// both together and says whether they landed.
package indexing

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/attempts"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

const (
	// ObjectType is the index and FGA type of a registration, defined in
	// the platform's OpenFGA model (lfx-v2-helm).
	ObjectType = "event_registration"
	// eventType is the FGA type of the event a registration references.
	eventType = "event"
	// viewerRelation is the relation an index read checks: the registrant
	// only.
	viewerRelation = "viewer"
	ownerRelation  = "owner"
	eventRelation  = "event"
	// authorization identifies the service to the indexer, which does not
	// validate it on unversioned messages.
	authorization = "Bearer lfx-v2-event-service"
	// Authorization is that header value, for the service's other publisher.
	Authorization = authorization

	// RequestTimeout is how long a request waits for the indexer's reply. It
	// must outlast the indexer's own timeout (48.2 s by default), or a
	// request still being applied is taken as lost, and within
	// attempts.PublishLease, so one replica's write cannot land after
	// another's.
	RequestTimeout = 50 * time.Second
	// Interval is how often the attempts left to publish are looked at.
	Interval = 30 * time.Second
	// maxRetries requests in a row that the indexer asked to retry end a
	// run: it is unavailable, and the next run tries again.
	maxRetries = 3
)

// MetricPublications counts publications by operation (update, delete) and
// outcome (published, retried, dropped).
const MetricPublications = "registration.publications"

// Store is the attempt store's publication bookkeeping.
type Store interface {
	ToPublish(ctx context.Context) ([]string, error)
	ClaimPublication(ctx context.Context, uid string) (*attempts.Publication, bool, error)
	DueUnpublications(ctx context.Context) ([]string, error)
	ClaimUnpublication(ctx context.Context, uid string) (uint64, bool, error)
	UnpublishDone(ctx context.Context, uid string, claim uint64) error
}

// Sender sends one request to the indexer and classifies its reply.
type Sender func(ctx context.Context, objectType string, req types.IndexRequest) (types.Outcome, error)

// NATSSender sends requests on lfx.indexer.index.<type> over nc.
func NATSSender(nc *nats.Conn) Sender {
	return func(ctx context.Context, objectType string, req types.IndexRequest) (types.Outcome, error) {
		return types.SendIndexRequest(ctx, nc, objectType, req, RequestTimeout)
	}
}

// Publisher publishes the registrations the store marks.
type Publisher struct {
	store        Store
	send         Sender
	publications metric.Int64Counter
}

// Option configures a Publisher.
type Option func(*Publisher)

// WithMeterProvider sends the publisher's metrics to mp instead of the
// global provider.
func WithMeterProvider(mp metric.MeterProvider) Option {
	return func(p *Publisher) { p.publications = counter(mp) }
}

func counter(mp metric.MeterProvider) metric.Int64Counter {
	// Creation only fails on an invalid name, which this constant is not.
	c, _ := mp.Meter("github.com/linuxfoundation/lfx-v2-event-service/indexing").Int64Counter(MetricPublications,
		metric.WithDescription("Registration publications to the index and FGA, by operation and outcome. Alert on dropped."))
	return c
}

// New returns a publisher.
func New(store Store, send Sender, opts ...Option) *Publisher {
	p := &Publisher{store: store, send: send, publications: counter(otel.GetMeterProvider())}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// Run publishes every Interval until ctx ends. Every replica may run it: a
// publication is claimed by one.
func (p *Publisher) Run(ctx context.Context) {
	ticker := time.NewTicker(Interval)
	defer ticker.Stop()
	for {
		if err := p.PublishPending(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "registration publication incomplete", log.ErrKey, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// PublishPending publishes the attempts marked for publication, then deletes
// those marked for deletion. Publication stops after maxRetries requests in a
// row the indexer could not apply, and deletion likewise; the next run tries
// again. An attempt that cannot be claimed, such as one whose record cannot
// be read, is reported and does not hold up the others.
func (p *Publisher) PublishPending(ctx context.Context) error {
	return errors.Join(p.publishDue(ctx), p.unpublishDue(ctx))
}

func (p *Publisher) publishDue(ctx context.Context) error {
	uids, err := p.store.ToPublish(ctx)
	if err != nil {
		return err
	}
	var errs []error
	retries := 0
	for _, uid := range uids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		pub, ok, err := p.store.ClaimPublication(ctx, uid)
		if errors.Is(err, attempts.ErrPublishInFlight) || (err == nil && !ok) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if p.publish(ctx, pub) == types.Retry {
			if retries++; retries >= maxRetries {
				return errors.Join(append(errs,
					errors.New("indexer unavailable; publication paused until the next run"))...)
			}
			continue
		}
		retries = 0
	}
	return errors.Join(errs...)
}

// publish sends the claimed state and records the outcome.
func (p *Publisher) publish(ctx context.Context, pub *attempts.Publication) types.Outcome {
	a := pub.Attempt
	logger := slog.With("registration_uid", a.UID, "event_uid", a.EventUID, "state", a.State)
	outcome, err := p.sendRequest(ctx, updateRequest(a, pub.Published == ""))
	// The claim's bookkeeping outlives a shutdown that cut the request short.
	bctx := context.WithoutCancel(ctx)
	switch outcome {
	case types.Success:
		if err := pub.Done(bctx); err != nil {
			// The claim expires and the same state is published again.
			logger.WarnContext(ctx, "registration published but not recorded", log.ErrKey, err)
		} else {
			logger.InfoContext(ctx, "registration published")
		}
		p.count(ctx, "update", "published")
	case types.Drop:
		// Invalid, and invalid again on every retry: recorded as published
		// so it is not resent until the attempt changes.
		_ = pub.Done(bctx)
		logger.ErrorContext(ctx, "registration publication rejected by the indexer", log.ErrKey, err)
		p.count(ctx, "update", "dropped")
	default:
		// The request may still be applied, so the claim is kept until it
		// expires: a later state sent sooner could land first and be
		// overwritten.
		logger.WarnContext(ctx, "registration publication not applied; retrying later", log.ErrKey, err)
		p.count(ctx, "update", "retried")
	}
	return outcome
}

// unpublishDue deletes the documents and access of purged or erased
// registrations. One not applied is sent again once its claim expires.
func (p *Publisher) unpublishDue(ctx context.Context) error {
	uids, listErr := p.store.DueUnpublications(ctx)
	errs := []error{listErr}
	retries := 0
	for _, uid := range uids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Claimed just before it is sent, so the claim covers the request.
		claim, ok, err := p.store.ClaimUnpublication(ctx, uid)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !ok {
			continue
		}
		logger := slog.With("registration_uid", uid)
		outcome, err := p.sendRequest(ctx, deleteRequest(uid))
		switch outcome {
		case types.Success:
			p.count(ctx, "delete", "published")
			if err := p.store.UnpublishDone(context.WithoutCancel(ctx), uid, claim); err != nil {
				logger.WarnContext(ctx, "registration deletion not recorded", log.ErrKey, err)
			}
			retries = 0
		case types.Drop:
			// The registration is gone and cannot change, so the deletion
			// is kept and sent again once its claim expires, until the
			// indexer applies it.
			logger.ErrorContext(ctx, "registration deletion rejected by the indexer; retrying later", log.ErrKey, err)
			p.count(ctx, "delete", "dropped")
			retries = 0
		default:
			logger.WarnContext(ctx, "registration deletion not applied; retrying later", log.ErrKey, err)
			p.count(ctx, "delete", "retried")
			if retries++; retries >= maxRetries {
				return errors.Join(append(errs,
					errors.New("indexer unavailable; deletion paused until the next run"))...)
			}
		}
	}
	return errors.Join(errs...)
}

// sendRequest sends req; success with an error is not trusted, and retried.
func (p *Publisher) sendRequest(ctx context.Context, req types.IndexRequest) (types.Outcome, error) {
	outcome, err := p.send(ctx, ObjectType, req)
	if outcome == types.Success && err != nil {
		return types.Retry, err
	}
	return outcome, err
}

// document is what the index holds of a registration: no answers, contact
// details, Cvent IDs or confirmation number.
func document(a *attempts.Attempt) map[string]any {
	return map[string]any{
		"uid":                  a.UID,
		"event_uid":            a.EventUID,
		"state":                string(a.State),
		"registration_type_id": a.RegistrationTypeID,
		"admission_item_id":    a.AdmissionItemID,
		"created_at":           a.CreatedAt.UTC().Format(time.RFC3339),
		"updated_at":           a.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

// updateRequest indexes the registration, readable by its registrant only,
// and writes its access: the registrant as owner, and its event.
func updateRequest(a *attempts.Attempt, created bool) types.IndexRequest {
	action := constants.ActionUpdated
	if created {
		action = constants.ActionCreated
	}
	public := false
	object := ObjectType + ":" + a.UID
	fga, _ := json.Marshal(types.FGAOperation{
		ObjectType: ObjectType,
		Operation:  types.FGAOperationUpdateAccess,
		Data: types.FGAAccessData{
			UID:        a.UID,
			Relations:  map[string][]string{ownerRelation: {a.Principal}},
			References: map[string][]string{eventRelation: {a.EventUID}},
		},
	})
	return types.IndexRequest{
		IndexerMessageEnvelope: types.IndexerMessageEnvelope{
			Action:  action,
			Headers: map[string]string{"authorization": authorization},
			Data:    document(a),
			IndexingConfig: &types.IndexingConfig{
				ObjectID:             a.UID,
				Public:               &public,
				AccessCheckObject:    object,
				AccessCheckRelation:  viewerRelation,
				HistoryCheckObject:   object,
				HistoryCheckRelation: viewerRelation,
				ParentRefs:           []string{eventType + ":" + a.EventUID},
				Tags:                 []string{"event_uid:" + a.EventUID},
			},
		},
		FGA: fga,
	}
}

// deleteRequest deletes the registration's document and access.
func deleteRequest(uid string) types.IndexRequest {
	fga, _ := json.Marshal(types.FGAOperation{
		ObjectType: ObjectType,
		Operation:  types.FGAOperationDeleteAccess,
		Data:       types.FGADeleteData{UID: uid},
	})
	return types.IndexRequest{
		IndexerMessageEnvelope: types.IndexerMessageEnvelope{
			Action:  constants.ActionDeleted,
			Headers: map[string]string{"authorization": authorization},
			Data:    uid,
		},
		FGA: fga,
	}
}

func (p *Publisher) count(ctx context.Context, operation, outcome string) {
	p.publications.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", operation),
		attribute.String("outcome", outcome)))
}
