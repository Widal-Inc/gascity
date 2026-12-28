package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// strandRecordingStore records every List the strand check makes, counts its
// exact batch reads and single Gets, and can answer the exact batch or leave it
// unsupported.
type strandRecordingStore struct {
	beads.Store
	mu      sync.Mutex
	queries []beads.ListQuery
	gets    int
	batches [][]string
	batched bool
	listErr error
}

func (s *strandRecordingStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.mu.Lock()
	s.queries = append(s.queries, q)
	err := s.listErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.Store.List(q)
}

func (s *strandRecordingStore) Get(id string) (beads.Bead, error) {
	s.mu.Lock()
	s.gets++
	s.mu.Unlock()
	return s.Store.Get(id)
}

// GetExactBatch answers the exact batch when batched is set, and is
// unsupported otherwise.
func (s *strandRecordingStore) GetExactBatch(ids []string) (map[string]beads.Bead, []string, error) {
	s.mu.Lock()
	batched := s.batched
	if batched {
		s.batches = append(s.batches, append([]string(nil), ids...))
	}
	s.mu.Unlock()
	if !batched {
		return nil, nil, beads.ErrExactBatchGetUnsupported
	}
	found := make(map[string]beads.Bead, len(ids))
	var unresolved []string
	for _, id := range ids {
		b, err := s.Store.Get(id)
		if err != nil {
			unresolved = append(unresolved, id)
			continue
		}
		found[id] = b
	}
	return found, unresolved, nil
}

func strandRoot(t *testing.T, store beads.Store, title string) beads.Bead {
	t.Helper()
	root, err := store.Create(beads.Bead{Title: title, Type: "task", Labels: []string{labelOrderTracking}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(root.ID); err != nil {
		t.Fatal(err)
	}
	return root
}

// strandClosedRoot creates b as a closed order-tracking record.
func strandClosedRoot(t *testing.T, store beads.Store, b beads.Bead) beads.Bead {
	t.Helper()
	b.Type = "task"
	b.Labels = []string{labelOrderTracking}
	made, err := store.Create(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(made.ID); err != nil {
		t.Fatal(err)
	}
	return made
}

func strandClosedChild(t *testing.T, store beads.Store, parent string) beads.Bead {
	t.Helper()
	mid, err := store.Create(beads.Bead{Title: "mid", ParentID: parent})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(mid.ID); err != nil {
		t.Fatal(err)
	}
	return mid
}

// The batch answer agrees with the per-id check for every shape of tree, with
// and without an exact batch read on the store.
func TestWorkflowDeleteHeldIDsMatchesPerIDCheck(t *testing.T) {
	for _, batched := range []bool{true, false} {
		t.Run(fmt.Sprintf("batched=%t", batched), func(t *testing.T) {
			mem := beads.NewMemStore()
			store := &strandRecordingStore{Store: mem, batched: batched}

			safe := strandRoot(t, mem, "safe")
			closedKid := strandRoot(t, mem, "closed-kid-root")
			strandClosedChild(t, mem, closedKid.ID)

			stamped := strandRoot(t, mem, "stamped")
			if _, err := mem.Create(beads.Bead{Title: "step", Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: stamped.ID}}); err != nil {
				t.Fatal(err)
			}

			// A partial-stamp molecule: the open step is linked by ParentID alone.
			parentOnly := strandRoot(t, mem, "parent-only")
			if _, err := mem.Create(beads.Bead{Title: "step", ParentID: parentOnly.ID}); err != nil {
				t.Fatal(err)
			}

			// An open step two levels down, below a closed intermediate node.
			nested := strandRoot(t, mem, "nested")
			mid := strandClosedChild(t, mem, nested.ID)
			if _, err := mem.Create(beads.Bead{Title: "deep", ParentID: mid.ID}); err != nil {
				t.Fatal(err)
			}

			// A deeper chain: three closed levels, then the open step.
			chain := strandRoot(t, mem, "chain")
			top := strandClosedChild(t, mem, chain.ID)
			second := strandClosedChild(t, mem, top.ID)
			third := strandClosedChild(t, mem, second.ID)
			if _, err := mem.Create(beads.Bead{Title: "leaf", ParentID: third.ID}); err != nil {
				t.Fatal(err)
			}

			// An open step under a candidate that hangs under another
			// candidate: both are kept, whether the outer one is the inner's
			// parent or only its stamped root.
			outerParent := strandRoot(t, mem, "outer-parent")
			innerParent := strandClosedRoot(t, mem, beads.Bead{Title: "inner-parent", ParentID: outerParent.ID})
			if _, err := mem.Create(beads.Bead{Title: "step", ParentID: innerParent.ID}); err != nil {
				t.Fatal(err)
			}
			outerStamp := strandRoot(t, mem, "outer-stamp")
			innerStamp := strandClosedRoot(t, mem, beads.Bead{
				Title: "inner-stamp", Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: outerStamp.ID},
			})
			if _, err := mem.Create(beads.Bead{Title: "step", ParentID: innerStamp.ID}); err != nil {
				t.Fatal(err)
			}

			// A lingering nudge does not hold a root, and neither does a closed
			// intermediate with only closed steps below it.
			nudged := strandRoot(t, mem, "nudged")
			if _, err := mem.Create(beads.Bead{
				Title: "nudge", Type: nudgeBeadType, Labels: []string{nudgeBeadLabel},
				ParentID: nudged.ID, Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: nudged.ID},
			}); err != nil {
				t.Fatal(err)
			}

			// An open item that belongs to another, open tree is not a hold.
			otherTree, err := mem.Create(beads.Bead{Title: "other tree"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := mem.Create(beads.Bead{Title: "other step", ParentID: otherTree.ID}); err != nil {
				t.Fatal(err)
			}

			ids := []string{
				safe.ID, closedKid.ID, stamped.ID, parentOnly.ID, nested.ID, chain.ID, nudged.ID,
				outerParent.ID, innerParent.ID, outerStamp.ID, innerStamp.ID,
			}
			held, err := workflowDeleteHeldIDs(context.Background(), beads.HandlesFor(store).Live, ids)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range ids {
				if id == outerStamp.ID {
					// The per-id check follows a stamp only to a graph dependent
					// it can reach by an edge, so the climb is stricter here.
					continue
				}
				perID := assertWorkflowDeleteLeavesNothingStranded(mem, id, nil)
				if (perID != nil) != (len(held[id]) > 0) {
					t.Errorf("%s: held by %v, per-id check = %v", id, held[id], perID)
				}
			}
			for _, id := range []string{safe.ID, closedKid.ID, nudged.ID} {
				if len(held[id]) > 0 {
					t.Errorf("%s should be safe, held by %v", id, held[id])
				}
			}
			for _, id := range []string{stamped.ID, parentOnly.ID, nested.ID, chain.ID, outerParent.ID, innerParent.ID, outerStamp.ID, innerStamp.ID} {
				if len(held[id]) == 0 {
					t.Errorf("%s should be held by an open step", id)
				}
			}
		})
	}
}

// The check reads the open items once, never lists by id or by parent (which
// the direct Dolt store would answer by reading the whole ledger), reads the
// closed parents by key, and so reads the same few times for 100 candidates as
// for one.
func TestWorkflowDeleteHeldIDsReadsOnlyKeyedAndOpen(t *testing.T) {
	mem := beads.NewMemStore()
	store := &strandRecordingStore{Store: mem, batched: true}
	var ids []string
	for i := range 100 {
		root := strandRoot(t, mem, fmt.Sprintf("root-%03d", i))
		ids = append(ids, root.ID)
		mid := strandClosedChild(t, mem, root.ID)
		if i%10 == 7 {
			if _, err := mem.Create(beads.Bead{Title: "open step", ParentID: mid.ID}); err != nil {
				t.Fatal(err)
			}
		}
	}

	held, err := workflowDeleteHeldIDs(context.Background(), beads.HandlesFor(store).Live, ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(held) != 10 {
		t.Fatalf("%d candidates held, want 10: %v", len(held), held)
	}

	if len(store.queries) != 1 {
		t.Fatalf("%d lists, want the one read of the open items: %+v", len(store.queries), store.queries)
	}
	for _, q := range store.queries {
		if q.IncludeClosed || len(q.IDs) > 0 || len(q.ParentIDs) > 0 {
			t.Errorf("list %+v reads closed rows or lists by id or parent", q)
		}
	}
	if store.gets != 0 {
		t.Errorf("%d single Gets, want the parents read by exact batch", store.gets)
	}
	// One batch per level of the climb: the 10 closed parents of open steps,
	// then the 10 candidates above them. The 90 candidates with nothing open
	// below are never read.
	if len(store.batches) != 2 {
		t.Fatalf("%d exact batch reads, want 2 (one per level): %v", len(store.batches), store.batches)
	}
	for level, batch := range store.batches {
		if len(batch) != 10 {
			t.Errorf("exact batch %d asked for %d ids, want 10", level, len(batch))
		}
	}
}

// With no exact batch the parents are read one Get at a time, and still only
// for the chain above open items.
func TestWorkflowDeleteHeldIDsFallsBackToGetWithoutExactBatch(t *testing.T) {
	mem := beads.NewMemStore()
	store := &strandRecordingStore{Store: mem}
	root := strandRoot(t, mem, "root")
	mid := strandClosedChild(t, mem, root.ID)
	if _, err := mem.Create(beads.Bead{Title: "step", ParentID: mid.ID}); err != nil {
		t.Fatal(err)
	}
	other := strandRoot(t, mem, "other")
	held, err := workflowDeleteHeldIDs(context.Background(), beads.HandlesFor(store).Live, []string{root.ID, other.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(held[root.ID]) != 1 || len(held[other.ID]) != 0 {
		t.Fatalf("held = %v, want only the root with the open step", held)
	}
	// The closed parent of the open step, then the candidate above it; the
	// other candidate is never read.
	if store.gets != 2 {
		t.Fatalf("%d Gets, want 2", store.gets)
	}
}

// A read that fails proves nothing: the check returns the error.
func TestWorkflowDeleteHeldIDsFailsClosedOnUnreadableList(t *testing.T) {
	mem := beads.NewMemStore()
	a := strandRoot(t, mem, "a")
	store := &strandRecordingStore{Store: mem, listErr: errors.New("dolt down")}
	held, err := workflowDeleteHeldIDs(context.Background(), beads.HandlesFor(store).Live, []string{a.ID})
	if err == nil || !strings.Contains(err.Error(), "dolt down") || len(held) != 0 {
		t.Fatalf("held = %v, err = %v, want the store error and no proof", held, err)
	}
	if err := assertWorkflowDeleteSetLeavesNothingStrandedBatch(context.Background(), beads.HandlesFor(store).Live, []string{a.ID}); err == nil || errors.Is(err, errWorkflowDeleteLiveDescendants) {
		t.Fatalf("set-level re-check err = %v, want the store error", err)
	}
}

// A canceled context stops the check before it reads.
func TestWorkflowDeleteHeldIDsStopsAtACanceledContext(t *testing.T) {
	mem := beads.NewMemStore()
	a := strandRoot(t, mem, "a")
	store := &strandRecordingStore{Store: mem}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := workflowDeleteHeldIDs(ctx, beads.HandlesFor(store).Live, []string{a.ID}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(store.queries) != 0 {
		t.Fatalf("%d lists after cancel, want none", len(store.queries))
	}
}

// cancelAfterParentReadStore cancels a context once the check has read a
// parent by id, as a stop that arrives in the middle of the climb.
type cancelAfterParentReadStore struct {
	*strandRecordingStore
	cancel context.CancelFunc
}

func (s *cancelAfterParentReadStore) Get(id string) (beads.Bead, error) {
	b, err := s.strandRecordingStore.Get(id)
	s.cancel()
	return b, err
}

func (s *cancelAfterParentReadStore) GetExactBatch(ids []string) (map[string]beads.Bead, []string, error) {
	found, unresolved, err := s.strandRecordingStore.GetExactBatch(ids)
	if !errors.Is(err, beads.ErrExactBatchGetUnsupported) {
		s.cancel()
	}
	return found, unresolved, err
}

// A stop that arrives after the first read of parents ends the climb at the
// next level: it does not read the rest of the chain.
func TestWorkflowDeleteHeldIDsStopsBetweenBatches(t *testing.T) {
	mem := beads.NewMemStore()
	root := strandRoot(t, mem, "root")
	mid := strandClosedChild(t, mem, root.ID)
	if _, err := mem.Create(beads.Bead{Title: "step", ParentID: mid.ID}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &cancelAfterParentReadStore{strandRecordingStore: &strandRecordingStore{Store: mem, batched: true}, cancel: cancel}
	if _, err := workflowDeleteHeldIDs(ctx, beads.HandlesFor(store).Live, []string{root.ID}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(store.batches) != 1 {
		t.Fatalf("%d exact batch reads, want only the one before the stop: %v", len(store.batches), store.batches)
	}
}

// Without an exact batch, a stop that arrives after the first single Get ends
// the run of Gets: the remaining parents are not read one by one.
func TestWorkflowDeleteHeldIDsStopsBetweenGets(t *testing.T) {
	mem := beads.NewMemStore()
	var ids []string
	for i := range 5 {
		root := strandRoot(t, mem, fmt.Sprintf("root-%d", i))
		ids = append(ids, root.ID)
		mid := strandClosedChild(t, mem, root.ID)
		if _, err := mem.Create(beads.Bead{Title: "step", ParentID: mid.ID}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &cancelAfterParentReadStore{strandRecordingStore: &strandRecordingStore{Store: mem}, cancel: cancel}
	if _, err := workflowDeleteHeldIDs(ctx, beads.HandlesFor(store).Live, ids); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if store.gets != 1 {
		t.Fatalf("%d single Gets, want only the one before the stop", store.gets)
	}
}
