package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
)

// capWatchHarness is a watch with a settable clock, its stderr and the events
// it recorded.
type capWatchHarness struct {
	watch  *poolDemandCapWatch
	stderr bytes.Buffer
	events []events.Event
	now    time.Time
}

func newCapWatchHarness() *capWatchHarness {
	h := &capWatchHarness{now: time.Date(2026, 12, 6, 14, 40, 48, 0, time.UTC)}
	h.watch = newPoolDemandCapWatch(func(e events.Event) { h.events = append(h.events, e) }, &h.stderr)
	h.watch.now = func() time.Time { return h.now }
	return h
}

func (h *capWatchHarness) lines() []string {
	text := strings.TrimSpace(h.stderr.String())
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func decodePoolDemandPayload(t *testing.T, e events.Event) events.PoolDemandPayload {
	t.Helper()
	var p events.PoolDemandPayload
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		t.Fatalf("decode %s payload: %v (%s)", e.Type, err, e.Payload)
	}
	return p
}

// twoPoolsUnderACityCap is the shape seen on a live city: the city's cap is
// shared, the first pool in the config holds every place with its assigned
// work, and the second pool has routed work waiting. alexBusy is how many
// sessions of the first pool hold assigned work.
func twoPoolsUnderACityCap(t *testing.T, alexBusy int, report *poolDemandCapReport) []PoolDesiredState {
	t.Helper()
	cfg := &config.City{
		Workspace: config.Workspace{MaxActiveSessions: intPtr(2)},
		Agents: []config.Agent{
			poolAgent("alex", "", intPtr(4), 0),
			poolAgent("nils", "", intPtr(4), 0),
		},
	}
	var work, sessions []beads.Bead
	for i, id := range []string{"a1", "a2"}[:alexBusy] {
		sid := []string{"sa1", "sa2"}[i]
		work = append(work, workBead(id, "alex", sid, "in_progress", 5))
		sessions = append(sessions, sessionBead(sid, "open"))
	}
	scale := map[string]int{"nils": 1}
	demand := map[string]scaleCheckDemand{"nils": {Count: 1, WorkBeadIDs: []string{"wi-37ce2"}}}
	return computePoolDesiredStatesYieldingAt(cfg, work, nil, sessionInfosFromBeads(sessions), scale, demand, time.Time{}, nil, nil, nil, report)
}

func poolRequests(states []PoolDesiredState, template string) int {
	for _, s := range states {
		if s.Template == template {
			return len(s.Requests)
		}
	}
	return 0
}

// TestPoolDemandCapWatchTellsWhenTheCityCapHoldsAPoolBack pins the fix for a
// silent wait: with no trace armed, a pool whose routed work gets no place
// under the city's full cap is told once, by a stderr line and a
// pool.demand_capped event that name the pool, the cap, the waiting bead and
// who holds the places; the wait is not told again while it lasts, and its
// end is told once with how long it took.
func TestPoolDemandCapWatchTellsWhenTheCityCapHoldsAPoolBack(t *testing.T) {
	h := newCapWatchHarness()

	report := newPoolDemandCapReport()
	states := twoPoolsUnderACityCap(t, 2, report)
	if got := poolRequests(states, "nils"); got != 0 {
		t.Fatalf("nils requests = %d, want 0 under a full city cap", got)
	}
	h.watch.observe(report, nil, false)

	lines := h.lines()
	if len(lines) != 1 {
		t.Fatalf("stderr = %q, want one line for the wait", h.stderr.String())
	}
	for _, want := range []string{
		"pool demand cap: pool nils gets no new session",
		"the city's session cap ([workspace] max_active_sessions = 2) is full",
		"2 of 2 places are held by alex (2)",
		"1 of the 1 new sessions its work asks for wait for a free place",
		"Waiting work: wi-37ce2.",
	} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("line %q does not say %q", lines[0], want)
		}
	}
	if len(h.events) != 1 || h.events[0].Type != events.PoolDemandCapped || h.events[0].Subject != "nils" {
		t.Fatalf("events = %+v, want one pool.demand_capped for nils", h.events)
	}
	got := decodePoolDemandPayload(t, h.events[0])
	want := events.PoolDemandPayload{
		Template:  "nils",
		Scope:     events.PoolDemandScopeWorkspace,
		Max:       2,
		Current:   2,
		Wanted:    1,
		Placed:    0,
		WorkBeads: []string{"wi-37ce2"},
		HeldBy:    []events.PoolDemandHolder{{Template: "alex", Places: 2}},
		Since:     h.now,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("payload = %+v\nwant      %+v", got, want)
	}

	// The wait goes on: nothing new is told.
	h.now = h.now.Add(time.Minute)
	report = newPoolDemandCapReport()
	twoPoolsUnderACityCap(t, 2, report)
	h.watch.observe(report, nil, false)
	if len(h.lines()) != 1 || len(h.events) != 1 {
		t.Fatalf("a wait that goes on was told again: stderr %q, events %d", h.stderr.String(), len(h.events))
	}

	// One of alex's sessions is done: nils gets the free place.
	h.now = h.now.Add(75 * time.Minute)
	report = newPoolDemandCapReport()
	states = twoPoolsUnderACityCap(t, 1, report)
	if got := poolRequests(states, "nils"); got != 1 {
		t.Fatalf("nils requests = %d, want 1 once a place is free", got)
	}
	h.watch.observe(report, nil, false)
	lines = h.lines()
	if len(lines) != 2 || len(h.events) != 2 {
		t.Fatalf("stderr %q, events %d, want the end of the wait told once", h.stderr.String(), len(h.events))
	}
	if want := "pool demand cap: pool nils no longer waits under the city's session cap ([workspace] max_active_sessions = 2): its work got the new sessions it asks for. It waited 1h16m0s, since 2026-12-06T14:40:48Z."; lines[1] != want {
		t.Fatalf("line = %q\nwant   %q", lines[1], want)
	}
	served := decodePoolDemandPayload(t, h.events[1])
	if h.events[1].Type != events.PoolDemandServed || served.Cause != events.PoolDemandCausePlaced || !served.Since.Equal(want.Since) {
		t.Fatalf("event %s payload %+v, want pool.demand_served, cause placed, since the wait began", h.events[1].Type, served)
	}
}

// TestPoolDemandCapWatchEndsAWaitOnlyOnAFullRead pins that a partial read
// ends no wait (it can miss work that still waits), and that a full read
// with no work left ends it as gone.
func TestPoolDemandCapWatchEndsAWaitOnlyOnAFullRead(t *testing.T) {
	h := newCapWatchHarness()
	report := newPoolDemandCapReport()
	twoPoolsUnderACityCap(t, 2, report)
	h.watch.observe(report, nil, false)
	if len(h.events) != 1 {
		t.Fatalf("events = %d, want the wait told", len(h.events))
	}

	empty := newPoolDemandCapReport()
	h.watch.observe(empty, map[string]bool{"nils": true}, false)
	h.watch.observe(empty, nil, true)
	if len(h.events) != 1 {
		t.Fatalf("a partial read ended the wait: %+v", h.events)
	}

	h.watch.observe(empty, nil, false)
	if len(h.events) != 2 || h.events[1].Type != events.PoolDemandServed {
		t.Fatalf("events = %+v, want the wait ended by a full read", h.events)
	}
	if p := decodePoolDemandPayload(t, h.events[1]); p.Cause != events.PoolDemandCauseGone {
		t.Fatalf("cause = %q, want gone", p.Cause)
	}
	if line := h.lines()[1]; !strings.Contains(line, "no new work waits for it any more") {
		t.Fatalf("line = %q, want it to say no work waits", line)
	}
}

// TestPoolDemandCapReportNamesOnlySharedCaps pins which cuts are told: a rig's
// cap is, with its rig; a pool's own max_active_sessions is not, since it is
// the pool's own setting.
func TestPoolDemandCapReportNamesOnlySharedCaps(t *testing.T) {
	t.Run("a rig cap", func(t *testing.T) {
		cfg := &config.City{
			Rigs: []config.Rig{{Name: "rig", Path: "/tmp/rig", MaxActiveSessions: intPtr(1)}},
			Agents: []config.Agent{
				poolAgent("alex", "rig", intPtr(4), 0),
				poolAgent("nils", "rig", intPtr(4), 0),
			},
		}
		report := newPoolDemandCapReport()
		computePoolDesiredStatesYieldingAt(cfg, nil, nil, nil, map[string]int{"rig/alex": 1, "rig/nils": 1}, nil, time.Time{}, nil, nil, nil, report)
		cut, ok := report.cuts["rig/nils"]
		if !ok || cut.scope != events.PoolDemandScopeRig || cut.rig != "rig" || cut.max != 1 {
			t.Fatalf("cuts = %+v, want rig/nils cut by rig's cap of 1", report.cuts)
		}
		if _, ok := report.cuts["rig/alex"]; ok || !report.demanded["rig/alex"] {
			t.Fatalf("rig/alex got its place: demanded %v, cuts %+v", report.demanded, report.cuts)
		}
	})
	t.Run("the pool's own cap", func(t *testing.T) {
		cfg := &config.City{Agents: []config.Agent{poolAgent("nils", "", intPtr(1), 0)}}
		work := []beads.Bead{workBead("w1", "nils", "s1", "in_progress", 5)}
		report := newPoolDemandCapReport()
		computePoolDesiredStatesYieldingAt(cfg, work, nil, sessionInfosFromBeads([]beads.Bead{sessionBead("s1", "open")}), map[string]int{"nils": 1}, nil, time.Time{}, nil, nil, nil, report)
		if len(report.cuts) != 0 || !report.demanded["nils"] {
			t.Fatalf("demanded %v, cuts %+v: want nils's demand seen and its own cap not told", report.demanded, report.cuts)
		}
	})
}

// TestBuildDesiredStateTellsTheCitysWatchOfACapWait runs the controller's
// legacy demand pass with a watch registered for the city: the wait is told
// with no trace armed. A pass over a subset of the agents tells nothing.
func TestBuildDesiredStateTellsTheCitysWatchOfACapWait(t *testing.T) {
	cityPath := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "gc", MaxActiveSessions: intPtr(1)},
		Agents: []config.Agent{
			{Name: "alex", StartCommand: "true", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(4)},
			{Name: "nils", StartCommand: "true", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(4)},
		},
	}
	city := beads.NewMemStore()
	routed := map[string]string{}
	for _, template := range []string{"alex", "nils"} {
		b, err := city.Create(beads.Bead{Title: "routed", Type: "task", Status: "open", Metadata: map[string]string{"gc.routed_to": template}})
		if err != nil {
			t.Fatal(err)
		}
		routed[template] = b.ID
	}

	subset := newCapWatchHarness()
	unregister := registerPoolDemandCapWatch(context.Background(), cityPath, subset.watch)
	buildDesiredStateWithSessionBeadsAtOpts("gc", cityPath, time.Now().UTC(), time.Now(), cfg, runtime.NewFake(), city, nil, nil, nil, io.Discard,
		desiredStateOptions{agentSubset: true})
	unregister()
	if len(subset.events) != 0 || subset.stderr.Len() != 0 {
		t.Fatalf("a subset pass told the watch: stderr %q, events %+v", subset.stderr.String(), subset.events)
	}

	h := newCapWatchHarness()
	t.Cleanup(registerPoolDemandCapWatch(context.Background(), cityPath, h.watch))
	buildDesiredStateWithSessionBeads("gc", cityPath, time.Now().UTC(), cfg, runtime.NewFake(), city, nil, nil, nil, io.Discard)

	if len(h.events) != 1 || h.events[0].Type != events.PoolDemandCapped || h.events[0].Subject != "nils" {
		t.Fatalf("events = %+v, stderr %q: want one pool.demand_capped for nils", h.events, h.stderr.String())
	}
	p := decodePoolDemandPayload(t, h.events[0])
	if !reflect.DeepEqual(p.WorkBeads, []string{routed["nils"]}) || !reflect.DeepEqual(p.HeldBy, []events.PoolDemandHolder{{Template: "alex", Places: 1}}) {
		t.Fatalf("payload = %+v, want %s waiting and alex holding the one place", p, routed["nils"])
	}
	if line := h.lines()[0]; !strings.Contains(line, "pool nils gets no new session") || !strings.Contains(line, routed["nils"]) {
		t.Fatalf("line = %q, want it to name nils and its waiting bead", line)
	}
}
