package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// workflowDeleteStrandBatchSize caps how many ids one exact batch read asks
// for, so a long chain of closed parents never turns into one huge command.
const workflowDeleteStrandBatchSize = 200

// workflowDeleteHeldIDs is assertWorkflowDeleteLeavesNothingStranded for many
// ids at once. It returns, for each id in ids that still owns an open
// descendant, the open items that hold it; an id missing from the result is
// proven safe. It fails closed, as the per-id check does: when a read fails it
// returns the error and proves nothing.
//
// The per-id check asks the store a list by metadata and then walks the
// children one record at a time, so N candidates cost at least N lists on
// every pass, and a store that takes a second per question holds the caller
// for minutes (HER-692). This one climbs instead of descending, and never
// reads wide:
//
//   - One read of the open items. The store leaves closed rows out, and no
//     other list is made: ListQuery.IDs and ListQuery.ParentIDs reach the
//     database only on the SQLite store, so on the direct Dolt store each such
//     list would read the whole ledger, closed rows included, once per level.
//   - From each open item that is not a transient nudge or mail chore, follow
//     ParentID upward. The parents that are not open are read by id, one batch
//     per level (GetExactBatch, or Get where the store has no batch).
//   - A candidate is kept when a chain meets it, or meets an item whose
//     gc.root_bead_id is that candidate. That is the descending walk's answer
//     or stricter: the walk follows a graph dependent only when it carries the
//     root's stamp, which is the second case.
func workflowDeleteHeldIDs(ctx context.Context, live beads.LiveReader, ids []string) (map[string][]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return screenOpenDescendants(ctx, live, strandIDSet(ids))
}

// assertWorkflowDeleteSetLeavesNothingStrandedBatch is the set-level re-check
// the retention sweep makes just before it deletes ids: the same climb as
// workflowDeleteHeldIDs, refusing the whole set when any id is held,
// and failing closed when the store cannot answer.
func assertWorkflowDeleteSetLeavesNothingStrandedBatch(ctx context.Context, live beads.LiveReader, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	held, err := workflowDeleteHeldIDs(ctx, live, ids)
	if err != nil {
		return fmt.Errorf("checking live descendants of %d beads: %w", len(ids), err)
	}
	for _, id := range ids {
		if holders := held[id]; len(holders) > 0 {
			return workflowDeleteRefusal(id, holders)
		}
	}
	return nil
}

// screenOpenDescendants returns, for each id in candidates that still owns an
// open descendant, the ids of the open items that hold it. It checks ctx
// before each read, so a stop waits for at most one store call.
func screenOpenDescendants(ctx context.Context, reader beads.LiveReader, candidates map[string]struct{}) (map[string][]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	skip := workflowDeleteSkip(nil)
	rows, err := reader.List(beads.ListQuery{AllowScan: true, TierMode: beads.TierBoth})
	if err != nil {
		return nil, fmt.Errorf("listing open work: %w", err)
	}
	nodes := make(map[string]beads.Bead, len(rows))
	var starts []string
	for _, b := range rows {
		if b.Status == "closed" {
			continue
		}
		nodes[b.ID] = b
		if !skip(b) {
			starts = append(starts, b.ID)
		}
	}

	// Read the parents the climb meets that are not open, a level at a time.
	// A candidate is a parent like any other: a chain goes on through it, so
	// a candidate under another candidate keeps both. It costs a read only for
	// a candidate that is held. absent holds ids the store does not have, so a
	// chain ends there.
	absent := make(map[string]struct{})
	frontier := starts
	for len(frontier) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var need []string
		queued := make(map[string]struct{})
		for _, id := range frontier {
			parent := nodes[id].ParentID
			if parent == "" {
				continue
			}
			if _, known := nodes[parent]; known {
				continue
			}
			if _, gone := absent[parent]; gone {
				continue
			}
			if _, dup := queued[parent]; dup {
				continue
			}
			queued[parent] = struct{}{}
			need = append(need, parent)
		}
		frontier = nil
		for start := 0; start < len(need); start += workflowDeleteStrandBatchSize {
			batch := need[start:min(start+workflowDeleteStrandBatchSize, len(need))]
			found, err := readBeadsByID(ctx, reader, batch)
			if err != nil {
				return nil, err
			}
			for _, id := range batch {
				b, ok := found[id]
				if !ok {
					absent[id] = struct{}{}
					continue
				}
				nodes[id] = b
				frontier = append(frontier, id)
			}
		}
	}

	// reach[id] is the set of candidates the chain from id up meets, id's own
	// stamp included; the chain ends at a root or an absent parent.
	reach := make(map[string]map[string]struct{}, len(nodes))
	own := func(b beads.Bead) map[string]struct{} {
		var set map[string]struct{}
		for _, id := range []string{b.Metadata[beadmeta.RootBeadIDMetadataKey], b.ParentID} {
			if _, ok := candidates[id]; ok && id != b.ID {
				if set == nil {
					set = make(map[string]struct{}, 1)
				}
				set[id] = struct{}{}
			}
		}
		return set
	}
	climb := func(id string) map[string]struct{} {
		// Iterative over the chain, so a deep tree cannot exhaust the stack.
		var path []string
		seen := make(map[string]struct{})
		cur := id
		for {
			if _, done := reach[cur]; done {
				break
			}
			if _, loop := seen[cur]; loop {
				break
			}
			seen[cur] = struct{}{}
			b, ok := nodes[cur]
			if !ok {
				reach[cur] = nil
				break
			}
			path = append(path, cur)
			if b.ParentID == "" {
				break
			}
			cur = b.ParentID
		}
		for i := len(path) - 1; i >= 0; i-- {
			b := nodes[path[i]]
			set := own(b)
			if b.ParentID != "" {
				if up := reach[b.ParentID]; len(up) > 0 {
					if set == nil {
						set = make(map[string]struct{}, len(up))
					}
					for c := range up {
						set[c] = struct{}{}
					}
				}
			}
			reach[path[i]] = set
		}
		return reach[id]
	}

	held := make(map[string][]string)
	for _, id := range starts {
		for c := range climb(id) {
			held[c] = append(held[c], id)
		}
	}
	return held, nil
}

// readBeadsByID reads ids by key: one GetExactBatch where the reader has one,
// and Get for every id it did not answer exactly, or for all of them where the
// reader has none. An id the store does not have is left out of the result.
// It checks ctx before the batch and before each Get, so a stop does not wait
// for a long run of single reads.
func readBeadsByID(ctx context.Context, reader beads.LiveReader, ids []string) (map[string]beads.Bead, error) {
	out := make(map[string]beads.Bead, len(ids))
	rest := ids
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if getter, ok := reader.(beads.ExactBatchGetter); ok {
		found, unresolved, err := getter.GetExactBatch(ids)
		switch {
		case err == nil:
			for id, b := range found {
				out[id] = b
			}
			rest = unresolved
		case errors.Is(err, beads.ErrExactBatchGetUnsupported):
		default:
			return nil, fmt.Errorf("reading parents: %w", err)
		}
	}
	for _, id := range rest {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b, err := reader.Get(id)
		if errors.Is(err, beads.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading parent %s: %w", id, err)
		}
		out[id] = b
	}
	return out, nil
}

func strandIDSet(ids []string) map[string]struct{} {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}
