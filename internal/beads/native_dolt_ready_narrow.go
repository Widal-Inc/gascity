package beads

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/steveyegge/beads/issueops"
)

// This file holds the small question a ready read that names metadata asks of
// the database before it asks the library for the ready list: does anything
// match at all?
//
// A worker looks for its own items again and again ("ready, unassigned, routed
// to me"), and nearly every look finds nothing. The library answers that read
// with a comparison of JSON_UNQUOTE(JSON_EXTRACT(metadata, ...)) in the
// database, and Dolt then opens the stored extra fields (the JSON text) of every
// open row, in both tables, to throw nearly all of them away. The small
// question reads, in one statement over the store's own pooled connection,
// only what the picking needs (id, assignee and metadata, plus whether an
// expired deferral would be woken) of every open, unblocked row of both tables,
// with no comparison in the database, and the picking happens here. Dolt plans
// that as an index read on the status column and it costs a fraction of the
// comparison.
//
// What keeps a wrong answer impossible rather than merely unlikely:
//
//   - The question over-approximates the ready list. Every row the library can
//     return is open (or a deferral the library wakes just before it reads, or
//     in a custom status of the "active" category) and unblocked, so it is read
//     here. The question leaves out what only narrows the list further
//     (labels, a type, the pinned mark, parents), and it matches case-blind and
//     without trailing blanks where a collation might: a row it shows that the
//     library then drops costs one ordinary read, and a row it leaves out is a
//     wrong answer. A row that a custom active status makes ready is the one
//     thing the question does not model: a store that has any such status is
//     read the ordinary way.
//   - Something shown: the ordinary read runs and answers, as it always has.
//     Nothing shown: the answer is empty, which is what the ordinary read would
//     have returned.
//   - A handle without a database of its own, a failed question and a stored
//     value that cannot be decoded all read the ordinary way, as before. A
//     failed question is logged (at most once a minute per store), so the loss
//     of the saving is not silent. A stored value that is valid JSON but no
//     object has no keys and cannot match: it is no failure.
//
// The question is asked only for the comparisons whose Go form is exact: a key
// in bd's key grammar and a wanted value that is not itself JSON text. A stored
// number or boolean unquotes to its JSON text, which a wanted value that is not
// JSON text can never equal, so only stored strings can match.

// nativeReadyNarrowKey is bd's metadata key grammar (the same one the ready
// pushdown checks): a key outside it is refused by the library instead of
// matched, so the ordinary read reports that.
var nativeReadyNarrowKey = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_./]*$`)

// nativeReadyActiveStatusQuery counts the custom statuses that make an item
// ready, which the ready list admits beside "open".
const nativeReadyActiveStatusQuery = "select count(*) from custom_statuses where category = 'active'"

// nativeReadyOpenRowsQuery reads, from every open or deferred, unblocked row of
// both tables, what the picking needs. `due` is 1 for a row the library reads as
// open: an open one, or a deferral whose date has passed and which the library's
// own sweep wakes before it reads. The union is wrapped in a derived table on
// purpose, for the reason readyProjectionSQL is: Dolt plans a top-level UNION
// ALL as a full scan of every row ever filed, and the same union inside `(...) t`
// as an index read on the status column for both legs.
const nativeReadyOpenRowsQuery = "select id, assignee, metadata, due from (" +
	"select id, assignee, metadata, " +
	"case when status = 'open' or defer_until <= utc_timestamp() then 1 else 0 end as due " +
	"from issues where status in ('open', 'deferred') and is_blocked = 0 " +
	"union all " +
	"select id, assignee, metadata, " +
	"case when status = 'open' or defer_until <= utc_timestamp() then 1 else 0 end as due " +
	"from wisps where status in ('open', 'deferred') and is_blocked = 0" +
	") t"

// nativeReadyNarrowEligible reports whether req is a read the small question
// can prove empty: one that names metadata whose keys and values compare in Go
// as they do in the database, and that asks for nothing that widens the ready
// list beyond the question's own rows (a request for deferred rows does).
func nativeReadyNarrowEligible(req issueops.ReadyRequest) bool {
	if len(req.MetadataFields) == 0 || req.IncludeDeferred {
		return false
	}
	for key, value := range req.MetadataFields {
		if !nativeReadyNarrowKey.MatchString(key) || json.Valid([]byte(value)) {
			return false
		}
	}
	return true
}

// nativeReadyFoldedEqual compares a stored text with a wanted one case-blind
// and without trailing blanks. Dolt's own comparison of the two is exact, so
// this shows every row that comparison matches, and some it does not; it makes
// no claim about other collations (accents, say).
func nativeReadyFoldedEqual(stored, wanted string) bool {
	return strings.EqualFold(strings.TrimRight(stored, " "), strings.TrimRight(wanted, " "))
}

// nativeReadyRowMatches reports whether one row of the small question could be
// in the ready list for req.
func nativeReadyRowMatches(req issueops.ReadyRequest, assignee sql.NullString, metadata sql.NullString, id string) (bool, error) {
	switch {
	case req.Unassigned:
		if strings.TrimSpace(assignee.String) != "" {
			return false, nil
		}
	case req.Assignee != "":
		if !assignee.Valid || !nativeReadyFoldedEqual(assignee.String, req.Assignee) {
			return false, nil
		}
	}
	if strings.TrimSpace(metadata.String) == "" {
		return false, nil
	}
	var decoded any
	if err := json.Unmarshal([]byte(metadata.String), &decoded); err != nil {
		return false, fmt.Errorf("decoding the metadata of %s: %w", id, err)
	}
	// Valid JSON that is no object (an array, a number, null) has no keys, so
	// it cannot match.
	stored, ok := decoded.(map[string]any)
	if !ok {
		return false, nil
	}
	for key, wanted := range req.MetadataFields {
		text, ok := stored[key].(string)
		if !ok || !nativeReadyFoldedEqual(text, wanted) {
			return false, nil
		}
	}
	return true, nil
}

// nativeReadyNothingMatches reports whether the small question proves that no
// row can be in the ready list for req. It is true only when the question ran
// and every row it read was ruled out; any other outcome (an ineligible request,
// a handle without a database, a custom active status, a match) is false, and
// the caller then reads the ordinary way. A question that failed (the
// connection, the statement, a row that cannot be decoded) is false with the
// error, for the caller to report.
func nativeReadyNothingMatches(ctx context.Context, storage any, req issueops.ReadyRequest) (bool, error) {
	if !nativeReadyNarrowEligible(req) {
		return false, nil
	}
	raw, ok := storage.(interface{ DB() *sql.DB })
	if !ok {
		return false, nil
	}
	db := raw.DB()
	if db == nil {
		return false, nil
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("taking a connection: %w", err)
	}
	defer conn.Close() //nolint:errcheck // returns the pinned connection to the pool

	var active int
	if err := conn.QueryRowContext(ctx, nativeReadyActiveStatusQuery).Scan(&active); err != nil {
		return false, fmt.Errorf("counting the custom active statuses: %w", err)
	}
	if active != 0 {
		return false, nil
	}
	rows, err := conn.QueryContext(ctx, nativeReadyOpenRowsQuery)
	if err != nil {
		return false, fmt.Errorf("reading the open rows: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only cursor; Err below reports a failed read
	for rows.Next() {
		var id string
		var assignee, metadata sql.NullString
		var due int
		if err := rows.Scan(&id, &assignee, &metadata, &due); err != nil {
			return false, fmt.Errorf("reading an open row: %w", err)
		}
		if due == 0 {
			continue
		}
		match, err := nativeReadyRowMatches(req, assignee, metadata, id)
		if err != nil {
			return false, err
		}
		if match {
			return false, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("reading the open rows: %w", err)
	}
	return true, nil
}

// nativeReadyNarrowLogInterval is the least time between two reports of a failed
// small question from one store.
const nativeReadyNarrowLogInterval = time.Minute

// readyNarrowedToNothing asks the small question for req and reports whether it
// proved the ready list empty. A failure is reported (at most once a minute) and
// answers false, so the ordinary read runs.
func (s *NativeDoltStore) readyNarrowedToNothing(ctx context.Context, storage any, req issueops.ReadyRequest) bool {
	nothing, err := nativeReadyNothingMatches(ctx, storage, req)
	if err == nil {
		return nothing
	}
	now := time.Now().UnixNano()
	last := s.readyNarrowFailLogged.Load()
	if last == 0 || now-last >= int64(nativeReadyNarrowLogInterval) {
		if s.readyNarrowFailLogged.CompareAndSwap(last, now) {
			s.listLogger().Warn("native bead store: the narrow ready question failed; reading the ready list the ordinary way (the saving is lost until it answers)",
				"prefix", s.idPrefix, "err", err)
		}
	}
	return false
}
