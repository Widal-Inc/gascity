package main

import (
	"context"
	"io"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/coordclass"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
)

// Count real BdStore runner invocations for the session census in a quiet
// supervisor reconcile tick. Other tick reads (waits, usage, idle claims) are
// left enabled. The fake runner supplies an empty ledger, without a city or
// database process, so this measures calls rather than SQL cost or latency.
func TestReconcileTickSessionCensusBDReadBudget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		boot     bool
		relocate bool
		want     int64
	}{
		{name: "patrol", want: 2},
		{name: "startup", boot: true, want: 6},
		{name: "relocated-sessions", relocate: true, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			var censusReads atomic.Int64
			var allReads atomic.Int64
			store := beads.NewBdStore(dir, func(_ string, command string, args ...string) ([]byte, error) {
				if command != "bd" || len(args) == 0 {
					t.Errorf("unexpected command: %s %v", command, args)
					return []byte("[]"), nil
				}
				allReads.Add(1)
				if args[0] == "list" && slices.Contains(args, "--status=open") &&
					(slices.Contains(args, "--type=session") || slices.Contains(args, "--label=gc:session")) {
					censusReads.Add(1)
				}
				return []byte("[]"), nil
			})
			cr := &CityRuntime{
				cityPath: dir, cityName: "test-city",
				cfg:                 &config.City{Daemon: config.DaemonConfig{NudgeDispatcher: "supervisor"}},
				standaloneCityStore: store, sp: runtime.NewFake(),
				sessionDrains: newDrainTracker(), rec: events.Discard,
				stdout: io.Discard, stderr: io.Discard,
			}
			if tc.relocate {
				cr.storageRoutes = &storageRoutes{
					stores:  map[coordclass.Class]beads.Store{coordclass.ClassSessions: store},
					binding: "test-sessions-binding",
				}
				cr.standaloneCityStore = beads.NewMemStore()
			}
			// A second tick must pay for its own census, even with identical data.
			for tick := range 2 {
				censusReads.Store(0)
				allReads.Store(0)
				snapshot := cr.loadSessionBeadSnapshot()
				if snapshot == nil {
					t.Fatal("initial census failed")
				}
				cr.beadReconcileTick(context.Background(), cr.newSeatWork(), DesiredStateResult{
					State: map[string]TemplateParams{},
				}, snapshot, nil, tc.boot)
				got := censusReads.Load()
				t.Logf("tick %d: session-census bd invocations=%d, all bd invocations=%d", tick, got, allReads.Load())
				if got != tc.want {
					t.Errorf("session-census bd invocations=%d, want %d", got, tc.want)
				}
			}
		})
	}
}
