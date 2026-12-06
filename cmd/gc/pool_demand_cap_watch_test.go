package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

// capPass is one demand pass over the shape seen on a live city: pools nils
// and alex share the city's cap, nils first in the config. alexBusy of alex's
// sessions hold assigned work, alexMin is alex's min_active_sessions, and
// nils's routed work asks for nilsWant new sessions under its own
// max_active_sessions nilsMax (4 when 0).
type capPass struct {
	cap      int
	alexBusy int
	alexMin  int
	nilsMax  int
	nilsWant int
}

// nilsWork names nils's routed beads; the first is FT-9's build step.
var nilsWork = []string{"wi-37ce2", "wi-nils2", "wi-nils3"}

func (p capPass) run(t *testing.T, report *poolDemandCapReport) []PoolDesiredState {
	t.Helper()
	nilsMax := p.nilsMax
	if nilsMax == 0 {
		nilsMax = 4
	}
	cfg := &config.City{
		Workspace: config.Workspace{MaxActiveSessions: intPtr(p.cap)},
		Agents: []config.Agent{
			poolAgent("nils", "", intPtr(nilsMax), 0),
			poolAgent("alex", "", intPtr(4), p.alexMin),
		},
	}
	var work, sessions []beads.Bead
	for i := 0; i < p.alexBusy; i++ {
		sid := fmt.Sprintf("sa%d", i+1)
		work = append(work, workBead(fmt.Sprintf("a%d", i+1), "alex", sid, "in_progress", 5))
		sessions = append(sessions, sessionBead(sid, "open"))
	}
	want := p.nilsWant
	if want == 0 {
		want = 1
	}
	scale := map[string]int{"nils": want}
	demand := map[string]scaleCheckDemand{"nils": {Count: want, WorkBeadIDs: nilsWork[:want]}}
	return computePoolDesiredStatesYieldingAt(cfg, work, nil, sessionInfosFromBeads(sessions), scale, demand, time.Time{}, nil, nil, nil, report)
}

// observe runs the pass and folds its report into h's watch.
func (p capPass) observe(t *testing.T, h *capWatchHarness) []PoolDesiredState {
	t.Helper()
	report := newPoolDemandCapReport()
	states := p.run(t, report)
	h.watch.observe(report, nil, false)
	return states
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

	states := capPass{cap: 2, alexBusy: 2}.observe(t, h)
	if got := poolRequests(states, "nils"); got != 0 {
		t.Fatalf("nils requests = %d, want 0 under a full city cap", got)
	}
	lines := h.lines()
	if len(lines) != 1 {
		t.Fatalf("stderr = %q, want one line for the wait", h.stderr.String())
	}
	if want := "pool demand cap: pool nils waits for a free place. The city's session cap ([workspace] max_active_sessions = 2) is full: 2 of its 2 places are held by alex (2). It got 0 of the 1 new sessions its work asks for. Waiting work: wi-37ce2."; lines[0] != want {
		t.Fatalf("line = %q\nwant   %q", lines[0], want)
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
	capPass{cap: 2, alexBusy: 2}.observe(t, h)
	if len(h.lines()) != 1 || len(h.events) != 1 {
		t.Fatalf("a wait that goes on was told again: stderr %q, events %d", h.stderr.String(), len(h.events))
	}

	// One of alex's sessions is done: nils gets the free place.
	h.now = h.now.Add(75 * time.Minute)
	states = capPass{cap: 2, alexBusy: 1}.observe(t, h)
	if got := poolRequests(states, "nils"); got != 1 {
		t.Fatalf("nils requests = %d, want 1 once a place is free", got)
	}
	lines = h.lines()
	if len(lines) != 2 || len(h.events) != 2 {
		t.Fatalf("stderr %q, events %d, want the end of the wait told once", h.stderr.String(), len(h.events))
	}
	if want := "pool demand cap: pool nils no longer waits for a place under the city's session cap ([workspace] max_active_sessions = 2): its work got every new session it asks for. It waited 1h16m0s, since 2026-12-06T14:40:48Z."; lines[1] != want {
		t.Fatalf("line = %q\nwant   %q", lines[1], want)
	}
	served := decodePoolDemandPayload(t, h.events[1])
	if h.events[1].Type != events.PoolDemandServed || served.Cause != events.PoolDemandCausePlaced || !served.Since.Equal(want.Since) || served.Wanted != 1 || served.Placed != 1 {
		t.Fatalf("event %s payload %+v, want pool.demand_served, cause placed, 1 of 1 placed, since the wait began", h.events[1].Type, served)
	}
}

// TestPoolDemandCapWatchCountsPlacesKeptForAnotherPoolsFloor pins that the
// watch reads a full cap on the same terms the places are given by: places
// kept for another pool's min_active_sessions fill the cap as held ones do.
// A fresh pass in which alex's floor fills the cap tells the wait and names
// the kept places; a pass in which alex's busy sessions give way to its floor
// keeps an open wait going instead of ending it as placed.
func TestPoolDemandCapWatchCountsPlacesKeptForAnotherPoolsFloor(t *testing.T) {
	t.Run("a fresh pass", func(t *testing.T) {
		h := newCapWatchHarness()
		states := capPass{cap: 2, alexMin: 2}.observe(t, h)
		if got := poolRequests(states, "nils"); got != 0 {
			t.Fatalf("nils requests = %d, want 0 while alex's floor keeps both places", got)
		}
		if len(h.events) != 1 || h.events[0].Type != events.PoolDemandCapped {
			t.Fatalf("events = %+v, stderr %q: want the wait told", h.events, h.stderr.String())
		}
		if want := "pool demand cap: pool nils waits for a free place. The city's session cap ([workspace] max_active_sessions = 2) is full: 0 of its 2 places are held and 2 are kept for other pools' min_active_sessions, by alex (2 kept for its min_active_sessions). It got 0 of the 1 new sessions its work asks for. Waiting work: wi-37ce2."; h.lines()[0] != want {
			t.Fatalf("line = %q\nwant   %q", h.lines()[0], want)
		}
		p := decodePoolDemandPayload(t, h.events[0])
		if p.Current != 0 || p.Kept != 2 || !reflect.DeepEqual(p.HeldBy, []events.PoolDemandHolder{{Template: "alex", Kept: 2}}) {
			t.Fatalf("payload = %+v, want 0 held, 2 kept by alex", p)
		}
	})
	t.Run("an open wait goes on", func(t *testing.T) {
		h := newCapWatchHarness()
		capPass{cap: 2, alexBusy: 2, alexMin: 2}.observe(t, h)
		if len(h.events) != 1 {
			t.Fatalf("events = %+v, want the wait told", h.events)
		}
		h.now = h.now.Add(time.Minute)
		capPass{cap: 2, alexMin: 2}.observe(t, h)
		if len(h.events) != 1 {
			t.Fatalf("alex's floor still fills the cap, but the wait was told to end: %q", h.stderr.String())
		}
		if last := h.watch.waits["nils"].last; last.current != 0 || last.kept != 2 {
			t.Fatalf("the wait's last reading = %+v, want 0 held and 2 kept", last)
		}
		// A third place frees one for nils past alex's floor.
		h.now = h.now.Add(time.Minute)
		capPass{cap: 3, alexMin: 2}.observe(t, h)
		if len(h.events) != 2 || decodePoolDemandPayload(t, h.events[1]).Cause != events.PoolDemandCausePlaced {
			t.Fatalf("events = %+v, want the wait ended as placed", h.events)
		}
	})
}

// TestPoolDemandCapWatchEndsAWaitThatMovesToThePoolsOwnCap pins that a wait
// ends as placed only when the work got every place it asks for. A pool whose
// wait moves from the city's cap to its own max_active_sessions is told that
// its own cap limits it now, with how many places it got.
func TestPoolDemandCapWatchEndsAWaitThatMovesToThePoolsOwnCap(t *testing.T) {
	h := newCapWatchHarness()
	capPass{cap: 3, alexBusy: 3, nilsMax: 2, nilsWant: 3}.observe(t, h)
	if len(h.events) != 1 || h.events[0].Type != events.PoolDemandCapped {
		t.Fatalf("events = %+v, want the wait under the city cap told", h.events)
	}
	h.now = h.now.Add(5 * time.Minute)
	states := capPass{cap: 3, alexBusy: 1, nilsMax: 2, nilsWant: 3}.observe(t, h)
	if got := poolRequests(states, "nils"); got != 2 {
		t.Fatalf("nils requests = %d, want 2, its own cap", got)
	}
	if len(h.events) != 2 || h.events[1].Type != events.PoolDemandServed {
		t.Fatalf("events = %+v, want the wait under the city cap ended", h.events)
	}
	p := decodePoolDemandPayload(t, h.events[1])
	if p.Cause != events.PoolDemandCauseOwnCap || p.Wanted != 3 || p.Placed != 2 {
		t.Fatalf("payload = %+v, want cause own_cap with 2 of 3 placed", p)
	}
	if want := "pool demand cap: pool nils no longer waits for a place under the city's session cap ([workspace] max_active_sessions = 3): its own max_active_sessions (2) now limits it, and it got 2 of the 3 new sessions its work asks for. It waited 5m0s, since 2026-12-06T14:40:48Z."; h.lines()[1] != want {
		t.Fatalf("line = %q\nwant   %q", h.lines()[1], want)
	}
}

// TestPoolDemandCapWatchEndsAWaitOnlyOnAFullRead pins that a partial read
// ends no wait (it can miss work that still waits), and that a full read
// with no work left ends it as gone.
func TestPoolDemandCapWatchEndsAWaitOnlyOnAFullRead(t *testing.T) {
	h := newCapWatchHarness()
	capPass{cap: 2, alexBusy: 2}.observe(t, h)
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
	if p := decodePoolDemandPayload(t, h.events[1]); p.Cause != events.PoolDemandCauseGone || p.Wanted != 0 || p.Placed != 0 {
		t.Fatalf("payload = %+v, want cause gone with nothing wanted", p)
	}
	if line := h.lines()[1]; !strings.Contains(line, "no new work waits for it any more") {
		t.Fatalf("line = %q, want it to say no work waits", line)
	}
}

// TestPoolDemandCapReportNamesOnlySharedCaps pins which waits are told: one
// under a rig's cap is, with its rig; a pool held back by its own
// max_active_sessions has its turn noted but no wait, since that is the
// pool's own setting.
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
		cut := report.turns["rig/nils"].cut
		if cut == nil || cut.scope != events.PoolDemandScopeRig || cut.rig != "rig" || cut.max != 1 || cut.current != 1 {
			t.Fatalf("turns = %+v, want rig/nils waiting under rig's full cap of 1", report.turns)
		}
		if alex, ok := report.turns["rig/alex"]; !ok || alex.cut != nil || alex.placed != 1 {
			t.Fatalf("rig/alex turn = %+v, want its place given", alex)
		}
	})
	t.Run("the pool's own cap", func(t *testing.T) {
		cfg := &config.City{Agents: []config.Agent{poolAgent("nils", "", intPtr(1), 0)}}
		work := []beads.Bead{workBead("w1", "nils", "s1", "in_progress", 5)}
		report := newPoolDemandCapReport()
		computePoolDesiredStatesYieldingAt(cfg, work, nil, sessionInfosFromBeads([]beads.Bead{sessionBead("s1", "open")}), map[string]int{"nils": 1}, nil, time.Time{}, nil, nil, nil, report)
		turn, ok := report.turns["nils"]
		if !ok || turn.cut != nil || turn.placed != 0 || !strings.Contains(turn.ownLimit, "max_active_sessions (1)") {
			t.Fatalf("turn = %+v (noted %v): want nils's demand seen, no shared wait, and its own cap named", turn, ok)
		}
	})
}

// TestPoolDemandCapWatchReadsTheFairSharePass runs the watch over the pass
// that shares a full cap's free places one at a time, fewest held first: the
// two waiting pools each got one place, so each is told with 1 of its 2, and
// the line counts the cap after every place was given. The pool yield reads
// the same wait (poolWaitsUnderSharedCap) and adds only its fair-share test.
func TestPoolDemandCapWatchReadsTheFairSharePass(t *testing.T) {
	cfg := &config.City{
		Workspace: config.Workspace{MaxActiveSessions: intPtr(4)},
		Agents: []config.Agent{
			poolAgent("nils", "", intPtr(4), 0),
			poolAgent("alex", "", intPtr(4), 0),
			poolAgent("jeff", "", intPtr(4), 0),
		},
	}
	busy := func(n int) ([]beads.Bead, []beads.Bead) {
		var work, sessions []beads.Bead
		for i := 0; i < n; i++ {
			sid := fmt.Sprintf("sa%d", i+1)
			work = append(work, workBead(fmt.Sprintf("a%d", i+1), "alex", sid, "in_progress", 5))
			sessions = append(sessions, sessionBead(sid, "open"))
		}
		return work, sessions
	}

	t.Run("two pools share the free places", func(t *testing.T) {
		work, sessions := busy(2)
		scale := map[string]int{"nils": 2, "jeff": 2}
		demand := map[string]scaleCheckDemand{
			"nils": {Count: 2, WorkBeadIDs: []string{"wi-n1", "wi-n2"}},
			"jeff": {Count: 2, WorkBeadIDs: []string{"wi-j1", "wi-j2"}},
		}
		h := newCapWatchHarness()
		report := newPoolDemandCapReport()
		states := computePoolDesiredStatesYieldingAt(cfg, work, nil, sessionInfosFromBeads(sessions), scale, demand, time.Time{}, nil, nil, nil, report)
		if poolRequests(states, "nils") != 1 || poolRequests(states, "jeff") != 1 {
			t.Fatalf("requests nils %d, jeff %d: want one free place each", poolRequests(states, "nils"), poolRequests(states, "jeff"))
		}
		h.watch.observe(report, nil, false)
		lines := h.lines()
		if len(lines) != 2 || len(h.events) != 2 {
			t.Fatalf("stderr %q: want one line for each waiting pool", h.stderr.String())
		}
		for i, template := range []string{"jeff", "nils"} {
			for _, want := range []string{
				"pool " + template + " waits for a free place",
				"is full: 4 of its 4 places are held by alex (2), jeff (1), nils (1).",
				"It got 1 of the 2 new sessions its work asks for.",
			} {
				if !strings.Contains(lines[i], want) {
					t.Errorf("line %q does not say %q", lines[i], want)
				}
			}
			if p := decodePoolDemandPayload(t, h.events[i]); p.Template != template || len(p.WorkBeads) != 1 {
				t.Errorf("payload %+v, want %s with one bead waiting", p, template)
			}
		}
	})

	t.Run("the yield reads the same wait", func(t *testing.T) {
		work, sessions := busy(3)
		now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
		yield := &poolYield{After: 10 * time.Minute, Since: map[string]time.Time{"nils": now.Add(-15 * time.Minute)}}
		report := newPoolDemandCapReport()
		scale := map[string]int{"nils": 2}
		demand := map[string]scaleCheckDemand{"nils": {Count: 2, WorkBeadIDs: []string{"wi-n1", "wi-n2"}}}
		states := computePoolDesiredStatesYieldingAt(cfg, work, nil, sessionInfosFromBeads(sessions), scale, demand, now, nil, yield, nil, report)
		turn := report.turns["nils"]
		if turn.cut == nil || turn.placed != 1 || turn.wanted != 2 {
			t.Fatalf("nils turn = %+v, want it waiting with 1 of 2 placed", turn)
		}
		if _, waits := yield.Waiting["nils"]; !waits {
			t.Fatalf("yield.Waiting = %v, want nils waiting as the watch says", yield.Waiting)
		}
		marked := 0
		for _, s := range states {
			for _, req := range s.Requests {
				if req.Template == "alex" && req.YieldTo == "nils" {
					marked++
				}
			}
		}
		if marked != 1 {
			t.Fatalf("alex sessions marked to yield to nils = %d, want 1", marked)
		}
	})
}

// TestBuildDesiredStateTellsTheCitysWatchOfACapWait runs the controller's
// legacy demand pass with a watch registered for the city: the wait is told
// with no trace armed. A pass over a subset of the agents tells nothing and
// leaves the pool yield's clock as it was.
func TestBuildDesiredStateTellsTheCitysWatchOfACapWait(t *testing.T) {
	cityPath := t.TempDir()
	cfg, city, routed := twoRoutedPoolsUnderACapOfOne(t)

	since := time.Now().Add(-5 * time.Minute).UTC()
	clock := poolYieldClockFor(cityPath)
	clock.since = map[string]time.Time{"nils": since}
	// The subset holds alex alone, as the control-dispatcher pass holds only
	// the dispatchers: it cannot see that nils waits.
	subsetCfg := *cfg
	subsetCfg.Agents = []config.Agent{cfg.Agents[1]}
	subsetCfg.Workspace.PoolYieldAfter = "10m"
	subset := newCapWatchHarness()
	unregister := registerPoolDemandCapWatch(context.Background(), cityPath, subset.watch)
	buildDesiredStateWithSessionBeadsAtOpts("gc", cityPath, time.Now().UTC(), time.Now(), &subsetCfg, runtime.NewFake(), city, nil, nil, nil, io.Discard,
		desiredStateOptions{agentSubset: true})
	unregister()
	if len(subset.events) != 0 || subset.stderr.Len() != 0 {
		t.Fatalf("a subset pass told the watch: stderr %q, events %+v", subset.stderr.String(), subset.events)
	}
	if got := clock.since["nils"]; !got.Equal(since) {
		t.Fatalf("the yield clock's wait for nils = %v after a subset pass, want it kept at %v", got, since)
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
	if line := h.lines()[0]; !strings.Contains(line, "pool nils waits for a free place") || !strings.Contains(line, routed["nils"]) {
		t.Fatalf("line = %q, want it to name nils and its waiting bead", line)
	}
}

// TestControllerToldOfACapWaitThroughItsRecorderAndStderr pins the controller
// wiring end to end: starting the tick's delta lanes publishes the runtime's
// own watch for its city, so a legacy demand pass under a full cap reaches
// the runtime's event recorder and its stderr. Without the registration in
// startTickDeltaLanes, or with the watch's record func cut from cr.rec, the
// controller would be silent again.
func TestControllerToldOfACapWaitThroughItsRecorderAndStderr(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cr, _ := detachedOrphanRuntime(t)
	cr.cityPath = t.TempDir()
	rec := events.NewFake()
	cr.rec = rec
	stderr := newSyncBuffer()
	cr.stderr = stderr
	cr.startTickDeltaLanes(ctx, events.NewFake())

	cfg, city, routed := twoRoutedPoolsUnderACapOfOne(t)
	buildDesiredStateWithSessionBeads("gc", cr.cityPath, time.Now().UTC(), cfg, runtime.NewFake(), city, nil, nil, nil, io.Discard)

	all, err := rec.List(events.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var capped []events.Event
	for _, e := range all {
		if e.Type == events.PoolDemandCapped {
			capped = append(capped, e)
		}
	}
	if len(capped) != 1 || capped[0].Subject != "nils" {
		t.Fatalf("recorded = %+v, want one pool.demand_capped for nils in the runtime's recorder", all)
	}
	if p := decodePoolDemandPayload(t, capped[0]); !reflect.DeepEqual(p.WorkBeads, []string{routed["nils"]}) {
		t.Fatalf("payload = %+v, want %s waiting", p, routed["nils"])
	}
	if out := stderr.String(); !strings.Contains(out, "pool demand cap: pool nils waits for a free place") {
		t.Fatalf("controller stderr = %q, want the wait's line", out)
	}
}

// twoRoutedPoolsUnderACapOfOne is a city whose session cap is 1, with one
// routed bead for each of its pools alex and nils. alex gets the one place
// (fewest held, then by name), and nils's bead waits.
func twoRoutedPoolsUnderACapOfOne(t *testing.T) (*config.City, beads.Store, map[string]string) {
	t.Helper()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "gc", MaxActiveSessions: intPtr(1)},
		Agents: []config.Agent{
			{Name: "nils", StartCommand: "true", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(4)},
			{Name: "alex", StartCommand: "true", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(4)},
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
	return cfg, city, routed
}
