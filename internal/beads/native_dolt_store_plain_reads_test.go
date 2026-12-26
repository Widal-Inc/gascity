package beads

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	beadslib "github.com/steveyegge/beads"
	"github.com/steveyegge/beads/issueops"
)

// The plain-search door (native_dolt_store_plain_reads.go) must hand back what
// the reader role hands back. These tests put both doors over one embedded
// store holding every row shape a listing meets, and compare the answers row
// by row, in order.

// plainReadsSpy counts the plain reads a store makes and forwards them, with
// the two edge reads the plain door asks the handle for.
type plainReadsSpy struct {
	beadslib.Storage
	searches  atomic.Int64
	readies   atomic.Int64
	refuse    atomic.Bool
	lastFound atomic.Pointer[beadslib.IssueFilter]
}

func (s *plainReadsSpy) SearchIssues(ctx context.Context, query string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
	s.searches.Add(1)
	s.lastFound.Store(&filter)
	if s.refuse.Load() {
		return nil, &beadslib.ErrUnsupported{Op: "SearchIssues", Backend: "served"}
	}
	return s.Storage.SearchIssues(ctx, query, filter)
}

func (s *plainReadsSpy) GetReadyWork(ctx context.Context, filter beadslib.WorkFilter) ([]*beadslib.Issue, error) {
	s.readies.Add(1)
	if s.refuse.Load() {
		return nil, &beadslib.ErrUnsupported{Op: "GetReadyWork", Backend: "served"}
	}
	return s.Storage.GetReadyWork(ctx, filter)
}

func (s *plainReadsSpy) GetAllDependencyRecords(ctx context.Context) (map[string][]*beadslib.Dependency, error) {
	return s.Storage.(nativeAllEdgesReader).GetAllDependencyRecords(ctx)
}

func (s *plainReadsSpy) GetDependencyRecordsForIssues(ctx context.Context, ids []string) (map[string][]*beadslib.Dependency, error) {
	return s.Storage.(nativeEdgesForIssuesReader).GetDependencyRecordsForIssues(ctx, ids)
}

// plainReadsBareSpy is a handle that offers the plain searches but neither
// edge read, as a double or a wrapper over the library's store would.
type plainReadsBareSpy struct {
	beadslib.Storage
	searches atomic.Int64
}

func (s *plainReadsBareSpy) SearchIssues(ctx context.Context, query string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
	s.searches.Add(1)
	return s.Storage.SearchIssues(ctx, query, filter)
}

type plainReadsFixture struct {
	store *NativeDoltStore
	spy   *plainReadsSpy
	ids   map[string]string
}

// openPlainReadsFixture opens a real embedded workspace and fills it with the
// rows the comparison has to cover: open, in-progress, closed, pinned (by flag
// and by status), custom-status, deferred (future and expired), blocked,
// no-history and wisp rows, with labels, metadata, an assignee, a parent, a
// blocks edge, an external edge and a wisp edge into a durable row.
func openPlainReadsFixture(t *testing.T) *plainReadsFixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	for _, key := range []string{"BEADS_DIR", "BEADS_DOLT_SERVER_MODE", "BEADS_DOLT_SHARED_SERVER", "BEADS_DOLT_SERVER_HOST", "BEADS_DOLT_SERVER_PORT", "BD_EVENTS_JOURNAL"} {
		t.Setenv(key, "")
	}
	ctx := context.Background()
	root := t.TempDir()
	seed, err := OpenNativeStorage(ctx, root, nil)
	if err != nil {
		t.Skipf("the linked beads library cannot open an embedded workspace here: %v", err)
	}
	if err := seed.SetConfig(ctx, "issue_prefix", "gc"); err != nil {
		_ = seed.Close()
		t.Fatalf("configuring the id prefix: %v", err)
	}
	if err := seed.SetConfig(ctx, "status.custom", "review:active"); err != nil {
		_ = seed.Close()
		t.Fatalf("configuring a custom status: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("closing the seed handle: %v", err)
	}
	store, err := OpenNativeDoltStoreAt(ctx, root, nil)
	if err != nil {
		t.Fatalf("opening the native store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.CloseStore(); err != nil {
			t.Errorf("closing the native store: %v", err)
		}
	})
	spy := &plainReadsSpy{Storage: store.storage}
	store.storage = spy

	f := &plainReadsFixture{store: store, spy: spy, ids: map[string]string{}}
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
		if err := spy.UpdateIssue(ctx, f.ids[name], updates, "plain-reads-test"); err != nil {
			t.Fatalf("raw update of %s with %v: %v", name, updates, err)
		}
	}
	one, zero := 1, 0

	parent := create("parent", Bead{Type: "epic", Labels: []string{"alpha"}})
	create("child-a", Bead{ParentID: parent, Priority: &zero, Labels: []string{"alpha", "beta"}, Metadata: map[string]string{"gc.kind": "work"}})
	create("child-b", Bead{ParentID: parent, Priority: &one, Assignee: "worker-1"})
	blocker := create("blocker", Bead{Metadata: map[string]string{"gc.kind": "work"}})
	dependent := create("blocked", Bead{})
	if err := store.DepAdd(dependent, blocker, "blocks"); err != nil {
		t.Fatalf("DepAdd blocks: %v", err)
	}
	if err := store.DepAdd(dependent, "external:zz-9", "blocks"); err != nil {
		t.Fatalf("DepAdd external: %v", err)
	}
	create("in-progress", Bead{Assignee: "worker-2"})
	if err := store.Update(f.ids["in-progress"], UpdateOpts{Status: stringPtrForPlainReads("in_progress")}); err != nil {
		t.Fatalf("Update in_progress: %v", err)
	}
	create("closed", Bead{})
	if err := store.Close(f.ids["closed"]); err != nil {
		t.Fatalf("Close: %v", err)
	}
	create("closed-child", Bead{ParentID: parent})
	if err := store.Close(f.ids["closed-child"]); err != nil {
		t.Fatalf("Close child: %v", err)
	}
	create("pinned-status", Bead{})
	raw("pinned-status", map[string]interface{}{"status": "pinned"})
	create("pinned-flag", Bead{})
	raw("pinned-flag", map[string]interface{}{"pinned": true})
	create("custom-status", Bead{})
	raw("custom-status", map[string]interface{}{"status": "review"})
	create("deferred-future", Bead{})
	raw("deferred-future", map[string]interface{}{"status": "deferred", "defer_until": time.Now().Add(48 * time.Hour).UTC()})
	create("deferred-expired", Bead{})
	raw("deferred-expired", map[string]interface{}{"status": "deferred", "defer_until": time.Now().Add(-48 * time.Hour).UTC()})
	create("deferred-indefinite", Bead{})
	raw("deferred-indefinite", map[string]interface{}{"status": "deferred"})
	create("message", Bead{Type: "message", Assignee: "worker-1", From: "worker-2"})
	create("gate", Bead{Type: "gate"})
	create("wisp", Bead{Ephemeral: true, Labels: []string{"alpha"}, Metadata: map[string]string{"gc.kind": "step"}})
	create("wisp-with-edge", Bead{Ephemeral: true, Assignee: "worker-1"})
	if err := store.DepAdd(f.ids["wisp-with-edge"], blocker, "blocks"); err != nil {
		t.Fatalf("DepAdd wisp edge: %v", err)
	}
	create("no-history", Bead{NoHistory: true, Metadata: map[string]string{"gc.kind": "step"}})
	create("wisp-closed", Bead{Ephemeral: true})
	if err := store.Close(f.ids["wisp-closed"]); err != nil {
		t.Fatalf("Close wisp: %v", err)
	}
	return f
}

func stringPtrForPlainReads(s string) *string { return &s }

// normalizedPlainReadBeads clears what two reads of one row may spell
// differently without meaning anything different: the zone a timestamp carries.
func normalizedPlainReadBeads(in []Bead) []Bead {
	out := make([]Bead, len(in))
	for i, b := range in {
		b.CreatedAt = b.CreatedAt.UTC()
		b.UpdatedAt = b.UpdatedAt.UTC()
		if b.DeferUntil != nil {
			u := b.DeferUntil.UTC()
			b.DeferUntil = &u
		}
		// The role aggregates a row's edges with JSON_ARRAYAGG, which has no
		// defined order (the library says so); the plain door sorts them. The
		// edge set is what must agree, so both sides are put in one order.
		if len(b.Dependencies) > 0 {
			deps := append([]Dep(nil), b.Dependencies...)
			sort.Slice(deps, func(a, c int) bool {
				if deps[a].DependsOnID != deps[c].DependsOnID {
					return deps[a].DependsOnID < deps[c].DependsOnID
				}
				return deps[a].Type < deps[c].Type
			})
			b.Dependencies = deps
		}
		out[i] = b
	}
	return out
}

func diffPlainReadBeads(got, want []Bead) string {
	got, want = normalizedPlainReadBeads(got), normalizedPlainReadBeads(want)
	var problems []string
	gotIDs, wantIDs := make([]string, len(got)), make([]string, len(want))
	for i, b := range got {
		gotIDs[i] = b.ID
	}
	for i, b := range want {
		wantIDs[i] = b.ID
	}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		problems = append(problems, fmt.Sprintf("ids (order matters):\n  plain: %v\n  role:  %v", gotIDs, wantIDs))
	}
	byID := make(map[string]Bead, len(want))
	for _, b := range want {
		byID[b.ID] = b
	}
	for _, b := range got {
		if w, ok := byID[b.ID]; ok && !reflect.DeepEqual(b, w) {
			problems = append(problems, fmt.Sprintf("row %s:\n  plain: %+v\n  role:  %+v", b.ID, b, w))
		}
	}
	return strings.Join(problems, "\n")
}

// Kills a plain door that answers a different set, order, label list, edge list,
// parent or revision than the role: every listing shape gc sends for an unkeyed
// read, and every ready shape, on one store holding every row kind.
func TestNativeDoltStorePlainReadsAnswerWhatTheRoleAnswers(t *testing.T) {
	f := openPlainReadsFixture(t)

	closedOut := []beadslib.Status{beadslib.StatusClosed}
	openOnly := []beadslib.Status{beadslib.StatusClosed, beadslib.StatusInProgress}
	listQueries := map[string]struct {
		query   ListQuery
		exclude []beadslib.Status
	}{
		"not closed, both tiers (the cache refresh)": {cacheFullScanQuery(), closedOut},
		"not closed, default tier":                   {ListQuery{AllowScan: true}, closedOut},
		"closed included":                            {ListQuery{AllowScan: true, IncludeClosed: true}, nil},
		"gc open":                                    {ListQuery{Status: "open", AllowScan: true}, openOnly},
		"raw open (the controller's live read)":      {ListQuery{Status: "open", Live: true, AllowScan: true}, nil},
		"in progress":                                {ListQuery{Status: "in_progress", AllowScan: true}, nil},
		"closed":                                     {ListQuery{Status: "closed", IncludeClosed: true, AllowScan: true}, nil},
		"durable tier":                               {ListQuery{AllowScan: true, TierMode: TierIssues}, closedOut},
		"wisp tier":                                  {ListQuery{AllowScan: true, TierMode: TierWisps, IncludeClosed: true}, nil},
	}
	for name, tc := range listQueries {
		query := tc.query
		t.Run("list/"+name, func(t *testing.T) {
			f.store.plainReadsOff.Store(true)
			want, err := f.store.List(query)
			f.store.plainReadsOff.Store(false)
			if err != nil {
				t.Fatalf("List through the role: %v", err)
			}
			before := f.spy.searches.Load()
			got, err := f.store.List(query)
			if err != nil {
				t.Fatalf("List through the plain search: %v", err)
			}
			if f.spy.searches.Load() == before {
				t.Fatal("the plain search was not used: the comparison proves nothing")
			}
			if len(want) == 0 {
				t.Fatal("fixture: the role answered no rows")
			}
			sent := f.spy.lastFound.Load()
			if sent == nil || !reflect.DeepEqual(sent.ExcludeStatus, tc.exclude) {
				t.Errorf("the plain search left out %+v, want %v", sent, tc.exclude)
			}
			if len(tc.exclude) > 0 {
				// What the database no longer sends must not take a row gc keeps
				// with it: a status gc folds into open (pinned, a custom one, a
				// deferral) survives both exclusions.
				listed := map[string]bool{}
				for _, b := range got {
					listed[b.ID] = true
				}
				for _, kept := range []string{"pinned-status", "pinned-flag", "custom-status", "deferred-future", "deferred-indefinite"} {
					if !listed[f.ids[kept]] {
						t.Errorf("the %s row (%s) is missing from the listing", kept, f.ids[kept])
					}
				}
			}
			if diff := diffPlainReadBeads(got, want); diff != "" {
				t.Errorf("the plain search and the role disagree:\n%s", diff)
			}
		})
	}

	readyQueries := map[string]ReadyQuery{
		"both tiers":     {TierMode: TierBoth},
		"durable tier":   {TierMode: TierIssues},
		"wisp tier":      {TierMode: TierWisps},
		"assignee":       {TierMode: TierBoth, Assignee: "worker-1"},
		"unassigned":     {TierMode: TierBoth, Unassigned: true},
		"metadata match": {TierMode: TierBoth, MetadataEquals: map[string]string{"gc.kind": "work"}},
	}
	for name, query := range readyQueries {
		t.Run("ready/"+name, func(t *testing.T) {
			f.store.plainReadsOff.Store(true)
			want, err := f.store.Ready(query)
			f.store.plainReadsOff.Store(false)
			if err != nil {
				t.Fatalf("Ready through the role: %v", err)
			}
			before := f.spy.readies.Load()
			got, err := f.store.Ready(query)
			if err != nil {
				t.Fatalf("Ready through the plain search: %v", err)
			}
			if f.spy.readies.Load() == before {
				t.Fatal("the plain ready search was not used: the comparison proves nothing")
			}
			if diff := diffPlainReadBeads(got, want); diff != "" {
				t.Errorf("the plain ready search and the role disagree:\n%s", diff)
			}
		})
	}

	// The fixture has to hold what the comparison claims to cover.
	all, err := f.store.List(ListQuery{AllowScan: true, IncludeClosed: true, TierMode: TierBoth})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	seen := map[string]Bead{}
	for _, b := range all {
		seen[b.ID] = b
	}
	for name, id := range f.ids {
		if _, ok := seen[id]; !ok {
			t.Errorf("fixture: %s (%s) is not listed at all", name, id)
		}
	}
	if b := seen[f.ids["child-a"]]; b.ParentID != f.ids["parent"] || len(b.Labels) != 2 || b.Metadata["gc.kind"] != "work" {
		t.Errorf("fixture: child-a carries parent %q, labels %v, metadata %v", b.ParentID, b.Labels, b.Metadata)
	}
	if b := seen[f.ids["blocked"]]; len(b.Dependencies) != 2 {
		t.Errorf("fixture: the blocked bead's edges = %v, want a blocks edge and an external one", b.Dependencies)
	}
	if b := seen[f.ids["wisp-with-edge"]]; len(b.Dependencies) != 1 {
		t.Errorf("fixture: the wisp's edges = %v, want one", b.Dependencies)
	}
	if b := seen[f.ids["no-history"]]; !b.NoHistory {
		t.Errorf("fixture: no-history row %+v is not flagged no-history", b)
	}
}

// Kills a plain door that opens for a keyed, bounded, typed or sorted read, or
// for a request carrying a field it was never taught: those stay the role's.
func TestNativePlainReadEligibilityIsExactlyTheUnkeyedShapes(t *testing.T) {
	unlimited := 0
	ten := 10
	eligible := nativeListReadRequest()
	eligible.Limit = &unlimited

	named := eligible
	named.Status = "in_progress"
	custom := eligible
	custom.Status = "review"
	bounded := eligible
	bounded.Limit = &ten
	unbounded := eligible
	unbounded.Limit = nil
	withParent := eligible
	withParent.ParentID = "gc-1"
	withAssignee := eligible
	withAssignee.Assignee = "w"
	withLabel := eligible
	withLabel.Labels = []string{"x"}
	withMetadata := eligible
	withMetadata.MetadataFields = map[string]string{"k": "v"}
	withType := eligible
	withType.IssueType = "task"
	withSort := eligible
	withSort.SortBy = "created"
	withBound := eligible
	withBound.CreatedBefore = zeroTimePtr(time.Unix(1, 0))
	withoutLift := eligible
	withoutLift.IncludeEphemeral = false

	for name, tc := range map[string]struct {
		req  issueops.ListRequest
		want bool
	}{
		"unkeyed, unbounded":    {eligible, true},
		"named status":          {named, true},
		"custom status":         {custom, false},
		"bounded":               {bounded, false},
		"no explicit limit":     {unbounded, false},
		"parent":                {withParent, false},
		"assignee":              {withAssignee, false},
		"label":                 {withLabel, false},
		"metadata":              {withMetadata, false},
		"type":                  {withType, false},
		"sort":                  {withSort, false},
		"created before":        {withBound, false},
		"a suppression back on": {withoutLift, false},
	} {
		if got := nativePlainListEligible(tc.req); got != tc.want {
			t.Errorf("list %s: eligible = %v, want %v", name, got, tc.want)
		}
	}

	ready := nativeReadyRequestFromReadyQuery(ReadyQuery{TierMode: TierBoth, Assignee: "w", MetadataEquals: map[string]string{"k": "v"}})
	if !nativePlainReadyEligible(ready) {
		t.Error("the request Ready sends is not eligible for the plain ready search")
	}
	ordered := ready
	ordered.Sort = "priority"
	paged := ready
	paged.Limit = &ten
	labeled := ready
	labeled.Labels = []string{"x"}
	for name, req := range map[string]issueops.ReadyRequest{"other policy": ordered, "bounded": paged, "label": labeled} {
		if nativePlainReadyEligible(req) {
			t.Errorf("ready %s: eligible, want the role's", name)
		}
	}
}

// Kills a plain door that fails a read the role answers: a backend that refuses
// the plain search is served by the role from that call on, and the refusal is
// remembered; a handle without the edge reads never gets the plain search.
func TestNativeDoltStorePlainReadsFallBackToTheRole(t *testing.T) {
	f := openPlainReadsFixture(t)
	f.store.plainReadsOff.Store(true)
	// A ready read first: it wakes the expired deferral in the fixture, which is
	// a write, so the listings after it all see the same rows.
	wantReady, err := f.store.Ready(ReadyQuery{TierMode: TierBoth})
	if err != nil {
		t.Fatalf("Ready through the role: %v", err)
	}
	want, err := f.store.List(ListQuery{AllowScan: true})
	if err != nil {
		t.Fatalf("List through the role: %v", err)
	}
	f.store.plainReadsOff.Store(false)

	f.spy.refuse.Store(true)
	for i := 0; i < 2; i++ {
		got, err := f.store.List(ListQuery{AllowScan: true})
		if err != nil {
			t.Fatalf("List %d with the plain search refused: %v", i, err)
		}
		if diff := diffPlainReadBeads(got, want); diff != "" {
			t.Errorf("List %d with the plain search refused differs from the role's answer:\n%s", i, diff)
		}
		gotReady, err := f.store.Ready(ReadyQuery{TierMode: TierBoth})
		if err != nil {
			t.Fatalf("Ready %d with the plain search refused: %v", i, err)
		}
		if diff := diffPlainReadBeads(gotReady, wantReady); diff != "" {
			t.Errorf("Ready %d with the plain search refused differs from the role's answer:\n%s", i, diff)
		}
	}
	if got := f.spy.searches.Load(); got != 1 {
		t.Errorf("the plain search was tried %d times, want once: the refusal must latch", got)
	}
	if got := f.spy.readies.Load(); got != 0 {
		t.Errorf("the plain ready search was tried %d times after the plain search latched off, want none", got)
	}
	if !f.store.plainReadsOff.Load() {
		t.Error("the refusal did not latch plainReadsOff")
	}

	bare := &plainReadsBareSpy{Storage: f.spy.Storage}
	f.store.storage = bare
	f.store.plainReadsOff.Store(false)
	got, err := f.store.List(ListQuery{AllowScan: true})
	if err != nil {
		t.Fatalf("List over a handle without the edge reads: %v", err)
	}
	if bare.searches.Load() != 0 {
		t.Error("the plain search ran over a handle that offers no edge read")
	}
	if diff := diffPlainReadBeads(got, want); diff != "" {
		t.Errorf("List over a handle without the edge reads differs from the role's answer:\n%s", diff)
	}
}
