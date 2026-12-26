package main

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/config"
)

// These tests pin the small question a control-ready scan asks of the scope's
// database before it reads the whole ready list (dispatch_control_ready_own.go):
// it never shows less than the full read returns, a look it answers "nothing"
// for reads no list, and a mistake in it is bounded and visible.

const ownTestTarget = "gascity/control-dispatcher"

// ownTestParsedQuery is the parsed query of the test dispatcher.
func ownTestParsedQuery(t *testing.T) parsedControlReadyQuery {
	t.Helper()
	parsed, ok := parseControlReadyQuery(workflowServeControlReadyQuery(freshnessControlAgent()))
	if !ok {
		t.Fatal("the test dispatcher's query is not a control-ready query")
	}
	if parsed.target != ownTestTarget {
		t.Fatalf("test dispatcher target = %q, want %q", parsed.target, ownTestTarget)
	}
	return parsed
}

// TestControlReadyShownIDsNeverMissesWhatTheFullReadReturns runs a made-up list
// with every kind of item through both pickings. Whatever evaluateControlReady
// returns from the ready list, the small question shows. It also shows, by
// design, what the rows it reads cannot rule out (an item parked by a label, a
// half-made one, an epic), and nothing that belongs to another dispatcher.
func TestControlReadyShownIDsNeverMissesWhatTheFullReadReturns(t *testing.T) {
	parsed := ownTestParsedQuery(t)
	holdLabel := config.PoolDemandServeRulesForQuery().ExcludeLabels[0]
	humanLabel := beadmeta.HumanLabel
	routedTo := func(route string) map[string]string { return map[string]string{beadmeta.RoutedToMetadataKey: route} }
	runTarget := func(route string) map[string]string { return map[string]string{beadmeta.RunTargetMetadataKey: route} }

	kinds := []struct {
		name string
		bead beads.Bead
		// inRows: the row is open and unblocked, so the question reads it.
		inRows bool
		// inReady: bd's ready list holds it (it is not also deferred).
		inReady bool
		// shown: what the question must show.
		shown bool
		// returned: what the full read's evaluation hands the dispatcher.
		returned bool
	}{
		{name: "own name", bead: beads.Bead{ID: "own-name", Type: "task", Assignee: ownTestTarget}, inRows: true, inReady: true, shown: true, returned: true},
		{name: "legacy name", bead: beads.Bead{ID: "legacy-name", Type: "task", Assignee: "gascity/workflow-control"}, inRows: true, inReady: true, shown: true, returned: true},
		{name: "route by run target", bead: beads.Bead{ID: "route-run-target", Type: "task", Metadata: runTarget(ownTestTarget)}, inRows: true, inReady: true, shown: true, returned: true},
		{name: "route by routed to", bead: beads.Bead{ID: "route-routed-to", Type: "task", Metadata: routedTo(ownTestTarget)}, inRows: true, inReady: true, shown: true, returned: true},
		{name: "legacy route", bead: beads.Bead{ID: "route-legacy", Type: "task", Metadata: routedTo("gascity/workflow-control")}, inRows: true, inReady: true, shown: true, returned: true},
		{name: "foreign route", bead: beads.Bead{ID: "route-foreign", Type: "task", Metadata: routedTo("gascity/another-dispatcher")}, inRows: true, inReady: true},
		{name: "foreign name", bead: beads.Bead{ID: "name-foreign", Type: "task", Assignee: "gascity/another-agent"}, inRows: true, inReady: true},
		{name: "assigned and routed", bead: beads.Bead{ID: "assigned-routed", Type: "task", Assignee: "gascity/another-agent", Metadata: routedTo(ownTestTarget)}, inRows: true, inReady: true},
		{name: "nobody's", bead: beads.Bead{ID: "plain", Type: "task"}, inRows: true, inReady: true},
		{name: "held", bead: beads.Bead{ID: "held", Type: "task", Metadata: routedTo(ownTestTarget), Labels: []string{holdLabel}}, inRows: true, inReady: true, shown: true},
		{name: "for a person", bead: beads.Bead{ID: "for-a-person", Type: "task", Metadata: routedTo(ownTestTarget), Labels: []string{humanLabel}}, inRows: true, inReady: true, shown: true},
		{name: "deferred", bead: beads.Bead{ID: "deferred", Type: "task", Assignee: ownTestTarget}, inRows: true, shown: true},
		{name: "blocked", bead: beads.Bead{ID: "blocked", Type: "task", Assignee: ownTestTarget}},
		{name: "closed", bead: beads.Bead{ID: "closed", Type: "task", Assignee: ownTestTarget, Status: "closed"}},
		{name: "epic", bead: beads.Bead{ID: "epic", Type: "epic", Assignee: ownTestTarget}, inRows: true, inReady: true},
		{name: "ephemeral", bead: beads.Bead{ID: "ephemeral", Type: "task", Assignee: ownTestTarget, Ephemeral: true}, inRows: true, inReady: true, shown: true, returned: true},
		{name: "half made", bead: beads.Bead{ID: "half-made", Type: "task", Metadata: map[string]string{beadmeta.RunTargetMetadataKey: ownTestTarget, beadmeta.InstantiatingMetadataKey: "true"}}, inRows: true, inReady: true, shown: true},
	}

	var rows []controlReadyOpenItem
	var ready []beads.Bead
	var wantShown, wantReturned []string
	for _, kind := range kinds {
		bead := kind.bead
		if bead.Status == "" {
			bead.Status = "open"
		}
		if kind.inRows {
			rows = append(rows, controlReadyOpenItem{ID: bead.ID, Assignee: bead.Assignee, Type: bead.Type, Metadata: bead.Metadata})
		}
		if kind.inReady {
			ready = append(ready, bead)
		}
		if kind.shown {
			wantShown = append(wantShown, bead.ID)
		}
		if kind.returned {
			wantReturned = append(wantReturned, bead.ID)
		}
	}

	returned := beadIDs(evaluateControlReady(ready, parsed, nil))
	slices.Sort(returned)
	slices.Sort(wantReturned)
	if !slices.Equal(returned, wantReturned) {
		t.Fatalf("evaluateControlReady ids = %v, want %v (the fixture's own account of the full read is wrong)", returned, wantReturned)
	}

	shown := controlReadyShownIDs(rows, parsed, nil)
	for _, id := range returned {
		if _, ok := shown[id]; !ok {
			t.Errorf("the question did not show %s, which the full read returns for this dispatcher", id)
		}
	}
	var shownIDs []string
	for id := range shown {
		shownIDs = append(shownIDs, id)
	}
	slices.Sort(shownIDs)
	slices.Sort(wantShown)
	if !slices.Equal(shownIDs, wantShown) {
		t.Errorf("shown ids = %v, want %v", shownIDs, wantShown)
	}
}

// TestControlReadyShownIDsUsesTheSessionNamesToo: the names a dispatcher answers
// to include its session name, alias and id, each with the legacy spelling.
func TestControlReadyShownIDsUsesTheSessionNamesToo(t *testing.T) {
	parsed := ownTestParsedQuery(t)
	env := []string{"GC_SESSION_NAME=gascity--session-one", "GC_ALIAS=gascity/alias-control-dispatcher", "GC_SESSION_ID=sess-7"}
	rows := []controlReadyOpenItem{
		{ID: "by-session-name", Assignee: "gascity--session-one"},
		{ID: "by-alias", Assignee: "gascity/alias-control-dispatcher"},
		{ID: "by-alias-legacy", Assignee: "gascity/alias-workflow-control"},
		{ID: "by-session-id", Assignee: "sess-7"},
		{ID: "someone-else", Assignee: "sess-8"},
	}
	var got []string
	for id := range controlReadyShownIDs(rows, parsed, env) {
		got = append(got, id)
	}
	slices.Sort(got)
	want := []string{"by-alias", "by-alias-legacy", "by-session-id", "by-session-name"}
	if !slices.Equal(got, want) {
		t.Fatalf("shown ids = %v, want %v", got, want)
	}
}

// TestControlReadyOpenItemsQueryReadsOnlyOpenUnblockedRowsOfBothTiers pins the
// shape of the question: both tables, open and unblocked rows only, inside a
// derived table so Dolt reads the status index, and only the columns the
// picking uses.
func TestControlReadyOpenItemsQueryReadsOnlyOpenUnblockedRowsOfBothTiers(t *testing.T) {
	q := controlReadyOpenItemsQuery
	for _, want := range []string{
		"from issues where status = 'open' and is_blocked = 0",
		"from wisps where status = 'open' and is_blocked = 0",
		"union all",
	} {
		if !strings.Contains(q, want) {
			t.Errorf("query = %q, want it to contain %q", q, want)
		}
	}
	if !strings.HasSuffix(q, ") t") || !strings.Contains(q, "from (select") {
		t.Errorf("query = %q, want the union inside a derived table", q)
	}
	if strings.Contains(q, "*") || strings.Contains(q, "description") {
		t.Errorf("query = %q reads more than the picking needs", q)
	}
}

// installControlReadyOpenItems swaps in the own-items question: ask answers it
// for one look, and the count of looks it was asked for is returned.
func installControlReadyOpenItems(t *testing.T, ask func() ([]controlReadyOpenItem, error)) *int {
	t.Helper()
	asked := 0
	prev := controlReadyOpenItemsFn
	controlReadyOpenItemsFn = func(contract.DoltConnectionTarget) ([]controlReadyOpenItem, error) {
		asked++
		return ask()
	}
	t.Cleanup(func() { controlReadyOpenItemsFn = prev })
	return &asked
}

// openItemsOf answers the question the way the database does: the open,
// unblocked items of the ledger.
func openItemsOf(t *testing.T, ledger *controlReadyTestLedger) func() ([]controlReadyOpenItem, error) {
	t.Helper()
	return func() ([]controlReadyOpenItem, error) {
		ready, err := ledger.MemStore.Ready(beads.ReadyQuery{TierMode: beads.TierBoth})
		if err != nil {
			return nil, err
		}
		items := make([]controlReadyOpenItem, 0, len(ready))
		for _, b := range ready {
			items = append(items, controlReadyOpenItem{ID: b.ID, Assignee: b.Assignee, Type: b.Type, Metadata: b.Metadata})
		}
		return items, nil
	}
}

// TestControlReadyScanLeavesTheWholeListUnreadWhenNothingIsItsOwn is the point
// of the question: in a ledger that is written to all the time (so the
// unchanged-ledger rule never applies) a look that finds nothing of the
// dispatcher's reads no ready list, and a look that finds something reads it
// and returns what it always returned.
func TestControlReadyScanLeavesTheWholeListUnreadWhenNothingIsItsOwn(t *testing.T) {
	ledger, cityDir, _ := installControlReadyTestLedger(t)
	asked := installControlReadyOpenItems(t, openItemsOf(t, ledger))

	var logBuf bytes.Buffer
	defer captureLogOutput(&logBuf)()

	if got := scanControlReadyIDs(t, cityDir); len(got) != 0 {
		t.Fatalf("first scan = %v, want an empty queue", got)
	}
	if ledger.readies != 1 {
		t.Fatalf("first scan read the ready list %d times, want 1: the first look is a whole read", ledger.readies)
	}

	for i := 0; i < 5; i++ {
		if _, err := ledger.Create(beads.Bead{Type: "task", Assignee: "someone-else"}); err != nil {
			t.Fatalf("create a bead for another agent: %v", err)
		}
		if got := scanControlReadyIDs(t, cityDir); len(got) != 0 {
			t.Fatalf("scan %d over another agent's write = %v, want an empty queue", i, got)
		}
	}
	if ledger.readies != 1 {
		t.Fatalf("ready list read %d times over five looks with nothing of the dispatcher's, want only the first", ledger.readies)
	}
	if *asked != 6 {
		t.Fatalf("the question was asked %d times, want once per look that the ledger's token did not answer (the first and the five after a write)", *asked)
	}

	control := createRoutedControl(t, ledger, beadmeta.KindRetry)
	if got, want := scanControlReadyIDs(t, cityDir), []string{control.ID}; !slices.Equal(got, want) {
		t.Fatalf("scan after the dispatcher's own step appeared = %v, want %v", got, want)
	}
	if ledger.readies != 2 {
		t.Fatalf("ready list read %d times, want 2: the question showed an item, so the whole list was read", ledger.readies)
	}
	if strings.Contains(logBuf.String(), "did not show") {
		t.Fatalf("the question showed everything the full read returned, but the log says otherwise: %q", logBuf.String())
	}
}

// TestControlReadyScanReadsTheWholeListEveryTenMinutes: whatever the question
// shows, one look in controlReadyFullReadCeiling reads the whole list.
func TestControlReadyScanReadsTheWholeListEveryTenMinutes(t *testing.T) {
	ledger, cityDir, clock := installControlReadyTestLedger(t)
	installControlReadyOpenItems(t, openItemsOf(t, ledger))

	scan := func(wantReads int, when string) {
		t.Helper()
		if _, err := ledger.Create(beads.Bead{Type: "task", Assignee: "someone-else"}); err != nil {
			t.Fatalf("create a bead for another agent: %v", err)
		}
		if got := scanControlReadyIDs(t, cityDir); len(got) != 0 {
			t.Fatalf("scan %s = %v, want an empty queue", when, got)
		}
		if ledger.readies != wantReads {
			t.Fatalf("ready list read %d times %s, want %d", ledger.readies, when, wantReads)
		}
	}

	scan(1, "at first")
	*clock = clock.Add(controlReadyFullReadCeiling - time.Second)
	scan(1, "a second before the ceiling")
	*clock = clock.Add(time.Second)
	scan(2, "at the ceiling")
	*clock = clock.Add(controlReadyFullReadCeiling - time.Second)
	scan(2, "a second before the ceiling of the second whole read")
	*clock = clock.Add(time.Second)
	scan(3, "at the ceiling of the second whole read")
}

// TestControlReadyScanReportsAnItemTheQuestionDidNotShow is the safety net: a
// gap in the question's rules delays pickup until the next whole read, which
// works on the item and says so in the log.
func TestControlReadyScanReportsAnItemTheQuestionDidNotShow(t *testing.T) {
	ledger, cityDir, clock := installControlReadyTestLedger(t)
	// A question with a gap: it shows nothing at all.
	installControlReadyOpenItems(t, func() ([]controlReadyOpenItem, error) { return nil, nil })

	var logBuf bytes.Buffer
	defer captureLogOutput(&logBuf)()

	if got := scanControlReadyIDs(t, cityDir); len(got) != 0 {
		t.Fatalf("first scan = %v, want an empty queue", got)
	}
	control := createRoutedControl(t, ledger, beadmeta.KindRetry)

	*clock = clock.Add(controlReadyFullReadCeiling / 2)
	if got := scanControlReadyIDs(t, cityDir); len(got) != 0 {
		t.Fatalf("scan inside the ceiling = %v, want the delay the safety net bounds", got)
	}
	if strings.Contains(logBuf.String(), "did not show") {
		t.Fatalf("nothing was reported before the whole read: %q", logBuf.String())
	}

	*clock = clock.Add(controlReadyFullReadCeiling / 2)
	if got, want := scanControlReadyIDs(t, cityDir), []string{control.ID}; !slices.Equal(got, want) {
		t.Fatalf("scan at the ceiling = %v, want %v: the whole read must work on what the question missed", got, want)
	}
	if !strings.Contains(logBuf.String(), "did not show 1 item(s)") || !strings.Contains(logBuf.String(), control.ID) {
		t.Fatalf("log = %q, want the missed item named", logBuf.String())
	}
}

// TestControlReadyScanReadsTheWholeListWhenTheQuestionFails: a question that
// cannot be answered is today's way, and is not asked again for the ceiling.
func TestControlReadyScanReadsTheWholeListWhenTheQuestionFails(t *testing.T) {
	ledger, cityDir, clock := installControlReadyTestLedger(t)
	asked := installControlReadyOpenItems(t, func() ([]controlReadyOpenItem, error) {
		return nil, errors.New("the server went away")
	})
	var logBuf bytes.Buffer
	defer captureLogOutput(&logBuf)()

	scan := func() {
		t.Helper()
		if _, err := ledger.Create(beads.Bead{Type: "task", Assignee: "someone-else"}); err != nil {
			t.Fatalf("create a bead for another agent: %v", err)
		}
		if got := scanControlReadyIDs(t, cityDir); len(got) != 0 {
			t.Fatalf("scan = %v, want an empty queue", got)
		}
	}
	for i := 0; i < 3; i++ {
		scan()
	}
	if got := strings.Count(logBuf.String(), "own-items question"); got != 1 || !strings.Contains(logBuf.String(), "the server went away") {
		t.Fatalf("a failed question was logged %d times over three looks, want once, with its reason: %q", got, logBuf.String())
	}
	if ledger.readies != 3 {
		t.Fatalf("ready list read %d times over three looks with a failing question, want 3", ledger.readies)
	}
	if *asked != 1 {
		t.Fatalf("the question was asked %d times inside the ceiling after it failed, want 1", *asked)
	}

	*clock = clock.Add(controlReadyUnchangedCeiling)
	scan()
	if *asked != 2 {
		t.Fatalf("the question was asked %d times after the ceiling, want 2", *asked)
	}
}

// TestControlReadyScanAsksNoQuestionOfALedgerWithoutAToken: a scope with no
// database this process can ask is read the whole way, as before.
func TestControlReadyScanAsksNoQuestionOfALedgerWithoutAToken(t *testing.T) {
	ledger, cityDir, _ := installControlReadyTestLedger(t)
	controlReadyScopeLedgerFn = func(string, string) (contract.DoltConnectionTarget, error) {
		return contract.DoltConnectionTarget{}, errors.New("the scope's beads are not in a database this process can ask")
	}
	asked := installControlReadyOpenItems(t, openItemsOf(t, ledger))

	for i := 0; i < 3; i++ {
		if got := scanControlReadyIDs(t, cityDir); len(got) != 0 {
			t.Fatalf("scan %d = %v, want an empty queue", i, got)
		}
	}
	if *asked != 0 {
		t.Fatalf("the question was asked %d times of a ledger without a token, want 0", *asked)
	}
	if ledger.readies != 3 {
		t.Fatalf("ready list read %d times, want every look", ledger.readies)
	}
}

// TestControlReadyScanDoesNotReportAStepThatBecameReadyDuringTheRead: the whole
// read takes a while on a busy store, and a step that appears between the
// question and the end of that read is not a gap in the question. It is worked
// on, and the second asking, which shows it, keeps the log quiet.
func TestControlReadyScanDoesNotReportAStepThatBecameReadyDuringTheRead(t *testing.T) {
	ledger, cityDir, _ := installControlReadyTestLedger(t)
	control := createRoutedControl(t, ledger, beadmeta.KindRetry)

	answers := 0
	asked := installControlReadyOpenItems(t, func() ([]controlReadyOpenItem, error) {
		answers++
		if answers == 1 {
			// The step had not appeared yet when the question was first asked.
			return nil, nil
		}
		return openItemsOf(t, ledger)()
	})

	var logBuf bytes.Buffer
	defer captureLogOutput(&logBuf)()

	if got, want := scanControlReadyIDs(t, cityDir), []string{control.ID}; !slices.Equal(got, want) {
		t.Fatalf("scan = %v, want %v: the step must be worked on", got, want)
	}
	if *asked != 2 {
		t.Fatalf("the question was asked %d times, want 2: once before the whole read and once for the miss", *asked)
	}
	if strings.Contains(logBuf.String(), "did not show") {
		t.Fatalf("a step that became ready during the read was reported as a gap: %q", logBuf.String())
	}
}

// TestDecodeControlReadyMetadataTreatsAnythingButAnObjectAsEmpty: one row whose
// metadata is not a JSON object must not fail the question, and with it every
// dispatcher's look, so it counts as empty metadata.
func TestDecodeControlReadyMetadataTreatsAnythingButAnObjectAsEmpty(t *testing.T) {
	for _, column := range []string{"", "  ", "null", `"text"`, `["a"]`, "42", "true", "{not json"} {
		if got := decodeControlReadyMetadata(column); len(got) != 0 {
			t.Errorf("decodeControlReadyMetadata(%q) = %v, want empty metadata", column, got)
		}
	}
	got := decodeControlReadyMetadata(`{"gc.routed_to":"gascity/control-dispatcher","count":3}`)
	if got[beadmeta.RoutedToMetadataKey] != "gascity/control-dispatcher" || len(got) != 1 {
		t.Errorf("decodeControlReadyMetadata(an object) = %v, want its string values only", got)
	}
}
