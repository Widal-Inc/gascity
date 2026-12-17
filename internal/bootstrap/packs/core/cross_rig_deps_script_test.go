//go:build unix

package core

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// crossRigDepsScriptPath is the on-disk copy of the cross-rig-deps order's
// script. The test runs it, so it needs a real path.
const crossRigDepsScriptPath = "assets/scripts/cross-rig-deps.sh"

// crossRigDepsEnvKeys are the settings each test supplies itself.
var crossRigDepsEnvKeys = map[string]struct{}{
	"GC_CITY":               {},
	"CROSS_RIG_LOOKBACK":    {},
	"GC_BD_TRACE_JSON":      {},
	"GC_ORDER_OUTCOME_FILE": {},
}

func runCrossRigDeps(t *testing.T, binDir string) (string, error) {
	t.Helper()
	return runPackScript(t, crossRigDepsScriptPath, binDir, crossRigDepsEnvKeys, nil)
}

// TestCrossRigDepsUsesQueryNotClosedAfter pins the HTTP-store fix: the script
// must ask for recently-closed issues with `bd query`, not
// `bd list --closed-after`. maintainer-city's HTTP-backed city store refuses
// the ClosedAfter listIssues filter outright (no wire member for it), so a
// script still calling --closed-after would always hit the error path and,
// before this fix, silently convert zero cross-rig deps on every run.
//
// It also pins the rest of the query's contract: the closed-after time
// filter, --json (the script parses the array), and --limit 0. bd before
// v1.3.1 caps an unflagged query at 50 rows even when piped, so without
// --limit 0 any recent close past the cap would be dropped without a word.
func TestCrossRigDepsUsesQueryNotClosedAfter(t *testing.T) {
	binDir, logPath := fakeGCBin(t, `case "$*" in
bd\ query\ status=closed*) printf '[]\n' ;;
rig\ list*) printf '{"rigs":[]}\n' ;;
esac
exit 0
`)
	out, err := runCrossRigDeps(t, binDir)
	if err != nil {
		t.Fatalf("cross-rig-deps.sh failed: %v\n%s", err, out)
	}
	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read gc log: %v", readErr)
	}
	if strings.Contains(string(logged), "closed-after") {
		t.Fatalf("script must not call the refused --closed-after flag, got:\n%s", logged)
	}
	query := regexp.MustCompile(`(?m)^gc bd query .*$`).FindString(string(logged))
	for _, want := range []string{"status=closed AND closed>\"", " --json", " --limit 0"} {
		if !strings.Contains(query, want) {
			t.Fatalf("script must call `bd query` with %q, got:\n%s", want, logged)
		}
	}
}

// TestCrossRigDepsConvertsExternalBlockOnQueryHit pins the happy path end to
// end with the new query-based lookup: a closed issue with an external
// (cross-rig) blocker dependent gets that dependency converted from blocks to
// related.
func TestCrossRigDepsConvertsExternalBlockOnQueryHit(t *testing.T) {
	binDir, logPath := fakeGCBin(t, `case "$*" in
bd\ query\ status=closed*) printf '[{"id":"ga-blocker","status":"closed"}]\n' ;;
rig\ list*) printf '{"rigs":[]}\n' ;;
bd\ dep\ list\ ga-blocker*) printf '[{"id":"external:dep-1"}]\n' ;;
bd\ dep\ remove*) ;;
bd\ dep\ add*) ;;
esac
exit 0
`)
	out, err := runCrossRigDeps(t, binDir)
	if err != nil {
		t.Fatalf("cross-rig-deps.sh failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "resolved 1 cross-rig dependencies") {
		t.Fatalf("expected one resolved dependency, got:\n%s", out)
	}
	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read gc log: %v", readErr)
	}
	if !strings.Contains(string(logged), "gc bd dep remove external:dep-1 external:ga-blocker") {
		t.Fatalf("expected the blocks dep to be removed, got:\n%s", logged)
	}
	if !strings.Contains(string(logged), "gc bd dep add external:dep-1 external:ga-blocker --type=related") {
		t.Fatalf("expected the related dep to be added, got:\n%s", logged)
	}
}

// Only a passing formula step can satisfy a cross-rig block despite a
// blocked work outcome. A pass stamp on ordinary work is insufficient.
func TestCrossRigDepsRespectsBlockedWorkOutcomes(t *testing.T) {
	binDir, logPath := fakeGCBin(t, `case "$*" in
bd\ query\ status=closed*) printf '%s\n' '[
  {"id":"ga-work","status":"closed","metadata":{"gc.work_outcome":"blocked","gc.outcome":"pass"}},
  {"id":"ga-failed","status":"closed","metadata":{"gc.work_outcome":"blocked","gc.step_ref":"check","gc.outcome":"fail"}},
  {"id":"ga-passed","status":"closed","metadata":{"gc.work_outcome":"blocked","gc.step_ref":"check","gc.outcome":"pass"}}
]' ;;
rig\ list*) printf '{"rigs":[]}\n' ;;
bd\ dep\ list*) printf '[{"id":"external:dep-1"}]\n' ;;
esac
exit 0
`)
	out, err := runCrossRigDeps(t, binDir)
	if err != nil {
		t.Fatalf("cross-rig-deps.sh failed: %v\n%s", err, out)
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logged), "ga-work") || strings.Contains(string(logged), "ga-failed") ||
		!strings.Contains(string(logged), "gc bd dep remove external:dep-1 external:ga-passed") {
		t.Fatalf("only the passed step should reach dependency resolution:\n%s", logged)
	}
}

// TestCrossRigDepsRefusalFailsLoudly pins the other half of the HTTP-store
// fix: a real bd refusal (not just "nothing closed recently") must not be
// swallowed. Before this fix the lookup redirected stderr to /dev/null and
// then exited 0 on any failure, so an HTTP store's refusal of the whole
// query shape looked identical, in the order log, to an empty result and the
// order went green while doing nothing. Now the script must exit non-zero
// (so the order fails visibly) and the refusal text must still reach the
// combined output so an operator can see why.
func TestCrossRigDepsRefusalFailsLoudly(t *testing.T) {
	binDir, _ := fakeGCBin(t, `case "$*" in
bd\ query\ status=closed*)
    echo "Error: bd query is not supported against HTTP workspace: part of this command is not served over HTTP" >&2
    exit 1
    ;;
esac
exit 0
`)
	out, err := runCrossRigDeps(t, binDir)
	if err == nil {
		t.Fatalf("a real bd refusal must fail the order (non-zero exit), got success:\n%s", out)
	}
	if !strings.Contains(out, "not supported against HTTP workspace") {
		t.Fatalf("a real bd refusal must reach the order's log, not be swallowed; got:\n%s", out)
	}
}

// TestCrossRigDepsSkipsNonBdStore pins the one refusal that is not a failure:
// on a city whose beads provider is not bd (file- or exec-backed) gc refuses
// every bd verb, and there is nothing for this order to do. The script must
// exit 0, print a line saying why, and declare the run skipped, as the reaper
// and jsonl-export orders do, instead of failing the order every cooldown.
func TestCrossRigDepsSkipsNonBdStore(t *testing.T) {
	binDir, logPath := fakeGCBin(t, `case "$*" in
bd\ query\ status=closed*)
    echo 'gc bd: only supported for bd-backed beads providers (resolved "file" for /city)' >&2
    exit 1
    ;;
esac
exit 0
`)
	outcomePath := filepath.Join(t.TempDir(), "outcome.json")
	out, err := runPackScript(t, crossRigDepsScriptPath, binDir, crossRigDepsEnvKeys,
		[]string{"GC_ORDER_OUTCOME_FILE=" + outcomePath})
	if err != nil {
		t.Fatalf("a city without a bd bead store must not fail the order: %v\n%s", err, out)
	}
	if !strings.Contains(out, "cross-rig-deps: city is not a bd bead store; nothing to resolve there") {
		t.Fatalf("a skipped run must say why in its output, got:\n%s", out)
	}
	data, readErr := os.ReadFile(outcomePath)
	if readErr != nil {
		t.Fatalf("read outcome declaration: %v", readErr)
	}
	type scopeSkip struct {
		Scope  string `json:"scope"`
		Reason string `json:"reason"`
	}
	var declared struct {
		Outcome string      `json:"outcome"`
		Reason  string      `json:"reason"`
		Scopes  []scopeSkip `json:"scopes"`
	}
	if err := json.Unmarshal(data, &declared); err != nil {
		t.Fatalf("decode outcome declaration %q: %v", data, err)
	}
	wantScope := scopeSkip{Scope: "city", Reason: "not a bd bead store"}
	if declared.Outcome != "skipped" || declared.Reason != "not a bd bead store" ||
		len(declared.Scopes) != 1 || declared.Scopes[0] != wantScope {
		t.Fatalf("outcome = %+v, want skipped: not a bd bead store, scope %+v", declared, wantScope)
	}
	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read gc log: %v", readErr)
	}
	if strings.Contains(string(logged), "dep list") {
		t.Fatalf("a skipped run must not walk dependencies, got:\n%s", logged)
	}
}

// TestCrossRigDepsNoRecentClosesIsQuiet pins that an empty query result (the
// ordinary idle case) exits 0 with no "resolved" line and no attempt to walk
// dependencies.
func TestCrossRigDepsNoRecentClosesIsQuiet(t *testing.T) {
	binDir, logPath := fakeGCBin(t, `case "$*" in
bd\ query\ status=closed*) printf '[]\n' ;;
esac
exit 0
`)
	out, err := runCrossRigDeps(t, binDir)
	if err != nil {
		t.Fatalf("cross-rig-deps.sh failed: %v\n%s", err, out)
	}
	if strings.Contains(out, "resolved") {
		t.Fatalf("an empty result must not report anything resolved, got:\n%s", out)
	}
	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read gc log: %v", readErr)
	}
	if strings.Contains(string(logged), "dep list") {
		t.Fatalf("an empty result must not attempt to walk dependencies, got:\n%s", logged)
	}
}

// TestCrossRigDepsSkipsOrderTrackingCloses pins the filter on order-tracking
// beads. Every order run creates and closes one, so they are nearly all of a
// busy city's recent closes, and none blocks anything. A lookback holding only
// tracking closes must cost the query alone: no rig listing, no dependency
// read.
func TestCrossRigDepsSkipsOrderTrackingCloses(t *testing.T) {
	binDir, logPath := fakeGCBin(t, `case "$*" in
bd\ query\ status=closed*) printf '[{"id":"ga-wisp-1","status":"closed","labels":["exec","order-run:gate-sweep","order-tracking"]},{"id":"ga-wisp-2","status":"closed","labels":["order-tracking"]}]\n' ;;
esac
exit 0
`)
	out, err := runCrossRigDeps(t, binDir)
	if err != nil {
		t.Fatalf("cross-rig-deps.sh failed: %v\n%s", err, out)
	}
	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read gc log: %v", readErr)
	}
	if strings.Contains(string(logged), "dep list") || strings.Contains(string(logged), "rig list") {
		t.Fatalf("order-tracking closes must cost only the query, got:\n%s", logged)
	}
}

// TestCrossRigDepsLookbackOfOnlyOrderRecordsCostsTheQueryAlone is the closed
// set made only of order records, at the size one small deployment measured:
// about 150 tracking beads closed inside the lookback. The records have the
// shape `bd query --json` prints for them on bd 1.3.4 (taken from a
// single-store city): a no-history task labeled order-run:<order> and
// order-tracking, plus exec-failed when the run failed. Before the filter such
// a lookback cost a rig listing and one dependency read per record, 151 gc
// calls on top of the query, each of which starts a bd. It must cost the
// query alone.
func TestCrossRigDepsLookbackOfOnlyOrderRecordsCostsTheQueryAlone(t *testing.T) {
	const records = 150
	type orderRecord struct {
		ID          string   `json:"id"`
		Title       string   `json:"title"`
		Status      string   `json:"status"`
		IssueType   string   `json:"issue_type"`
		CreatedBy   string   `json:"created_by"`
		ClosedAt    string   `json:"closed_at"`
		CloseReason string   `json:"close_reason"`
		Labels      []string `json:"labels"`
		NoHistory   bool     `json:"no_history"`
	}
	orders := []string{"gate-sweep", "beads-health", "order-tracking-sweep", "cross-rig-deps"}
	closed := make([]orderRecord, 0, records)
	for i := 0; i < records; i++ {
		order := orders[i%len(orders)]
		labels := []string{"order-run:" + order, "order-tracking"}
		if i%10 == 0 {
			labels = append([]string{"exec-failed"}, labels...)
		}
		closed = append(closed, orderRecord{
			ID:          fmt.Sprintf("ga-wisp-%03d", i),
			Title:       "order:" + order,
			Status:      "closed",
			IssueType:   "task",
			CreatedBy:   "controller",
			ClosedAt:    "2026-01-02T03:04:05Z",
			CloseReason: "order dispatch completed: tracking bead lifecycle finished",
			Labels:      labels,
			NoHistory:   true,
		})
	}
	closedJSON, err := json.Marshal(closed)
	if err != nil {
		t.Fatalf("marshal closed set: %v", err)
	}
	closedFile := filepath.Join(t.TempDir(), "closed.json")
	if err := os.WriteFile(closedFile, closedJSON, 0o644); err != nil {
		t.Fatalf("write closed set: %v", err)
	}

	binDir, logPath := fakeGCBin(t, `case "$*" in
bd\ query\ status=closed*) cat '`+closedFile+`' ;;
esac
exit 0
`)
	out, err := runCrossRigDeps(t, binDir)
	if err != nil {
		t.Fatalf("cross-rig-deps.sh failed: %v\n%s", err, out)
	}
	if strings.Contains(out, "resolved") {
		t.Fatalf("order records block nothing, so nothing is resolved, got:\n%s", out)
	}
	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read gc log: %v", readErr)
	}
	calls := strings.Split(strings.TrimSpace(string(logged)), "\n")
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "gc bd query status=closed AND closed>") {
		t.Fatalf("a lookback of %d order records must cost the query alone, got %d gc calls:\n%s", records, len(calls), logged)
	}
}

// TestCrossRigDepsBatchesTheDependentsRead pins the batched read: when no
// closed bead has an external dependent, one dep list over every closed bead
// answers the run, and tracking beads are not in it.
func TestCrossRigDepsBatchesTheDependentsRead(t *testing.T) {
	binDir, logPath := fakeGCBin(t, `case "$*" in
bd\ query\ status=closed*) printf '[{"id":"ga-a","status":"closed","labels":["gc:task"]},{"id":"ga-b","status":"closed"},{"id":"ga-wisp-1","status":"closed","labels":["order-tracking"]}]\n' ;;
rig\ list*) printf '{"rigs":[]}\n' ;;
bd\ dep\ list*) printf '[{"id":"ga-local-dependent","status":"open"}]\n' ;;
esac
exit 0
`)
	out, err := runCrossRigDeps(t, binDir)
	if err != nil {
		t.Fatalf("cross-rig-deps.sh failed: %v\n%s", err, out)
	}
	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read gc log: %v", readErr)
	}
	lists := regexp.MustCompile(`(?m)^gc bd dep list .*$`).FindAllString(string(logged), -1)
	if len(lists) != 1 || !strings.HasPrefix(lists[0], "gc bd dep list ga-a ga-b --direction=up --type=blocks --json") {
		t.Fatalf("want one batched dep list over ga-a ga-b, got:\n%s", logged)
	}
}

// TestCrossRigDepsWalksEachBeadWhenTheBatchReadFails pins the fallback: a bd
// that refuses the multi-id read (or any failure of it) leaves the per-bead
// walk to do the work. The run's output says so, with gc's own stderr, so a
// refused batch leaves a trace in the order log.
func TestCrossRigDepsWalksEachBeadWhenTheBatchReadFails(t *testing.T) {
	binDir, logPath := fakeGCBin(t, `case "$*" in
bd\ query\ status=closed*) printf '[{"id":"ga-a","status":"closed"},{"id":"ga-b","status":"closed"}]\n' ;;
rig\ list*) printf '{"rigs":[]}\n' ;;
bd\ dep\ list\ ga-a\ ga-b*)
    echo 'Error: dep list: storage unavailable' >&2
    exit 1
    ;;
bd\ dep\ list\ ga-b*) printf '[{"id":"external:dep-9"}]\n' ;;
bd\ dep\ list*) printf '[]\n' ;;
esac
exit 0
`)
	out, err := runCrossRigDeps(t, binDir)
	if err != nil {
		t.Fatalf("cross-rig-deps.sh failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "resolved 1 cross-rig dependencies") {
		t.Fatalf("expected one resolved dependency, got:\n%s", out)
	}
	for _, want := range []string{
		"Error: dep list: storage unavailable",
		"cross-rig-deps: the batched dependents read gave no usable answer (exit 1); reading each closed bead",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("a failed batched read must leave %q in the order log, got:\n%s", want, out)
		}
	}
	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read gc log: %v", readErr)
	}
	if !strings.Contains(string(logged), "gc bd dep add external:dep-9 external:ga-b --type=related") {
		t.Fatalf("expected the per-bead walk to convert ga-b's dependent, got:\n%s", logged)
	}
}

// TestCrossRigDepsReadsTheBeadsTheBatchSkipped pins the fallback for a batched
// read that leaves a bead out. Given more than one id, bd's dep list (1.3.4, on
// a store it reaches directly) skips an id it cannot resolve, or one with no
// issue, with a warning on stderr, and still exits 0 with the other ids'
// dependents. That answer says nothing about the skipped bead, so it must not
// end the run: the skipped bead's external dependent is converted in this run,
// not in a later one. The batch did answer for the other beads, so when every
// line of bd's stderr is a one-line skip warning about a bead the run asked
// for, only the skipped beads are read again. Anything else on stderr, such as
// a warning whose error runs over two lines, leaves the walk to read every
// closed bead. A proxied bd fails the whole batch instead, which
// TestCrossRigDepsWalksEachBeadWhenTheBatchReadFails covers.
func TestCrossRigDepsReadsTheBeadsTheBatchSkipped(t *testing.T) {
	const (
		batchRead = "gc bd dep list ga-a ga-b --direction=up --type=blocks --json"
		readA     = "gc bd dep list ga-a --direction=up --type=blocks --json"
		readB     = "gc bd dep list ga-b --direction=up --type=blocks --json"
	)
	for _, tc := range []struct {
		name      string
		stderr    string
		wantReads []string
	}{
		{"unresolved id", "warning: resolving ga-b: dial tcp 127.0.0.1:3307: connect: connection refused (skipped)", []string{batchRead, readB}},
		{"no issue", "warning: no issue found: ga-b (skipped)", []string{batchRead, readB}},
		{"error over two lines", "warning: resolving ga-b: rpc error: code = Unavailable\ndesc = connection refused (skipped)", []string{batchRead, readA, readB}},
		{"another line beside the warning", "warning: no issue found: ga-b (skipped)\nnote: store is read-only", []string{batchRead, readA, readB}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binDir, logPath := fakeGCBin(t, `case "$*" in
bd\ query\ status=closed*) printf '[{"id":"ga-a","status":"closed"},{"id":"ga-b","status":"closed"}]\n' ;;
rig\ list*) printf '{"rigs":[]}\n' ;;
bd\ dep\ list\ ga-a\ ga-b*)
    printf '%s\n' '`+tc.stderr+`' >&2
    printf '[{"id":"ga-local-dependent","status":"open"}]\n'
    ;;
bd\ dep\ list\ ga-b*) printf '[{"id":"external:dep-7"}]\n' ;;
bd\ dep\ list*) printf '[{"id":"ga-local-dependent","status":"open"}]\n' ;;
esac
exit 0
`)
			out, err := runCrossRigDeps(t, binDir)
			if err != nil {
				t.Fatalf("cross-rig-deps.sh failed: %v\n%s", err, out)
			}
			if !strings.Contains(out, "resolved 1 cross-rig dependencies") {
				t.Fatalf("expected the skipped bead's dependent to be resolved in this run, got:\n%s", out)
			}
			logged, readErr := os.ReadFile(logPath)
			if readErr != nil {
				t.Fatalf("read gc log: %v", readErr)
			}
			reads := regexp.MustCompile(`(?m)^gc bd dep list .*$`).FindAllString(string(logged), -1)
			if strings.Join(reads, "\n") != strings.Join(tc.wantReads, "\n") {
				t.Fatalf("dep list reads:\n%s\nwant:\n%s", strings.Join(reads, "\n"), strings.Join(tc.wantReads, "\n"))
			}
			if !strings.Contains(string(logged), "gc bd dep add external:dep-7 external:ga-b --type=related") {
				t.Fatalf("expected the per-bead walk to convert ga-b's dependent, got:\n%s", logged)
			}
			if !strings.Contains(out, tc.stderr) {
				t.Fatalf("bd's warning must reach the order log, got:\n%s", out)
			}
		})
	}
}

// TestCrossRigDepsWalksEachBeadWhenGCRefusesAClassOwnedID pins the batch that
// holds a bead the class binding owns (a graph bead, under the reserved gcg-
// prefix). On a split city gc does not serve a dep list of more than one id
// when the binding owns one of them: it refuses with exit 1 and asks for each
// id on its own (refuseUnservedClassRead in cmd/gc). The run goes on with the
// per-bead walk, which reads the owned bead by itself as well, and gc's
// refusal reaches the order log.
func TestCrossRigDepsWalksEachBeadWhenGCRefusesAClassOwnedID(t *testing.T) {
	binDir, logPath := fakeGCBin(t, `case "$*" in
bd\ query\ status=closed*) printf '[{"id":"ga-a","status":"closed"},{"id":"gcg-step","status":"closed"}]\n' ;;
rig\ list*) printf '{"rigs":[]}\n' ;;
bd\ dep\ list\ ga-a\ gcg-step*)
    echo 'gc bd: gcg-step is owned by the graph class binding, and gc bd dep list with more than one id is not served in process; read each id on its own' >&2
    exit 1
    ;;
bd\ dep\ list\ ga-a*) printf '[{"id":"external:dep-5"}]\n' ;;
bd\ dep\ list\ gcg-step*) printf '[]\n' ;;
esac
exit 0
`)
	out, err := runCrossRigDeps(t, binDir)
	if err != nil {
		t.Fatalf("cross-rig-deps.sh failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "resolved 1 cross-rig dependencies") {
		t.Fatalf("expected one resolved dependency, got:\n%s", out)
	}
	if !strings.Contains(out, "read each id on its own") {
		t.Fatalf("gc's refusal of the batch must reach the order log, got:\n%s", out)
	}
	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read gc log: %v", readErr)
	}
	for _, want := range []string{
		"gc bd dep list gcg-step --direction=up --type=blocks --json",
		"gc bd dep add external:dep-5 external:ga-a --type=related",
	} {
		if !strings.Contains(string(logged), want) {
			t.Fatalf("expected %q after gc refused the batch, got:\n%s", want, logged)
		}
	}
}

// TestCrossRigDepsWalksEachBeadWhenTheBatchFindsAnExternalDependent pins the
// other way past the batch: a batched read that succeeds but lists an external
// dependent cannot say which closed bead it hangs off, so the per-bead walk
// runs and converts that dependent against the bead it waits on, and against
// no other.
func TestCrossRigDepsWalksEachBeadWhenTheBatchFindsAnExternalDependent(t *testing.T) {
	binDir, logPath := fakeGCBin(t, `case "$*" in
bd\ query\ status=closed*) printf '[{"id":"ga-a","status":"closed"},{"id":"ga-b","status":"closed"}]\n' ;;
rig\ list*) printf '{"rigs":[]}\n' ;;
bd\ dep\ list\ ga-a\ ga-b*) printf '[{"id":"ga-local-dependent","status":"open"},{"id":"external:dep-3"}]\n' ;;
bd\ dep\ list\ ga-b*) printf '[{"id":"external:dep-3"}]\n' ;;
bd\ dep\ list*) printf '[{"id":"ga-local-dependent","status":"open"}]\n' ;;
esac
exit 0
`)
	out, err := runCrossRigDeps(t, binDir)
	if err != nil {
		t.Fatalf("cross-rig-deps.sh failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "resolved 1 cross-rig dependencies") {
		t.Fatalf("expected one resolved dependency, got:\n%s", out)
	}
	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read gc log: %v", readErr)
	}
	lists := regexp.MustCompile(`(?m)^gc bd dep list .*$`).FindAllString(string(logged), -1)
	wantLists := []string{
		"gc bd dep list ga-a ga-b --direction=up --type=blocks --json",
		"gc bd dep list ga-a --direction=up --type=blocks --json",
		"gc bd dep list ga-b --direction=up --type=blocks --json",
	}
	if strings.Join(lists, "\n") != strings.Join(wantLists, "\n") {
		t.Fatalf("want the batched read, then one read per bead, got:\n%s", logged)
	}
	if !strings.Contains(string(logged), "gc bd dep add external:dep-3 external:ga-b --type=related") {
		t.Fatalf("expected ga-b's external dependent to be converted, got:\n%s", logged)
	}
	if strings.Contains(string(logged), "external:ga-a") {
		t.Fatalf("ga-a has no external dependent, so nothing may be converted against it, got:\n%s", logged)
	}
}

// TestCrossRigDepsKeepsSuspendedRigOutOfTheBatchedRead pins the suspended-rig
// filter in front of the batched read. A suspended rig is left cold: any bd
// read restarts its retired proxy, so a close of one of its beads must not
// reach the batched dep list. The suspended prefix is listed first among more
// prefixes than a pipe buffer holds, the shape in which a `printf | grep -q`
// membership check under pipefail reads a match as a miss: grep exits on the
// early match while printf is still writing, and printf's SIGPIPE fails the
// pipeline.
func TestCrossRigDepsKeepsSuspendedRigOutOfTheBatchedRead(t *testing.T) {
	type rigRow struct {
		Name      string `json:"name"`
		Suspended bool   `json:"suspended"`
		Prefix    string `json:"prefix"`
	}
	rigs := []rigRow{{Name: "parked-first", Suspended: true, Prefix: "ga"}}
	for i := 0; i < 3000; i++ {
		rigs = append(rigs, rigRow{
			Name:      fmt.Sprintf("parked-%04d", i),
			Suspended: true,
			Prefix:    fmt.Sprintf("parked-rig-prefix-%04d-%020d", i, i),
		})
	}
	rigJSON, err := json.Marshal(map[string][]rigRow{"rigs": rigs})
	if err != nil {
		t.Fatalf("marshal rig list: %v", err)
	}
	rigListFile := filepath.Join(t.TempDir(), "rig-list.json")
	if err := os.WriteFile(rigListFile, rigJSON, 0o644); err != nil {
		t.Fatalf("write rig list: %v", err)
	}

	binDir, logPath := fakeGCBin(t, `case "$*" in
bd\ query\ status=closed*) printf '[{"id":"ga-parked","status":"closed"},{"id":"hq-live","status":"closed"}]\n' ;;
rig\ list*) cat '`+rigListFile+`' ;;
bd\ dep\ list*) printf '[]\n' ;;
esac
exit 0
`)
	out, err := runCrossRigDeps(t, binDir)
	if err != nil {
		t.Fatalf("cross-rig-deps.sh failed: %v\n%s", err, out)
	}
	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read gc log: %v", readErr)
	}
	lists := regexp.MustCompile(`(?m)^gc bd dep list .*$`).FindAllString(string(logged), -1)
	want := "gc bd dep list hq-live --direction=up --type=blocks --json"
	if len(lists) != 1 || lists[0] != want {
		t.Fatalf("want one batched dep list over hq-live alone (ga is suspended), got %q", lists)
	}
}

// TestCrossRigDepsLeavesAnEmptyIDOutOfTheReads pins the id filter: a closed row
// whose id is the empty string reaches no dep list as an empty argument.
func TestCrossRigDepsLeavesAnEmptyIDOutOfTheReads(t *testing.T) {
	binDir, logPath := fakeGCBin(t, `case "$*" in
bd\ query\ status=closed*) printf '[{"id":"","status":"closed"},{"id":"ga-a","status":"closed"}]\n' ;;
rig\ list*) printf '{"rigs":[]}\n' ;;
bd\ dep\ list*) printf '[]\n' ;;
esac
exit 0
`)
	out, err := runCrossRigDeps(t, binDir)
	if err != nil {
		t.Fatalf("cross-rig-deps.sh failed: %v\n%s", err, out)
	}
	logged, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read gc log: %v", readErr)
	}
	lists := regexp.MustCompile(`(?m)^gc bd dep list .*$`).FindAllString(string(logged), -1)
	want := "gc bd dep list ga-a --direction=up --type=blocks --json"
	if len(lists) != 1 || lists[0] != want {
		t.Fatalf("want one dep list over ga-a alone, got %q", lists)
	}
}

// TestCrossRigDepsRemovesItsStderrCaptureWhenKilled pins the trap on the
// temporary files that hold gc's stderr. The order runner ends an exec order
// that outlives its timeout with a signal to the order's process group, which
// can land while gc runs and a capture file exists. The script must remove the
// file on its way out, not leave one in TMPDIR per killed run.
func TestCrossRigDepsRemovesItsStderrCaptureWhenKilled(t *testing.T) {
	for _, tc := range []struct{ name, call string }{
		{"during the query", `bd\ query\ status=closed*`},
		{"during the batched read", `bd\ dep\ list\ ga-a\ ga-b*`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The call under test says on fd 3 that it runs, then waits for
			// the signal.
			binDir, _ := fakeGCBin(t, `case "$*" in
`+tc.call+`)
    printf 'running\n' >&3
    exec sleep 600
    ;;
bd\ query\ status=closed*) printf '[{"id":"ga-a","status":"closed"},{"id":"ga-b","status":"closed"}]\n' ;;
rig\ list*) printf '{"rigs":[]}\n' ;;
esac
exit 0
`)
			tmpDir := t.TempDir()
			running, runningW, err := os.Pipe()
			if err != nil {
				t.Fatalf("pipe: %v", err)
			}
			defer running.Close() //nolint:errcheck // test cleanup
			cmd := exec.Command("bash", crossRigDepsScriptPath)
			cmd.Env = packScriptEnv(binDir, crossRigDepsEnvKeys, []string{"TMPDIR=" + tmpDir})
			cmd.ExtraFiles = []*os.File{runningW}
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			var out bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &out
			startErr := cmd.Start()
			_ = runningW.Close()
			if startErr != nil {
				t.Fatalf("start cross-rig-deps.sh: %v", startErr)
			}
			pgid := cmd.Process.Pid
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()
			// stop kills the group, waits for the script, and fails the test.
			stop := func(why string) {
				t.Helper()
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
				<-exited
				t.Fatalf("%s\noutput:\n%s", why, out.String())
			}

			// A safety deadline only: the read returns as soon as gc runs,
			// or at EOF when the script ends without reaching it.
			if err := running.SetReadDeadline(time.Now().Add(5 * time.Minute)); err != nil {
				stop(fmt.Sprintf("set read deadline: %v", err))
			}
			if _, err := bufio.NewReader(running).ReadString('\n'); err != nil {
				stop(fmt.Sprintf("the gc call under test never ran: %v", err))
			}
			if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
				stop(fmt.Sprintf("signal the script's process group: %v", err))
			}
			select {
			case waitErr := <-exited:
				if waitErr == nil {
					t.Fatalf("the signaled script exited 0, want it ended by the signal\noutput:\n%s", out.String())
				}
			case <-time.After(5 * time.Minute):
				stop("the script did not end within 5m of SIGTERM")
			}
			entries, err := os.ReadDir(tmpDir)
			if err != nil {
				t.Fatalf("read TMPDIR: %v", err)
			}
			if len(entries) != 0 {
				var left []string
				for _, entry := range entries {
					left = append(left, entry.Name())
				}
				t.Fatalf("killed %s, the script left %q in TMPDIR, want its stderr capture removed", tc.name, left)
			}
		})
	}
}
