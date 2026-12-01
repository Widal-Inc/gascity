package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/reconcilekey"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// A draining seat's claim waits for the seat's stop.
//
// The specimen: a pool seat on a runtime that lives on another host claimed a
// work bead, was drained, and acknowledged the drain. The provider's stop then
// failed on every attempt, for hours. The ack had already released the claim,
// so two minutes later a second session claimed the same bead while the first
// still ran, with the work's files in its box.
//
// The tests below hold the legacy reconciler to the rule that replaces that
// order: the ack marks the claim (gc.release_on_stop) and leaves it assigned,
// and the finalize gives it back, recording the move on the bead, only once
// the runtime is confirmed stopped.

// heldClaimEnv is one drain-acked pool seat on a provider the test profiles,
// and the reconciler's stop-pending pass over it.
type heldClaimEnv struct {
	t        *testing.T
	fake     *runtime.Fake
	sp       runtime.Provider
	store    beads.Store
	clk      *clock.Fake
	cfg      *config.City
	cityPath string
	seat     beads.Bead
	name     string
	now      time.Time
	out      *synchronizedBuffer
	rec      *capturingRecorder
}

const heldClaimTemplate = "worker"

// newHeldClaimEnv builds the seat running on profile, already parked
// stop-pending by a drain it acknowledged itself, and quiet for half an hour.
func newHeldClaimEnv(t *testing.T, profile runtime.Profile) *heldClaimEnv {
	t.Helper()
	now := time.Date(2026, 12, 1, 9, 10, 0, 0, time.UTC)
	fake := runtime.NewFake()
	store := beads.NewMemStore()
	cityPath := t.TempDir()
	const name = "city--worker-sewl"

	seat, err := store.Create(beads.Bead{
		Title: "pool worker",
		Type:  sessionBeadType,
		Metadata: map[string]string{
			"session_name":   name,
			"template":       heldClaimTemplate,
			"generation":     "1",
			"state":          string(sessionpkg.StateDraining),
			"state_reason":   sessionpkg.DrainAckStopPendingReason,
			"drain_at":       now.UTC().Format(time.RFC3339),
			"instance_token": "tok-sewl",
			"pool_managed":   "true",
			"work_dir":       t.TempDir(),
		},
	})
	if err != nil {
		t.Fatalf("creating the session bead: %v", err)
	}
	if err := fake.Start(context.Background(), name, runtime.Config{Env: map[string]string{
		"GC_SESSION_ID": seat.ID,
		"GC_CITY_PATH":  cityPath,
	}}); err != nil {
		t.Fatalf("starting the runtime: %v", err)
	}
	mustSetMeta(t, fake, name, reconcilerDrainAckSourceKey, drainAckSourceAgentValue)
	mustSetMeta(t, fake, name, "GC_DRAIN_ACK", "1")
	fake.SetActivity(name, now.Add(-30*time.Minute))

	// The confirm-dead loop's production bounds would add seconds per tick.
	prevTimeout, prevPoll := drainAckStopConfirmDeadTimeout, drainAckStopConfirmDeadPoll
	drainAckStopConfirmDeadTimeout, drainAckStopConfirmDeadPoll = 20*time.Millisecond, 5*time.Millisecond
	// Left un-swapped the poke dials the host's controller socket. Tests using
	// this env therefore must not call t.Parallel.
	prevPoke := drainAckAsyncStopPokeController
	drainAckAsyncStopPokeController = func(string, reconcilekey.Key) error { return nil }
	t.Cleanup(func() {
		drainAckStopConfirmDeadTimeout, drainAckStopConfirmDeadPoll = prevTimeout, prevPoll
		drainAckAsyncStopPokeController = prevPoke
	})

	return &heldClaimEnv{
		t: t, fake: fake, sp: runtime.NewFakeProfile(profile, runtime.FullFake{Fake: fake}),
		store: store, clk: &clock.Fake{Time: now}, cfg: servingCity(heldClaimTemplate),
		cityPath: cityPath, seat: seat, name: name, now: now,
		out: &synchronizedBuffer{}, rec: &capturingRecorder{},
	}
}

// claim seeds a work bead the seat holds in_progress, routed to its pool.
func (e *heldClaimEnv) claim(title string) beads.Bead {
	e.t.Helper()
	return mustCreateDrainAckBead(e.t, e.store, beads.Bead{
		Title: title, Type: "task", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: heldClaimTemplate},
	}, "in_progress", e.name)
}

// ack runs the claim pass of a legacy city's `gc runtime drain-ack` for the
// seat: the pass doRuntimeDrainAck asks for, over this env's store.
func (e *heldClaimEnv) ack() string {
	e.t.Helper()
	return releaseUnexecutedClaimsForSessionStore(e.cityPath, e.cfg, e.store, nil, e.name, drainAckCaller{holdForStop: true}, e.out)
}

func (e *heldClaimEnv) info() sessionpkg.Info {
	e.t.Helper()
	got, err := e.store.Get(e.seat.ID)
	if err != nil {
		e.t.Fatalf("reading the session bead: %v", err)
	}
	return seedSessionInfo(got)
}

// tick runs one reconcile tick's stop-pending pass and waits for the stop or
// escalation it queued, so assertions see a settled world.
func (e *heldClaimEnv) tick() {
	e.t.Helper()
	tracker := &asyncStartTracker{}
	sessions := beads.SessionStore{Store: e.store}
	finalizeDrainAckStopPendingSessions(
		e.cityPath, e.cfg, e.sp, sessions, testSeatWork(e.cityPath, e.cfg, sessions, nil),
		[]sessionpkg.Info{e.info()}, nil, newDrainTracker(), tracker,
		e.clk, e.rec, e.out,
	)
	tracker.wait(10 * time.Second)
}

func (e *heldClaimEnv) bead(id string) beads.Bead {
	e.t.Helper()
	got, err := e.store.Get(id)
	if err != nil {
		e.t.Fatalf("reading %s: %v", id, err)
	}
	return got
}

// stillHeldBySeat fails unless work is exactly as the seat claimed it: no
// other session can be served it, and the pool counts no demand for it.
func (e *heldClaimEnv) stillHeldBySeat(work beads.Bead, when string) {
	e.t.Helper()
	got := e.bead(work.ID)
	if got.Status != "in_progress" || got.Assignee != e.name {
		e.t.Fatalf("%s: claim %s is status=%q assignee=%q, want in_progress and still assigned to %s: it moved while the seat's runtime lives; journal:\n%s",
			when, work.ID, got.Status, got.Assignee, e.name, e.out.String())
	}
	if template, servable := demandServableForTemplates(e.cfg, got, map[string]struct{}{heldClaimTemplate: {}}); servable {
		e.t.Fatalf("%s: claim %s is demand for %q while its seat still runs: the pool would mint a second session for it", when, work.ID, template)
	}
	if got.Metadata[beadmeta.ReleasedFromMetadataKey] != "" || got.Metadata[beadmeta.ReleasedAtMetadataKey] != "" {
		e.t.Fatalf("%s: claim %s records a move (%q at %q) that has not happened", when, work.ID,
			got.Metadata[beadmeta.ReleasedFromMetadataKey], got.Metadata[beadmeta.ReleasedAtMetadataKey])
	}
}

func (e *heldClaimEnv) escalations() []events.Event {
	return e.rec.eventsOfType(events.SessionDrainStopEscalated)
}

// The ack of a legacy city does not give the claim back: it marks it for the
// seat's stop and leaves it assigned. Kills releasing at the ack.
func TestLegacyDrainAckHoldsItsClaimForTheSeatsStop(t *testing.T) {
	e := newHeldClaimEnv(t, runtime.ProfileTmux)
	work := e.claim("claimed and never started")

	if refusal := e.ack(); refusal != "" {
		t.Fatalf("the ack was refused: %s", refusal)
	}

	e.stillHeldBySeat(work, "after the ack")
	if got := e.bead(work.ID).Metadata[beadmeta.ReleaseOnStopMetadataKey]; got != e.seat.ID {
		t.Fatalf("%s = %q after the ack, want the seat %q: nothing tells the finalize to release the claim at the stop",
			beadmeta.ReleaseOnStopMetadataKey, got, e.seat.ID)
	}
	if !strings.Contains(e.out.String(), "until its runtime has stopped") {
		t.Errorf("the ack does not say it kept the claim for the stop; stderr:\n%s", e.out.String())
	}

	// A second ack (the hook's drain result, then the command) writes nothing new
	// and changes nothing.
	if refusal := e.ack(); refusal != "" {
		t.Fatalf("the repeated ack was refused: %s", refusal)
	}
	e.stillHeldBySeat(work, "after a repeated ack")
}

// Control: the v2 path's pass still releases at the ack, as its own finalize
// expects. The hold is the legacy path's alone.
func TestDrainAckWithoutTheHoldStillReleasesAtTheAck(t *testing.T) {
	e := newHeldClaimEnv(t, runtime.ProfileTmux)
	work := e.claim("claimed and never started")

	if refusal := releaseUnexecutedClaimsForSessionStore(e.cityPath, e.cfg, e.store, nil, e.name, drainAckCaller{}, e.out); refusal != "" {
		t.Fatalf("the ack was refused: %s", refusal)
	}

	got := e.bead(work.ID)
	if got.Status != "open" || got.Assignee != "" {
		t.Fatalf("claim is status=%q assignee=%q, want open and unassigned", got.Status, got.Assignee)
	}
	if mark := got.Metadata[beadmeta.ReleaseOnStopMetadataKey]; mark != "" {
		t.Fatalf("a claim released at the ack carries %s=%q", beadmeta.ReleaseOnStopMetadataKey, mark)
	}
}

// The legacy command is what asks for the hold: doRuntimeDrainAck runs its
// claim pass with holdForStop set, whoever the caller is.
func TestLegacyDrainAckCommandAsksForTheHold(t *testing.T) {
	var seen []drainAckCaller
	prev := drainAckReleaseHeldClaims
	drainAckReleaseHeldClaims = func(_, _ string, caller drainAckCaller, _ io.Writer) string {
		seen = append(seen, caller)
		return "refused, so the test needs no runtime"
	}
	t.Cleanup(func() { drainAckReleaseHeldClaims = prev })

	for _, operator := range []bool{false, true} {
		seen = nil
		var stdout, stderr strings.Builder
		if code := doRuntimeDrainAck(nil, t.TempDir(), sessionRuntimeTarget{display: "worker", sessionName: "city--worker-sewl"}, drainAckCaller{operator: operator}, false, &stdout, &stderr); code != drainAckRefused {
			t.Fatalf("operator=%v: doRuntimeDrainAck = %d, want the stubbed refusal %d", operator, code, drainAckRefused)
		}
		if len(seen) != 1 || !seen[0].holdForStop || seen[0].operator != operator {
			t.Fatalf("operator=%v: the claim pass ran as %+v, want one pass that holds for the stop", operator, seen)
		}
	}
}

// THE PIN. A draining seat's claim is not released to another session while
// its runtime still lives, however long the stop takes, and moves the moment
// the stop is confirmed, with the move written on the bead.
func TestDrainingSeatKeepsItsClaimUntilItsRuntimeHasStopped(t *testing.T) {
	e := newHeldClaimEnv(t, runtime.ProfileExec)
	work := e.claim("the work whose files sit in the seat's box")
	if refusal := e.ack(); refusal != "" {
		t.Fatalf("the ack was refused: %s", refusal)
	}

	// The provider's stop does not land, as on the remote runtime of the
	// incident: the row stays stop-pending and its stop is re-queued each tick.
	e.fake.StopErrors[e.name] = errors.New("the host service did not release the box: no answer in time")
	for tick := 1; tick <= 4; tick++ {
		e.clk.Time = e.now.Add(time.Duration(tick) * time.Minute)
		e.tick()
		if !e.fake.IsRunning(e.name) {
			t.Fatalf("tick %d: the fixture's runtime stopped; the stop was meant to fail", tick)
		}
		e.stillHeldBySeat(work, fmt.Sprintf("tick %d of the failing stop", tick))
		if got := e.bead(e.seat.ID).Status; got == "closed" {
			t.Fatalf("tick %d: the seat's row closed over a live runtime", tick)
		}
	}
	// Neither does the dead-assignee sweep take it: its holder's row is open.
	held := e.bead(work.ID)
	if released := releaseOrphanedPoolAssignments(e.store, beads.SessionStore{Store: e.store}, e.cfg, e.cityPath,
		[]sessionpkg.Info{e.info()}, []beads.Bead{held}, []beads.Store{e.store}, []string{""}, nil, nil, nil, nil); len(released) != 0 {
		t.Fatalf("the dead-assignee sweep released %+v from a seat whose runtime still lives", released)
	}
	e.stillHeldBySeat(work, "after the dead-assignee sweep")

	// The stop lands. The next tick observes the runtime gone, and only now
	// does the claim move.
	delete(e.fake.StopErrors, e.name)
	if err := e.fake.Stop(e.name); err != nil {
		t.Fatalf("stopping the runtime: %v", err)
	}
	stoppedAt := e.now.Add(3 * time.Hour)
	e.clk.Time = stoppedAt
	e.tick()

	got := e.bead(work.ID)
	if got.Status != "open" || got.Assignee != "" {
		t.Fatalf("after the confirmed stop the claim is status=%q assignee=%q, want open and unassigned; journal:\n%s", got.Status, got.Assignee, e.out.String())
	}
	if from := got.Metadata[beadmeta.ReleasedFromMetadataKey]; from != e.seat.ID {
		t.Errorf("%s = %q, want the seat %q: the move is not written on the bead", beadmeta.ReleasedFromMetadataKey, from, e.seat.ID)
	}
	if at := got.Metadata[beadmeta.ReleasedAtMetadataKey]; at != stoppedAt.UTC().Format(time.RFC3339) {
		t.Errorf("%s = %q, want the tick that confirmed the stop, %s", beadmeta.ReleasedAtMetadataKey, at, stoppedAt.UTC().Format(time.RFC3339))
	}
	if mark := got.Metadata[beadmeta.ReleaseOnStopMetadataKey]; mark != "" {
		t.Errorf("the released claim still carries %s=%q; it would ride into the next claim", beadmeta.ReleaseOnStopMetadataKey, mark)
	}
	if _, servable := demandServableForTemplates(e.cfg, got, map[string]struct{}{heldClaimTemplate: {}}); !servable {
		t.Error("the released claim is not demand for its pool: no fresh seat would take it")
	}
	if !hookClaimMatchesRoute(got, hookClaimRouteTargets(heldClaimTemplate)) {
		t.Error("the released claim is not claimable by a worker of its pool")
	}
	if status := e.bead(e.seat.ID).Status; status != "closed" {
		t.Errorf("the seat's row is %q after its stop and the release, want closed: it still counts against the pool; journal:\n%s", status, e.out.String())
	}
	if !strings.Contains(e.out.String(), "released claim "+work.ID+" from session "+e.seat.ID) {
		t.Errorf("the controller's journal does not name the move; journal:\n%s", e.out.String())
	}
}

// The finalize releases what the ack held, and only that: work the seat holds
// without the mark stays on the stopped seat, as before, and so does a held
// claim the seat's started records name since the ack.
func TestFinalizeReleasesOnlyTheClaimsHeldForTheStop(t *testing.T) {
	e := newHeldClaimEnv(t, runtime.ProfileTmux)
	held := e.claim("given up by the ack")
	started := e.claim("given up by the ack, then started")
	unmarked := e.claim("claimed after the ack, never given up")
	foreign := mustCreateDrainAckBead(t, e.store, beads.Bead{
		Title: "another seat's claim carrying this seat's mark", Type: "task",
		Metadata: map[string]string{beadmeta.RoutedToMetadataKey: heldClaimTemplate, beadmeta.ReleaseOnStopMetadataKey: e.seat.ID},
	}, "in_progress", "city--worker-other")

	for _, id := range []string{held.ID, started.ID} {
		if err := e.store.SetMetadata(id, beadmeta.ReleaseOnStopMetadataKey, e.seat.ID); err != nil {
			t.Fatalf("marking %s: %v", id, err)
		}
	}
	// A turn began the second claim after the ack: the backstop's stamp, at the
	// seat's own incarnation.
	if err := e.store.SetMetadata(e.seat.ID, executionClaimStartedKey, "tok-sewl|"+started.ID); err != nil {
		t.Fatalf("stamping the started claim: %v", err)
	}
	if err := e.fake.Stop(e.name); err != nil {
		t.Fatalf("stopping the runtime: %v", err)
	}

	e.tick()

	if got := e.bead(held.ID); got.Status != "open" || got.Assignee != "" || got.Metadata[beadmeta.ReleasedFromMetadataKey] != e.seat.ID {
		t.Errorf("the held claim is status=%q assignee=%q released_from=%q, want released from %s; journal:\n%s",
			got.Status, got.Assignee, got.Metadata[beadmeta.ReleasedFromMetadataKey], e.seat.ID, e.out.String())
	}
	for name, id := range map[string]string{"the claim the seat started since": started.ID, "the claim without the mark": unmarked.ID} {
		if got := e.bead(id); got.Status != "in_progress" || got.Assignee != e.name || got.Metadata[beadmeta.ReleasedFromMetadataKey] != "" {
			t.Errorf("%s is status=%q assignee=%q released_from=%q, want it kept on the seat", name, got.Status, got.Assignee, got.Metadata[beadmeta.ReleasedFromMetadataKey])
		}
	}
	if got := e.bead(foreign.ID); got.Status != "in_progress" || got.Assignee != "city--worker-other" {
		t.Errorf("another seat's claim is status=%q assignee=%q: the mark alone moved work this seat does not hold", got.Status, got.Assignee)
	}
	// The seat keeps work, so its row stays open, as a drain that keeps work
	// always has.
	if status := e.bead(e.seat.ID).Status; status == "closed" {
		t.Error("the seat's row closed over the claims it keeps")
	}
}

// A wedged drain on a runtime with no local process to force is reported.
//
// The exec profile cannot scan a process table, so the terminal exit has no
// force to add to the stop that keeps failing. The seat acked while holding a
// claim, which now stays on it: the escalation must not read that held claim
// as work in flight and go silent, or the rows it reported before the hold
// would be the ones it never reports again.
func TestWedgedDrainOnAnExecRuntimeIsReportedAndMovesNoWork(t *testing.T) {
	e := newHeldClaimEnv(t, runtime.ProfileExec)
	if _, ok := runtime.AsProcessTableScanner(e.sp); ok {
		t.Fatal("the exec profile scans a process table; this fixture no longer models a remote runtime")
	}
	work := e.claim("the work whose files sit in the seat's box")
	if refusal := e.ack(); refusal != "" {
		t.Fatalf("the ack was refused: %s", refusal)
	}
	e.fake.StopErrors[e.name] = errors.New("the host service did not release the box: no answer in time")

	// Inside the bound the wedge is the ordinary stop's alone.
	e.clk.Time = e.now.Add(drainAckEscalationGrace - time.Minute)
	e.tick()
	if n := len(e.escalations()); n != 0 {
		t.Fatalf("escalations inside the bound = %d, want 0", n)
	}

	// Past it, the stop is reported: one event, naming the seat and why this
	// pass could not end it.
	e.clk.Time = e.now.Add(drainAckEscalationGrace + time.Minute)
	e.fake.SetActivity(e.name, e.clk.Time.Add(-30*time.Minute))
	e.tick()
	evs := e.escalations()
	if len(evs) != 1 {
		t.Fatalf("escalation events past the bound = %d, want 1: a stop that cannot land on a remote runtime reaches nobody; journal:\n%s", len(evs), e.out.String())
	}
	if evs[0].SessionID != e.seat.ID || !strings.Contains(evs[0].Message, "no_process_table") {
		t.Errorf("event = session %q, %q; want the seat %q and the no_process_table outcome", evs[0].SessionID, evs[0].Message, e.seat.ID)
	}
	if !strings.Contains(string(evs[0].Payload), "no_process_table") {
		t.Errorf("event payload %s does not carry the outcome an order would mail", evs[0].Payload)
	}
	e.stillHeldBySeat(work, "after the escalation")
	if status := e.bead(e.seat.ID).Status; status == "closed" {
		t.Error("the escalation closed the row of a runtime it could not stop")
	}

	// It is paced: the next tick re-queues the stop and raises nothing, and the
	// interval after raises one more, for as long as the stop is outstanding.
	e.tick()
	if n := len(e.escalations()); n != 1 {
		t.Errorf("escalations after an immediate second tick = %d, want 1", n)
	}
	e.clk.Time = e.clk.Time.Add(drainAckEscalationRetryInterval + time.Minute)
	e.fake.SetActivity(e.name, e.clk.Time.Add(-30*time.Minute))
	e.tick()
	if n := len(e.escalations()); n != 2 {
		t.Errorf("escalations an interval later = %d, want 2", n)
	}
	e.stillHeldBySeat(work, "after the second escalation")
}

// A seat that still owns work is not forced, and before this report it was not
// mentioned either: the refusal went to the journal on every tick and raised
// nothing. It is an outcome now, at the escalation's pace.
func TestEscalationReportsTheSeatItWillNotForceOverAssignedWork(t *testing.T) {
	e := newHeldClaimEnv(t, runtime.ProfileExec)
	work := e.claim("work the seat never gave up")
	e.fake.StopErrors[e.name] = errors.New("the host service did not release the box: no answer in time")
	e.clk.Time = e.now.Add(drainAckEscalationGrace + time.Minute)
	e.fake.SetActivity(e.name, e.clk.Time.Add(-30*time.Minute))

	e.tick()
	e.tick()

	evs := e.escalations()
	if len(evs) != 1 {
		t.Fatalf("escalation events = %d, want 1, paced: a wedged seat that holds work is reported once an interval; journal:\n%s", len(evs), e.out.String())
	}
	if !strings.Contains(evs[0].Message, drainAckEscalationHeldWork) || !strings.Contains(string(evs[0].Payload), drainAckEscalationHeldWork) {
		t.Errorf("event = %q payload %s, want the %s outcome", evs[0].Message, evs[0].Payload, drainAckEscalationHeldWork)
	}
	e.stillHeldBySeat(work, "after the report")
	if got := e.bead(e.seat.ID).Metadata[drainAckEscalationCountKey]; got != "1" {
		t.Errorf("%s = %q, want 1: the report is not paced durably", drainAckEscalationCountKey, got)
	}

	e.clk.Time = e.clk.Time.Add(drainAckEscalationRetryInterval + time.Minute)
	e.fake.SetActivity(e.name, e.clk.Time.Add(-30*time.Minute))
	e.tick()
	if n := len(e.escalations()); n != 2 {
		t.Errorf("escalations an interval later = %d, want 2", n)
	}
}

// The kill gate's exclusion is exact: a claim the ack gave up does not hold
// the escalation back, and the same claim does once a turn began it.
func TestEscalationGateCountsAHeldClaimOnlyOnceItIsStarted(t *testing.T) {
	e := newHeldClaimEnv(t, runtime.ProfileTmux)
	work := e.claim("given up by the ack")
	if refusal := e.ack(); refusal != "" {
		t.Fatalf("the ack was refused: %s", refusal)
	}
	sw := func() *SeatWork { return testSeatWork(e.cityPath, e.cfg, e.store, nil) }

	has, err := sessionHasOpenAssignedWorkForEscalation(sw(), e.info())
	if err != nil {
		t.Fatalf("the escalation's work probe: %v", err)
	}
	if has {
		t.Error("a claim the seat's own ack gave up reads as assigned work: the terminal exit would refuse every seat that acked holding one")
	}

	if err := e.store.SetMetadata(e.seat.ID, executionClaimStartedKey, "tok-sewl|"+work.ID); err != nil {
		t.Fatalf("stamping the started claim: %v", err)
	}
	has, err = sessionHasOpenAssignedWorkForEscalation(sw(), e.info())
	if err != nil {
		t.Fatalf("the escalation's work probe: %v", err)
	}
	if !has {
		t.Error("a held claim the seat started since does not refuse the kill: the escalation would end a turn in flight")
	}
}
