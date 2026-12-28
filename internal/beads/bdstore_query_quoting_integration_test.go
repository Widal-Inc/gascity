//go:build integration

package beads_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

// A populated disposable database proves both the CLI comparison semantics and
// the bytes saved without changing the number of bd processes. The comparison
// disables only pushdown; Go's exact predicates remain in both reads. Neither
// read may carry the closed history: the blockers of the candidates are read by
// id (bd show), whatever the database holds beside them.
func TestBdStoreSelectiveReadyAgainstRealBd(t *testing.T) {
	seed, dir := newConditionalIntegrationBdStore(t)
	realBd := newConditionalIntegrationRunner(t, dir)
	version, err := realBd(dir, "bd", "version")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("backend: %s", version)
	var history strings.Builder
	for _, ephemeral := range []bool{false, true} {
		table := "issues"
		if ephemeral {
			table = "wisps"
		}
		for i := range 200 {
			fmt.Fprintf(&history, "{\"id\":\"tst-history-%s-%d\",\"title\":\"history\",\"status\":\"closed\",\"priority\":2,\"issue_type\":\"task\",\"created_at\":\"2026-01-01T00:00:00Z\",\"updated_at\":\"2026-01-01T00:00:00Z\",\"ephemeral\":%t}\n", table, i, ephemeral)
		}
	}
	path := filepath.Join(t.TempDir(), "history.jsonl")
	if err := os.WriteFile(path, []byte(history.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := realBd(dir, "bd", "import", path, "--json"); err != nil {
		t.Fatalf("seed closed history: %v\n%s", err, out)
	}
	for _, tc := range []struct {
		route     string
		assignee  string
		ephemeral bool
		blocked   bool
	}{
		{route: "pool/a"},
		{route: "pool/a", ephemeral: true},
		{route: "POOL/A"},
		{route: "pool/other"},
		{route: "pool/a", assignee: "worker"},
		{route: "pool/a", blocked: true},
	} {
		blocker, err := seed.Create(beads.Bead{Title: "blocker", Type: "task", Ephemeral: tc.ephemeral})
		if err != nil {
			t.Fatal(err)
		}
		if tc.blocked {
			if err := seed.SetMetadata(blocker.ID, "gc.work_outcome", "blocked"); err != nil {
				t.Fatal(err)
			}
		}
		if err := seed.Close(blocker.ID); err != nil {
			t.Fatal(err)
		}
		work, err := seed.Create(beads.Bead{Title: "candidate", Type: "task", Ephemeral: tc.ephemeral, Assignee: tc.assignee, Metadata: map[string]string{"gc.routed_to": tc.route}})
		if err != nil {
			t.Fatal(err)
		}
		if err := seed.DepAdd(work.ID, blocker.ID, "blocks"); err != nil {
			t.Fatal(err)
		}
	}
	type cost struct{ calls, bytes int }
	read := func(push bool) ([]beads.Bead, cost) {
		t.Helper()
		var measured cost
		runner := func(d, name string, args ...string) ([]byte, error) {
			if !push {
				kept := make([]string, 0, len(args))
				for i := 0; i < len(args); i++ {
					switch args[i] {
					case "--unassigned":
					case "--metadata-field":
						i++
					default:
						kept = append(kept, args[i])
					}
				}
				args = kept
			}
			out, err := realBd(d, name, args...)
			measured.calls++
			measured.bytes += len(out)
			return out, err
		}
		store := beads.NewBdStore(dir, runner, beads.WithBdStoreEphemeralListProbe(func() (bool, error) { return true, nil }))
		rows, err := store.Ready(beads.ReadyQuery{TierMode: beads.TierBoth, Unassigned: true, MetadataEquals: map[string]string{"gc.routed_to": "pool/a"}, Limit: 2})
		if err != nil {
			t.Fatal(err)
		}
		return rows, measured
	}
	plain, before := read(false)
	selective, after := read(true)
	if len(plain) != 2 || !slices.Equal(fanoutIDs(plain), fanoutIDs(selective)) {
		t.Fatalf("pushdown changed result/order: plain %v, selective %v", fanoutIDs(plain), fanoutIDs(selective))
	}
	if before.calls != after.calls || after.bytes >= before.bytes || before.bytes*10 >= history.Len() {
		t.Fatalf("insufficient reduction: before %+v, after %+v, closed history %d bytes", before, after, history.Len())
	}
	t.Logf("400 closed history rows, 6 dependent candidates: before %d calls/%d bytes; selective %d calls/%d bytes", before.calls, before.bytes, after.calls, after.bytes)
}

// The real CLI's default list excludes pinned rows, unlike its ephemeral
// query. Exercise both adapters against the same isolated database so a
// capability flag alone cannot hide a change in status visibility.
func TestBdStoreUnifiedListStatusVisibilityAgainstRealBd(t *testing.T) {
	seed, dir := newConditionalIntegrationBdStore(t)
	realBd := newConditionalIntegrationRunner(t, dir)
	help, err := realBd(dir, "bd", "list", "--help")
	if err != nil {
		t.Fatalf("bd list --help: %v\n%s", err, help)
	}
	if !strings.Contains(string(help), "--include-ephemeral") {
		t.Skip("installed bd has no mixed-tier list support")
	}
	if out, err := realBd(dir, "bd", "config", "set", "status.custom", "archived:done,frozen:frozen,review:active"); err != nil {
		t.Fatalf("configure custom statuses: %v\n%s", err, out)
	}
	for _, kind := range []string{"durable", "no-history", "ephemeral"} {
		for _, status := range []string{"open", "pinned", "archived", "frozen", "review", "closed"} {
			// BdStore.Create starts new work open regardless of Bead.Status.
			// Seed raw statuses in each tier to exercise bd's own defaults.
			args := []string{
				"create", kind + " status " + status, "--type", "task", "--status", status,
				"--metadata", `{"visibility":"fixture"}`, "--json",
			}
			if kind != "durable" {
				args = append(args, "--"+kind)
			}
			if out, err := realBd(dir, "bd", args...); err != nil {
				t.Fatalf("bd create %s %s: %v\n%s", kind, status, err, out)
			}
		}
	}

	var calls atomic.Int32
	combined := beads.NewBdStore(dir, func(d, name string, args ...string) ([]byte, error) {
		calls.Add(1)
		return realBd(d, name, args...)
	}, beads.WithBdStoreEphemeralListProbe(func() (bool, error) { return true, nil }))
	for _, tier := range []beads.TierMode{beads.TierBoth, beads.TierWisps} {
		tierName := "both"
		if tier == beads.TierWisps {
			tierName = "wisps"
		}
		for _, tc := range []struct {
			name          string
			status        string
			includeClosed bool
			limit         int
			sort          beads.SortOrder
			want          int
			wantWisps     int
		}{
			{name: "default", want: 9, wantWisps: 7},
			{name: "all", includeClosed: true, want: 18, wantWisps: 12},
			{name: "open", status: "open", want: 3, wantWisps: 2},
			{name: "pinned", status: "pinned"}, // toBead folds pinned to open before Matches
			{name: "closed", status: "closed", want: 3, wantWisps: 2},
			{name: "client limit asc", limit: 3, sort: beads.SortCreatedAsc, want: 3, wantWisps: 3},
			{name: "client limit desc", limit: 3, sort: beads.SortCreatedDesc, want: 3, wantWisps: 3},
		} {
			t.Run(tierName+"/"+tc.name, func(t *testing.T) {
				q := beads.ListQuery{
					Type: "task", TierMode: tier, Status: tc.status, IncludeClosed: tc.includeClosed,
					Limit: tc.limit, Sort: tc.sort, Metadata: map[string]string{"visibility": "fixture"},
				}
				legacyRows, err := seed.List(q)
				if err != nil {
					t.Fatalf("legacy List: %v", err)
				}
				calls.Store(0)
				rows, err := combined.List(q)
				if err != nil {
					t.Fatalf("combined List: %v", err)
				}
				got, want := fanoutIDs(rows), fanoutIDs(legacyRows)
				slices.Sort(got)
				slices.Sort(want)
				wantCount := tc.want
				if tier == beads.TierWisps {
					wantCount = tc.wantWisps
				}
				if len(want) != wantCount || !slices.Equal(got, want) {
					t.Fatalf("capable ids = %v (%d calls), legacy = %v; want %d matching rows", got, calls.Load(), want, wantCount)
				}
				if tc.sort != beads.SortDefault && !slices.Equal(fanoutIDs(rows), fanoutIDs(legacyRows)) {
					t.Fatalf("capable order = %v, legacy = %v", fanoutIDs(rows), fanoutIDs(legacyRows))
				}
			})
		}
	}
}

// The wisp-leg bd query carries a value outside the bare-token set as a quoted
// string. This runs the real bd on PATH: for a slash assignee, a slash label
// and an assignee holding a quote and a backslash, the rows bd's raw output
// holds for the bd query call must equal the rows List keeps. A value bd
// dropped would come back unpredicated (more rows than kept), and one it
// misread would match nothing or fail the query.
func TestBdStoreListWispsQuotedPredicatesAgainstRealBd(t *testing.T) {
	const odd = `ops/"night" \shift`
	seed, dir := newConditionalIntegrationBdStore(t)
	for _, b := range []beads.Bead{
		{Title: "a labeled 1", Type: "task", Ephemeral: true, Assignee: "rig/a", Labels: []string{"team/ops"}},
		{Title: "a labeled 2", Type: "task", Ephemeral: true, Assignee: "rig/a", Labels: []string{"team/ops"}},
		{Title: "a unlabeled", Type: "task", Ephemeral: true, Assignee: "rig/a"},
		{Title: "b labeled", Type: "task", Ephemeral: true, Assignee: "rig/b", Labels: []string{"team/ops"}},
		{Title: "odd", Type: "task", Ephemeral: true, Assignee: odd},
	} {
		if _, err := seed.Create(b); err != nil {
			t.Fatalf("Create %q: %v", b.Title, err)
		}
	}

	realBd := newConditionalIntegrationRunner(t, dir)
	var (
		queryCmd string
		queryOut []byte
	)
	store := beads.NewBdStore(dir, func(d, name string, args ...string) ([]byte, error) {
		out, err := realBd(d, name, args...)
		if len(args) > 0 && args[0] == "query" {
			queryCmd, queryOut = strings.Join(args, " "), out
		}
		return out, err
	})

	cases := []struct {
		name   string
		query  beads.ListQuery
		clause string
		want   int
	}{
		{"slash assignee", beads.ListQuery{Assignee: "rig/a", TierMode: beads.TierWisps}, `assignee="rig/a"`, 3},
		{"slash label", beads.ListQuery{Label: "team/ops", TierMode: beads.TierWisps}, `label="team/ops"`, 3},
		{"escaped assignee", beads.ListQuery{Assignee: odd, TierMode: beads.TierWisps}, `assignee="ops/\"night\" \\shift"`, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			queryCmd, queryOut = "", nil // each case reads its own bd query
			got, err := store.List(tc.query)
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if !strings.Contains(queryCmd, tc.clause) {
				t.Fatalf("bd query args = %q, want predicate %s", queryCmd, tc.clause)
			}
			var rows []json.RawMessage
			if err := json.Unmarshal(queryOut, &rows); err != nil {
				t.Fatalf("decode bd query output: %v\n%s", err, queryOut)
			}
			if len(rows) != len(got) || len(got) != tc.want {
				t.Fatalf("bd query returned %d rows, List kept %d, want %d: bd did not apply %s",
					len(rows), len(got), tc.want, tc.clause)
			}
		})
	}
}

// A created-desc read with a limit must return the newest rows whatever their
// priority. bd's own page puts priority first, so the wisp query reaches bd
// unlimited and Go cuts the limit. The rows are created in ID order, so a
// created_at tie (bd stamps whole seconds) breaks by id DESC to the same
// answer. order-run:<name> read with IncludeClosed is the shape of an order's
// recent runs.
func TestBdStoreListWispsCreatedDescLimitAgainstRealBd(t *testing.T) {
	seed, dir := newConditionalIntegrationBdStore(t)
	for _, b := range []beads.Bead{
		{ID: "tst-wq-1", Title: "oldest", Priority: ptr(0)},
		{ID: "tst-wq-2", Title: "middle", Priority: ptr(2)},
		{ID: "tst-wq-3", Title: "newest", Priority: ptr(2)},
	} {
		b.Type, b.Ephemeral, b.Assignee, b.Labels = "task", true, "rig/a", []string{"order-run:rig/agent"}
		if _, err := seed.Create(b); err != nil {
			t.Fatalf("Create %s: %v", b.ID, err)
		}
	}

	realBd := newConditionalIntegrationRunner(t, dir)
	var queryCmd string
	store := beads.NewBdStore(dir, func(d, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "query" {
			queryCmd = strings.Join(args, " ")
		}
		return realBd(d, name, args...)
	})

	cases := []struct {
		name   string
		query  beads.ListQuery
		clause string
	}{
		{"slash assignee", beads.ListQuery{Assignee: "rig/a"}, `assignee="rig/a"`},
		{"order-run label", beads.ListQuery{Label: "order-run:rig/agent", IncludeClosed: true}, `label="order-run:rig/agent"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			queryCmd = ""
			q := tc.query
			q.TierMode, q.Sort, q.Limit = beads.TierBoth, beads.SortCreatedDesc, 2
			got, err := store.List(q)
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if !strings.Contains(queryCmd, tc.clause) || !strings.Contains(queryCmd, "--limit 0") {
				t.Fatalf("bd query args = %q, want predicate %s read with --limit 0", queryCmd, tc.clause)
			}
			if want := []string{"tst-wq-3", "tst-wq-2"}; !slices.Equal(fanoutIDs(got), want) {
				t.Fatalf("List ids = %v, want the two newest %v", fanoutIDs(got), want)
			}
		})
	}
}

// A pushed metadata.<key>="<value>" clause must keep every row the client
// metadata filter keeps. This runs the real bd on PATH: a dotted key must
// read as the top-level key (not a nested path), a JSON boolean must compare
// by its text, and a value holding an escaped quote must round-trip. Each
// filtered List must equal an unfiltered List narrowed by the filter in Go.
func TestBdStoreListWispsMetadataPushdownAgainstRealBd(t *testing.T) {
	const quoted = `say "hi" \now`
	seed, dir := newConditionalIntegrationBdStore(t)
	for _, b := range []beads.Bead{
		{ID: "tst-md-1", Title: "routed", Metadata: map[string]string{"gc.routed_to": "rig/pool"}},
		{ID: "tst-md-2", Title: "routed elsewhere", Metadata: map[string]string{"gc.routed_to": "rig/other"}},
		{ID: "tst-md-3", Title: "quoted", Metadata: map[string]string{"alias": quoted}},
		{ID: "tst-md-4", Title: "plain"},
	} {
		b.Type, b.Ephemeral = "task", true
		if _, err := seed.Create(b); err != nil {
			t.Fatalf("Create %s: %v", b.ID, err)
		}
	}
	realBd := newConditionalIntegrationRunner(t, dir)
	// BdStore writes metadata as strings; seed a JSON boolean through bd
	// directly so the pushed clause meets a non-string scalar.
	if out, err := realBd(dir, "bd", "create", "--json", "boolean read", "-t", "task", "--id", "tst-md-5",
		"--ephemeral", "--metadata", `{"mail.read":true,"gc.routed_to":"rig/pool"}`); err != nil {
		t.Fatalf("bd create boolean metadata row: %v\n%s", err, out)
	}

	var queryCmd string
	store := beads.NewBdStore(dir, func(d, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "query" {
			queryCmd = strings.Join(args, " ")
		}
		return realBd(d, name, args...)
	})
	all, err := store.List(beads.ListQuery{TierMode: beads.TierWisps, AllowScan: true})
	if err != nil {
		t.Fatalf("unfiltered List: %v", err)
	}

	cases := []struct {
		name   string
		filter map[string]string
		clause string
	}{
		{"dotted key", map[string]string{"gc.routed_to": "rig/pool"}, `metadata.gc.routed_to="rig/pool"`},
		{"boolean value", map[string]string{"mail.read": "true"}, `metadata.mail.read="true"`},
		{"escaped quote", map[string]string{"alias": quoted}, `metadata.alias="say \"hi\" \\now"`},
		{"two keys", map[string]string{"gc.routed_to": "rig/pool", "mail.read": "true"}, `metadata.gc.routed_to="rig/pool" AND metadata.mail.read="true"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			queryCmd = ""
			got, err := store.List(beads.ListQuery{TierMode: beads.TierWisps, Metadata: tc.filter})
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if !strings.Contains(queryCmd, tc.clause) {
				t.Fatalf("bd query args = %q, want predicate %s", queryCmd, tc.clause)
			}
			var want []string
			for _, b := range all {
				keep := true
				for k, v := range tc.filter {
					if b.Metadata[k] != v {
						keep = false
					}
				}
				if keep {
					want = append(want, b.ID)
				}
			}
			gotIDs := fanoutIDs(got)
			slices.Sort(gotIDs)
			slices.Sort(want)
			if len(want) == 0 {
				t.Fatalf("client filter kept no rows for %v; the row proves nothing", tc.filter)
			}
			if !slices.Equal(gotIDs, want) {
				t.Fatalf("pushed List ids = %v, unfiltered List narrowed in Go = %v", gotIDs, want)
			}
		})
	}
}
