package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

// depListScopeStoreFixture is a city whose scope store is a MemStore that the
// factory is said to have opened natively, plus a count of the opens.
type depListScopeStoreFixture struct {
	store *beads.MemStore
	opens int
}

func newDepListScopeStoreFixture(t *testing.T) *depListScopeStoreFixture {
	t.Helper()
	fx := &depListScopeStoreFixture{store: beads.NewMemStore()}
	prev := bdDepListOpenScopeStore
	t.Cleanup(func() { bdDepListOpenScopeStore = prev })
	bdDepListOpenScopeStore = func(string, string, *config.City) (beads.StoreOpenResult, error) {
		fx.opens++
		return beads.StoreOpenResult{
			Store:      fx.store,
			Diagnostic: beads.BeadsDiagnostic{Store: beads.BeadsStoreNameNativeDoltStore},
		}, nil
	}
	return fx
}

func (fx *depListScopeStoreFixture) create(t *testing.T, b beads.Bead) beads.Bead {
	t.Helper()
	created, err := fx.store.Create(b)
	if err != nil {
		t.Fatalf("Create(%q): %v", b.Title, err)
	}
	return created
}

func serveDepList(t *testing.T, cfg *config.City, args ...string) (stdout, stderr string, code int, handled bool) {
	t.Helper()
	var out, errOut bytes.Buffer
	code, handled = maybeServeBdDepListFromScopeStore(t.TempDir(), cfg, execStoreTarget{ScopeRoot: t.TempDir()}, args, &out, &errOut)
	return out.String(), errOut.String(), code, handled
}

type depListRow struct {
	ID             string         `json:"id"`
	Status         string         `json:"status"`
	Assignee       string         `json:"assignee"`
	Metadata       map[string]any `json:"metadata"`
	DependencyType string         `json:"dependency_type"`
	External       bool           `json:"external"`
}

func TestBdDepListScopeStoreServesDependentsOfAWorkBead(t *testing.T) {
	fx := newDepListScopeStoreFixture(t)
	blocker := fx.create(t, beads.Bead{Title: "blocker"})
	open := fx.create(t, beads.Bead{Title: "open dependent", Assignee: "worker-1"})
	routed := fx.create(t, beads.Bead{Title: "routed dependent", Metadata: map[string]string{"gc.routed_to": "pool"}})
	related := fx.create(t, beads.Bead{Title: "related only"})
	for _, dep := range []struct{ id, typ string }{{open.ID, "blocks"}, {routed.ID, "blocks"}, {related.ID, "related"}} {
		if err := fx.store.DepAdd(dep.id, blocker.ID, dep.typ); err != nil {
			t.Fatalf("DepAdd(%s): %v", dep.id, err)
		}
	}

	stdout, stderr, code, handled := serveDepList(t, &config.City{},
		"dep", "list", "--direction=up", "--type=blocks", "--json", "--", blocker.ID)
	if !handled || code != 0 {
		t.Fatalf("handled=%v code=%d stderr=%q, want an in-process answer", handled, code, stderr)
	}
	var rows []depListRow
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil {
		t.Fatalf("output is not a JSON array: %v\n%s", err, stdout)
	}
	got := map[string]depListRow{}
	for _, row := range rows {
		got[row.ID] = row
	}
	if len(rows) != 2 || got[open.ID].Assignee != "worker-1" || got[open.ID].Status != "open" || got[open.ID].DependencyType != "blocks" {
		t.Fatalf("rows = %+v, want the two blocks dependents with their status and assignee", rows)
	}
	if got[routed.ID].Metadata["gc.routed_to"] != "pool" {
		t.Fatalf("routed dependent = %+v, want its metadata kept", got[routed.ID])
	}
	if _, leaked := got[related.ID]; leaked {
		t.Fatalf("a related edge leaked through --type=blocks: %+v", rows)
	}
	if fx.opens != 1 {
		t.Fatalf("scope store opened %d times, want 1", fx.opens)
	}
}

func TestBdDepListScopeStoreDownDirectionNamesAnExternalBlockerAlone(t *testing.T) {
	fx := newDepListScopeStoreFixture(t)
	dependent := fx.create(t, beads.Bead{Title: "dependent"})
	blocker := fx.create(t, beads.Bead{Title: "blocker"})
	if err := fx.store.DepAdd(dependent.ID, blocker.ID, "blocks"); err != nil {
		t.Fatal(err)
	}
	if err := fx.store.DepAdd(dependent.ID, "external:elsewhere:cap", "blocks"); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code, handled := serveDepList(t, &config.City{},
		"dep", "list", "--direction=down", "--type=blocks", "--json", "--", dependent.ID)
	if !handled || code != 0 {
		t.Fatalf("handled=%v code=%d stderr=%q", handled, code, stderr)
	}
	var rows []depListRow
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, stdout)
	}
	external, local := 0, 0
	for _, row := range rows {
		switch {
		case row.External && row.ID == "external:elsewhere:cap":
			external++
		case row.ID == blocker.ID && !row.External:
			local++
		}
	}
	if len(rows) != 2 || external != 1 || local != 1 {
		t.Fatalf("rows = %+v, want the local blocker and the external reference", rows)
	}
}

func TestBdDepListScopeStoreAnswersAnEmptyListForABeadWithNoDependents(t *testing.T) {
	fx := newDepListScopeStoreFixture(t)
	lonely := fx.create(t, beads.Bead{Title: "lonely"})

	stdout, _, code, handled := serveDepList(t, &config.City{}, "dep", "list", "--direction=up", "--type=blocks", "--json", "--", lonely.ID)
	if !handled || code != 0 || stdout != "[]\n" {
		t.Fatalf("handled=%v code=%d stdout=%q, want [] in process", handled, code, stdout)
	}
}

func TestBdDepListScopeStoreLeavesEveryOtherShapeToBd(t *testing.T) {
	fx := newDepListScopeStoreFixture(t)
	bead := fx.create(t, beads.Bead{Title: "present"})

	tests := []struct {
		name string
		cfg  *config.City
		args []string
	}{
		{"an id bd does not hold", &config.City{}, []string{"dep", "list", "--json", "--", "gc-absent"}},
		{"human output", &config.City{}, []string{"dep", "list", "--", bead.ID}},
		{"another verb", &config.City{}, []string{"show", "--json", bead.ID}},
		{"dep tree", &config.City{}, []string{"dep", "tree", "--json", bead.ID}},
		{"an unserved flag", &config.City{}, []string{"dep", "list", "--json", "--external", bead.ID}},
		{"a bare hash", &config.City{}, []string{"dep", "list", "--json", "abc123"}},
		{"two ids", &config.City{}, []string{"dep", "list", "--json", bead.ID, bead.ID}},
		{"a qualified operand", &config.City{}, []string{"dep", "list", "--json", "//work/x"}},
		{"no config", nil, []string{"dep", "list", "--json", bead.ID}},
		{"native transport off", &config.City{Beads: config.BeadsConfig{NativeTransport: "off"}}, []string{"dep", "list", "--json", bead.ID}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stdout, _, _, handled := serveDepList(t, tc.cfg, tc.args...)
			if handled || stdout != "" {
				t.Fatalf("handled=%v stdout=%q, want nothing printed and the passthrough to run", handled, stdout)
			}
		})
	}
}

func TestBdDepListScopeStoreLeavesAScopeThatOpensOnBdToBd(t *testing.T) {
	fx := newDepListScopeStoreFixture(t)
	bead := fx.create(t, beads.Bead{Title: "present"})
	bdDepListOpenScopeStore = func(string, string, *config.City) (beads.StoreOpenResult, error) {
		return beads.StoreOpenResult{Store: fx.store, Diagnostic: beads.BeadsDiagnostic{Store: beads.BeadsStoreNameBdStore}}, nil
	}
	if stdout, _, _, handled := serveDepList(t, &config.City{}, "dep", "list", "--json", "--", bead.ID); handled || stdout != "" {
		t.Fatalf("handled=%v stdout=%q, want the bd passthrough for a scope bd serves", handled, stdout)
	}

	bdDepListOpenScopeStore = func(string, string, *config.City) (beads.StoreOpenResult, error) {
		return beads.StoreOpenResult{}, errors.New("no database")
	}
	if stdout, _, _, handled := serveDepList(t, &config.City{}, "dep", "list", "--json", "--", bead.ID); handled || stdout != "" {
		t.Fatalf("handled=%v stdout=%q, want the bd passthrough when the open fails", handled, stdout)
	}
}

func TestBdDepListScopeStoreLeavesAFailedReadToBd(t *testing.T) {
	fx := newDepListScopeStoreFixture(t)
	bead := fx.create(t, beads.Bead{Title: "present"})
	bdDepListOpenScopeStore = func(string, string, *config.City) (beads.StoreOpenResult, error) {
		return beads.StoreOpenResult{
			Store:      scopeDepListFailingStore{Store: fx.store},
			Diagnostic: beads.BeadsDiagnostic{Store: beads.BeadsStoreNameNativeDoltStore},
		}, nil
	}
	stdout, stderr, _, handled := serveDepList(t, &config.City{}, "dep", "list", "--direction=up", "--json", "--", bead.ID)
	if handled || stdout != "" {
		t.Fatalf("handled=%v stdout=%q, want nothing printed when the read fails", handled, stdout)
	}
	if stderr == "" {
		t.Fatal("the fallback to bd is silent, want its reason on stderr")
	}
}

// scopeDepListFailingStore fails every edge read.
type scopeDepListFailingStore struct{ beads.Store }

func (scopeDepListFailingStore) DepList(string, string) ([]beads.Dep, error) {
	return nil, errors.New("database unreachable")
}

func TestParseBdDepListArgsTakesTheSubjectAfterTheEndOfFlags(t *testing.T) {
	op, ok := parseBdDepListArgs([]string{"--direction=up", "--type=blocks", "--json", "--", "gc-1"})
	if !ok || op.ID != "gc-1" || op.Direction != bdByIDDepDirectionUp || op.DepType != "blocks" || !op.JSON {
		t.Fatalf("op=%+v ok=%v, want the id after -- with its flags kept", op, ok)
	}
	for name, args := range map[string][]string{
		"two subjects after the marker":         {"--", "gc-1", "gc-2"},
		"a subject on both sides of the marker": {"gc-1", "--", "gc-2"},
		"no subject after the marker":           {"--json", "--"},
		"an empty subject after the marker":     {"--", ""},
		"an unknown flag before the marker":     {"--wide", "--", "gc-1"},
		"an unrecognized direction":             {"--direction=sideways", "--", "gc-1"},
	} {
		if op, ok := parseBdDepListArgs(args); ok {
			t.Errorf("%s: parsed %+v, want it unrecognized", name, op)
		}
	}
	// A flag-looking word after the marker is the subject, as bd reads it; the
	// scope arm then refuses it as not a bead id.
	if op, ok := parseBdDepListArgs([]string{"--", "--json"}); !ok || op.ID != "--json" || op.JSON {
		t.Fatalf("op=%+v ok=%v, want --json taken as the subject", op, ok)
	}
}

// TestPreflightCheckerWithoutBDContextNeverStartsBD pins that the checker the
// dependency read opens with reports bd context as unreachable without
// running anything, and that the default checker still reads it.
func TestPreflightCheckerWithoutBDContextNeverStartsBD(t *testing.T) {
	cityPath := t.TempDir()
	skipped := preflightCheckerForOpen(cityPath, "bd", nil, true)
	if _, err := skipped.BDContext(cityPath); !errors.Is(err, errPreflightBDContextNotStarted) {
		t.Fatalf("skipped checker's bd context = %v, want errPreflightBDContextNotStarted", err)
	}
	full := preflightCheckerForOpen(cityPath, "bd", nil, false)
	if full.BDContext == nil {
		t.Fatal("default checker lost its bd context reader")
	}
}
