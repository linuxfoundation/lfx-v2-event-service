// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package snowflake

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type querier struct {
	statements []string
	rows       [][]*string
	err        error
}

func (q *querier) Query(_ context.Context, statement string) ([][]*string, error) {
	q.statements = append(q.statements, statement)
	return q.rows, q.err
}

func TestTheEventTableIsReadWithOneFixedStatement(t *testing.T) {
	q := &querier{rows: [][]*string{
		{str("lfmZSsBde09Nb7LMue"), str("6b0e14bf-42c2-4621-a35c-9d0b3eeb8042"), str("true"), str("a0941000002wBjEAAU")},
		{str("a0A2M00000UD2ueUAD"), str("B7F5CD4B-EC78-4216-ADE9-56427F157689"), str("false"), nil},
		{str("lfNoCvent"), nil, nil, nil},
	}}
	table := NewEventTable(q)
	for range 2 {
		got, err := table.EventMappings(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []EventMapping{
			{EventUID: "lfmZSsBde09Nb7LMue", CventEventID: "6b0e14bf-42c2-4621-a35c-9d0b3eeb8042", Test: true,
				ProjectSFID: "a0941000002wBjEAAU"},
			{EventUID: "a0A2M00000UD2ueUAD", CventEventID: "B7F5CD4B-EC78-4216-ADE9-56427F157689"},
			{EventUID: "lfNoCvent"},
		}, got, "values as the table holds them; NULL is empty")
	}
	require.Len(t, q.statements, 2)
	assert.Equal(t, q.statements[0], q.statements[1], "the same text, so Snowflake's result cache answers it")
	assert.Equal(t, "SELECT ID, EXTERNAL_ID, IS_TEST, PROJECT_ID FROM FIVETRAN_INGEST.SFDC_CONNECTOR_PROD_PLATFORM.EVENT "+
		"WHERE SOURCE = 'cvent' AND NOT COALESCE(_FIVETRAN_DELETED, FALSE)", q.statements[0])
}

func TestARowOfTheWrongShapeFailsTheRead(t *testing.T) {
	_, err := NewEventTable(&querier{rows: [][]*string{{str("a"), str("b")}}}).EventMappings(t.Context())
	assert.ErrorContains(t, err, "has 2 columns, want 4")
}

func TestAFailedQueryFailsTheRead(t *testing.T) {
	boom := errors.New("boom")
	_, err := NewEventTable(&querier{err: boom}).EventMappings(t.Context())
	assert.ErrorIs(t, err, boom)
}

// refusing refuses, with err, the statement that reads projects.
type refusing struct {
	err        error
	statements []string
}

func (q *refusing) Query(_ context.Context, statement string) ([][]*string, error) {
	q.statements = append(q.statements, statement)
	if statement == eventMappingStatement {
		return nil, q.err
	}
	return [][]*string{{str("lfA"), str("6b0e14bf-42c2-4621-a35c-9d0b3eeb8042"), str("false")}}, nil
}

func TestARefusedProjectColumnLeavesTheMapWithoutProjects(t *testing.T) {
	q := &refusing{err: &Error{Status: http.StatusUnprocessableEntity, Message: "invalid identifier 'PROJECT_ID'"}}
	table := NewEventTable(q)
	for range 2 {
		got, err := table.EventMappings(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []EventMapping{{EventUID: "lfA", CventEventID: "6b0e14bf-42c2-4621-a35c-9d0b3eeb8042"}}, got)
	}
	assert.Equal(t, []string{eventMappingStatement, eventMappingWithoutProjects, eventMappingStatement,
		eventMappingWithoutProjects}, q.statements, "the projects are asked for again, so a fix needs no restart")
}

func TestAnyOtherFailureDoesNotDropTheProjects(t *testing.T) {
	for name, err := range map[string]error{
		"unavailable": &Error{Status: http.StatusServiceUnavailable},
		"transport":   errors.New("connection reset"),
	} {
		t.Run(name, func(t *testing.T) {
			q := &refusing{err: err}
			_, got := NewEventTable(q).EventMappings(t.Context())
			assert.ErrorIs(t, got, err)
			assert.Len(t, q.statements, 1)
		})
	}
}
