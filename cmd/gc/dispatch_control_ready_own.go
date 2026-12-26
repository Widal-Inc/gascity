package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads/contract"
)

// This file holds the small question a control-ready scan asks of the scope's
// database before it asks for the whole ready list: is there anything of mine?
//
// A dispatcher looks again and again, and on a quiet dispatcher nearly every
// look finds nothing. Answering "nothing" the usual way costs a full ready read
// (one `bd ready` process that lists every ready item with all its text),
// whose cost grows with the list, to throw nearly all of it away. The small
// question reads, over gc's pooled connection and with no process, only what
// the dispatcher picks by: the id, assignee, type and metadata of every open,
// unblocked item, in the issues and wisps tables. It costs a small fraction of
// the full read, and the picking stays in Go, with the same names and routes
// the full read's evaluation uses (controlReadyCandidates, controlReadyRoutes).
//
// What keeps a wrong answer cheap and visible:
//
//   - The question over-approximates readiness. Every item the full read
//     returns is open and unblocked, so none is left out. (Only the shell
//     fallback of the full read can return an item in a custom status of
//     bd's "active" category; gc's own reader drops every status but open, and
//     gc creates no such status. The ten-minute full read names such an item
//     in the log if one ever turns up.) The question does not look at the rest
//     of what makes an item ready or not (deferral, labels that park an item
//     for a hold or a person, the half-made mark), so it may show an item the
//     full read then drops. That costs a full read on every look for as long as
//     the item stays shown: a held, human-labelled, far-deferred or half-made
//     item of the dispatcher's own does it. It does skip the epic type, as both
//     pickings do.
//   - Something shown: the full read runs, as it always has, and returns what
//     it always returned.
//   - A scope without a connection to its database, and any failure of the
//     question, read the whole list as before.
//   - Every controlReadyFullReadCeiling one look reads the whole list whatever
//     the question says, and compares: an item for this dispatcher that the
//     question did not show is worked on and reported in the log. The whole
//     read takes a while on a busy store, and a step that became ready after
//     the question was asked is not a gap, so a miss asks the question once
//     more and reports only what its second answer does not show either. A gap
//     in the question's rules therefore delays pickup by at most that
//     interval, and does not stay hidden.

// controlReadyFullReadCeiling is how long the small question may stand in for
// the full read. After it, the next look reads the whole list whatever the
// question shows, and checks the question against it.
const controlReadyFullReadCeiling = 10 * time.Minute

// controlReadyOpenItemsQuery reads what the dispatcher picks by from every
// open, unblocked item, in both tiers. The union is wrapped in a derived table
// on purpose, for the reason readyProjectionSQL is: Dolt plans a top-level
// UNION ALL as a full scan of every row ever filed, and the same union inside
// `(...) t` as an index read on the status column for both legs.
const controlReadyOpenItemsQuery = "select id, assignee, issue_type, metadata from (" +
	"select id, assignee, issue_type, metadata from issues where status = 'open' and is_blocked = 0 " +
	"union all " +
	"select id, assignee, issue_type, metadata from wisps where status = 'open' and is_blocked = 0" +
	") t"

// controlReadyOpenItemsFn is the test seam for reading the open, unblocked
// items of a scope's ledger.
var controlReadyOpenItemsFn = controlReadyOpenItems

// controlReadyOpenItem is one row of the small question: the fields a
// dispatcher picks its own items by.
type controlReadyOpenItem struct {
	ID       string
	Assignee string
	Type     string
	Metadata map[string]string
}

// controlReadyOpenItems reads every open, unblocked item of ledger's database,
// over gc's own pooled connection to it.
func controlReadyOpenItems(ledger contract.DoltConnectionTarget) ([]controlReadyOpenItem, error) {
	var items []controlReadyOpenItem
	err := withDoltTargetConn(ledger, func(ctx context.Context, conn *sql.Conn, _ contract.DoltConnectionTarget) error {
		rows, err := conn.QueryContext(ctx, controlReadyOpenItemsQuery)
		if err != nil {
			return err
		}
		defer rows.Close() //nolint:errcheck // read-only cursor; Err below reports a failed read
		for rows.Next() {
			var id string
			var assignee, issueType, metadata sql.NullString
			if err := rows.Scan(&id, &assignee, &issueType, &metadata); err != nil {
				return err
			}
			item := controlReadyOpenItem{ID: id, Assignee: assignee.String, Type: issueType.String}
			item.Metadata = decodeControlReadyMetadata(metadata.String)
			items = append(items, item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("reading the open items of database %q at %s: %w", ledger.Database, doltSQLEndpointLabel(ledger), err)
	}
	return items, nil
}

// decodeControlReadyMetadata reads the string values of an item's metadata
// column. A value that is not a JSON object (a string, a list, a number, null)
// names no route, so it counts as empty metadata: one such row must not fail
// the question for every dispatcher of the scope on every look.
func decodeControlReadyMetadata(column string) map[string]string {
	var raw map[string]any
	if strings.TrimSpace(column) == "" || json.Unmarshal([]byte(column), &raw) != nil {
		return nil
	}
	metadata := make(map[string]string, len(raw))
	for key, value := range raw {
		if text, ok := value.(string); ok {
			metadata[key] = text
		}
	}
	return metadata
}

// controlReadyShownIDs returns the ids of the items the full read could return
// for this dispatcher: those assigned to one of its names, and the unassigned
// ones routed to one of its routes by either routing key. It is the same
// picking evaluateControlReady does, epics skipped as filterReadyByAssignee and
// filterReadyByRoute skip them, without the parts the question's columns do not
// carry (labels, the half-made mark, the per-pick limit), so it is never
// shorter than what evaluateControlReady returns from the same rows. Only the
// epic type is skipped: bd's ready list holds other types gc's own list of
// never-ready types names.
func controlReadyShownIDs(items []controlReadyOpenItem, parsed parsedControlReadyQuery, envList []string) map[string]struct{} {
	names := controlReadyCandidates(parsed, envList)
	routes := controlReadyRoutes(parsed)
	shown := make(map[string]struct{})
	for _, item := range items {
		if item.Type == controlReadyExcludeType {
			continue
		}
		if item.Assignee != "" {
			if slices.Contains(names, item.Assignee) {
				shown[item.ID] = struct{}{}
			}
			continue
		}
		for _, key := range []string{beadmeta.RunTargetMetadataKey, beadmeta.RoutedToMetadataKey} {
			if slices.Contains(routes, item.Metadata[key]) {
				shown[item.ID] = struct{}{}
				break
			}
		}
	}
	return shown
}

// controlReadyMissedIDs returns the ids in queue that the small question did
// not show, in queue order.
func controlReadyMissedIDs(queue []hookBead, shown map[string]struct{}) []string {
	var missed []string
	for _, bead := range queue {
		if _, ok := shown[bead.ID]; !ok {
			missed = append(missed, bead.ID)
		}
	}
	return missed
}

// controlReadyStillMissed asks the question once more and returns those of
// missed that its second answer does not show either. A failed second asking
// proves nothing, so missed is then returned as it is.
func controlReadyStillMissed(missed []string, ledger contract.DoltConnectionTarget, parsed parsedControlReadyQuery, envList []string) []string {
	items, err := controlReadyOpenItemsFn(ledger)
	if err != nil {
		return missed
	}
	again := controlReadyShownIDs(items, parsed, envList)
	var still []string
	for _, id := range missed {
		if _, ok := again[id]; !ok {
			still = append(still, id)
		}
	}
	return still
}
