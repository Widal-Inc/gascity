package scripts_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The split unit run of a fork (.github/workflows/fork-unit.yml and
// .github/scripts/fork-unit.py). A fork has no runner that can hold the
// unit lane of bazel.yml; this run covers the same tests on GitHub's hosted
// runners in parts, and a last job fails when a test fell out of the parts.

const (
	forkUnitWorkflow = ".github/workflows/fork-unit.yml"
	forkUnitScript   = ".github/scripts/fork-unit.py"
	forkUnitSeconds  = ".github/scripts/fork-unit-seconds.txt"
	// forkUnitCondition is every job's `if` (the last job's after always()):
	// only in a fork, and only while nobody named a runner of their own, so
	// that one variable decides between this file and bazel.yml's unit lane.
	forkUnitCondition = "github.repository_owner_id != '255961667' && vars.FORK_HEAVY_RUNNER == ''"
)

type forkUnitStep struct {
	Name            string            `yaml:"name"`
	ID              string            `yaml:"id"`
	If              string            `yaml:"if"`
	Uses            string            `yaml:"uses"`
	Run             string            `yaml:"run"`
	ContinueOnError any               `yaml:"continue-on-error"`
	With            map[string]string `yaml:"with"`
	Env             map[string]string `yaml:"env"`
}

type forkUnitJob struct {
	Name        string         `yaml:"name"`
	If          string         `yaml:"if"`
	Needs       any            `yaml:"needs"`
	RunsOn      string         `yaml:"runs-on"`
	Permissions map[string]any `yaml:"permissions"`
	Steps       []forkUnitStep `yaml:"steps"`
}

type forkUnitFile struct {
	Name        string                 `yaml:"name"`
	On          map[string]any         `yaml:"on"`
	Permissions map[string]string      `yaml:"permissions"`
	Concurrency map[string]any         `yaml:"concurrency"`
	Jobs        map[string]forkUnitJob `yaml:"jobs"`
}

// forkUnitNeeds reports whether a job's `needs` (a name or a list of names)
// holds the job.
func forkUnitNeeds(needs any, job string) bool {
	if name, ok := needs.(string); ok {
		return name == job
	}
	list, _ := needs.([]any)
	return slices.Contains(list, any(job))
}

func readForkUnitWorkflow(t *testing.T) forkUnitFile {
	t.Helper()
	var wf forkUnitFile
	if err := yaml.Unmarshal([]byte(readFile(t, repoRoot(t), forkUnitWorkflow)), &wf); err != nil {
		t.Fatalf("parse %s: %v", forkUnitWorkflow, err)
	}
	return wf
}

// TestForkUnitWorkflowShape pins what makes the run safe and complete: it
// starts on pull requests only (GitHub starts a workflow by hand only when
// the file is on the default branch, and a fork's release lines are not),
// reads and nothing else, runs only where the repository variable leaves it
// to, and ends in a job that always runs and waits for every other job.
func TestForkUnitWorkflowShape(t *testing.T) {
	wf := readForkUnitWorkflow(t)

	if !reflect.DeepEqual(wf.Permissions, map[string]string{"contents": "read"}) {
		t.Errorf("permissions = %v, want contents: read and nothing else", wf.Permissions)
	}
	pr, ok := wf.On["pull_request"].(map[string]any)
	if len(wf.On) != 1 || !ok {
		t.Fatalf("on = %v, want pull_request only (no workflow_dispatch: it needs the file on the default branch)", wf.On)
	}
	for _, key := range []string{"branches", "branches-ignore", "paths", "paths-ignore"} {
		if _, filtered := pr[key]; filtered {
			t.Errorf("pull_request has a %s filter; the run covers every pull request", key)
		}
	}
	if wf.Concurrency["cancel-in-progress"] != true || !strings.Contains(fmt.Sprint(wf.Concurrency["group"]), "github.event.pull_request.number") {
		t.Errorf("concurrency = %v, want one group per pull request that cancels the older run", wf.Concurrency)
	}

	pinned := regexp.MustCompile(`^[^@]+@[0-9a-f]{40}( |$)`)
	for id, job := range wf.Jobs {
		want := "${{ " + forkUnitCondition + " }}"
		if id == "all" {
			want = "${{ always() && " + forkUnitCondition + " }}"
		}
		if job.If != want {
			t.Errorf("job %s: if = %q, want %q", id, job.If, want)
		}
		if job.RunsOn != "ubuntu-24.04" {
			t.Errorf("job %s: runs-on = %q, want ubuntu-24.04 (a fork has no Blacksmith)", id, job.RunsOn)
		}
		if len(job.Permissions) != 0 {
			t.Errorf("job %s: permissions %v; the workflow's read-only grant is all it gets", id, job.Permissions)
		}
		// Every part waits for the first job and merges onto the commit that
		// job fixed, so that all parts test one tree. The first job resolves
		// that commit itself.
		wantBase := "${{ needs.plan.outputs.base-sha }}"
		if id == "plan" {
			wantBase = "${{ steps.base.outputs.base-sha }}"
		} else if !forkUnitNeeds(job.Needs, "plan") {
			t.Errorf("job %s: needs %v, want plan among them", id, job.Needs)
		}
		for _, step := range job.Steps {
			if step.Uses == freshMergeUses && step.With["base-sha"] != wantBase {
				t.Errorf("job %s: fresh-merge takes base-sha %q, want %q", id, step.With["base-sha"], wantBase)
			}
		}
		for i, step := range job.Steps {
			if step.Uses != "" && !strings.HasPrefix(step.Uses, "./") && !pinned.MatchString(step.Uses) {
				t.Errorf("job %s: step %q uses %q, which is not pinned by its commit", id, step.Name, step.Uses)
			}
			if strings.HasPrefix(step.Uses, "actions/setup-go@") {
				if i+1 >= len(job.Steps) || job.Steps[i+1].Uses != goModDownloadActionRef {
					t.Errorf("job %s: the step after actions/setup-go must be %s", id, goModDownloadActionRef)
				}
			}
			if step.Uses == "actions/checkout@de0fac2e4500dabe0009e67214ff5f5447ce83dd # v6" {
				if step.With["fetch-depth"] != "0" || step.With["persist-credentials"] != "false" {
					t.Errorf("job %s: checkout must have full history and no credentials: %v", id, step.With)
				}
				if i+1 >= len(job.Steps) || job.Steps[i+1].Uses != freshMergeUses {
					t.Errorf("job %s: the checkout must be followed by %s, so every part tests one tree", id, freshMergeUses)
				}
			}
			for _, banned := range []string{"make ", "flaky_test_attempts", "${{"} {
				if strings.Contains(step.Run, banned) {
					t.Errorf("job %s: step %q runs text with %q (make targets, Bazel's own retry, and expressions in a script are not allowed)", id, step.Name, banned)
				}
			}
		}
	}

	// Every part of the run is a job the last one waits for.
	all := wf.Jobs["all"]
	needs, _ := all.Needs.([]any)
	var got []string
	for _, n := range needs {
		got = append(got, fmt.Sprint(n))
	}
	var want []string
	for id := range wf.Jobs {
		if id != "all" {
			want = append(want, id)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the last job needs %v, want every other job %v", got, want)
	}
	if all.Name != "fork unit (all parts)" {
		t.Errorf("the last job is named %q", all.Name)
	}
	last := all.Steps[len(all.Steps)-1]
	if !strings.Contains(last.Run, "fork-unit.py verify") || last.Env["NEEDS"] != "${{ toJSON(needs) }}" {
		t.Errorf("the last step must run `fork-unit.py verify` with the result of every job in NEEDS: %+v", last)
	}

	// Every part hands what it ran to the last job, even when it failed.
	for _, id := range []string{"sims", "metrics", "web", "gc", "packages"} {
		var uploads int
		for _, step := range wf.Jobs[id].Steps {
			if strings.HasPrefix(step.Uses, "actions/upload-artifact@") && strings.HasPrefix(step.With["name"], "fork-unit-ran-") {
				uploads++
				if step.If != "${{ always() }}" {
					t.Errorf("job %s: the record is uploaded only if %q", id, step.If)
				}
			}
		}
		if uploads != 1 {
			t.Errorf("job %s uploads %d records, want 1", id, uploads)
		}
	}

	// The Dolt version is the repository's pin, installed by the shared script.
	if !strings.Contains(readFile(t, repoRoot(t), forkUnitWorkflow), `.github/scripts/install-dolt-archive.sh "$DOLT_VERSION"`) {
		t.Error("the Go jobs must install Dolt with .github/scripts/install-dolt-archive.sh from the pinned DOLT_VERSION")
	}
}

// TestForkUnitAndTheUnitLaneNeverBothRun holds the condition of fork-unit.yml
// against the one with which bazel.yml's Lanes step drops the unit lane: for a
// pull request, whoever owns the repository and whether or not it names a
// runner of its own, exactly one of the two runs the unit tests. Neither is
// left running nothing (the closing check would pass without them), and
// neither runs twice.
func TestForkUnitAndTheUnitLaneNeverBothRun(t *testing.T) {
	step := multiLaneRBEStep(t, readMultiLaneWorkflow(t), "lanes")
	plan := readForkUnitWorkflow(t).Jobs["plan"]
	for _, c := range []struct{ name, owner, heavy string }{
		{"upstream", gastownhallOwnerID, ""},
		{"upstream, variable set", gastownhallOwnerID, "self-hosted-linux"},
		{"fork", "31337", ""},
		{"fork, runner named", "31337", "self-hosted-linux"},
		{"fork, hosted runner named", "31337", "ubuntu-24.04"},
	} {
		forkUnitRuns := evalGHIf(t, plan.If, map[string]string{
			"github.repository_owner_id": c.owner,
			"vars.FORK_HEAVY_RUNNER":     c.heavy,
		})
		for _, mode := range multiLaneModes {
			raw, out, err := multiLaneLanesFrom(t, step.Run, map[string]string{
				"EVENT": "pull_request", "MODE": mode, "FRESH": "false", "SPLIT_STRICT_PATHS": "false",
				"OWNER_ID": c.owner, "FORK_HEAVY_RUNNER": c.heavy,
			})
			if err != nil {
				t.Fatalf("%s, mode %s: Lanes step failed: %v\n%s", c.name, mode, err, out)
			}
			unitLaneRuns := strings.Contains(raw, `"lane":"unit"`)
			if forkUnitRuns == unitLaneRuns {
				t.Errorf("%s, mode %s: fork-unit.yml runs %v and bazel.yml's unit lane runs %v, want exactly one of them", c.name, mode, forkUnitRuns, unitLaneRuns)
			}
		}
	}
}

// TestForkUnitScriptKeepsItsBazelOptions pins what the old lane learned: every
// `bazel test` has the long --test_timeout (the check that all Go files are
// formatted took 164 to 287 seconds on these machines, and Bazel stops a
// medium test at 300 without a verdict), and the retry is the script's own.
func TestForkUnitScriptKeepsItsBazelOptions(t *testing.T) {
	script := readFile(t, repoRoot(t), forkUnitScript)
	if !strings.Contains(script, `"--test_timeout=180,900,2700,10800"`) {
		t.Error("the script's bazel test options lack --test_timeout=180,900,2700,10800")
	}
	if strings.Contains(script, "flaky_test_attempts") {
		t.Error("the script uses Bazel's --flaky_test_attempts, which TestBazelNoFlakyTestRetries forbids")
	}
	if strings.Contains(script, "head -n") {
		t.Error("the script pipes into head, which can end a pipefail step with exit 141")
	}
	if !strings.Contains(script, `"-test.run=^(`) {
		t.Error("the test program of cmd/gc needs its options as -test.run=... (with the equals sign)")
	}
}

func runForkUnit(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := testCommand("python3", append([]string{"-I", filepath.Join(repoRoot(t), forkUnitScript)}, args...)...)
	cmd.Env = append(os.Environ(), append([]string{"PYTHONDONTWRITEBYTECODE=1"}, env...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func writeForkUnitJSON(t *testing.T, path string, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, string(data))
}

func readForkUnitPlan(t *testing.T, path string) map[string]any {
	t.Helper()
	var plan map[string]any
	if err := json.Unmarshal([]byte(readFile(t, filepath.Dir(path), filepath.Base(path))), &plan); err != nil {
		t.Fatal(err)
	}
	return plan
}

// TestForkUnitPlan: the first job's classification of the Bazel test targets
// and its spreading of the Go packages over the machines.
func TestForkUnitPlan(t *testing.T) {
	dir := t.TempDir()
	const module = "example.test/gascity"
	query := strings.Join([]string{
		"go_test rule //cmd/gc:gc_test",
		"go_test rule //cmd/gc:gc_sim_corpus_floored_0_test",
		"go_test rule //cmd/gc:gc_sim_exec_test",
		"go_test rule //cmd/gc:gc_productmetrics_testhook_test",
		"go_test rule //internal/slow:slow_test",
		"go_test rule //internal/quick:quick_test",
		"go_test rule //internal/quick:quick_extra_test",
		"go_test rule //cmd/openapi-breaking:openapi-breaking_test",
		"sh_test rule //scripts:check_gomod_replace_test",
		"go_test rule //scripts/testdata/env:env_test",
		"go_test rule //:go_format_test",
		"sh_test rule //tools/darwincheck:darwin_check_test",
		"",
	}, "\n")
	packages := strings.Join([]string{
		module + "/cmd/gc", module + "/internal/slow", module + "/internal/quick", module + "/cmd/openapi-breaking",
		module + "/internal/a", module + "/internal/b", module + "/internal/c", module + "/internal/d",
	}, "\n")
	writeTestFile(t, filepath.Join(dir, "query.txt"), query)
	writeTestFile(t, filepath.Join(dir, "packages.txt"), packages)
	writeTestFile(t, filepath.Join(dir, "seconds.txt"), "# comment\ninternal/slow 40\ninternal/quick 10\ninternal/a 10\n")

	out, err := runForkUnit(t, nil, "plan",
		"--query", filepath.Join(dir, "query.txt"), "--packages", filepath.Join(dir, "packages.txt"),
		"--seconds", filepath.Join(dir, "seconds.txt"), "--module", module,
		"--base-sha", strings.Repeat("a", 40), "--out", filepath.Join(dir, "plan.json"))
	if err != nil {
		t.Fatalf("plan: %v\n%s", err, out)
	}
	plan := readForkUnitPlan(t, filepath.Join(dir, "plan.json"))
	expected := plan["expected"].(map[string]any)
	jobs := plan["jobs"].(map[string]any)

	// The macOS check is in the query and in no job and not in what the last
	// job expects; the plan names it, with its reason, as left out.
	const leftOut = "//tools/darwincheck:darwin_check_test"
	for _, list := range [][]any{
		expected["bazel"].([]any), expected["covered_by_go"].([]any),
		jobs["sims"].([]any), jobs["metrics"].([]any), jobs["web"].([]any),
	} {
		if slices.Contains(list, any(leftOut)) {
			t.Errorf("%s is in a list of the plan: %v", leftOut, list)
		}
	}
	if reason, _ := plan["left_out"].(map[string]any)[leftOut].(string); reason == "" {
		t.Errorf("the plan does not record %s as left out with a reason: %v", leftOut, plan["left_out"])
	}
	if !strings.Contains(out, "left out on purpose: "+leftOut) {
		t.Errorf("the plan's summary does not name the check that is left out:\n%s", out)
	}

	// cmd/gc has its own jobs; every other package with a test is in exactly one group.
	wantPackages := []any{"cmd/openapi-breaking", "internal/a", "internal/b", "internal/c", "internal/d", "internal/quick", "internal/slow"}
	if !reflect.DeepEqual(expected["packages"], wantPackages) {
		t.Errorf("expected packages = %v, want %v", expected["packages"], wantPackages)
	}
	var grouped []string
	for _, g := range jobs["package_groups"].([]any) {
		for _, p := range g.([]any) {
			grouped = append(grouped, p.(string))
		}
	}
	slices.Sort(grouped)
	if len(grouped) != len(wantPackages) || len(jobs["package_groups"].([]any)) != 4 {
		t.Errorf("package groups %v do not hold each of %v once in 4 groups", jobs["package_groups"], wantPackages)
	}
	if slow := jobs["package_groups"].([]any)[0].([]any); len(slow) != 1 || slow[0] != "internal/slow" {
		t.Errorf("the slowest package must start a group of its own: %v", jobs["package_groups"])
	}

	// A package's own test rule is covered by go test of the package (and
	// the OpenAPI check also stays in Bazel, where it gets its base
	// document); a package that is not in the go list, a rule of another
	// name, and every non-Go rule go to the job of web pages and tools.
	if want := []any{"//cmd/gc:gc_test", "//cmd/openapi-breaking:openapi-breaking_test", "//internal/quick:quick_test", "//internal/slow:slow_test"}; !reflect.DeepEqual(expected["covered_by_go"], want) {
		t.Errorf("covered by go test = %v, want %v", expected["covered_by_go"], want)
	}
	for key, want := range map[string][]any{
		"sims":    {"//cmd/gc:gc_sim_corpus_floored_0_test", "//cmd/gc:gc_sim_exec_test"},
		"metrics": {"//cmd/gc:gc_productmetrics_testhook_test"},
		"web": {
			"//:go_format_test", "//cmd/openapi-breaking:openapi-breaking_test", "//internal/quick:quick_extra_test",
			"//scripts/testdata/env:env_test", "//scripts:check_gomod_replace_test",
		},
	} {
		if !reflect.DeepEqual(jobs[key], want) {
			t.Errorf("jobs[%s] = %v, want %v", key, jobs[key], want)
		}
	}
	wantBazel := []any{}
	for _, key := range []string{"sims", "metrics", "web"} {
		wantBazel = append(wantBazel, jobs[key].([]any)...)
	}
	gotBazel := slices.Clone(expected["bazel"].([]any))
	slices.SortFunc(wantBazel, func(a, b any) int { return strings.Compare(a.(string), b.(string)) })
	if !reflect.DeepEqual(gotBazel, wantBazel) {
		t.Errorf("expected Bazel targets = %v, want %v", gotBazel, wantBazel)
	}

	// No test rule for cmd/gc, or no test target at all, is no plan.
	writeTestFile(t, filepath.Join(dir, "query-nogc.txt"), "go_test rule //internal/quick:quick_test\nsh_test rule "+leftOut+"\n")
	if out, err := runForkUnit(t, nil, "plan",
		"--query", filepath.Join(dir, "query-nogc.txt"), "--packages", filepath.Join(dir, "packages.txt"),
		"--seconds", filepath.Join(dir, "seconds.txt"), "--module", module,
		"--base-sha", strings.Repeat("a", 40), "--out", filepath.Join(dir, "plan2.json")); err == nil || !strings.Contains(out, "//cmd/gc:gc_test is not among the test targets") {
		t.Errorf("a query without cmd/gc's own test rule made a plan: %v\n%s", err, out)
	}
	// A left-out name that the query does not have is an error: the table
	// must not go stale unseen.
	writeTestFile(t, filepath.Join(dir, "query-stale.txt"), "go_test rule //cmd/gc:gc_test\ngo_test rule //internal/quick:quick_test\n")
	if out, err := runForkUnit(t, nil, "plan",
		"--query", filepath.Join(dir, "query-stale.txt"), "--packages", filepath.Join(dir, "packages.txt"),
		"--seconds", filepath.Join(dir, "seconds.txt"), "--module", module,
		"--base-sha", strings.Repeat("a", 40), "--out", filepath.Join(dir, "plan4.json")); err == nil || !strings.Contains(out, leftOut+" is left out on purpose") || !strings.Contains(out, "is not among the test targets of the query") {
		t.Errorf("a query without the left-out target made a plan: %v\n%s", err, out)
	}
	writeTestFile(t, filepath.Join(dir, "query-empty.txt"), "Loading: 0 packages loaded\n")
	if out, err := runForkUnit(t, nil, "plan",
		"--query", filepath.Join(dir, "query-empty.txt"), "--packages", filepath.Join(dir, "packages.txt"),
		"--seconds", filepath.Join(dir, "seconds.txt"), "--module", module,
		"--base-sha", strings.Repeat("a", 40), "--out", filepath.Join(dir, "plan3.json")); err == nil || !strings.Contains(out, "listed no test targets") {
		t.Errorf("an empty query made a plan: %v\n%s", err, out)
	}
}

// forkUnitRecord is the record a part hands to the last job.
func forkUnitRecord(part, kind string, names []string, extra map[string]any) map[string]any {
	items := map[string]any{}
	for _, n := range names {
		items[n] = map[string]any{"first": "pass", "final": "pass", "retried": false}
	}
	rec := map[string]any{"part": part, "kind": kind, "items": items, "counts": map[string]any{"passed": len(names), "failed": 0, "skipped": 0, "other": 0}, "retried_tests": []any{}}
	for k, v := range extra {
		rec[k] = v
	}
	return rec
}

// TestForkUnitVerify: the last job fails unless every job before it
// succeeded and what ran is exactly what was listed, and it names what is
// missing.
func TestForkUnitVerify(t *testing.T) {
	listed := []any{"TestA", "TestB", "TestC", "TestD"}
	plan := map[string]any{
		"gc_groups": 4,
		"expected": map[string]any{
			"packages": []any{"internal/a", "internal/b"},
			"bazel":    []any{"//x:one", "//x:sim", "//x:two"},
		},
		"jobs": map[string]any{"package_groups": []any{[]any{"internal/a"}, []any{"internal/b"}, []any{}, []any{}}},
	}
	good := func() map[string]map[string]any {
		return map[string]map[string]any{
			"packages-0": forkUnitRecord("packages-0", "packages", []string{"internal/a"}, nil),
			"packages-1": forkUnitRecord("packages-1", "packages", []string{"internal/b"}, nil),
			"packages-2": forkUnitRecord("packages-2", "packages", nil, nil),
			"packages-3": forkUnitRecord("packages-3", "packages", nil, nil),
			"gc-0":       forkUnitRecord("gc-0", "gc", []string{"TestD"}, map[string]any{"listed": listed}),
			"gc-1":       forkUnitRecord("gc-1", "gc", []string{"TestA"}, map[string]any{"listed": listed}),
			"gc-2":       forkUnitRecord("gc-2", "gc", []string{"TestB"}, map[string]any{"listed": listed}),
			"gc-3":       forkUnitRecord("gc-3", "gc", []string{"TestC"}, map[string]any{"listed": listed}),
			"sims":       forkUnitRecord("sims", "bazel", []string{"//x:sim"}, nil),
			"metrics":    forkUnitRecord("metrics", "bazel", nil, nil),
			"web":        forkUnitRecord("web", "bazel", []string{"//x:one", "//x:two"}, nil),
		}
	}
	allSuccess := func(skip ...string) string {
		needs := map[string]any{}
		for _, job := range []string{"plan", "lintgc", "lintrest", "sims", "metrics", "web", "gc", "packages"} {
			needs[job] = map[string]any{"result": "success"}
		}
		for _, job := range skip {
			needs[job] = map[string]any{"result": "skipped"}
		}
		data, _ := json.Marshal(needs)
		return "NEEDS=" + string(data)
	}
	write := func(t *testing.T, records map[string]map[string]any) (string, string) {
		dir := t.TempDir()
		writeForkUnitJSON(t, filepath.Join(dir, "plan", "plan.json"), plan)
		for part, rec := range records {
			writeForkUnitJSON(t, filepath.Join(dir, "ran", part+".json"), rec)
		}
		return filepath.Join(dir, "plan", "plan.json"), filepath.Join(dir, "ran")
	}

	t.Run("everything ran", func(t *testing.T) {
		planPath, ran := write(t, good())
		if out, err := runForkUnit(t, []string{allSuccess()}, "verify", "--plan", planPath, "--ran", ran); err != nil {
			t.Fatalf("verify failed on a complete run: %v\n%s", err, out)
		}
	})

	for _, c := range []struct {
		name   string
		mutate func(map[string]map[string]any)
		needs  string
		want   []string
	}{
		{"a Bazel target is out of the lists", func(r map[string]map[string]any) {
			delete(r["web"]["items"].(map[string]any), "//x:two")
		}, allSuccess(), []string{"Bazel target //x:two did not run"}},
		{"a package ran nowhere", func(r map[string]map[string]any) {
			r["packages-1"] = forkUnitRecord("packages-1", "packages", nil, nil)
		}, allSuccess(), []string{"package internal/b did not run"}},
		{"a test of cmd/gc ran twice", func(r map[string]map[string]any) {
			r["gc-3"]["items"].(map[string]any)["TestA"] = map[string]any{"first": "pass", "final": "pass", "retried": false}
		}, allSuccess(), []string{"cmd/gc test TestA ran 2 times: gc-1, gc-3"}},
		{"a test of cmd/gc is not in the test program's list", func(r map[string]map[string]any) {
			r["gc-3"]["items"].(map[string]any)["TestExtra"] = map[string]any{"first": "pass", "final": "pass", "retried": false}
		}, allSuccess(), []string{"cmd/gc test TestExtra ran, but is not in the list"}},
		{"a group of cmd/gc left no record", func(r map[string]map[string]any) {
			delete(r, "gc-2")
		}, allSuccess(), []string{"gc-2 left no record", "cmd/gc test TestB did not run"}},
		{"a result that is not a pass", func(r map[string]map[string]any) {
			r["sims"]["items"].(map[string]any)["//x:sim"] = map[string]any{"first": "failed", "final": "failed", "retried": false}
		}, allSuccess(), []string{"sims: //x:sim ended failed"}},
		{"a job was skipped", nil, allSuccess("lintgc"), []string{"job lintgc skipped"}},
		{"the groups disagree on the test list", func(r map[string]map[string]any) {
			r["gc-3"]["listed"] = []any{"TestA", "TestB", "TestC"}
		}, allSuccess(), []string{"disagree on the tests"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			records := good()
			if c.mutate != nil {
				c.mutate(records)
			}
			planPath, ran := write(t, records)
			out, err := runForkUnit(t, []string{c.needs}, "verify", "--plan", planPath, "--ran", ran)
			if err == nil {
				t.Fatalf("verify passed:\n%s", out)
			}
			for _, want := range c.want {
				if !strings.Contains(out, want) {
					t.Errorf("verify does not say %q:\n%s", want, out)
				}
			}
		})
	}

	t.Run("no plan", func(t *testing.T) {
		_, ran := write(t, good())
		out, err := runForkUnit(t, []string{allSuccess()}, "verify", "--plan", filepath.Join(t.TempDir(), "plan.json"), "--ran", ran)
		if err == nil || !strings.Contains(out, "there is no plan") {
			t.Errorf("verify without a plan: %v\n%s", err, out)
		}
	})
}

// fakeBazel writes a bazel that records the build events a run would, so
// the retry rules run without Bazel: //x:flaky fails unless run one test at a
// time, //x:slow runs into its time limit unless run one test at a time,
// //x:hang always does, //x:broken always fails, //x:nobuild does not build,
// //x:silent says nothing.
func fakeBazel(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "bazel"), `#!/bin/bash
bep=""; retry=0; targets=(); after=0
for a in "$@"; do
  case "$a" in
    --build_event_json_file=*) bep="${a#*=}" ;;
    --local_test_jobs=1) retry=1 ;;
    --) after=1 ;;
    *) [ "$after" = 1 ] && targets+=("$a") ;;
  esac
done
echo "$*" >> "$FAKE_BAZEL_LOG"
rc=0
: > "$bep"
for t in "${targets[@]}"; do
  status=PASSED
  case "$t" in
    //x:flaky) if [ "$retry" = 0 ]; then status=FAILED; rc=3; fi ;;
    //x:slow) if [ "$retry" = 0 ]; then status=TIMEOUT; rc=3; fi ;;
    //x:hang) status=TIMEOUT; rc=3 ;;
    //x:broken) status=FAILED; rc=3 ;;
    //x:nobuild) status=FAILED_TO_BUILD; rc=1 ;;
    //x:silent) continue ;;
  esac
  echo "{\"id\":{\"testSummary\":{\"label\":\"$t\"}},\"testSummary\":{\"overallStatus\":\"$status\"}}" >> "$bep"
done
exit $rc
`)
	if err := os.Chmod(filepath.Join(dir, "bazel"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestForkUnitRunBazelRetriesFailedTestsOnly: a failed target, and one that
// ran into its time limit, gets one second try, alone; a target that did not
// build, or any failure beside one, never does; a target that says nothing is
// missing.
func TestForkUnitRunBazelRetriesFailedTestsOnly(t *testing.T) {
	bin := fakeBazel(t)
	for _, c := range []struct {
		name    string
		targets []string
		retried []string
		ok      bool
		want    map[string]string // target -> final
	}{
		{"a flaky target passes on its second try", []string{"//x:ok", "//x:flaky"}, []string{"//x:flaky"}, true, map[string]string{"//x:ok": "pass", "//x:flaky": "pass"}},
		{"a target that fails twice stays red", []string{"//x:ok", "//x:broken"}, []string{"//x:broken"}, false, map[string]string{"//x:ok": "pass", "//x:broken": "failed"}},
		// A target over its time limit is tried once more alone, like a failed one.
		{"a target over its time limit passes on its second try", []string{"//x:ok", "//x:slow"}, []string{"//x:slow"}, true, map[string]string{"//x:ok": "pass", "//x:slow": "pass"}},
		{"a target over its time limit twice stays red", []string{"//x:ok", "//x:hang"}, []string{"//x:hang"}, false, map[string]string{"//x:ok": "pass", "//x:hang": "timeout"}},
		{"nothing is retried beside a target that did not build", []string{"//x:flaky", "//x:nobuild"}, nil, false, map[string]string{"//x:flaky": "failed", "//x:nobuild": "failed_to_build"}},
		{"a target without a result is missing", []string{"//x:ok", "//x:silent"}, nil, false, map[string]string{"//x:ok": "pass"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			log := filepath.Join(dir, "bazel.log")
			writeForkUnitJSON(t, filepath.Join(dir, "plan.json"), map[string]any{"jobs": map[string]any{"web": c.targets}})
			out, err := runForkUnit(t, []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "FAKE_BAZEL_LOG=" + log},
				"run-bazel", "--plan", filepath.Join(dir, "plan.json"), "--key", "web", "--part", "web", "--scratch", dir, "--out", filepath.Join(dir, "web.json"))
			if (err == nil) != c.ok {
				t.Fatalf("run-bazel: err %v, want ok=%v\n%s", err, c.ok, out)
			}
			var rec struct {
				Items map[string]struct {
					First, Final string
					Retried      bool
				} `json:"items"`
			}
			if err := json.Unmarshal([]byte(readFile(t, dir, "web.json")), &rec); err != nil {
				t.Fatal(err)
			}
			var retried []string
			for target, want := range c.want {
				got, ok := rec.Items[target]
				if !ok || got.Final != want {
					t.Errorf("%s: record %+v, want final %s", target, got, want)
				}
			}
			for target, item := range rec.Items {
				if item.Retried {
					retried = append(retried, target)
				}
			}
			if !slices.Equal(retried, c.retried) {
				t.Errorf("retried %v, want %v", retried, c.retried)
			}
			calls := readFile(t, dir, "bazel.log")
			for _, line := range strings.Split(strings.TrimSpace(calls), "\n") {
				if !strings.Contains(line, "--test_timeout=180,900,2700,10800") || !strings.Contains(line, "--keep_going") {
					t.Errorf("a bazel call lacks the lane's options: %s", line)
				}
			}
			if c.retried != nil && !strings.Contains(out, ", second try alone") {
				t.Errorf("both results are not printed:\n%s", out)
			}
		})
	}
}

// fakeTestProgram writes a stand-in for cmd/gc's compiled test program:
// `-test.list .` lists its tests; `-test.run=^(a|b)$` runs them: TestFlaky
// fails the first time, TestBroken always, TestSkipped skips.
func fakeTestProgram(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "gc.test")
	writeTestFile(t, path, `#!/bin/bash
if [ "$1" = "-test.list" ]; then
  printf '%s\n' TestBroken TestFlaky TestOk TestSkipped TestZed ExampleDoc
  exit 0
fi
case "$1" in -test.run=*) ;; *) echo "the option must be -test.run=...: $*" >&2; exit 2 ;; esac
expr="${1#-test.run=^(}"; expr="${expr%)\$}"
rc=0
IFS='|' read -r -a names <<<"$expr"
for n in "${names[@]}"; do
  n="${n//\\/}"
  echo "=== RUN   $n"
  case "$n" in
    TestBroken) echo "--- FAIL: $n (0.00s)"; rc=1 ;;
    TestFlaky) if [ -e "$FLAKY_MARKER" ]; then echo "--- PASS: $n (0.00s)"; else : > "$FLAKY_MARKER"; echo "--- FAIL: $n (0.00s)"; rc=1; fi ;;
    TestSkipped) echo "    x_test.go:3: not on this machine"; echo "--- SKIP: $n (0.00s)" ;;
    *) echo "--- PASS: $n (0.00s)" ;;
  esac
done
exit $rc
`)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestForkUnitRunGC: a group runs every fourth name of the sorted list the
// test program prints, a failed test gets one second try alone, and the
// record keeps both results.
func TestForkUnitRunGC(t *testing.T) {
	dir := t.TempDir()
	bin := fakeTestProgram(t, dir)
	writeForkUnitJSON(t, filepath.Join(dir, "plan.json"), map[string]any{"gc_groups": 4})
	run := func(group int) (map[string]any, string, error) {
		part := fmt.Sprintf("gc-%d", group)
		out, err := runForkUnit(t, []string{"FLAKY_MARKER=" + filepath.Join(dir, "marker")},
			"run-gc", "--plan", filepath.Join(dir, "plan.json"), "--binary", bin, "--workdir", dir,
			"--group", fmt.Sprint(group), "--part", part, "--scratch", dir, "--out", filepath.Join(dir, part+".json"))
		var rec map[string]any
		if data, readErr := os.ReadFile(filepath.Join(dir, part+".json")); readErr == nil {
			if jsonErr := json.Unmarshal(data, &rec); jsonErr != nil {
				t.Fatal(jsonErr)
			}
		}
		return rec, out, err
	}
	// Sorted: ExampleDoc TestBroken TestFlaky TestOk TestSkipped TestZed, so
	// group 1 has ExampleDoc and TestSkipped (numbers 1 and 5), group 2
	// TestBroken and TestZed, group 3 TestFlaky, group 0 TestOk.
	want := map[int][]string{0: {"TestOk"}, 1: {"ExampleDoc", "TestSkipped"}, 2: {"TestBroken", "TestZed"}, 3: {"TestFlaky"}}
	for group := 0; group < 4; group++ {
		rec, out, err := run(group)
		items, _ := rec["items"].(map[string]any)
		var got []string
		for name := range items {
			got = append(got, name)
		}
		slices.Sort(got)
		if !slices.Equal(got, want[group]) {
			t.Errorf("group %d ran %v, want %v\n%s", group, got, want[group], out)
		}
		if listed, _ := rec["listed"].([]any); len(listed) != 6 {
			t.Errorf("group %d lists %v, want the six names of the test program", group, listed)
		}
		switch group {
		case 2: // TestBroken fails twice
			if err == nil {
				t.Errorf("group 2 passed with a test that always fails:\n%s", out)
			}
		default:
			if err != nil {
				t.Errorf("group %d failed: %v\n%s", group, err, out)
			}
		}
		if group == 3 {
			flaky := items["TestFlaky"].(map[string]any)
			if flaky["first"] != "fail" || flaky["final"] != "pass" || flaky["retried"] != true {
				t.Errorf("TestFlaky record %v, want first fail, final pass, retried", flaky)
			}
			if !strings.Contains(out, "TestFlaky: first try fail, second try alone pass") {
				t.Errorf("both results are not printed:\n%s", out)
			}
		}
		if group == 1 && !strings.Contains(out, "not on this machine") {
			t.Errorf("the skip reason is not reported:\n%s", out)
		}
	}
}

// fakeGoToolchain writes a `go` that prints what `go test -json` would for
// the package a case names by its directory, so run-packages runs without
// the real toolchain. The calls are logged. A rerun of one test (-run) is the
// only difference between a package's first and second try.
func fakeGoToolchain(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "go"), `#!/bin/bash
echo "$*" >> "$FAKE_GO_LOG"
retry=0; pkgs=()
for a in "$@"; do
  case "$a" in
    -run) retry=1 ;;
    ./*) pkgs+=("${a#./}") ;;
  esac
done
ev() { printf '{"Action":"%s","Package":"example.com/m/%s"%s}\n' "$2" "$1" "$3"; }
t() { ev "$1" "$3" ",\"Test\":\"$2\""; }
for p in "${pkgs[@]}"; do
  case "$p" in
    ok) t $p TestOk run; t $p TestOk pass; ev $p pass "" ;;
    flaky) t $p TestF run
      if [ "$retry" = 0 ]; then t $p TestF fail; ev $p fail ""; else t $p TestF pass; ev $p pass ""; fi ;;
    broken) t $p TestB run; t $p TestB fail; ev $p fail "" ;;
    guard) t $p TestG run
      if [ "$retry" = 0 ]; then t $p TestG fail; ev $p fail ""; else t $p TestG pass; ev $p fail ""; fi ;;
    skipretry) t $p TestS run
      if [ "$retry" = 0 ]; then t $p TestS fail; ev $p fail ""; else t $p TestS skip; ev $p pass ""; fi ;;
    nobuild) ev $p output ',"Output":"build failed\n"'; ev $p fail "" ;;
    crash) t $p TestC run; ev $p output ',"Output":"panic: boom\n"'; ev $p fail "" ;;
    timeout) t $p TestC run; ev $p output ',"Output":"panic: test timed out after 1s\n"'; ev $p output ',"Output":"goroutine 1 [running]:\n"'; ev $p fail "" ;;
    guardpkg) t $p TestG run; t $p TestG pass
      ev $p output ',"Output":"session field guard: wrote an unregistered key\n"'; ev $p fail "" ;;
    flakyguard) t $p TestF run
      if [ "$retry" = 0 ]; then
        t $p TestF fail; ev $p output ',"Output":"no-city guard: a runtime started without a city path\n"'; ev $p fail ""
      else t $p TestF pass; ev $p pass ""; fi ;;
    guardwords) t $p TestW run
      ev $p output ',"Output":"the no-city guard: is a name, not a report\n"'
      ev $p output ',"Output":"  session field guard: indented, so not a report\n"'
      t $p TestW pass; ev $p pass "" ;;
    manyguards) t $p TestM run; t $p TestM pass
      for i in 1 2 3 4 5 6 7 8 9 10 11 12; do ev $p output ",\"Output\":\"no-city guard: report $i\\n\""; done
      ev $p fail "" ;;
    missing) ;;
  esac
done
exit 0
`)
	if err := os.Chmod(filepath.Join(dir, "go"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestForkUnitRunPackagesRetryRules: a failed test of a package that ran to
// its end gets one second try, alone, and only a pass of the test and of the
// package's own result clears it; nothing is retried for a package that did
// not build or was cut short; a package without a result is missing.
func TestForkUnitRunPackagesRetryRules(t *testing.T) {
	bin := fakeGoToolchain(t)
	for _, c := range []struct {
		pkg     string
		ok      bool
		final   string // "" when the package has no item
		retried bool
		says    string // the reason the log must carry
	}{
		{"ok", true, "pass", false, ""},
		{"flaky", true, "pass", true, ""},
		{"broken", false, "fail", true, ""},
		{"guard", false, "fail", true, ""},     // the retried test passes, the package's result does not
		{"skipretry", false, "fail", true, ""}, // a skip on the second try clears nothing
		{"nobuild", false, "fail", false, "== nobuild, end of its output\nbuild failed"},
		{"crash", false, "fail", false, "== crash, from the crash line on\npanic: boom"},
		{"timeout", false, "fail", false, "== timeout, from the crash line on\npanic: test timed out after 1s\ngoroutine 1 [running]:"},
		// A guard's report fails the package whatever else happened in it:
		// the exit status cannot tell it from a failed test.
		{"guardpkg", false, "fail", false, "== guardpkg, guard report\nsession field guard: wrote an unregistered key"},
		{"flakyguard", false, "fail", true, "== flakyguard, guard report\nno-city guard: a runtime started without a city path"},
		// The guards' words in the middle of a line, or indented, are no guard's
		// report: the package stays green.
		{"guardwords", true, "pass", false, ""},
		// At most ten reports of a part are printed, and the log says how many
		// more there were.
		{"manyguards", false, "fail", false, "2 more guard reports not printed (12 in all)"},
		{"missing", false, "", false, ""},
	} {
		t.Run(c.pkg, func(t *testing.T) {
			dir := t.TempDir()
			log := filepath.Join(dir, "go.log")
			writeForkUnitJSON(t, filepath.Join(dir, "plan.json"), map[string]any{
				"module": "example.com/m",
				"jobs":   map[string]any{"package_groups": [][]string{{c.pkg}}},
			})
			out, err := runForkUnit(t, []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "FAKE_GO_LOG=" + log},
				"run-packages", "--plan", filepath.Join(dir, "plan.json"), "--group", "0", "--part", "packages-0", "--scratch", dir, "--out", filepath.Join(dir, "packages-0.json"))
			if (err == nil) != c.ok {
				t.Fatalf("run-packages: err %v, want ok=%v\n%s", err, c.ok, out)
			}
			var rec struct {
				Items map[string]struct {
					First, Final string
					Retried      bool
				} `json:"items"`
			}
			if err := json.Unmarshal([]byte(readFile(t, dir, "packages-0.json")), &rec); err != nil {
				t.Fatal(err)
			}
			item, has := rec.Items[c.pkg]
			if has != (c.final != "") || item.Final != c.final || item.Retried != c.retried {
				t.Errorf("record %+v (present %v), want final %q retried %v\n%s", item, has, c.final, c.retried, out)
			}
			reruns := strings.Count(readFile(t, dir, "go.log"), " -run ")
			if (reruns > 0) != c.retried {
				t.Errorf("%d reruns, want retried=%v", reruns, c.retried)
			}
			if c.retried && !strings.Contains(out, "first try fail, second try alone") {
				t.Errorf("both results are not printed:\n%s", out)
			}
			if !strings.Contains(out, c.says) {
				t.Errorf("the reason %q is not in the log:\n%s", c.says, out)
			}
			if c.pkg == "guardwords" && strings.Contains(out, "guard report") {
				t.Errorf("words of a guard in the middle of a line or indented were taken for a report:\n%s", out)
			}
			if n := strings.Count(out, "== manyguards, guard report"); c.pkg == "manyguards" && n != 10 {
				t.Errorf("%d guard reports printed, want 10:\n%s", n, out)
			}
		})
	}
}

// fakeTestProgramModes writes a test program with four tests (TestA is in
// group 1 of four) whose behavior the case picks in FAKE_MODE: guard (every
// test says PASS, a guard report follows and the program exits 1, as
// cmd/gc's TestMain does for a guard violation), flakyguard (TestA fails and
// passes alone, and the guard report is in the first run), exit (every test
// says PASS and the program exits 1 with a line of its own), retryskip (TestA
// fails, then skips alone), retryexit (TestA fails, then says PASS alone and
// exits 1), crash (TestA panics), timeout (TestA prints a timeout and no
// result), lost (TestA prints no result), ok.
func fakeTestProgramModes(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "gc-modes.test")
	writeTestFile(t, path, `#!/bin/bash
if [ "$1" = "-test.list" ]; then printf '%s\n' TestA TestB TestC TestD; exit 0; fi
case "$1" in -test.run=*) ;; *) echo "the option must be -test.run=...: $*" >&2; exit 2 ;; esac
expr="${1#-test.run=^(}"; expr="${expr%)\$}"
rc=0; first=1
if [ -e "$FAKE_MARKER" ]; then first=0; fi
IFS='|' read -r -a names <<<"$expr"
for n in "${names[@]}"; do
  n="${n//\\/}"
  echo "=== RUN   $n"
  case "$FAKE_MODE:$n" in
    guard:*|exit:*|manyguards:*) echo "--- PASS: $n (0.00s)" ;;
    guardwords:*)
      echo "the no-city guard: is a name, not a report"
      echo "  session field guard: indented, so not a report"
      echo "--- PASS: $n (0.00s)" ;;
    flakyguard:TestA)
      if [ -e "$FAKE_MARKER" ]; then echo "--- PASS: $n (0.00s)"; else : > "$FAKE_MARKER"; echo "--- FAIL: $n (0.00s)"; rc=1; fi ;;
    retryskip:TestA)
      if [ -e "$FAKE_MARKER" ]; then echo "--- SKIP: $n (0.00s)"; else : > "$FAKE_MARKER"; echo "--- FAIL: $n (0.00s)"; rc=1; fi ;;
    retryexit:TestA)
      if [ -e "$FAKE_MARKER" ]; then echo "--- PASS: $n (0.00s)"; rc=1; else : > "$FAKE_MARKER"; echo "--- FAIL: $n (0.00s)"; rc=1; fi ;;
    crash:TestA) echo "panic: boom"; echo "--- FAIL: $n (0.00s)"; rc=2 ;;
    timeout:TestA) echo "panic: test timed out after 1s"; echo "goroutine 1 [running]:"; rc=2 ;;
    lost:TestA) ;;
    *) echo "--- PASS: $n (0.00s)" ;;
  esac
done
# The epilogue of TestMain: the guards print their report after the tests.
case "$FAKE_MODE" in
  guard) echo "no-city guard: a test started a runtime without a city path"; printf '\tat fake.go:12\n'; rc=1 ;;
  flakyguard) if [ "$first" = 1 ]; then echo "session field guard: wrote an unregistered key"; rc=1; fi ;;
  exit) echo "TestMain: a goroutine leaked"; rc=1 ;;
  manyguards) for i in 1 2 3 4 5 6 7 8 9 10 11 12; do echo "no-city guard: report $i"; done; rc=1 ;;
esac
exit $rc
`)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestForkUnitRunGCFailures: a run that only the test program's exit status
// calls red, a failed test that skips or exits nonzero on its second try, a
// crash and a test without a result all fail the group, and a retry runs
// only for a failed test of a run that came to its end.
func TestForkUnitRunGCFailures(t *testing.T) {
	for _, c := range []struct {
		mode    string
		ok      bool
		final   string // "" when the test has no item
		retried bool
		says    string // the reason the log must carry
	}{
		{"ok", true, "pass", false, ""},
		// Every result says PASS, the exit status and the guard's report say otherwise.
		{"guard", false, "pass", false, "== guard report in chunk 0\nno-city guard: a test started a runtime without a city path\n\tat fake.go:12"},
		// A failed test that passes alone does not clear a guard's report in the same chunk.
		{"flakyguard", false, "pass", true, "== guard report in chunk 0\nsession field guard: wrote an unregistered key"},
		{"exit", false, "pass", false, "== end of the output of chunk 0\n"},
		// The guards' words in the middle of a line, or indented, are no
		// guard's report.
		{"guardwords", true, "pass", false, ""},
		// At most ten reports of a part are printed; the rest are counted.
		{"manyguards", false, "pass", false, "2 more guard reports not printed (12 in all)"},
		{"retryskip", false, "fail", true, ""},
		{"retryexit", false, "fail", true, ""},
		{"crash", false, "fail", false, "== why chunk 0 was cut short (from the crash line on)\npanic: boom"},
		{"timeout", false, "", false, "== why chunk 0 was cut short (from the crash line on)\npanic: test timed out after 1s\ngoroutine 1 [running]:"},
		{"lost", false, "", false, ""},
	} {
		t.Run(c.mode, func(t *testing.T) {
			dir := t.TempDir()
			bin := fakeTestProgramModes(t, dir)
			writeForkUnitJSON(t, filepath.Join(dir, "plan.json"), map[string]any{"gc_groups": 4})
			out, err := runForkUnit(t, []string{"FAKE_MODE=" + c.mode, "FAKE_MARKER=" + filepath.Join(dir, "marker")},
				"run-gc", "--plan", filepath.Join(dir, "plan.json"), "--binary", bin, "--workdir", dir,
				"--group", "1", "--part", "gc-1", "--scratch", dir, "--out", filepath.Join(dir, "gc-1.json"))
			if (err == nil) != c.ok {
				t.Fatalf("run-gc: err %v, want ok=%v\n%s", err, c.ok, out)
			}
			var rec struct {
				Items map[string]struct {
					First, Final string
					Retried      bool
				} `json:"items"`
			}
			if err := json.Unmarshal([]byte(readFile(t, dir, "gc-1.json")), &rec); err != nil {
				t.Fatal(err)
			}
			item, has := rec.Items["TestA"]
			if has != (c.final != "") || item.Final != c.final || item.Retried != c.retried {
				t.Errorf("TestA record %+v (present %v), want final %q retried %v\n%s", item, has, c.final, c.retried, out)
			}
			if !strings.Contains(out, c.says) {
				t.Errorf("the reason %q is not in the log:\n%s", c.says, out)
			}
			if c.mode == "exit" && !strings.Contains(out, "exited nonzero, and no test failed") {
				t.Errorf("the run does not say why it failed:\n%s", out)
			}
			if c.mode == "exit" && !strings.Contains(out, "TestMain: a goroutine leaked") {
				t.Errorf("the end of the output is not printed:\n%s", out)
			}
			if c.retried && !strings.Contains(out, "first try fail, second try alone") {
				t.Errorf("both results are not printed:\n%s", out)
			}
			if c.mode == "guardwords" && strings.Contains(out, "guard report") {
				t.Errorf("words of a guard in the middle of a line or indented were taken for a report:\n%s", out)
			}
			if n := strings.Count(out, "== guard report in chunk 0"); c.mode == "manyguards" && n != 10 {
				t.Errorf("%d guard reports printed, want 10:\n%s", n, out)
			}
		})
	}
}

// TestForkUnitGuardWordsMatchTheGuards: fork-unit.py fails a part on the two
// words the guards of internal/session print at the start of a line. This
// reads them from the guards' own files, so that a renamed report cannot
// make the script blind to it.
func TestForkUnitGuardWordsMatchTheGuards(t *testing.T) {
	root := repoRoot(t)
	var want []string
	for _, c := range []struct{ file, pattern string }{
		{"internal/session/fields_guard.go", `fmt\.Fprintf\(w, "([a-z -]+ guard): `},
		{"internal/session/nocity_guard.go", `noCityReport = "([a-z -]+ guard): `},
	} {
		m := regexp.MustCompile(c.pattern).FindStringSubmatch(readFile(t, root, c.file))
		if m == nil {
			t.Fatalf("%s: no guard report matching %s", c.file, c.pattern)
		}
		want = append(want, m[1])
	}
	m := regexp.MustCompile(`GUARD_REPORT = re\.compile\(r"\^\(([^)]*)\): "`).FindStringSubmatch(readFile(t, root, forkUnitScript))
	if m == nil {
		t.Fatal("fork-unit.py has no GUARD_REPORT of the expected shape")
	}
	got := strings.Split(m[1], "|")
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("GUARD_REPORT names %v, the guards print %v", got, want)
	}
}

// TestForkUnitLintsEveryCmdGCPackage: the lint job of cmd/gc builds three
// targets by name (building //cmd/gc/... would also run the simulation
// ranges as build actions and compile the tagged variant), and the job of
// everything else leaves //cmd/gc/... out. A package below cmd/gc would
// therefore be linted by neither: this fails when one appears.
func TestForkUnitLintsEveryCmdGCPackage(t *testing.T) {
	root := repoRoot(t)
	var below []string
	err := filepath.WalkDir(filepath.Join(root, "cmd", "gc"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == "BUILD.bazel" && filepath.Dir(path) != filepath.Join(root, "cmd", "gc") {
			rel, _ := filepath.Rel(root, path)
			below = append(below, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(below) > 0 {
		t.Errorf("cmd/gc has packages the lint jobs of fork-unit.yml skip (lintgc builds three targets by name, lintrest leaves //cmd/gc/... out): %v", below)
	}
	wf := readFile(t, root, forkUnitWorkflow)
	if !strings.Contains(wf, "-- //cmd/gc:gc_lib //cmd/gc:gc_test //cmd/gc:gc >") || !strings.Contains(wf, "-- //... -//cmd/gc/... -//tools/darwincheck/... >") {
		t.Error("the lint jobs no longer split cmd/gc as this test expects: update it with them")
	}
}
