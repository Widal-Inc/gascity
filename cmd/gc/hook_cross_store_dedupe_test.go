package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
)

// TestHookWorkQueryStoresRigSeatAsksEachStoreOnce pins the fan-out of a
// rig-scoped seat: the rig's store and the city's, each once, however the
// seat's own work-query env is pointed. Before, a seat whose own env reads the
// rig store (its usual case) asked that store twice with the same question.
func TestHookWorkQueryStoresRigSeatAsksEachStoreOnce(t *testing.T) {
	prev := hookStoreQueryEnv
	hookStoreQueryEnv = func(_ string, _ *config.City, a *config.Agent) (map[string]string, error) {
		if a.Dir == "" {
			return map[string]string{"GC_STORE": "city", "BEADS_DIR": "city-beads"}, nil
		}
		return map[string]string{"GC_STORE": "rig-" + a.Dir, "BEADS_DIR": "rig-beads"}, nil
	}
	t.Cleanup(func() { hookStoreQueryEnv = prev })

	cityDir := t.TempDir()
	cfg := &config.City{Workspace: config.Workspace{Name: "testcity"}, Rigs: []config.Rig{
		{Name: "riga", Path: filepath.Join(cityDir, "rigs", "riga")},
	}}
	agent := &config.Agent{Name: "witness", Dir: "riga"}
	rigDir := agentCommandDir(cityDir, agent, cfg.Rigs)
	identity := map[string]string{"GC_AGENT": "riga/witness"}
	// The seat's own env is the process environment with its variables on top,
	// as the other legs are built.
	envOf := func(set map[string]string) []string {
		return mergeRuntimeEnv(os.Environ(), set)
	}

	t.Run("own env reads the rig store: rig, then city", func(t *testing.T) {
		rigEnv := envOf(map[string]string{"GC_STORE": "rig-riga", "BEADS_DIR": "rig-beads", "GC_AGENT": "riga/witness"})
		slices.Reverse(rigEnv) // same variables, another order
		stores := hookWorkQueryStores(cityDir, cfg, agent, "riga/witness", rigDir, rigEnv, identity, nil)
		if len(stores) != 2 {
			t.Fatalf("got %d stores, want the rig's and the city's: %+v", len(stores), stores)
		}
		if stores[0].rig != "riga" || stores[0].storeRef != "rig:riga" || stores[0].dir != rigDir {
			t.Fatalf("first store = %+v, want the rig's, named riga", stores[0])
		}
		if stores[1].rig != "" || stores[1].dir != cityDir || stores[1].storeRef == "" {
			t.Fatalf("second store = %+v, want the city's", stores[1])
		}
	})

	t.Run("own env reads the city store: rig, then city", func(t *testing.T) {
		cityEnv := envOf(map[string]string{"GC_STORE": "city", "BEADS_DIR": "city-beads", "GC_AGENT": "riga/witness"})
		stores := hookWorkQueryStores(cityDir, cfg, agent, "riga/witness", cityDir, cityEnv, identity, nil)
		if len(stores) != 2 {
			t.Fatalf("got %d stores, want the rig's and the city's: %+v", len(stores), stores)
		}
		if stores[0].rig != "riga" || stores[0].storeRef != "rig:riga" {
			t.Fatalf("first store = %+v, want the rig's, named riga", stores[0])
		}
		if stores[1].dir != cityDir {
			t.Fatalf("second store = %+v, want the city's", stores[1])
		}
		if stores[1].storeRef == "" || stores[1].storeRef == "rig:riga" {
			t.Fatalf("the city store carries storeRef %q, want the city's name", stores[1].storeRef)
		}
	})

	t.Run("legs that differ in one variable both stay", func(t *testing.T) {
		own := envOf(map[string]string{"GC_STORE": "city", "BEADS_DIR": "elsewhere", "GC_AGENT": "riga/witness"})
		stores := hookWorkQueryStores(cityDir, cfg, agent, "riga/witness", cityDir, own, identity, nil)
		if len(stores) != 3 {
			t.Fatalf("got %d stores, want the rig's, the seat's own and the city's: %+v", len(stores), stores)
		}
	})

	t.Run("a look runs the query once per store and a claim once more", func(t *testing.T) {
		own := envOf(map[string]string{"GC_STORE": "rig-riga", "BEADS_DIR": "rig-beads", "GC_AGENT": "riga/witness"})
		stores := hookWorkQueryStores(cityDir, cfg, agent, "riga/witness", rigDir, own, identity, nil)
		runs := 0
		run := func(_, _ string, _ []string) (string, error) {
			runs++
			return "[]", nil
		}
		if _, _, err := bestStoreWithWork("q", stores, stores[0], run); err != nil {
			t.Fatalf("bestStoreWithWork: %v", err)
		}
		if runs != 2 {
			t.Fatalf("a look without work ran the query %d times, want once per store (2)", runs)
		}
		if got := hookClaimReadsPerTick(stores); got != 3 {
			t.Fatalf("a claim reads %d times at most, want 3 (the look, once more for the store it picks)", got)
		}
	})
}

// TestDedupeHookStoresKeepsTheFirstOfEqualLegs covers the comparison itself:
// the environment is a set of variables (order and a repeated name's earlier
// value do not count), the folder is compared cleaned, and the first leg's
// rig name survives.
func TestDedupeHookStoresKeepsTheFirstOfEqualLegs(t *testing.T) {
	first := hookStore{dir: "/c/rigs/a", env: []string{"A=1", "B=2", "A=3"}, rig: "a", storeRef: "rig:a"}
	same := hookStore{dir: "/c/rigs/a/", env: []string{"B=2", "A=3"}}
	otherEnv := hookStore{dir: "/c/rigs/a", env: []string{"B=2", "A=3", "BEADS_DIR=x"}}
	otherDir := hookStore{dir: "/c/rigs/b", env: []string{"B=2", "A=3"}}

	got := dedupeHookStores([]hookStore{first, same, otherEnv, otherDir})
	if len(got) != 3 {
		t.Fatalf("got %d stores, want 3: %+v", len(got), got)
	}
	if got[0].rig != "a" || got[0].storeRef != "rig:a" {
		t.Fatalf("first store = %+v, want the first of the equal legs", got[0])
	}

	// A dropped leg's name goes to the kept leg when that has none.
	got = dedupeHookStores([]hookStore{{dir: "/c", env: []string{"A=1"}}, {dir: "/c", env: []string{"A=1"}, storeRef: "city:c"}})
	if len(got) != 1 || got[0].storeRef != "city:c" {
		t.Fatalf("got %+v, want one store named city:c", got)
	}
}
