//go:build acceptance_a

// Suspension is quiescence: a suspended rig, and every scope of a suspended
// city, gets no bd call from gc at all — no cache scan, no order sweep, no
// health ping, no maintenance order — and its bd-owned proxy and Dolt child are
// stopped on suspend, the same `bd dolt stop` gc stop runs last. Measured
// through a BD_BIN shim that records every fork with the scope it targeted,
// over a window long enough for every periodic backstop to come round.
package acceptance_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/clock"
	helpers "github.com/gastownhall/gascity/test/acceptance/helpers"
)

// realQuiescenceWindow is long enough for every periodic backstop that
// touches a scope on a running city (the 30s beads-health, the 1m
// order-tracking sweep, the controller's reconcile and demand passes) to come
// round several times.
const realQuiescenceWindow = 3 * time.Minute

// backstopSpeedup is the factor this test runs under: clock.BackstopSpeedupEnv
// parsed the way a test-hooks gc parses it, or 1 when unset. Bazel's PR
// targets set it (and run the testhooks-stamped gc); the nightly
// *_realtime_test targets leave it unset and run the real three minutes.
func backstopSpeedup() int {
	n, _, ok := clock.ParseBackstopSpeedup(os.Getenv(clock.BackstopSpeedupEnv))
	if !ok {
		return 1
	}
	return n
}

// quiescenceWindow is realQuiescenceWindow divided by backstopSpeedup. gc
// divides the backstop cadences that go through clock.Backstop (listed in
// clock.BackstopSpeedupEnv's doc) by the same factor, so each of those still
// comes round as many times inside the window. A cadence outside that list
// keeps its real period and comes round fewer times; the nightly
// *_realtime_test targets, which run the full window, cover it.
func quiescenceWindow() time.Duration { return realQuiescenceWindow / time.Duration(backstopSpeedup()) }

// forwardBackstopSpeedup hands this process's clock.BackstopSpeedupEnv, if
// any, to the gc processes env starts (the supervisor and its controller
// inherit it), so the window and gc's divided cadences shrink together. Those
// backstops come round as many times in the shortened window as in the real
// one only if gc really divided them, so with a factor above 1 it requires
// gc's active-hook notice: a gc without test hooks ignores the variable and
// fails the test here.
func forwardBackstopSpeedup(t *testing.T, env *helpers.Env) *helpers.Env {
	t.Helper()
	v, ok := os.LookupEnv(clock.BackstopSpeedupEnv)
	if !ok {
		return env.Without(clock.BackstopSpeedupEnv)
	}
	env = env.With(clock.BackstopSpeedupEnv, v)
	if backstopSpeedup() > 1 {
		_, stderr, _ := helpers.RunGCStreams(env, "", "version")
		if !strings.Contains(stderr, clock.BackstopActiveNotice) {
			t.Fatalf("%s=%s but gc did not report %q (a gc without test hooks ignores it, so its backstops would come round "+
				"fewer times in the shortened window); gc stderr:\n%s", clock.BackstopSpeedupEnv, v, clock.BackstopActiveNotice, stderr)
		}
	}
	return env
}

// minLiveCityCalls is the fewest bd calls the suspended-rig row expects its
// running, unsuspended city to get over the window. The backstops whose visits
// to the rig the row counts visit the city too; a city they left alone would
// make the rig's zero vacuous. beads-health alone comes round six times in
// realQuiescenceWindow, and as often in the divided window under a speedup.
const minLiveCityCalls = 3

// suspendDrainWait bounds how long a suspend takes to reach quiescence: the
// controller stops the suspended scope's sessions over its next ticks, then
// stops the scope's bd pair.
const suspendDrainWait = 3 * time.Minute

// orderRunsEndWait bounds how long the suspended-rig row waits for the order
// runs still going once the rig's pair has stopped to end. A run that outlasts it is
// logged and the row counts anyway: a run that never ends is a failure the
// calls it makes then show, not a reason for the test to hang.
const orderRunsEndWait = 3 * time.Minute

// orderRunEvent is the part of a `gc events` line the order-run wait reads:
// the controller writes one order.fired when a run starts and one
// order.completed or order.failed when it ends, with the order's name as the
// subject and a rising seq.
type orderRunEvent struct {
	Seq     uint64 `json:"seq"`
	Subject string `json:"subject"`
}

// orderEventSeqs returns, per order name, the highest seq of the events of
// the given type.
func orderEventSeqs(t *testing.T, city *helpers.City, eventType string) map[string]uint64 {
	t.Helper()
	out, err := city.GCStdout("events", "--type", eventType)
	if err != nil {
		t.Fatalf("gc events --type %s: %v\n%s", eventType, err, out)
	}
	newest := map[string]uint64{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		// Config-load advisories can precede the JSON lines.
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var ev orderRunEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("gc events --type %s: line is not a JSON event: %v\n%s", eventType, err, line)
		}
		if ev.Subject != "" && ev.Seq > newest[ev.Subject] {
			newest[ev.Subject] = ev.Seq
		}
	}
	return newest
}

// orderRunsEnded returns, per order name, the highest seq of its order.completed
// and order.failed events.
func orderRunsEnded(t *testing.T, city *helpers.City) map[string]uint64 {
	t.Helper()
	ended := orderEventSeqs(t, city, "order.completed")
	for name, seq := range orderEventSeqs(t, city, "order.failed") {
		if seq > ended[name] {
			ended[name] = seq
		}
	}
	return ended
}

// orderRunsInFlight returns the order runs that have started and not ended,
// as order name to the seq of its newest order.fired: a run is still going
// when that seq is above the order's newest order.completed or order.failed.
func orderRunsInFlight(t *testing.T, city *helpers.City) map[string]uint64 {
	t.Helper()
	ended := orderRunsEnded(t, city)
	inFlight := map[string]uint64{}
	for name, fired := range orderEventSeqs(t, city, "order.fired") {
		if fired > ended[name] {
			inFlight[name] = fired
		}
	}
	return inFlight
}

// waitForOrderRunsToEnd waits until every run in inFlight has ended (the order
// has an order.completed or order.failed after the seq the run fired at), or
// until timeout. It returns the names it waited for, sorted, and the names
// still going when it gave up.
func waitForOrderRunsToEnd(t *testing.T, city *helpers.City, inFlight map[string]uint64, timeout time.Duration) (waited, stillRunning []string) {
	t.Helper()
	for name := range inFlight {
		waited = append(waited, name)
	}
	sort.Strings(waited)
	deadline := time.Now().Add(timeout)
	for len(inFlight) > 0 {
		ended := orderRunsEnded(t, city)
		stillRunning = stillRunning[:0]
		for name, fired := range inFlight {
			if ended[name] <= fired {
				stillRunning = append(stillRunning, name)
			}
		}
		sort.Strings(stillRunning)
		if len(stillRunning) == 0 || time.Now().After(deadline) {
			return waited, stillRunning
		}
		time.Sleep(2 * time.Second)
	}
	return waited, nil
}

// scopeRecordingBD is a BD_BIN shim that records, per fork, the scope it
// targets (BEADS_DIR and the working directory), its argv, when it ran and
// the processes that called it, then execs the real bd.
type scopeRecordingBD struct {
	path    string
	logPath string
}

func newScopeRecordingBD(t *testing.T, realBD string) *scopeRecordingBD {
	t.Helper()
	dir := filepath.Join(helpers.TempDir(t), "scope-recording-bd")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r := &scopeRecordingBD{path: filepath.Join(dir, "bd"), logPath: filepath.Join(dir, "calls.log")}
	script := fmt.Sprintf(`#!/bin/sh
# The calling process chain (parent, grandparent, great-grandparent) names
# whatever made a call the row did not expect.
callers=""
pid=$PPID
for _ in 1 2 3; do
	case "$pid" in ''|0|1) break ;; esac
	callers="$callers [$(ps -o args= -p "$pid" 2>/dev/null | cut -c1-200)]"
	pid=$(ps -o ppid= -p "$pid" 2>/dev/null | tr -d ' ')
done
record="ts=$(date +%%s) beads_dir=${BEADS_DIR:-} pwd=$(pwd) argv=$* callers=$callers"
printf '%%s\n' "$record" >>%s 2>/dev/null || true
exec %s "$@"
`, shellQuoteArg(r.logPath), shellQuoteArg(realBD))
	if err := os.WriteFile(r.path, []byte(script), 0o755); err != nil { //nolint:gosec // the shim must be executable
		t.Fatal(err)
	}
	return r
}

func shellQuoteArg(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// reset forgets every call recorded so far.
func (r *scopeRecordingBD) reset(t *testing.T) {
	t.Helper()
	if err := os.Remove(r.logPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

// callsUnder returns the recorded calls that targeted a scope under root.
func (r *scopeRecordingBD) callsUnder(t *testing.T, root string) []string {
	t.Helper()
	data, err := os.ReadFile(r.logPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var hits []string
	for _, line := range strings.Split(string(data), "\n") {
		// The callers only explain a call; the scope is what it targeted.
		target, _, _ := strings.Cut(line, " callers=")
		if line != "" && strings.Contains(target, root) {
			hits = append(hits, line)
		}
	}
	return hits
}

// runEveryCityOrder runs each city-level order once with `gc order run`, all
// at once (one after another they took half a minute), and returns their
// names. A failing order fails the test: an order that stopped short never
// reached the scopes it would touch, so the caller's assertion on which scopes
// the orders touched would pass without measuring it.
func runEveryCityOrder(t *testing.T, city *helpers.City) []string {
	t.Helper()
	out, err := city.GCStdout("order", "list", "--json")
	if err != nil {
		t.Fatalf("gc order list --json: %v\n%s", err, out)
	}
	var list struct {
		Orders []struct {
			Name string `json:"name"`
			Rig  string `json:"rig"`
		} `json:"orders"`
	}
	lastJSONLine(t, out, &list)
	var ran []string
	var wg sync.WaitGroup
	for _, order := range list.Orders {
		if order.Rig != "" {
			continue
		}
		ran = append(ran, order.Name)
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			if out, err := city.GC("order", "run", name); err != nil {
				t.Errorf("gc order run %s: %v\n%s", name, err, out)
			}
		}(order.Name)
	}
	wg.Wait()
	if len(ran) == 0 {
		t.Fatal("the city has no city-level orders to run")
	}
	return ran
}

// quiescenceCity is a running city with one rig, both bd-owned proxied
// scopes with their pairs up, whose bd forks go through a scopeRecordingBD.
type quiescenceCity struct {
	city    *helpers.City
	rigDir  string
	rigName string
	shim    *scopeRecordingBD
}

// newQuiescenceCity starts the city each suspension row measures. Each row
// gets its own: the two quiescence windows are minutes of waiting each, and
// as independent top-level tests the sharded Bazel lane runs them at once.
func newQuiescenceCity(t *testing.T) *quiescenceCity {
	t.Helper()
	// Multi-minute quiescence windows over a running city: not Tier A smoke
	// material. Bazel's acceptance lane sets the switch and runs each row as
	// a target of its own.
	helpers.RequireTopologyMatrix(t)
	bdPath, doltPath := requireProxiedTooling(t)
	env, wrappedBD := proxiedEnvWithBD(t, bdPath, doltPath)
	shim := newScopeRecordingBD(t, wrappedBD)
	bdTrace := helpers.NewBDTrace(t)
	env = forwardBackstopSpeedup(t, env.With("BD_BIN", shim.path).With("GC_BD_TRACE_JSON", bdTrace.Path))
	// The orders the rows run, and the controller's, call bare `gc` through
	// PATH: unless that gc is the binary under test, they never start or run
	// another gc, and a row measures nothing or the wrong binary.
	if err := helpers.VerifyPathGC(env); err != nil {
		t.Fatal(err)
	}

	city := helpers.NewCity(t, env)
	cityRoot := city.Dir
	rigDir := createGitRig(t)
	t.Cleanup(func() {
		// The city's own cleanups (helpers.City) have stopped it by now, so
		// only a pair still running calls for a further gc stop.
		stopIfPairsRemain(t, env, cityRoot, rigDir)
		helpers.RunGC(env, "", "supervisor", "stop", "--wait") //nolint:errcheck // best effort
		for _, root := range []string{cityRoot, rigDir} {
			if leaked := waitForNoDoltProcesses(t, root, 20*time.Second); len(leaked) > 0 {
				t.Errorf("processes under %s outlived the test:\n%s", root, strings.Join(leaked, "\n"))
			}
		}
	})
	city.Init("claude")
	city.RigAdd(rigDir, "")
	const rigName = "testrig"
	if len(doltProcessesUnder(t, rigDir)) == 0 {
		if out, err := city.GC("bd", "--rig", rigName, "list", "--json"); err != nil {
			t.Fatalf("gc bd --rig %s list: %v\n%s", rigName, err, out)
		}
	}
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		t.Logf("all rig-targeted shim calls:\n%s", strings.Join(shim.callsUnder(t, rigDir), "\n"))
		if data, err := os.ReadFile(bdTrace.Path); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				// The Go trace also captures bd calls whose scope-specific
				// binary resolution bypasses the ambient BD_BIN shim.
				if strings.Contains(line, rigDir) || strings.Contains(line, `"source":"provider-script"`) {
					t.Logf("bd trace: %s", line)
				}
			}
		} else {
			t.Logf("reading bd trace: %v", err)
		}
		if data, err := os.ReadFile(filepath.Join(env.Get("GC_HOME"), "supervisor.log")); err == nil {
			if len(data) > 64<<10 {
				data = data[len(data)-(64<<10):]
			}
			t.Logf("supervisor log tail:\n%s", data)
		}
		for _, args := range [][]string{
			{"trace", "status"},
			{"trace", "reasons", "--since", "15m"},
			{"trace", "show", "--since", "15m", "--type", "cycle_result", "--json"},
			{"trace", "show", "--since", "15m", "--json"},
		} {
			out, err := city.GC(args...)
			t.Logf("gc %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	})
	return &quiescenceCity{city: city, rigDir: rigDir, rigName: rigName, shim: shim}
}

func TestProxiedSuspensionIsQuiescenceSuspendedRig(t *testing.T) {
	q := newQuiescenceCity(t)
	city, rigDir, rigName, shim := q.city, q.rigDir, q.rigName, q.shim

	if out, err := city.GC("rig", "suspend", rigName); err != nil {
		t.Fatalf("gc rig suspend: %v\n%s", err, out)
	}
	if leaked := waitForNoDoltProcesses(t, rigDir, suspendDrainWait); len(leaked) > 0 {
		t.Fatalf("the suspended rig's pair is still running:\n%s", strings.Join(leaked, "\n"))
	}
	// An order run that began before the suspension chose its rigs then, and
	// may still be working through this one. The runs still going now are
	// those, plus any that began after the suspension and so leave this rig
	// alone; waiting for those too only costs a little time. The controller
	// stops the rig's pair between a run's commands, the run's next command
	// starts it again, and the controller stops it a second time on its next
	// round (the stop it owes a suspended scope: retireSuspendedScopes). That
	// second stop is not a visit the suspension should have prevented, so the
	// row counts only once every run still going has ended and the pair is
	// gone again.
	waitStart := time.Now()
	waited, stillRunning := waitForOrderRunsToEnd(t, city, orderRunsInFlight(t, city), orderRunsEndWait)
	t.Logf("waited %s for %d order run(s) still going when the rig's pair had stopped: %s", time.Since(waitStart).Round(time.Second), len(waited), strings.Join(waited, ", "))
	if len(stillRunning) > 0 {
		t.Logf("order run(s) still going after %s, counting anyway: %s", orderRunsEndWait, strings.Join(stillRunning, ", "))
	}
	if leaked := waitForNoDoltProcesses(t, rigDir, suspendDrainWait); len(leaked) > 0 {
		t.Fatalf("the suspended rig's pair is still running after the earlier order runs ended:\n%s", strings.Join(leaked, "\n"))
	}
	shim.reset(t)
	start := time.Now()
	// Every city-level order once, so no order's cadence can hide a
	// visit to the suspended rig behind the window.
	ran := runEveryCityOrder(t, city)
	t.Logf("ran %d city-level orders in %s", len(ran), time.Since(start).Round(time.Second))
	window := quiescenceWindow()
	t.Logf("quiescence window %s (backstop speedup %d)", window, backstopSpeedup())
	// The window starts once the orders are done, so the periodic backstops
	// get all of it.
	cityCallsBefore := len(shim.callsUnder(t, city.Dir))
	time.Sleep(window)
	// The city itself is not suspended, so its controller keeps touching it
	// through the window: a city that went quiet would make the rig's zero
	// below vacuous.
	if n := len(shim.callsUnder(t, city.Dir)) - cityCallsBefore; n < minLiveCityCalls {
		t.Fatalf("gc touched the running city %d time(s) in the %s window, want at least %d: its periodic backstops did not run", n, window, minLiveCityCalls)
	} else {
		t.Logf("gc touched the running city %d time(s) in the %s window", n, window)
	}
	if calls := shim.callsUnder(t, rigDir); len(calls) > 0 {
		t.Fatalf("gc touched the suspended rig %d time(s) in %s (orders run: %s):\n%s", len(calls), time.Since(start).Round(time.Second), strings.Join(ran, ", "), strings.Join(calls, "\n"))
	}
	if started := doltProcessesUnder(t, rigDir); len(started) > 0 {
		t.Fatalf("the suspended rig's pair came back:\n%s", strings.Join(started, "\n"))
	}
	if out, err := city.GC("rig", "resume", rigName); err != nil {
		t.Fatalf("gc rig resume: %v\n%s", err, out)
	}
	if out, err := city.GC("bd", "--rig", rigName, "list", "--json"); err != nil {
		t.Fatalf("gc bd --rig %s list after resume: %v\n%s", rigName, err, out)
	}
}

func TestProxiedSuspensionIsQuiescenceSuspendedCity(t *testing.T) {
	q := newQuiescenceCity(t)
	city, rigDir, shim := q.city, q.rigDir, q.shim
	cityRoot := city.Dir

	if out, err := city.GC("suspend"); err != nil {
		t.Fatalf("gc suspend: %v\n%s", err, out)
	}
	// The controller stops the city's sessions first and only then the
	// pairs, so this waits for the whole drain.
	for _, root := range []string{cityRoot, rigDir} {
		if leaked := waitForNoDoltProcesses(t, root, suspendDrainWait); len(leaked) > 0 {
			sessions, _ := city.GC("session", "list")
			t.Fatalf("a suspended city's pair under %s is still running:\n%s\nsessions:\n%s", root, strings.Join(leaked, "\n"), sessions)
		}
	}
	shim.reset(t)
	window := quiescenceWindow()
	t.Logf("quiescence window %s (backstop speedup %d)", window, backstopSpeedup())
	time.Sleep(window)
	for _, root := range []string{cityRoot, rigDir} {
		if calls := shim.callsUnder(t, root); len(calls) > 0 {
			t.Errorf("gc touched %s %d time(s) in %s while the city was suspended:\n%s", root, len(calls), window, strings.Join(calls, "\n"))
		}
		if started := doltProcessesUnder(t, root); len(started) > 0 {
			t.Errorf("a pair under %s came back while the city was suspended:\n%s", root, strings.Join(started, "\n"))
		}
	}
	if out, err := city.GC("resume"); err != nil {
		t.Fatalf("gc resume: %v\n%s", err, out)
	}
	if out, err := city.GC("bd", "list", "--json"); err != nil {
		t.Fatalf("gc bd list after resume: %v\n%s", err, out)
	}
}
