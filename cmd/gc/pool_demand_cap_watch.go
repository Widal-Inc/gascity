package main

// The pool demand cap watch.
//
// The city's session cap ([workspace] max_active_sessions) and a rig's cap are
// shared by every pool under them. When one is full, a pool whose routed work
// waits gets no new session until a place frees. Before this watch the only
// record of that was a trace decision (recordNewDemandCapTrace), which is kept
// only while someone has armed a trace for the template. On a city that had
// not, a pool waited 76 minutes with its work routed and unclaimed, and the
// controller's log, its event log and every order were silent about it.
//
// The watch turns such a wait into two facts per template, one when it begins
// and one when it ends, each written as one line to the controller's stderr
// and recorded as an event:
//
//   - pool.demand_capped: a workspace or rig cap cut the new sessions the
//     template's work asks for. It names the template, the cap, the work that
//     waits and the templates that hold the cap's places.
//   - pool.demand_served: the wait ended. The work got its places (cause
//     placed), or no new work waits for the template any more (cause gone).
//
// A wait that goes on is not reported again: a pass that cuts the template
// again only refreshes what the end will report. A pass that read the
// template's demand, or the city's work or sessions, only in part ends no
// wait, since it can miss work that still waits. A template's own
// max_active_sessions is not reported here: it is the pool's own setting, and
// the trace covers it. The watch holds no judgment and changes no decision:
// it reads what the demand pass decided. Its state is in memory, so a
// controller restart forgets it and reports a wait that still stands once
// more.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
)

// poolDemandCapLineBeads is how many waiting beads a stderr line names before
// it only counts the rest. The event carries them all.
const poolDemandCapLineBeads = 10

// poolDemandCut is what a workspace or rig cap cut from one template's new
// demand in one pass.
type poolDemandCut struct {
	scope   string // events.PoolDemandScopeWorkspace or events.PoolDemandScopeRig
	rig     string // the rig, for scope rig
	max     int
	current int // the cap's places taken when the template's turn came
	wanted  int // new sessions the template's work asked for
	placed  int // new sessions it got
	heldBy  []events.PoolDemandHolder
	waiting []string // routed beads that got no place
}

// newDemandCapCut is the cut a workspace or rig cap makes in template's new
// demand, read from usage before the template's own requests are accepted. ok
// is false when nothing is cut, or when what cuts is the template's own
// max_active_sessions or a rig that does not resolve: those are the template's
// own settings.
func newDemandCapCut(template string, agent *config.Agent, limits nestedCapLimits, usage nestedCapUsage, wanted, placed int) (poolDemandCut, bool) {
	if wanted <= 0 || placed >= wanted || limits.agentRigUnresolved[template] {
		return poolDemandCut{}, false
	}
	_, reason, capMax, current, blockers := newDemandBlockingScope(template, agent, limits, usage)
	cut := poolDemandCut{max: capMax, current: current, wanted: wanted, placed: placed, heldBy: poolDemandHolders(blockers)}
	switch reason {
	case TraceReasonWorkspaceCap:
		cut.scope = events.PoolDemandScopeWorkspace
	case TraceReasonRigCap:
		cut.scope = events.PoolDemandScopeRig
		cut.rig = limits.agentRig[template]
	default:
		return poolDemandCut{}, false
	}
	return cut, true
}

// poolDemandHolders counts the accepted requests that hold a cap's places by
// template, most places first, then by name.
func poolDemandHolders(requests []SessionRequest) []events.PoolDemandHolder {
	counts := make(map[string]int)
	for _, req := range requests {
		counts[req.Template]++
	}
	holders := make([]events.PoolDemandHolder, 0, len(counts))
	for template, places := range counts {
		holders = append(holders, events.PoolDemandHolder{Template: template, Places: places})
	}
	sort.Slice(holders, func(i, j int) bool {
		if holders[i].Places != holders[j].Places {
			return holders[i].Places > holders[j].Places
		}
		return holders[i].Template < holders[j].Template
	})
	return holders
}

// poolDemandCapReport is what one demand pass tells the watch: the templates
// that had new demand, and the cuts a workspace or rig cap made in it.
type poolDemandCapReport struct {
	demanded map[string]bool
	cuts     map[string]poolDemandCut
}

func newPoolDemandCapReport() *poolDemandCapReport {
	return &poolDemandCapReport{demanded: map[string]bool{}, cuts: map[string]poolDemandCut{}}
}

// note records one template's turn in the pass: wanted new sessions, the cut
// read before its requests were accepted (cutOK false: none), the beads its
// demand names, and the requests it was given. A nil report notes nothing.
func (r *poolDemandCapReport) note(template string, wanted int, cut poolDemandCut, cutOK bool, demandBeads []string, given []SessionRequest) {
	if r == nil || wanted <= 0 {
		return
	}
	r.demanded[template] = true
	if !cutOK {
		return
	}
	placed := make(map[string]bool, len(given))
	for _, req := range given {
		if req.WorkBeadID != "" {
			placed[req.WorkBeadID] = true
		}
	}
	cut.waiting = nil
	for _, id := range demandBeads {
		if id != "" && !placed[id] {
			cut.waiting = append(cut.waiting, id)
		}
	}
	r.cuts[template] = cut
}

// poolDemandWait is one template's open wait under a cap.
type poolDemandWait struct {
	since time.Time
	last  poolDemandCut
}

// poolDemandCapWatch is one city's watch. observe is safe for concurrent use.
type poolDemandCapWatch struct {
	mu     sync.Mutex
	now    func() time.Time
	record func(events.Event)
	stderr io.Writer
	waits  map[string]*poolDemandWait
}

func newPoolDemandCapWatch(record func(events.Event), stderr io.Writer) *poolDemandCapWatch {
	if stderr == nil {
		stderr = io.Discard
	}
	return &poolDemandCapWatch{
		now:    time.Now,
		record: record,
		stderr: stderr,
		waits:  map[string]*poolDemandWait{},
	}
}

// observe folds one demand pass's report. partial names the templates whose
// demand the pass read only in part, and partialPass says the pass's work or
// session read was partial as a whole: neither ends a wait. A nil watch or
// report does nothing.
func (w *poolDemandCapWatch) observe(report *poolDemandCapReport, partial map[string]bool, partialPass bool) {
	if w == nil || report == nil {
		return
	}
	w.mu.Lock()
	now := w.now().UTC()
	var out []events.Event
	for _, template := range sortedPoolDemandKeys(report.cuts) {
		cut := report.cuts[template]
		if wait, ok := w.waits[template]; ok {
			wait.last = cut
			continue
		}
		wait := &poolDemandWait{since: now, last: cut}
		w.waits[template] = wait
		out = append(out, poolDemandCappedEvent(template, wait, now))
	}
	if !partialPass {
		for _, template := range sortedPoolDemandKeys(w.waits) {
			if _, still := report.cuts[template]; still || partial[template] {
				continue
			}
			wait := w.waits[template]
			delete(w.waits, template)
			cause := events.PoolDemandCauseGone
			if report.demanded[template] {
				cause = events.PoolDemandCausePlaced
			}
			out = append(out, poolDemandServedEvent(template, wait, cause, now))
		}
	}
	w.mu.Unlock()
	for _, e := range out {
		fmt.Fprintf(w.stderr, "pool demand cap: %s\n", e.Message) //nolint:errcheck // best-effort stderr
		if w.record != nil {
			w.record(e)
		}
	}
}

func sortedPoolDemandKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func poolDemandPayload(template string, wait *poolDemandWait, cause string) json.RawMessage {
	cut := wait.last
	waiting := cut.waiting
	if waiting == nil {
		waiting = []string{}
	}
	heldBy := cut.heldBy
	if heldBy == nil {
		heldBy = []events.PoolDemandHolder{}
	}
	payload, _ := json.Marshal(events.PoolDemandPayload{ //nolint:errchkjson // a struct of strings, ints and a time always marshals
		Template:  template,
		Scope:     cut.scope,
		Rig:       cut.rig,
		Max:       cut.max,
		Current:   cut.current,
		Wanted:    cut.wanted,
		Placed:    cut.placed,
		WorkBeads: waiting,
		HeldBy:    heldBy,
		Since:     wait.since,
		Cause:     cause,
	})
	return payload
}

func poolDemandCappedEvent(template string, wait *poolDemandWait, now time.Time) events.Event {
	cut := wait.last
	return events.Event{
		Type:    events.PoolDemandCapped,
		Ts:      now,
		Actor:   "controller",
		Subject: template,
		Message: fmt.Sprintf("pool %s gets no new session: %s is full, %d of %d places are held by %s. %d of the %d new sessions its work asks for wait for a free place. Waiting work: %s.",
			template, poolDemandCapLabel(cut), cut.current, cut.max, poolDemandHolderList(cut.heldBy), cut.wanted-cut.placed, cut.wanted, poolDemandBeadList(cut.waiting)),
		Payload: poolDemandPayload(template, wait, ""),
	}
}

func poolDemandServedEvent(template string, wait *poolDemandWait, cause string, now time.Time) events.Event {
	waited := now.Sub(wait.since).Round(time.Second)
	how := "its work got the new sessions it asks for"
	if cause == events.PoolDemandCauseGone {
		how = "no new work waits for it any more"
	}
	return events.Event{
		Type:    events.PoolDemandServed,
		Ts:      now,
		Actor:   "controller",
		Subject: template,
		Message: fmt.Sprintf("pool %s no longer waits under %s: %s. It waited %s, since %s.",
			template, poolDemandCapLabel(wait.last), how, waited, wait.since.Format(time.RFC3339)),
		Payload: poolDemandPayload(template, wait, cause),
	}
}

func poolDemandCapLabel(cut poolDemandCut) string {
	if cut.scope == events.PoolDemandScopeRig {
		return fmt.Sprintf("the session cap of rig %q (max_active_sessions = %d)", cut.rig, cut.max)
	}
	return fmt.Sprintf("the city's session cap ([workspace] max_active_sessions = %d)", cut.max)
}

func poolDemandHolderList(holders []events.PoolDemandHolder) string {
	if len(holders) == 0 {
		return "no session this pass names"
	}
	parts := make([]string, 0, len(holders))
	for _, h := range holders {
		parts = append(parts, fmt.Sprintf("%s (%d)", h.Template, h.Places))
	}
	return strings.Join(parts, ", ")
}

func poolDemandBeadList(ids []string) string {
	switch {
	case len(ids) == 0:
		return "not named (a custom scale_check count names no beads)"
	case len(ids) <= poolDemandCapLineBeads:
		return strings.Join(ids, ", ")
	default:
		return fmt.Sprintf("%s and %d more", strings.Join(ids[:poolDemandCapLineBeads], ", "), len(ids)-poolDemandCapLineBeads)
	}
}

// poolDemandCapWatches maps a normalized city path to its controller's watch,
// as claimStallGuards does for the claims-stall guard: the demand pass reaches
// it by city path, and a process that runs no controller registers none.
var poolDemandCapWatches sync.Map // normalized city path → *poolDemandCapWatch

// registerPoolDemandCapWatch publishes w for cityPath until ctx ends, as
// registerClaimStallGuard does.
func registerPoolDemandCapWatch(ctx context.Context, cityPath string, w *poolDemandCapWatch) (unregister func()) {
	key := normalizePathForCompare(cityPath)
	poolDemandCapWatches.Store(key, w)
	unregister = func() { poolDemandCapWatches.CompareAndDelete(key, w) }
	if ctx != nil {
		context.AfterFunc(ctx, unregister)
	}
	return unregister
}

// poolDemandCapWatchFor is cityPath's registered watch, or nil.
func poolDemandCapWatchFor(cityPath string) *poolDemandCapWatch {
	if strings.TrimSpace(cityPath) == "" {
		return nil
	}
	w, ok := poolDemandCapWatches.Load(normalizePathForCompare(cityPath))
	if !ok {
		return nil
	}
	return w.(*poolDemandCapWatch)
}
