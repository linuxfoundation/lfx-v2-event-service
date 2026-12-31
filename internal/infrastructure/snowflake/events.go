// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package snowflake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/linuxfoundation/lfx-v2-event-service/pkg/log"
)

// eventMappingStatement reads the Cvent events of the platform's event table.
// Its text never changes: Snowflake answers a statement it ran before, on a
// table not changed since, from its result cache, without resuming the
// warehouse, so frequent reads cost nothing while the table is unchanged.
const (
	eventMappingStatement = "SELECT ID, EXTERNAL_ID, IS_TEST, PROJECT_ID " + eventMappingRows
	// eventMappingWithoutProjects is read when Snowflake refuses the
	// statement above, so the map does not depend on PROJECT_ID.
	eventMappingWithoutProjects = "SELECT ID, EXTERNAL_ID, IS_TEST " + eventMappingRows
	eventMappingRows            = "FROM FIVETRAN_INGEST.SFDC_CONNECTOR_PROD_PLATFORM.EVENT " +
		"WHERE SOURCE = 'cvent' AND NOT COALESCE(_FIVETRAN_DELETED, FALSE)"
)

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
	// projectsRefused logs the first refusal of the statement with projects.
	projectsRefused sync.Once
}

// NewEventTable returns an EventTable reading with q.
func NewEventTable(q Querier) *EventTable { return &EventTable{q: q} }

// EventMappings returns the table's Cvent events, rows without a Cvent event
// ID included: the caller validates them.
func (t *EventTable) EventMappings(ctx context.Context) ([]EventMapping, error) {
	rows, columns, err := t.rows(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]EventMapping, 0, len(rows))
	for i, row := range rows {
		if len(row) != columns {
			return nil, fmt.Errorf("snowflake: event row %d has %d columns, want %d", i, len(row), columns)
		}
		m := EventMapping{EventUID: value(row[0]), CventEventID: value(row[1]),
			Test: strings.EqualFold(value(row[2]), "true")}
		if columns == 4 {
			m.ProjectSFID = value(row[3])
		}
		out = append(out, m)
	}
	return out, nil
}

// rows reads the table's rows and says how many columns each has. A statement
// Snowflake refuses, such as for a column it may not read, is read again
// without PROJECT_ID, leaving every event without a project. Any other failure
// is returned, so the caller keeps the map it has.
func (t *EventTable) rows(ctx context.Context) ([][]*string, int, error) {
	rows, err := t.q.Query(ctx, eventMappingStatement)
	var refused *Error
	if !errors.As(err, &refused) || refused.Status != http.StatusUnprocessableEntity {
		return rows, 4, err
	}
	t.projectsRefused.Do(func() {
		slog.ErrorContext(ctx, "event map statement with PROJECT_ID refused: reading the map without projects, "+
			"so events not configured get no public page", log.ErrKey, err)
	})
	rows, err = t.q.Query(ctx, eventMappingWithoutProjects)
	return rows, 3, err
}

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
