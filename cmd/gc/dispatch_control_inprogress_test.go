package main

import (
	"errors"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/config"
)

// These tests pin the in-progress question a --follow dispatcher asks before a
// long sleep (dispatch_control_inprogress.go): it is answered from the scope's
// database with no process, "none" is reused only while the database's
// working-set hash holds, and a scope that cannot be asked reads its legs as it
// always did.

// installControlWorkflowRows swaps the rows seam and the memo for the duration
// of a test. The returned counter is how many times the rows were read.
func installControlWorkflowRows(t *testing.T, rows func() ([]beads.Bead, error)) *int {
	t.Helper()
	prevRows, prevNone := controlWorkflowRowsFn, controlWorkflowNone
	reads := 0
	controlWorkflowRowsFn = func(contract.DoltConnectionTarget) ([]beads.Bead, error) {
		reads++
		return rows()
	}
	controlWorkflowNone = &controlWorkflowNoneMemo{}
	t.Cleanup(func() { controlWorkflowRowsFn, controlWorkflowNone = prevRows, prevNone })
	return &reads
}

// failIfLegsRead makes any read of the legs fail the test: a scope the database
// answers for opens no store.
func failIfLegsRead(t *testing.T) {
	t.Helper()
	installControlReadyLegSourcesFn(t, func(_, _ string, _ *config.City) ([]beads.Store, []beads.Store, error) {
		t.Error("the legs were read, but the database answered")
		return nil, nil, errors.New("legs must not be read")
	})
}

func TestControlWorkflowInProgressBySQLAnswersFromTheRows(t *testing.T) {
	workflow := map[string]string{beadmeta.KindMetadataKey: beadmeta.KindWorkflow}
	graphV2 := map[string]string{beadmeta.FormulaContractMetadataKey: beadmeta.FormulaContractGraphV2}
	for _, tc := range []struct {
		name string
		rows []beads.Bead
		want bool
	}{
		{name: "no rows", want: false},
		{name: "plain tasks only", rows: []beads.Bead{{ID: "a-1", Type: "task"}, {ID: "a-2", Type: "task", Metadata: map[string]string{"k": "v"}}}, want: false},
		{name: "a workflow root", rows: []beads.Bead{{ID: "a-1", Type: "task"}, {ID: "a-2", Type: "task", Metadata: workflow}}, want: true},
		{name: "a graph.v2 root", rows: []beads.Bead{{ID: "a-1", Type: "task", Metadata: graphV2}}, want: true},
		{name: "a workflow mark on a controller-owned type is no root", rows: []beads.Bead{{ID: "a-1", Type: "session", Metadata: workflow}}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installControlReadyLedgerToken(t, func(string, string) (string, error) { return "hash-1", nil })
			installControlWorkflowRows(t, func() ([]beads.Bead, error) { return tc.rows, nil })
			failIfLegsRead(t)
			cityDir := newControlReadyTestCity(t)

			got, err := controlWorkflowInProgress(cityDir)
			if err != nil {
				t.Fatalf("controlWorkflowInProgress: %v", err)
			}
			if got != tc.want {
				t.Errorf("controlWorkflowInProgress = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestControlWorkflowInProgressNoneIsReusedWhileTheHashHolds(t *testing.T) {
	hash := "hash-1"
	now := installControlReadyLedgerToken(t, func(string, string) (string, error) { return hash, nil })
	var rows []beads.Bead
	reads := installControlWorkflowRows(t, func() ([]beads.Bead, error) { return rows, nil })
	failIfLegsRead(t)
	cityDir := newControlReadyTestCity(t)
	ask := func(want bool) {
		t.Helper()
		got, err := controlWorkflowInProgress(cityDir)
		if err != nil {
			t.Fatalf("controlWorkflowInProgress: %v", err)
		}
		if got != want {
			t.Fatalf("controlWorkflowInProgress = %t, want %t", got, want)
		}
	}

	ask(false)
	if *reads != 1 {
		t.Fatalf("first question read the rows %d times, want 1", *reads)
	}
	*now = now.Add(controlReadyUnchangedCeiling - time.Second)
	ask(false)
	if *reads != 1 {
		t.Errorf("an unchanged hash inside the ceiling read the rows again (%d reads)", *reads)
	}

	// The ceiling passing asks again, even under the same hash.
	*now = now.Add(2 * time.Second)
	ask(false)
	if *reads != 2 {
		t.Errorf("a question past the ceiling read the rows %d times, want 2", *reads)
	}

	// A write moves the hash; a workflow created by it is seen at once.
	hash = "hash-2"
	rows = []beads.Bead{{ID: "a-9", Type: "task", Metadata: map[string]string{beadmeta.KindMetadataKey: beadmeta.KindWorkflow}}}
	ask(true)
	if *reads != 3 {
		t.Errorf("a moved hash read the rows %d times, want 3", *reads)
	}

	// "Yes" is never remembered: the same hash asks again.
	ask(true)
	if *reads != 4 {
		t.Errorf("a workflow in progress was reused: %d reads, want 4", *reads)
	}
}

func TestControlWorkflowInProgressReadsTheLegsWhenTheDatabaseCannotBeAsked(t *testing.T) {
	workflow := map[string]string{beadmeta.KindMetadataKey: beadmeta.KindWorkflow}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T)
	}{
		{name: "no ledger", setup: func(t *testing.T) {
			installControlReadyLedgerToken(t, func(string, string) (string, error) { return "hash-1", nil })
			controlReadyScopeLedgerFn = func(string, string) (contract.DoltConnectionTarget, error) {
				return contract.DoltConnectionTarget{}, errors.New("the scope's beads are not a bd store")
			}
			installControlWorkflowRows(t, func() ([]beads.Bead, error) { return nil, errors.New("must not be asked") })
		}},
		{name: "no token", setup: func(t *testing.T) {
			installControlReadyLedgerToken(t, func(string, string) (string, error) { return "", errors.New("no connection") })
			installControlWorkflowRows(t, func() ([]beads.Bead, error) { return nil, errors.New("must not be asked") })
		}},
		{name: "the rows fail", setup: func(t *testing.T) {
			installControlReadyLedgerToken(t, func(string, string) (string, error) { return "hash-1", nil })
			installControlWorkflowRows(t, func() ([]beads.Bead, error) { return nil, errors.New("connection reset") })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup(t)
			legs := newCloseCountingStore(t, false)
			if _, err := legs.Create(beads.Bead{Type: "task", Metadata: workflow}); err != nil {
				t.Fatalf("seed workflow root: %v", err)
			}
			installControlReadyLegSourcesFn(t, func(_, _ string, _ *config.City) ([]beads.Store, []beads.Store, error) {
				return []beads.Store{legs}, []beads.Store{legs}, nil
			})
			cityDir := newControlReadyTestCity(t)

			got, err := controlWorkflowInProgress(cityDir)
			if err != nil {
				t.Fatalf("controlWorkflowInProgress: %v", err)
			}
			if !got {
				t.Errorf("controlWorkflowInProgress = false, want the legs' workflow root to be found")
			}
			if n := legs.closes(); n != 1 {
				t.Errorf("owned leg closed %d times, want 1", n)
			}
		})
	}
}
