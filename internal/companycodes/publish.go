// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package companycodes

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-indexer-service/pkg/types"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/linuxfoundation/lfx-v2-event-service/internal/indexing"
	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

const (
	// ObjectType is the index type of a company code. It has no FGA type: its
	// documents are read by the company's auditors, writers included.
	ObjectType  = "company_event_code"
	companyType = "b2b_org"
	// companyRelation is who reads a code's record in the index: the company's
	// admins and admin viewers, who read its share history (#168).
	companyRelation = "auditor"

	// PublishInterval is how often the records left to publish are looked at.
	PublishInterval = 30 * time.Second
	// publishLease holds a record for the replica publishing it, and outlasts
	// the request, so one replica's write cannot land after another's.
	publishLease = indexing.RequestTimeout + 10*time.Second
	// maxRetries requests in a row the indexer asked to retry end a run.
	maxRetries = 3
)

// MetricPublications counts company code publications by outcome (published,
// retried, dropped).
const MetricPublications = "company_codes.publications"

// Publisher publishes company codes to the index, without their codes. It
// sends no FGA message: the company's access is another service's.
type Publisher struct {
	store        *Store
	send         indexing.Sender
	now          func() time.Time
	publications metric.Int64Counter
}

// NewPublisher returns a publisher of the store's records.
func NewPublisher(store *Store, send indexing.Sender) *Publisher {
	// Creation only fails on an invalid name, which this constant is not.
	c, _ := otel.GetMeterProvider().Meter("github.com/linuxfoundation/lfx-v2-event-service/companycodes").
		Int64Counter(MetricPublications, metric.WithDescription("Company code publications to the index, by outcome. Alert on dropped."))
	return &Publisher{store: store, send: send, now: time.Now, publications: c}
}

// Run publishes every PublishInterval until ctx ends. Every replica may run
// it: a publication is claimed by one.
func (p *Publisher) Run(ctx context.Context) {
	ticker := time.NewTicker(PublishInterval)
	defer ticker.Stop()
	for {
		if err := p.PublishPending(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "company code publication incomplete", log.ErrKey, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// PublishPending publishes the ready records changed since they were last
// published.
func (p *Publisher) PublishPending(ctx context.Context) error {
	records, err := p.store.records(ctx, recordPrefix)
	if err != nil {
		return err
	}
	var errs []error
	retries := 0
	for _, r := range records {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if r.State != stateReady || r.Revision <= r.Published || r.PublishLease.After(p.now()) {
			continue
		}
		key := p.store.recordKey(r.EventUID, r.UID)
		claimed := false
		current, err := p.store.update(ctx, key, func(current *record) bool {
			claimed = current.Revision > current.Published && !current.PublishLease.After(p.now())
			if claimed {
				current.PublishLease = p.now().Add(publishLease).UTC()
			}
			return claimed
		})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !claimed {
			continue
		}
		if p.publish(ctx, key, current) != types.Retry {
			retries = 0
			continue
		}
		if retries++; retries >= maxRetries {
			return errors.Join(append(errs, errors.New("indexer unavailable; publication paused until the next run"))...)
		}
	}
	return errors.Join(errs...)
}

func (p *Publisher) publish(ctx context.Context, key string, r *record) types.Outcome {
	logger := slog.With("code_uid", r.UID, "event_uid", r.EventUID)
	outcome, err := p.send(ctx, ObjectType, indexRequest(r))
	if outcome == types.Success && err != nil {
		outcome = types.Retry
	}
	name := "published"
	switch outcome {
	case types.Success:
	case types.Drop:
		// Invalid again on every retry: recorded as published until the
		// record changes.
		logger.ErrorContext(ctx, "company code publication rejected by the indexer", log.ErrKey, err)
		name = "dropped"
	default:
		// The claim is kept until it expires, since the request may still be
		// applied.
		logger.WarnContext(ctx, "company code publication not applied; retrying later", log.ErrKey, err)
		p.publications.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", "retried")))
		return types.Retry
	}
	revision, lease := r.Revision, r.PublishLease
	if _, err := p.store.update(context.WithoutCancel(ctx), key, func(current *record) bool {
		// Past its lease this send may have been taken over by another
		// replica, whose claim and marks are left alone.
		if !current.PublishLease.Equal(lease) {
			return false
		}
		current.Published, current.PublishLease = revision, time.Time{}
		return true
	}); err != nil {
		logger.WarnContext(ctx, "company code published but not recorded", log.ErrKey, err)
	}
	p.publications.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", name)))
	return outcome
}

// document is what the index holds of a code: never the code.
func document(r *record) map[string]any {
	return map[string]any{
		"uid":          r.UID,
		"event_uid":    r.EventUID,
		"event_slug":   r.EventSlug,
		"event_name":   r.EventName,
		"company_uid":  r.CompanyUID,
		"company_name": r.CompanyName,
		"method":       r.Method,
		"value":        r.Value,
		"currency":     r.Currency,
		"capacity":     r.Capacity,
		"used":         r.Used,
		"expires_on":   r.ExpiresOn,
		"active":       r.Active,
		"code_hint":    r.CodeHint,
		"shared_count": len(r.SharedTo) + r.PurgedShared,
		"created_at":   r.CreatedAt.UTC().Format(time.RFC3339),
		"updated_at":   r.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

// indexRequest indexes the code, readable by its company's auditors only.
func indexRequest(r *record) types.IndexRequest {
	action := constants.ActionUpdated
	if r.Published == 0 {
		action = constants.ActionCreated
	}
	public := false
	company := companyType + ":" + r.CompanyUID
	return types.IndexRequest{
		IndexerMessageEnvelope: types.IndexerMessageEnvelope{
			Action:  action,
			Headers: map[string]string{"authorization": indexing.Authorization},
			Data:    document(r),
			IndexingConfig: &types.IndexingConfig{
				ObjectID:             r.UID,
				Public:               &public,
				AccessCheckObject:    company,
				AccessCheckRelation:  companyRelation,
				HistoryCheckObject:   company,
				HistoryCheckRelation: companyRelation,
				ParentRefs:           []string{company},
				Tags:                 []string{"b2b_org_uid:" + r.CompanyUID, "event_uid:" + r.EventUID},
			},
		},
	}
}
