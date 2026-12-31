// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package snowflake

import (
	"context"
	"fmt"
	"strings"
)

// eventMappingStatement reads the Cvent events of the platform's event table.
// Its text never changes: Snowflake answers a statement it ran before, on a
// table not changed since, from its result cache, without resuming the
// warehouse, so frequent reads cost nothing while the table is unchanged.
const eventMappingStatement = "SELECT ID, EXTERNAL_ID, IS_TEST, PROJECT_ID " +
	"FROM FIVETRAN_INGEST.SFDC_CONNECTOR_PROD_PLATFORM.EVENT " +
	"WHERE SOURCE = 'cvent' AND NOT COALESCE(_FIVETRAN_DELETED, FALSE)"

// EventMapping is one row of the platform's event table: an LFX event and
// its Cvent event. Neither is validated here.
type EventMapping struct {
	// EventUID is the LFX event ID.
	EventUID string
	// CventEventID is the Cvent event ID, as the table holds it.
	CventEventID string
	// Test says the platform marks the event a test event.
	Test bool
	// ProjectSFID is the Salesforce ID of the event's project, empty when the
	// table names none.
	ProjectSFID string
}

// Querier runs a statement.
type Querier interface {
	Query(ctx context.Context, statement string) ([][]*string, error)
}

// EventTable reads the LFX to Cvent event mapping from the platform's event
// table, FIVETRAN_INGEST.SFDC_CONNECTOR_PROD_PLATFORM.EVENT.
type EventTable struct {
	q Querier
}

// NewEventTable returns an EventTable reading with q.
func NewEventTable(q Querier) *EventTable { return &EventTable{q: q} }

// EventMappings returns the table's Cvent events, rows without a Cvent event
// ID included: the caller validates them.
func (t *EventTable) EventMappings(ctx context.Context) ([]EventMapping, error) {
	rows, err := t.q.Query(ctx, eventMappingStatement)
	if err != nil {
		return nil, err
	}
	out := make([]EventMapping, 0, len(rows))
	for i, row := range rows {
		if len(row) != 4 {
			return nil, fmt.Errorf("snowflake: event row %d has %d columns, want 4", i, len(row))
		}
		out = append(out, EventMapping{EventUID: value(row[0]), CventEventID: value(row[1]),
			Test: strings.EqualFold(value(row[2]), "true"), ProjectSFID: value(row[3])})
	}
	return out, nil
}

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
