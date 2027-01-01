package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/sourceworkflow"
)

// This file holds the question a --follow dispatcher asks before it sleeps
// long: is a workflow in progress in the ledger I read? It asks the scope's
// database over gc's own pooled connection, as the control-ready scan does
// (dispatch_control_ready_unchanged.go, dispatch_control_ready_own.go), and so
// starts no process.
//
// The question used to be a `bd list` of every workflow root the ledger had
// ever held, closed ones included (the combined tier reads with bd's --all and
// an unlimited count), asked before every long sleep of every dispatcher that
// found none. On a city with many rigs and a long history that was a
// subprocess, and the whole table read behind it, a few times a minute per
// dispatcher, to learn what a one-line database question learns: the open
// workflow roots are a few rows of the non-closed ones.
//
// What keeps a wrong answer cheap:
//
//   - The question over-approximates. It reads every non-closed row of both
//     tables and applies the same root test the store read applied
//     (sourceworkflow.IsWorkflowRoot), except for the one label the test also
//     reads (the session label, which no workflow root carries): a row shown
//     that the store read would drop keeps the dispatcher at its short sleep,
//     the safe side. A row left out would be the wrong answer, and none is: a
//     root is a non-closed row carrying one of two metadata marks.
//   - "None" is remembered with the database's working-set hash, read before
//     the rows, and reused only while the hash is unchanged and for less than
//     controlReadyUnchangedCeiling: any write to the database, a workflow
//     created by a raw bd write included, moves the hash, so the next question
//     reads again.
//   - A scope with no such database (a file or exec store, DoltLite, a relocated
//     graph class, a hosted credential provider), and any failure of either
//     query, is not answered here: the caller reads the legs as before, so a
//     failure costs the saving and never a wrong answer.

// controlWorkflowRowsQuery reads what the root test needs from every non-closed
// row of both tables. The union sits in a derived table for the reason
// controlReadyOpenItemsQuery does: Dolt plans a top-level UNION ALL as a full
// scan of every row ever filed, and the same union inside `(...) t` as an index
// read on the status column for both legs.
const controlWorkflowRowsQuery = "select id, issue_type, metadata from (" +
	"select id, issue_type, metadata from issues where status <> 'closed' " +
	"union all " +
	"select id, issue_type, metadata from wisps where status <> 'closed'" +
	") t"

var (
	// controlWorkflowRowsFn is the test seam for reading the non-closed rows of
	// a scope's ledger.
	controlWorkflowRowsFn = controlWorkflowRows
	// controlWorkflowNone is what this process remembers between questions: the
	// last one that found no workflow in progress.
	controlWorkflowNone = &controlWorkflowNoneMemo{}
)

// controlWorkflowNoneMemo remembers the reading under which the last question
// found no workflow in progress. One slot is enough: a dispatcher process asks
// about one scope; a question about another starts the slot over.
type controlWorkflowNoneMemo struct {
	mu  sync.Mutex
	dir string
	at  controlReadyLedgerReading
}

// unchanged reports whether the last question about dir found none under the
// token the ledger still has, inside the ceiling.
func (m *controlWorkflowNoneMemo) unchanged(dir string, ledger contract.DoltConnectionTarget, token string, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dir == dir && m.at.token != "" && m.at.token == token && m.at.ledger == ledger && withinControlReadyCeiling(now, m.at.at)
}

// remember records that the question about dir, asked after reading, found
// none; forget drops what an earlier answer left.
func (m *controlWorkflowNoneMemo) remember(dir string, reading controlReadyLedgerReading) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dir, m.at = dir, reading
}

func (m *controlWorkflowNoneMemo) forget() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dir, m.at = "", controlReadyLedgerReading{}
}

// controlWorkflowInProgressBySQL answers the in-progress question from the
// scope's database. answered is false when the database cannot be asked, and
// the caller then reads the legs.
func controlWorkflowInProgressBySQL(dir, cityPath string) (inProgress, answered bool) {
	// The ledger of a relocated scope is the graph binding's, not the scope
	// database the hash and the rows below come from.
	if controlGraphRelocated(cityPath, dir) {
		return false, false
	}
	ledger, err := controlReadyScopeLedgerFn(dir, cityPath)
	if err != nil {
		workflowTracef("workflow-in-progress check source=legs dir=%s reason=%v", dir, err)
		return false, false
	}
	now := controlReadyNow()
	token, err := controlReadyLedgerTokenFn(ledger)
	if err != nil || token == "" {
		controlWorkflowNone.forget()
		workflowTracef("workflow-in-progress check source=legs dir=%s reason=no-token err=%v", dir, err)
		return false, false
	}
	if controlWorkflowNone.unchanged(dir, ledger, token, now) {
		workflowTracef("workflow-in-progress check source=unchanged dir=%s in_progress=false", dir)
		return false, true
	}
	rows, err := controlWorkflowRowsFn(ledger)
	if err != nil {
		controlWorkflowNone.forget()
		log.Printf("workflow-in-progress check: the question for %s failed; reading the legs instead: %v", dir, err)
		workflowTracef("workflow-in-progress check source=legs dir=%s reason=failed err=%v", dir, err)
		return false, false
	}
	for _, row := range rows {
		if sourceworkflow.IsWorkflowRoot(row) {
			controlWorkflowNone.forget()
			workflowTracef("workflow-in-progress check source=sql dir=%s in_progress=true", dir)
			return true, true
		}
	}
	controlWorkflowNone.remember(dir, controlReadyLedgerReading{ledger: ledger, token: token, at: now})
	workflowTracef("workflow-in-progress check source=sql dir=%s in_progress=false rows=%d", dir, len(rows))
	return false, true
}

// controlWorkflowRows reads every non-closed row of ledger's database as a
// bead carrying the id, type and metadata the root test reads.
func controlWorkflowRows(ledger contract.DoltConnectionTarget) ([]beads.Bead, error) {
	var rows []beads.Bead
	err := withDoltTargetConn(ledger, func(ctx context.Context, conn *sql.Conn, _ contract.DoltConnectionTarget) error {
		cursor, err := conn.QueryContext(ctx, controlWorkflowRowsQuery)
		if err != nil {
			return err
		}
		defer cursor.Close() //nolint:errcheck // read-only cursor; Err below reports a failed read
		for cursor.Next() {
			var id string
			var issueType, metadata sql.NullString
			if err := cursor.Scan(&id, &issueType, &metadata); err != nil {
				return err
			}
			rows = append(rows, beads.Bead{ID: id, Type: issueType.String, Metadata: decodeControlReadyMetadata(metadata.String)})
		}
		return cursor.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("reading the non-closed rows of database %q at %s: %w", ledger.Database, doltSQLEndpointLabel(ledger), err)
	}
	return rows, nil
}
