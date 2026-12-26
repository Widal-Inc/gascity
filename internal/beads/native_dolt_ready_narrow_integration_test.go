//go:build integration

package beads

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	beadslib "github.com/steveyegge/beads"
)

// A ready read that names metadata asks the database one small question first
// (native_dolt_ready_narrow.go). These tests put the question and the ordinary
// read over one store on a real Dolt server, holding every row shape a routed
// read meets, and require the same answer in the same order.

// narrowReadsSpy is a storage handle that counts the library's ready reads and
// offers the database of the store beneath it, as the library's own handle does.
// plainReadsSpy beside it hides the database, which is how the ordinary read is
// forced over the same rows.
type narrowReadsSpy struct {
	*plainReadsSpy
	db *sql.DB
}

func (s *narrowReadsSpy) DB() *sql.DB { return s.db }

type narrowReadsFixture struct {
	*plainReadsFixture
	narrow   *narrowReadsSpy
	ordinary *plainReadsSpy
}

// openNarrowReadsFixture opens a store on a throwaway Dolt server, with or
// without a custom active status (a store with one is read the ordinary way,
// tested apart), and fills it with items routed to one pool in every state a
// ready read can meet.
func openNarrowReadsFixture(t *testing.T, withCustomStatus bool) *narrowReadsFixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	for _, key := range []string{"BEADS_DIR", "BEADS_DOLT_SERVER_MODE", "BEADS_DOLT_SHARED_SERVER", "BEADS_DOLT_SERVER_HOST", "BEADS_DOLT_SERVER_PORT", "BD_EVENTS_JOURNAL"} {
		t.Setenv(key, "")
	}
	ctx := context.Background()
	scopeRoot := t.TempDir()
	port := startTestDoltServer(t)
	beadsDir := filepath.Join(scopeRoot, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatalf("create .beads directory: %v", err)
	}
	metadata := fmt.Sprintf(`{"backend":"dolt","database":"beads","dolt_mode":"server","dolt_server_host":"127.0.0.1","dolt_server_port":%d}`, port)
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(metadata), 0o644); err != nil {
		t.Fatalf("write metadata.json: %v", err)
	}
	seed, err := beadslib.OpenBestAvailable(ctx, beadsDir)
	if err != nil {
		t.Skipf("upstream native beads storage unavailable: %v", err)
	}
	if err := seed.SetConfig(ctx, "issue_prefix", "gc"); err != nil {
		_ = seed.Close()
		t.Fatalf("configuring the id prefix: %v", err)
	}
	if withCustomStatus {
		if err := seed.SetConfig(ctx, "status.custom", "review:active"); err != nil {
			_ = seed.Close()
			t.Fatalf("configuring a custom status: %v", err)
		}
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("closing the seed handle: %v", err)
	}
	store, err := newNativeDoltStoreAt(ctx, scopeRoot, nil)
	if err != nil {
		t.Fatalf("opening the native store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.CloseStore(); err != nil {
			t.Errorf("closing the native store: %v", err)
		}
	})
	withDB, ok := store.storage.(interface{ DB() *sql.DB })
	if !ok || withDB.DB() == nil {
		t.Fatal("the store gc itself opens offers no database of its own, so the narrow ready question would never run")
	}
	db := withDB.DB()
	ordinary := &plainReadsSpy{Storage: store.storage}
	narrow := &narrowReadsSpy{plainReadsSpy: &plainReadsSpy{Storage: store.storage}, db: db}
	store.storage = ordinary

	f := &narrowReadsFixture{
		plainReadsFixture: &plainReadsFixture{store: store, spy: ordinary, ids: map[string]string{}},
		narrow:            narrow,
		ordinary:          ordinary,
	}
	create := func(name string, b Bead) string {
		t.Helper()
		if b.Title == "" {
			b.Title = name
		}
		if b.Type == "" {
			b.Type = "task"
		}
		created, err := store.Create(b)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		f.ids[name] = created.ID
		return created.ID
	}
	raw := func(name string, updates map[string]interface{}) {
		t.Helper()
		if err := ordinary.UpdateIssue(ctx, f.ids[name], updates, "narrow-reads-test"); err != nil {
			t.Fatalf("raw update of %s with %v: %v", name, updates, err)
		}
	}
	routed := func(route string) map[string]string { return map[string]string{"gc.routed_to": route} }

	create("routed", Bead{Metadata: routed("pool/a")})
	create("routed-too", Bead{Metadata: routed("pool/a"), Labels: []string{"alpha"}})
	create("routed-assigned", Bead{Metadata: routed("pool/a"), Assignee: "worker-1"})
	create("routed-other", Bead{Metadata: routed("pool/b")})
	create("routed-case", Bead{Metadata: routed("Pool/C")})
	create("routed-run-target", Bead{Metadata: map[string]string{"gc.run_target": "pool/a"}})
	create("unrouted", Bead{Metadata: map[string]string{"gc.kind": "work"}})
	create("bare", Bead{})
	create("in-progress", Bead{Metadata: routed("pool/in-progress")})
	if err := store.Update(f.ids["in-progress"], UpdateOpts{Status: stringPtrForPlainReads("in_progress")}); err != nil {
		t.Fatalf("Update in_progress: %v", err)
	}
	create("closed", Bead{Metadata: routed("pool/closed")})
	if err := store.Close(f.ids["closed"]); err != nil {
		t.Fatalf("Close: %v", err)
	}
	blocker := create("blocker", Bead{})
	create("blocked", Bead{Metadata: routed("pool/blocked")})
	if err := store.DepAdd(f.ids["blocked"], blocker, "blocks"); err != nil {
		t.Fatalf("DepAdd blocks: %v", err)
	}
	create("epic", Bead{Type: "epic", Metadata: routed("pool/epic")})
	create("gate", Bead{Type: "gate", Metadata: routed("pool/gate")})
	create("pinned", Bead{Metadata: routed("pool/pinned")})
	raw("pinned", map[string]interface{}{"pinned": true})
	create("deferred-future", Bead{Metadata: routed("pool/future")})
	raw("deferred-future", map[string]interface{}{"status": "deferred", "defer_until": time.Now().Add(48 * time.Hour).UTC()})
	create("deferred-expired", Bead{Metadata: routed("pool/expired")})
	raw("deferred-expired", map[string]interface{}{"status": "deferred", "defer_until": time.Now().Add(-48 * time.Hour).UTC()})
	create("deferred-indefinite", Bead{Metadata: routed("pool/indefinite")})
	raw("deferred-indefinite", map[string]interface{}{"status": "deferred"})
	create("wisp", Bead{Ephemeral: true, Metadata: routed("pool/wisp")})
	create("wisp-assigned", Bead{Ephemeral: true, Assignee: "worker-2", Metadata: routed("pool/wisp")})
	create("wisp-closed", Bead{Ephemeral: true, Metadata: routed("pool/wisp-closed")})
	if err := store.Close(f.ids["wisp-closed"]); err != nil {
		t.Fatalf("Close wisp: %v", err)
	}
	return f
}

// useNarrow and useOrdinary switch which handle the store reads through; the
// rows beneath are the same.
func (f *narrowReadsFixture) useNarrow()   { f.store.storage = f.narrow }
func (f *narrowReadsFixture) useOrdinary() { f.store.storage = f.ordinary }

// Kills a small question that changes an answer: for every route, assignee and
// tier shape a worker asks with, over rows in every state, the answer with the
// question is the ordinary read's, row for row and in order, and the library's
// ready search is not asked at all when nothing matches.
func TestNativeReadyNarrowAnswersWhatTheOrdinaryReadAnswers(t *testing.T) {
	f := openNarrowReadsFixture(t, false)

	routes := []string{
		"pool/a", "pool/b", "pool/none", "Pool/A", "pool/a ", "pool/c", "pool/in-progress", "pool/closed",
		"pool/blocked", "pool/epic", "pool/gate", "pool/pinned", "pool/future", "pool/expired",
		"pool/indefinite", "pool/wisp", "pool/wisp-closed", "",
	}
	shapes := []struct {
		name string
		q    func(route string) ReadyQuery
	}{
		{"unassigned, both tiers", func(r string) ReadyQuery {
			return ReadyQuery{TierMode: FederatedReadTier, Unassigned: true, MetadataEquals: map[string]string{"gc.routed_to": r}}
		}},
		{"any assignee, both tiers", func(r string) ReadyQuery {
			return ReadyQuery{TierMode: FederatedReadTier, MetadataEquals: map[string]string{"gc.routed_to": r}}
		}},
		{"assigned to worker-1", func(r string) ReadyQuery {
			return ReadyQuery{TierMode: FederatedReadTier, Assignee: "worker-1", MetadataEquals: map[string]string{"gc.routed_to": r}}
		}},
		{"assigned to a worker who has none", func(r string) ReadyQuery {
			return ReadyQuery{TierMode: FederatedReadTier, Assignee: "worker-9", MetadataEquals: map[string]string{"gc.routed_to": r}}
		}},
		{"durable tier only", func(r string) ReadyQuery {
			return ReadyQuery{TierMode: TierIssues, Unassigned: true, MetadataEquals: map[string]string{"gc.routed_to": r}}
		}},
		{"run target key", func(r string) ReadyQuery {
			return ReadyQuery{TierMode: FederatedReadTier, Unassigned: true, MetadataEquals: map[string]string{"gc.run_target": r}}
		}},
		{"two keys", func(r string) ReadyQuery {
			return ReadyQuery{TierMode: FederatedReadTier, MetadataEquals: map[string]string{"gc.routed_to": r, "gc.kind": "work"}}
		}},
	}
	// Routes only rows the question rules out hold: in progress, closed, blocked,
	// deferred beyond now or indefinitely, closed in the wisps table, and none.
	ruledOut := map[string]bool{
		"pool/none": true, "pool/in-progress": true, "pool/closed": true, "pool/blocked": true,
		"pool/future": true, "pool/indefinite": true, "pool/wisp-closed": true, "": true,
	}
	narrowedToNothing := 0
	for _, shape := range shapes {
		for _, route := range routes {
			q := shape.q(route)
			label := fmt.Sprintf("%s, route %q", shape.name, route)

			f.useOrdinary()
			want, err := f.store.Ready(q)
			if err != nil {
				t.Fatalf("%s: ordinary Ready: %v", label, err)
			}
			wantOrdered, _, err := f.store.ReadyOrdered(q, ReadyOrderCanonical)
			if err != nil {
				t.Fatalf("%s: ordinary ReadyOrdered: %v", label, err)
			}

			f.useNarrow()
			before := f.narrow.readies.Load()
			got, err := f.store.Ready(q)
			if err != nil {
				t.Fatalf("%s: Ready with the small question: %v", label, err)
			}
			if diff := diffPlainReadBeads(got, want); diff != "" {
				t.Errorf("%s: Ready with the small question differs from the ordinary read:\n%s", label, diff)
			}
			ranOrdinary := f.narrow.readies.Load() - before
			if len(want) == 0 {
				// The question over-approximates, so it may show a row the
				// ordinary read then drops (a gate, a pinned row, a route that
				// differs in case or by a trailing blank): then the ordinary
				// read ran and answered. Where no row can be shown, it is not
				// asked at all.
				if ruledOut[route] {
					narrowedToNothing++
					if ranOrdinary != 0 {
						t.Errorf("%s: the ready search ran %d times for a read the question rules out, want none", label, ranOrdinary)
					}
				}
				if got != nil {
					t.Errorf("%s: an empty answer is %#v, want nil as the ordinary read returns", label, got)
				}
			}
			gotOrdered, _, err := f.store.ReadyOrdered(q, ReadyOrderCanonical)
			if err != nil {
				t.Fatalf("%s: ReadyOrdered with the small question: %v", label, err)
			}
			if diff := diffPlainReadBeads(gotOrdered, wantOrdered); diff != "" {
				t.Errorf("%s: ReadyOrdered with the small question differs from the ordinary read:\n%s", label, diff)
			}
		}
	}
	if narrowedToNothing == 0 {
		t.Fatal("no read in the matrix found nothing, so the small question was never the answer")
	}

	// The rows the matrix must have found, so a fixture that stopped producing
	// them cannot turn the comparison into two empty answers.
	f.useNarrow()
	got, err := f.store.Ready(ReadyQuery{TierMode: FederatedReadTier, MetadataEquals: map[string]string{"gc.routed_to": "pool/a"}})
	if err != nil {
		t.Fatalf("route pool/a: %v", err)
	}
	have := make(map[string]bool, len(got))
	for _, b := range got {
		have[b.ID] = true
	}
	for _, name := range []string{"routed", "routed-too", "routed-assigned"} {
		if !have[f.ids[name]] {
			t.Errorf("route pool/a does not find %s; found %v", name, got)
		}
	}
}

// Kills a small question that misses a row the library would wake: a deferral
// whose date has passed is open to the library after its own sweep, so a read
// that finds only that row must not be answered "nothing".
func TestNativeReadyNarrowSeesAnExpiredDeferral(t *testing.T) {
	f := openNarrowReadsFixture(t, false)
	f.useNarrow()
	got, err := f.store.Ready(ReadyQuery{TierMode: FederatedReadTier, Unassigned: true, MetadataEquals: map[string]string{"gc.routed_to": "pool/expired"}})
	if err != nil {
		t.Fatalf("Ready: %v", err)
	}
	if len(got) != 1 || got[0].ID != f.ids["deferred-expired"] {
		t.Fatalf("a read for the one expired deferral found %v, want %s", got, f.ids["deferred-expired"])
	}
	future, err := f.store.Ready(ReadyQuery{TierMode: FederatedReadTier, Unassigned: true, MetadataEquals: map[string]string{"gc.routed_to": "pool/future"}})
	if err != nil {
		t.Fatalf("Ready for the future deferral: %v", err)
	}
	if len(future) != 0 {
		t.Fatalf("a read for a deferral that has not expired found %v, want nothing", future)
	}
}

// Kills a small question that runs on a store where a custom status makes items
// ready: such a row is not one the question models, so the store reads the
// ordinary way and finds it.
func TestNativeReadyNarrowLeavesAStoreWithACustomActiveStatusToTheOrdinaryRead(t *testing.T) {
	f := openNarrowReadsFixture(t, true)
	ctx := context.Background()
	f.useOrdinary()
	created, err := f.store.Create(Bead{Title: "in review", Type: "task", Metadata: map[string]string{"gc.routed_to": "pool/review"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := f.ordinary.UpdateIssue(ctx, created.ID, map[string]interface{}{"status": "review"}, "narrow-reads-test"); err != nil {
		t.Fatalf("raw update: %v", err)
	}
	f.useNarrow()
	before := f.narrow.readies.Load()
	got, err := f.store.Ready(ReadyQuery{TierMode: FederatedReadTier, Unassigned: true, MetadataEquals: map[string]string{"gc.routed_to": "pool/review"}})
	if err != nil {
		t.Fatalf("Ready: %v", err)
	}
	if len(got) != 1 || got[0].ID != created.ID {
		t.Fatalf("a read for the item in an active custom status found %v, want %s", got, created.ID)
	}
	if f.narrow.readies.Load() == before {
		t.Error("the library's ready search did not run on a store with a custom active status")
	}
}

// Kills a small question taken for a handle that cannot ask it: a handle with no
// database of its own reads the ordinary way.
func TestNativeReadyNarrowNeedsADatabase(t *testing.T) {
	f := openNarrowReadsFixture(t, false)
	f.useOrdinary()
	before := f.ordinary.readies.Load()
	got, err := f.store.Ready(ReadyQuery{TierMode: FederatedReadTier, Unassigned: true, MetadataEquals: map[string]string{"gc.routed_to": "pool/none"}})
	if err != nil {
		t.Fatalf("Ready: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("found %v for a route nothing holds", got)
	}
	if f.ordinary.readies.Load() == before {
		t.Error("a handle without a database did not read the ordinary way")
	}
}
