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
//   - pool.demand_capped: a full workspace or rig cap holds back new sessions
//     the template's work asks for. It names the template, the cap, the work
//     that waits, and the templates that hold the cap's places or keep them
//     for their min_active_sessions.
//   - pool.demand_served: the wait ended. The work got every place it asks
//     for (cause placed), the template's own max_active_sessions now limits
//     it (cause own_cap), or no new work waits for it any more (cause gone).
//
// Whether a template waits is poolWaitsUnderSharedCap's answer, read once per
// pass after givePoolNewDemandPlaces gave out the free places, against the
// pass's final usage: the same definition the pool yield (markPoolYield)
// uses, counting the places kept for other templates' floors as
// capNewDemandCount does.
//
// A wait that goes on is not reported again: a pass that finds the template
// waiting again only refreshes what the end will report. A pass that read the
// template's demand, or the city's work or sessions, only in part ends no
// wait, since it can miss work that still waits. The watch holds no judgment
// and changes no decision: it reads what the demand pass decided. Its state is
// in memory, so a controller restart forgets it and reports a wait that still
// stands once more.
//
// The watch reads the legacy build pass (buildDesiredState's pool demand
// compute). The number of sessions the reconciler keeps awake comes from a
// count-only compute of the same inputs (loadDemandSnapshot's
// second_pool_compute, or the tick's compute_pool_desired), and the build runs
// only when the demand snapshot refreshes. So an end can be told one refresh
// late, and while the snapshot is cached the watch hears nothing.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/events"
)

// poolDemandCapLineBeads is how many waiting beads a stderr line names before
// it only counts the rest. The event carries them all.
const poolDemandCapLineBeads = 10

// poolDemandCut is how a full workspace or rig cap holds back one template's
// new demand in one pass, read against the pass's final usage.
type poolDemandCut struct {
	scope   string // events.PoolDemandScopeWorkspace or events.PoolDemandScopeRig
	rig     string // the rig, for scope rig
	max     int
	current int // the cap's places held at the end of the pass
	kept    int // places kept for other templates' min_active_sessions
	wanted  int // new sessions the template's work asked for
	placed  int // new sessions it got
	heldBy  []events.PoolDemandHolder
	waiting []string // routed beads that got no place
}

// poolDemandTurn is one template's share of one pass, as the watch reads it.
type poolDemandTurn struct {
	wanted int // new sessions its work asked for
	placed int // new sessions it got
	// cut is set when a full shared cap holds its work back
	// (poolWaitsUnderSharedCap), and nil when it does not.
	cut *poolDemandCut
	// ownLimit says what of the template's own holds it back when it got
	// fewer than it wants and no shared cap is the reason: its
	// max_active_sessions, or a rig that does not resolve.
	ownLimit string
}

// poolDemandCapReport is what one demand pass tells the watch: every template
// that had new demand, with what it wanted and got, and how a full shared cap
// held it back, if one did.
type poolDemandCapReport struct {
	turns map[string]poolDemandTurn
}

func newPoolDemandCapReport() *poolDemandCapReport {
	return &poolDemandCapReport{turns: map[string]poolDemandTurn{}}
}

// noteShare records share's turn in the pass. usage and floors are the pass's
// final usage and its floor reservations. A nil report notes nothing.
func (r *poolDemandCapReport) noteShare(share *poolNewDemandShare, limits nestedCapLimits, usage nestedCapUsage, floors nestedCapFloorReservations) {
	if r == nil || share.effectiveDemand <= 0 {
		return
	}
	turn := poolDemandTurn{wanted: share.effectiveDemand, placed: share.places}
	wait, waits := poolWaitsUnderSharedCap(share, limits, usage, floors)
	switch {
	case waits:
		turn.cut = poolDemandCutOf(share, wait, limits, usage, floors)
	case share.unresolved:
		turn.ownLimit = "its rig does not resolve, so it takes no new session"
	case turn.placed < turn.wanted:
		turn.ownLimit = fmt.Sprintf("its own max_active_sessions (%d) now limits it", limits.agentMax[share.template])
	}
	r.turns[share.template] = turn
}

// poolDemandCutOf describes wait for the line and the event: the cap, who
// holds its places and who keeps them for a floor, and the routed beads of
// share that got no place.
func poolDemandCutOf(share *poolNewDemandShare, wait poolSharedCapWait, limits nestedCapLimits, usage nestedCapUsage, floors nestedCapFloorReservations) *poolDemandCut {
	cut := &poolDemandCut{
		scope:   events.PoolDemandScopeWorkspace,
		max:     wait.capMax,
		current: wait.held,
		kept:    wait.kept,
		wanted:  share.effectiveDemand,
		placed:  share.places,
	}
	if wait.rig != "" {
		cut.scope, cut.rig = events.PoolDemandScopeRig, wait.rig
	}
	inScope := func(template string) bool { return wait.rig == "" || limits.agentRig[template] == wait.rig }
	held := make(map[string]int)
	for _, req := range usage.requests {
		if inScope(req.Template) {
			held[req.Template]++
		}
	}
	kept := make(map[string]int)
	for template, minimum := range floors {
		if template == share.template || !inScope(template) {
			continue
		}
		if unmet := minimum - usage.agentCount[template]; unmet > 0 {
			kept[template] = unmet
		}
	}
	cut.heldBy = poolDemandHolders(held, kept)
	given := make(map[string]bool, len(share.requests))
	for _, req := range share.requests {
		if req.WorkBeadID != "" {
			given[req.WorkBeadID] = true
		}
	}
	for _, id := range share.demand.WorkBeadIDs {
		if id != "" && !given[id] {
			cut.waiting = append(cut.waiting, id)
		}
	}
	return cut
}

// poolDemandHolders lists the templates that hold a cap's places or keep them
// for their floor, most places first, then by name.
func poolDemandHolders(held, kept map[string]int) []events.PoolDemandHolder {
	holders := make([]events.PoolDemandHolder, 0, len(held)+len(kept))
	for template, places := range held {
		holders = append(holders, events.PoolDemandHolder{Template: template, Places: places, Kept: kept[template]})
	}
	for template, n := range kept {
		if held[template] == 0 {
			holders = append(holders, events.PoolDemandHolder{Template: template, Kept: n})
		}
	}
	sort.Slice(holders, func(i, j int) bool {
		if ti, tj := holders[i].Places+holders[i].Kept, holders[j].Places+holders[j].Kept; ti != tj {
			return ti > tj
		}
		return holders[i].Template < holders[j].Template
	})
	return holders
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
	for _, template := range sortedPoolDemandKeys(report.turns) {
		turn := report.turns[template]
		if turn.cut == nil {
			continue
		}
		if wait, ok := w.waits[template]; ok {
			wait.last = *turn.cut
			continue
		}
		wait := &poolDemandWait{since: now, last: *turn.cut}
		w.waits[template] = wait
		out = append(out, poolDemandCappedEvent(template, wait, now))
	}
	if !partialPass {
		for _, template := range sortedPoolDemandKeys(w.waits) {
			turn, demanded := report.turns[template]
			if (demanded && turn.cut != nil) || partial[template] {
				continue
			}
			wait := w.waits[template]
			delete(w.waits, template)
			out = append(out, poolDemandServedEvent(template, wait, turn, demanded, now))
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

// poolDemandPayload is the event payload for template's wait. On the wait's
// end, turn is the pass that ended it: its wanted and placed replace the
// wait's last reading, and the other fields stay that reading.
func poolDemandPayload(template string, wait *poolDemandWait, end *poolDemandTurn, cause string) json.RawMessage {
	cut := wait.last
	wanted, placed := cut.wanted, cut.placed
	if end != nil {
		wanted, placed = end.wanted, end.placed
	}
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
		Kept:      cut.kept,
		Wanted:    wanted,
		Placed:    placed,
		WorkBeads: waiting,
		HeldBy:    heldBy,
		Since:     wait.since,
		Cause:     cause,
	})
	return payload
}

func poolDemandCappedEvent(template string, wait *poolDemandWait, now time.Time) events.Event {
	cut := wait.last
	label := poolDemandCapLabel(cut)
	use := fmt.Sprintf("%d of its %d places are held", cut.current, cut.max)
	if cut.kept > 0 {
		use += fmt.Sprintf(" and %d are kept for other pools' min_active_sessions,", cut.kept)
	}
	return events.Event{
		Type:    events.PoolDemandCapped,
		Ts:      now,
		Actor:   "controller",
		Subject: template,
		Message: fmt.Sprintf("pool %s waits for a free place. %s%s is full: %s by %s. It got %d of the %d new sessions its work asks for. Waiting work: %s.",
			template, strings.ToUpper(label[:1]), label[1:], use, poolDemandHolderList(cut.heldBy), cut.placed, cut.wanted, poolDemandBeadList(cut.waiting)),
		Payload: poolDemandPayload(template, wait, nil, ""),
	}
}

// poolDemandServedEvent ends template's wait. turn is the template's turn in
// the pass that ended it; demanded is false when it had no new demand then.
func poolDemandServedEvent(template string, wait *poolDemandWait, turn poolDemandTurn, demanded bool, now time.Time) events.Event {
	waited := now.Sub(wait.since).Round(time.Second)
	cause, how := events.PoolDemandCauseGone, "no new work waits for it any more"
	end := &turn
	switch {
	case !demanded:
		end = &poolDemandTurn{}
	case turn.placed >= turn.wanted:
		cause = events.PoolDemandCausePlaced
		how = "its work got every new session it asks for"
	default:
		cause = events.PoolDemandCauseOwnCap
		how = fmt.Sprintf("%s, and it got %d of the %d new sessions its work asks for", turn.ownLimit, turn.placed, turn.wanted)
	}
	return events.Event{
		Type:    events.PoolDemandServed,
		Ts:      now,
		Actor:   "controller",
		Subject: template,
		Message: fmt.Sprintf("pool %s no longer waits for a place under %s: %s. It waited %s, since %s.",
			template, poolDemandCapLabel(wait.last), how, waited, wait.since.Format(time.RFC3339)),
		Payload: poolDemandPayload(template, wait, end, cause),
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
		switch {
		case h.Kept == 0:
			parts = append(parts, fmt.Sprintf("%s (%d)", h.Template, h.Places))
		case h.Places == 0:
			parts = append(parts, fmt.Sprintf("%s (%d kept for its min_active_sessions)", h.Template, h.Kept))
		default:
			parts = append(parts, fmt.Sprintf("%s (%d, and %d kept for its min_active_sessions)", h.Template, h.Places, h.Kept))
		}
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
