package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
)

// retentionGateStore holds the retention clean-up's read of the closed
// tracking records until release is closed, as a store that answers slowly
// would, and counts how many times the clean-up asked.
type retentionGateStore struct {
	beads.Store
	entered chan struct{}
	release chan struct{}
	reads   atomic.Int64
	once    sync.Once
}

func (s *retentionGateStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if q.Status == "closed" && q.Label == labelOrderTracking {
		s.reads.Add(1)
		s.once.Do(func() { close(s.entered) })
		<-s.release
	}
	return s.Store.List(q)
}

// newRetentionLaneRuntime builds a phase-fixture runtime whose city store is a
// retentionGateStore holding minClosedOrderTrackingRetained+100 closed
// tracking records past their TTL, so a clean-up deletes exactly its budget of
// 100, and one whose backup is fresh enough for a bulk delete.
func newRetentionLaneRuntime(t *testing.T) (*CityRuntime, *retentionGateStore, *recordingOrderDispatcher, *bytes.Buffer) {
	t.Helper()
	cr, _ := newPhaseFixtureRuntime(t, false, false)
	backupDir := filepath.Join(cr.cityPath, ".beads", "backup")
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		t.Fatal(err)
	}
	state := fmt.Sprintf(`{"timestamp":%q}`, time.Now().Add(-time.Hour).Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(backupDir, "backup_state.json"), []byte(state), 0o644); err != nil {
		t.Fatal(err)
	}
	seed := make([]beads.Bead, 0, minClosedOrderTrackingRetained+100)
	for i := range minClosedOrderTrackingRetained + orderTrackingRetentionWatchdogDeleteBudget {
		seed = append(seed, beads.Bead{
			ID:        fmt.Sprintf("track-%03d", i),
			Title:     "order:track",
			Status:    "closed",
			Type:      "task",
			CreatedAt: time.Now().Add(-8*24*time.Hour + time.Duration(i)*time.Minute),
			Labels:    []string{"order-run:track", labelOrderTracking},
			Ephemeral: true,
		})
	}
	gate := &retentionGateStore{
		Store:   beads.NewMemStoreFrom(1000, seed, nil),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	cs := newControllerState(context.Background(), cr.cfg, cr.sp, events.NewFake(), "test-city", cr.cityPath)
	cs.cityBeadStore = gate
	cr.setControllerState(cs)
	od := &recordingOrderDispatcher{}
	cr.od = od
	cr.wispIndexMigrationApplied = true
	var stderr bytes.Buffer
	cr.stderr = &stderr
	// Whatever a failed assertion leaves running must not outlive the test.
	t.Cleanup(func() {
		select {
		case <-gate.release:
		default:
			close(gate.release)
		}
		cr.stopOrderTrackingRetention()
	})
	return cr, gate, od, &stderr
}

// While the retention clean-up runs, every order pass still dispatches, no
// second clean-up starts, and the clean-up finishes its work once it can.
func TestOrdersPassDoesNotWaitForRetentionCleanUp(t *testing.T) {
	cr, gate, od, stderr := newRetentionLaneRuntime(t)

	passDone := make(chan struct{})
	go func() {
		defer close(passDone)
		cr.dispatchOrdersLocked(context.Background(), cr.cityPath, 0, cr.cfg)
	}()
	select {
	case <-passDone:
	case <-time.After(30 * time.Second):
		t.Fatal("the order pass waited for the retention clean-up")
	}
	select {
	case <-gate.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the retention clean-up never started")
	}
	if got := od.calls.Load(); got != 1 {
		t.Fatalf("dispatches after the first pass = %d, want 1", got)
	}

	// A later pass while the clean-up is still running: it is due by the
	// clock, but one runs at a time, and the pass is not held up.
	cr.orderTrackingRetentionWatchdogLast = time.Time{}
	cr.dispatchOrdersLocked(context.Background(), cr.cityPath, 0, cr.cfg)
	if got := od.calls.Load(); got != 2 {
		t.Fatalf("dispatches after the second pass = %d, want 2", got)
	}
	if !cr.orderTrackingRetentionWatchdogLast.IsZero() {
		t.Fatal("a second clean-up was started while the first was running")
	}
	if got := gate.reads.Load(); got != 1 {
		t.Fatalf("clean-ups started = %d, want 1", got)
	}

	close(gate.release)
	cr.ordersLaneOf().retentionWG.Wait() // let it finish; a stop would cancel it
	if got := stderr.String(); !strings.Contains(got, "pruned 100 closed bead(s)") {
		t.Fatalf("stderr = %q, want the clean-up to prune 100", got)
	}
	left, err := gate.Store.List(beads.ListQuery{Label: labelOrderTracking, IncludeClosed: true, TierMode: beads.TierBoth})
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != minClosedOrderTrackingRetained {
		t.Fatalf("%d tracking records left, want the floor of %d", len(left), minClosedOrderTrackingRetained)
	}
}

// The city's start does not run the clean-up, and the first pass after the
// city is ready does.
func TestRetentionCleanUpWaitsForTheCityToBeReady(t *testing.T) {
	cr, gate, _, stderr := newRetentionLaneRuntime(t)
	close(gate.release)

	cr.startingUp.Store(true)
	cr.dispatchOrdersLocked(context.Background(), cr.cityPath, 0, cr.cfg)
	cr.stopOrderTrackingRetention()
	if got := gate.reads.Load(); got != 0 {
		t.Fatalf("the clean-up read the store %d time(s) while the city was starting", got)
	}
	if !cr.orderTrackingRetentionWatchdogLast.IsZero() {
		t.Fatal("the start pass spent the clean-up's interval")
	}

	cr.startingUp.Store(false)
	cr.dispatchOrdersLocked(context.Background(), cr.cityPath, 0, cr.cfg)
	select {
	case <-gate.entered:
	case <-time.After(30 * time.Second):
		t.Fatalf("the clean-up never started after the city was ready (stderr %q)", stderr.String())
	}
	cr.ordersLaneOf().retentionWG.Wait() // let it finish; a stop would cancel it
	if got := gate.reads.Load(); got != 1 {
		t.Fatalf("clean-ups after the city was ready = %d, want 1 (stderr %q)", got, stderr.String())
	}
}

// stopOrderTrackingRetention ends a clean-up that has not yet read the store.
func TestStopOrderTrackingRetentionWaitsForARunningCleanUp(t *testing.T) {
	cr, gate, _, _ := newRetentionLaneRuntime(t)
	cr.dispatchOrdersLocked(context.Background(), cr.cityPath, 0, cr.cfg)
	<-gate.entered

	stopped := make(chan struct{})
	go func() {
		cr.stopOrderTrackingRetention()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Fatal("stop returned while the clean-up was still reading the store")
	case <-time.After(200 * time.Millisecond):
	}
	close(gate.release)
	select {
	case <-stopped:
	case <-time.After(30 * time.Second):
		t.Fatal("stop did not return after the clean-up finished")
	}
}

// retentionSweepFixture seeds one store with expired closed tracking records
// (track-000 the oldest) past the floor of recent ones, and an open step under
// each of the newest held of them, which the sweep reaches first: it looks at
// the newest candidates first, so the kept records stand in the path of the
// loop, ahead of the clean ones it takes.
func retentionSweepFixture(t *testing.T, now time.Time, expired, held int) (*beads.MemStore, orderTrackingRetentionPolicy) {
	t.Helper()
	policy := orderTrackingRetentionPolicy{deleteAfterClose: 24 * time.Hour, retainLast: minClosedOrderTrackingRetained}
	seed := make([]beads.Bead, 0, minClosedOrderTrackingRetained+expired)
	for i := range minClosedOrderTrackingRetained + expired {
		seed = append(seed, beads.Bead{
			ID:        fmt.Sprintf("track-%03d", i),
			Title:     "order:track",
			Status:    "closed",
			Type:      "task",
			CreatedAt: now.Add(-48*time.Hour + time.Duration(i)*time.Minute),
			Labels:    []string{"order-run:track", labelOrderTracking},
			Ephemeral: true,
		})
	}
	mem := beads.NewMemStoreFrom(1000, seed, nil)
	for i := range held {
		if _, err := mem.Create(beads.Bead{Title: "open step", ParentID: fmt.Sprintf("track-%03d", expired-1-i)}); err != nil {
			t.Fatal(err)
		}
	}
	return mem, policy
}

// With 100 expired records, the sweep reads the open items once to screen them
// and once to re-check the ones it deletes, however many it screens, and keeps
// a record that still has an open step.
func TestRetentionSweepChecksExpiredRecordsTogether(t *testing.T) {
	now := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	mem, policy := retentionSweepFixture(t, now, 101, 1)
	store := &strandRecordingStore{Store: mem, batched: true}

	deleted, err := sweepClosedOrderTrackingRetentionBounded(context.Background(), store, now, policy, nil, 100)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if deleted != 100 {
		t.Fatalf("deleted = %d, want 100", deleted)
	}
	// The record with an open step is the newest candidate, so the sweep meets
	// it first and keeps it; every other candidate is pruned.
	if _, err := mem.Get("track-100"); err != nil {
		t.Fatalf("the record with an open step was deleted: %v", err)
	}
	for _, id := range []string{"track-000", "track-099"} {
		if _, err := mem.Get(id); !errors.Is(err, beads.ErrNotFound) {
			t.Fatalf("%s should be pruned, Get err = %v", id, err)
		}
	}
	// The closed records, the screen and the re-check: three lists, not a few
	// per record.
	if got := len(store.queries); got != 3 {
		t.Fatalf("the sweep made %d lists, want 3: %+v", got, store.queries)
	}
}

// Many kept records do not cost a read each: the screen is one read, and the
// first records past the kept ones fill the budget.
func TestRetentionSweepWithManyKeptRecordsReadsOpenItemsOnce(t *testing.T) {
	now := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	mem, policy := retentionSweepFixture(t, now, 120, 40)
	store := &strandRecordingStore{Store: mem, batched: true}

	deleted, err := sweepClosedOrderTrackingRetentionBounded(context.Background(), store, now, policy, nil, 50)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if deleted != 50 {
		t.Fatalf("deleted = %d, want the budget of 50", deleted)
	}
	// The 40 newest candidates (track-080 to track-119) have open steps and are
	// met first; the 50 after them (track-079 to track-030) are the clean ones
	// taken, and the 30 oldest are left for a later sweep.
	for i := 80; i < 120; i++ {
		if _, err := mem.Get(fmt.Sprintf("track-%03d", i)); err != nil {
			t.Fatalf("track-%03d has an open step and must be kept: %v", i, err)
		}
	}
	for i := 30; i < 80; i++ {
		if _, err := mem.Get(fmt.Sprintf("track-%03d", i)); !errors.Is(err, beads.ErrNotFound) {
			t.Fatalf("track-%03d should be pruned, Get err = %v", i, err)
		}
	}
	for i := range 30 {
		if _, err := mem.Get(fmt.Sprintf("track-%03d", i)); err != nil {
			t.Fatalf("track-%03d is past the budget and must be left: %v", i, err)
		}
	}
	if got := len(store.queries); got != 3 {
		t.Fatalf("the sweep made %d lists, want 3 whatever the number kept: %+v", got, store.queries)
	}
}

// cancelOnOpenListStore cancels a context when the sweep has read the open
// items, as a stop that arrives during the screen.
type cancelOnOpenListStore struct {
	beads.Store
	cancel context.CancelFunc
}

func (s *cancelOnOpenListStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	got, err := s.Store.List(q)
	if q.AllowScan && q.Status == "" && !q.IncludeClosed && s.cancel != nil {
		s.cancel()
	}
	return got, err
}

// A stop that arrives while the sweep screens its candidates ends it before
// the delete: nothing is deleted, and a stop before the sweep reads nothing.
func TestRetentionSweepStopsAtItsContext(t *testing.T) {
	now := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)

	mem, policy := retentionSweepFixture(t, now, 20, 0)
	ctx, cancel := context.WithCancel(context.Background())
	store := &cancelOnOpenListStore{Store: mem, cancel: cancel}
	deleted, err := sweepClosedOrderTrackingRetentionBounded(ctx, store, now, policy, nil, 100)
	if deleted != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("sweep stopped during the screen = (%d, %v), want (0, context.Canceled)", deleted, err)
	}
	for i := range minClosedOrderTrackingRetained + 20 {
		if _, err := mem.Get(fmt.Sprintf("track-%03d", i)); err != nil {
			t.Fatalf("track-%03d deleted after the stop: %v", i, err)
		}
	}

	rec := &strandRecordingStore{Store: mem}
	stopped, stop := context.WithCancel(context.Background())
	stop()
	deleted, err = sweepClosedOrderTrackingRetentionAcrossStoresBounded(stopped, []beads.Store{rec}, now, policy, nil, 100)
	if deleted != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("sweep stopped before it began = (%d, %v), want (0, context.Canceled)", deleted, err)
	}
	if len(rec.queries) != 0 {
		t.Fatalf("a stopped sweep read the store: %+v", rec.queries)
	}
}

// A stop reaches a clean-up that is waiting on the store: once the read comes
// back, it deletes nothing, and the stop returns.
func TestStopOrderTrackingRetentionDeletesNothingAfterTheStop(t *testing.T) {
	cr, gate, _, _ := newRetentionLaneRuntime(t)
	cr.dispatchOrdersLocked(context.Background(), cr.cityPath, 0, cr.cfg)
	<-gate.entered

	// Learn of the stop's cancel by wrapping it, so the store's read returns
	// only after the clean-up's context is canceled, however long that takes.
	lane := cr.ordersLaneOf()
	canceled := make(chan struct{})
	var once sync.Once
	lane.retentionMu.Lock()
	cancel := lane.retentionCancel
	lane.retentionCancel = func() {
		cancel()
		once.Do(func() { close(canceled) })
	}
	lane.retentionMu.Unlock()

	stopped := make(chan struct{})
	go func() {
		cr.stopOrderTrackingRetention()
		close(stopped)
	}()
	select {
	case <-canceled:
	case <-time.After(30 * time.Second):
		t.Fatal("stop did not cancel the clean-up")
	}
	close(gate.release)
	select {
	case <-stopped:
	case <-time.After(30 * time.Second):
		t.Fatal("stop did not return")
	}
	left, err := gate.Store.List(beads.ListQuery{Label: labelOrderTracking, IncludeClosed: true, TierMode: beads.TierBoth})
	if err != nil {
		t.Fatal(err)
	}
	if want := minClosedOrderTrackingRetained + orderTrackingRetentionWatchdogDeleteBudget; len(left) != want {
		t.Fatalf("%d tracking records left after the stop, want all %d", len(left), want)
	}
}
