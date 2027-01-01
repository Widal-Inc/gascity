#!/usr/bin/env python3
"""The split unit run of .github/workflows/fork-unit.yml.

A fork has no Blacksmith runners and, unless its owner names one, no runner of
its own that can hold the whole `bazel test //...` unit lane. This run covers
the same tests on GitHub's hosted runners, in parts:

  plan          works out the parts from the repository (the Bazel test
                targets, the Go packages) and writes plan.json.
  run-packages  runs one group of Go packages with plain `go test`.
  run-gc        runs one group of cmd/gc's tests from the compiled test
                program.
  run-bazel     runs the Bazel targets of one part (simulations, the product
                metrics variant, web pages and generated files).
  verify        the last job: every part succeeded, and what ran is exactly
                what the plan listed (and, for cmd/gc, what the test program
                lists).

Every run-* command writes a record of what it really ran, name by name with
its result, which the workflow hands to `verify` as an artifact. A failed test
gets one second try, alone, on the same machine: `go test -run` for Go tests,
`--local_test_jobs=1` for Bazel targets. A Bazel target that ran into its time
limit (TIMEOUT) counts as failed and is tried once more alone; a Go test
program that crashed or timed out is not, because its tests would otherwise be
lost without a trace. Never for something that did not build. Only a pass
clears a failure: a skip on the second try does not, nor a test program that
exits nonzero (a guard of cmd/gc's TestMain fails the run that way even when
every result line says PASS). Both results are printed and kept in the record.

Standard library only: the jobs run it with `python3 -I`.
"""

import argparse
import collections
import json
import os
import re
import subprocess
import sys
import time

GC_PACKAGE = "cmd/gc"
GC_OWN_TARGET = "//cmd/gc:gc_test"
PACKAGE_GROUPS = 4
GC_GROUPS = 4
# Seconds a package counts for when the table does not list it. A wrong
# number costs balance between the machines, never a test.
DEFAULT_SECONDS = 3
SIM_PREFIX = "gc_sim_"
METRICS_TARGET = "gc_productmetrics_testhook_test"
# Targets whose package plain `go test` covers as well, but whose Bazel
# version runs with something plain `go test` lacks (this one gets the base
# OpenAPI document of the pull request in GC_OPENAPI_BREAKING_BASE_SPEC), so
# both stay.
ALSO_IN_BAZEL = frozenset({"//cmd/openapi-breaking:openapi-breaking_test"})
# Bazel test targets this run leaves out on purpose, each with its reason.
# `plan` takes them out of the parts and out of what `verify` expects, names
# them in its summary, and fails when one is not among the targets of the
# query, so that an entry cannot go stale unseen.
LEFT_OUT = {
    "//tools/darwincheck:darwin_check_test": (
        "it compiles and lints every Go package a second time, for macOS, which doubled the run; "
        "this fork publishes nothing for macOS, and upstream runs the check on its own pull requests"
    ),
}
# The options of every `bazel test` here. --test_timeout is three times
# Bazel's default for each test size (short, moderate, long, eternal): the
# check that all Go files are formatted (//:go_format_test) took 164 to 287
# seconds on these machines, and Bazel stops a medium test at 300 without a
# verdict.
BAZEL_TEST_FLAGS = ["--config=ci", "--norun_validations", "--keep_going", "--test_timeout=180,900,2700,10800"]
# Bazel's statuses that count as a pass.
BAZEL_PASS = frozenset({"PASSED", "FLAKY"})
# Output lines that say a test process was cut short.
CRASH_MARKER = re.compile(r"^(panic: |fatal error: )|test timed out after")
# The reports of the two guards that fail a test binary from its TestMain
# epilogue (internal/session/fields_guard.go and nocity_guard.go): each
# starts a line, and no test prints these words. A report fails the part
# whatever else happened in it, because the exit status is 1 for a guard and
# for a failed test alike, and a failed test that passes alone would hide it.
GUARD_REPORT = re.compile(r"^(session field guard|no-city guard): ", re.M)
# How much of a red part's output is printed: from the first crash line on,
# or the end of the output of a run that failed without a failed test.
CRASH_SHOWN = 8000
TAIL_SHOWN = 6000
GUARD_SHOWN = 3000
# Guard reports printed for one part; the rest are counted, not printed.
GUARD_REPORTS_SHOWN = 10
# One argument of an exec is at most 128 KiB on Linux; a -test.run
# expression stays far below it.
RUN_EXPRESSION_LIMIT = 60000


def fail(message):
    print(f"::error title=fork unit::{message}")
    sys.exit(1)


def summary(*lines):
    """Appends lines to the step summary, when there is one."""
    path = os.environ.get("GITHUB_STEP_SUMMARY")
    if path:
        with open(path, "a", encoding="utf-8") as out:
            out.write("\n".join(lines) + "\n")


def github_output(**values):
    path = os.environ.get("GITHUB_OUTPUT")
    if path:
        with open(path, "a", encoding="utf-8") as out:
            for key, value in values.items():
                out.write(f"{key}={value}\n")


def write_json(path, value):
    with open(path, "w", encoding="utf-8") as out:
        json.dump(value, out, indent=1, sort_keys=True)
        out.write("\n")


def read_json(path):
    with open(path, encoding="utf-8") as src:
        return json.load(src)


def guard_reports(text):
    """The guard reports in text, each with what follows it (the call and
    where it came from), up to GUARD_SHOWN characters."""
    return [text[m.start() : m.start() + GUARD_SHOWN] for m in GUARD_REPORT.finditer(text)]


class GuardPrinter:
    """Prints the guard reports of one part, at most GUARD_REPORTS_SHOWN in
    all; `finish` says how many more there were."""

    def __init__(self):
        self.shown = 0
        self.skipped = 0

    def show(self, heading, reports):
        for report in reports:
            if self.shown < GUARD_REPORTS_SHOWN:
                self.shown += 1
                print(f"{heading}\n{report}")
            else:
                self.skipped += 1

    def finish(self):
        if self.skipped:
            print(f"== {self.skipped} more guard reports not printed ({self.shown + self.skipped} in all)")


def from_crash(text):
    """The text from its first crash line on, or ''."""
    m = re.search(CRASH_MARKER.pattern, text, re.M)
    return text[m.start() : m.start() + CRASH_SHOWN] if m else ""


def run_to_file(argv, path, cwd=None):
    """Runs a command with its output (both streams) in a file; returns its
    exit code."""
    with open(path, "w", encoding="utf-8") as out:
        return subprocess.run(argv, cwd=cwd, stdout=out, stderr=subprocess.STDOUT, check=False).returncode


# ---------------------------------------------------------------- plan


def parse_query(text):
    """The labels of `bazel query --output=label_kind`, which prints
    `go_test rule //internal/x:x_test` for every target."""
    labels = []
    for line in text.splitlines():
        m = re.match(r"^\S+ rule (//\S+)\s*$", line)
        if m:
            labels.append(m.group(1))
    return sorted(set(labels))


def parse_packages(text, module):
    """Package directories, relative to the module, of `go list` import paths."""
    packages = []
    for line in text.split():
        if line == module:
            packages.append(".")
        elif line.startswith(module + "/"):
            packages.append(line[len(module) + 1 :])
        else:
            fail(f"go list printed '{line}', which is not in module {module}")
    return sorted(set(packages))


def parse_seconds(text):
    seconds = {}
    for line in text.splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        name, _, value = line.partition(" ")
        seconds[name] = int(value)
    return seconds


def classify(labels, go_packages):
    """Who runs each Bazel test target.

    A package's own test rule (`//internal/x:x_test`) is covered by plain
    `go test` of that package; the simulations and the product metrics variant
    of cmd/gc have a job each; everything else (web pages, generated files,
    the lint tools' own tests) goes to one more job."""
    go_set = set(go_packages)
    covered, sims, metrics, web = [], [], [], []
    for label in labels:
        pkg, _, name = label[2:].partition(":")
        leaf = pkg.rsplit("/", 1)[-1]
        if name.startswith(SIM_PREFIX):
            sims.append(label)
        elif name == METRICS_TARGET:
            metrics.append(label)
        elif pkg and pkg in go_set and name == leaf + "_test":
            covered.append(label)
            if label in ALSO_IN_BAZEL:
                web.append(label)
        else:
            web.append(label)
    return {"covered_by_go": covered, "sims": sims, "metrics": metrics, "web": web}


def spread(packages, seconds, groups):
    """Spreads the packages over the groups, the slowest first onto the group
    that has the least so far. Returns the groups and each one's seconds."""
    ordered = sorted(packages, key=lambda p: (-seconds.get(p, DEFAULT_SECONDS), p))
    out = [[] for _ in range(groups)]
    load = [0] * groups
    for pkg in ordered:
        lightest = min(range(groups), key=lambda i: (load[i], i))
        out[lightest].append(pkg)
        load[lightest] += seconds.get(pkg, DEFAULT_SECONDS)
    return [sorted(g) for g in out], load


def build_plan(labels, go_packages, seconds, module, base_sha):
    if not labels:
        fail("the Bazel query listed no test targets")
    if GC_PACKAGE not in go_packages:
        fail(f"go list does not list {GC_PACKAGE}")
    for name in sorted(LEFT_OUT):
        if name not in labels:
            fail(f"{name} is left out on purpose (LEFT_OUT), but is not among the test targets of the query: remove it from the table")
    labels = [label for label in labels if label not in LEFT_OUT]
    kinds = classify(labels, go_packages)
    if GC_OWN_TARGET not in kinds["covered_by_go"]:
        fail(f"{GC_OWN_TARGET} is not among the test targets of the query")
    packages = [p for p in go_packages if p != GC_PACKAGE]
    groups, load = spread(packages, seconds, PACKAGE_GROUPS)
    # What each job runs is derived from what the plan lists, in this one
    # place. A target or package that drops out between `expected` and `jobs`
    # is still expected, and `verify` names it.
    return {
        "base_sha": base_sha,
        "module": module,
        "gc_groups": GC_GROUPS,
        "left_out": dict(sorted(LEFT_OUT.items())),
        "expected": {
            "packages": packages,
            "bazel": sorted(kinds["sims"] + kinds["metrics"] + kinds["web"]),
            "covered_by_go": kinds["covered_by_go"],
        },
        "jobs": {
            "package_groups": groups,
            "package_seconds": load,
            "sims": kinds["sims"],
            "metrics": kinds["metrics"],
            "web": kinds["web"],
        },
    }


def cmd_plan(args):
    with open(args.query, encoding="utf-8") as src:
        labels = parse_query(src.read())
    with open(args.packages, encoding="utf-8") as src:
        go_packages = parse_packages(src.read(), args.module)
    with open(args.seconds, encoding="utf-8") as src:
        seconds = parse_seconds(src.read())
    plan = build_plan(labels, go_packages, seconds, args.module, args.base_sha)
    write_json(args.out, plan)
    jobs, expected = plan["jobs"], plan["expected"]
    lines = [
        "### fork unit: the plan",
        f"- Bazel test targets: {len(labels) - len(plan['left_out'])}; {len(expected['covered_by_go'])} are covered by go test of their package, "
        f"{len(jobs['sims'])} are simulations, {len(jobs['metrics'])} the product metrics variant, "
        f"{len(jobs['web'])} web pages, generated files and tools",
        f"- Go packages besides {GC_PACKAGE}: {len(expected['packages'])}, in {PACKAGE_GROUPS} groups of "
        + ", ".join(f"{len(g)} (about {s} s)" for g, s in zip(jobs["package_groups"], jobs["package_seconds"])),
        f"- {GC_PACKAGE}: {GC_GROUPS} groups",
    ]
    lines += [f"- left out on purpose: {name}: {reason}" for name, reason in sorted(plan["left_out"].items())]
    print("\n".join(lines))
    summary(*lines)
    github_output(
        **{
            "package-groups": json.dumps(list(range(PACKAGE_GROUPS))),
            "gc-groups": json.dumps(list(range(GC_GROUPS))),
        }
    )


# ---------------------------------------------------------------- records


def counts_of(items):
    n = collections.Counter(v["final"] for v in items.values())
    return {
        "passed": n["pass"],
        "failed": n["fail"],
        "skipped": n["skip"],
        "other": sum(n.values()) - n["pass"] - n["fail"] - n["skip"],
    }


def retry_lines(items):
    """One line for every test that needed its second try, with both results."""
    return [
        f"- `{name}`: first try {v['first']}, second try alone {v.get('second', v['final'])}"
        for name, v in sorted(items.items())
        if v["retried"]
    ]


def report_retries(lines):
    if lines:
        text = [f"### Tests that needed a second try ({len(lines)})"] + lines
        print("\n".join(text))
        summary(*text)


def write_record(path, part, kind, items, retried, counts=None, **extra):
    """Writes what a part ran: its items by name with both results, and the
    counts of what its tests came to (the items' own, unless given)."""
    counts = counts or counts_of(items)
    write_json(path, {"part": part, "kind": kind, "items": items, "counts": counts, "retried_tests": retried, **extra})
    return counts


# ---------------------------------------------------------------- go packages


class PackageRun:
    """What `go test -json` said about one package."""

    def __init__(self):
        self.result = None
        self.elapsed = 0.0
        self.tests = {}
        self.started = set()
        self.output = {}
        self.package_output = collections.deque(maxlen=200)
        self.crash = False
        # Output from the first crash line on (a timeout's goroutine dump
        # is longer than package_output keeps), and the guard reports.
        self.crash_text = []
        self.crash_size = 0
        self.guards = []

    def top_level(self):
        return {t: r for t, r in self.tests.items() if "/" not in t}

    def cut_short(self):
        """True when the package's process died or hit its timeout, or a
        test began and never said how it ended."""
        return self.crash or bool(self.started - set(self.tests))


def parse_go_json(path, module):
    pkgs = collections.defaultdict(PackageRun)
    prefix = module + "/"
    with open(path, encoding="utf-8", errors="replace") as src:
        for line in src:
            try:
                e = json.loads(line)
            except ValueError:
                continue
            name = e.get("Package")
            if not name:
                continue
            pkg = name[len(prefix) :] if name.startswith(prefix) else ("." if name == module else name)
            run = pkgs[pkg]
            test, action = e.get("Test"), e.get("Action")
            if action == "output":
                text = e.get("Output", "")
                if CRASH_MARKER.search(text):
                    run.crash = True
                if run.crash and run.crash_size < CRASH_SHOWN:
                    run.crash_text.append(text)
                    run.crash_size += len(text)
                run.guards.extend(guard_reports(text))
                bucket = run.output.setdefault(test, collections.deque(maxlen=200)) if test else run.package_output
                bucket.append(text)
            elif action == "run" and test:
                run.started.add(test)
            elif action in ("pass", "fail", "skip"):
                if test:
                    run.tests[test] = action
                else:
                    run.result = action
                    run.elapsed = e.get("Elapsed", 0)
    return pkgs


def cmd_run_packages(args):
    plan = read_json(args.plan)
    module = plan["module"]
    pkgs = plan["jobs"]["package_groups"][args.group]
    first_path = os.path.join(args.scratch, f"{args.part}.json")
    t0 = time.time()
    rc = 0
    runs = {}
    if pkgs:
        rc = run_to_file(["go", "test", "-p", "2", "-count=1", "-timeout=45m", "-json", *["./" + p for p in pkgs]], first_path)
        runs = parse_go_json(first_path, module)
    else:
        print("no packages in this group")
    print(f"{args.part}: go test exited {rc} after {int(time.time() - t0)} s")

    items = {}
    missing = []
    for pkg in pkgs:
        run = runs.get(pkg)
        if run is None or run.result is None:
            missing.append(pkg)
            print(f"::error title=fork unit::{pkg} has no result: go test said nothing about it")
        else:
            # A guard's report fails the package whatever its tests came to.
            items[pkg] = {"first": run.result, "final": "fail" if run.guards else run.result, "retried": False}
            if run.guards:
                print(f"::error title=fork unit::{pkg}: a guard reported a violation (its report is printed below)")

    # One second try for the failed tests of a package that ran to its end,
    # each alone. A package that did not build, crashed or timed out has no
    # named failures to retry, and the tests it never reached would be lost.
    tests = {}
    for pkg in sorted(items):
        run = runs[pkg]
        for test, result in run.top_level().items():
            tests[f"{pkg} {test}"] = {"first": result, "final": result, "retried": False}
        failed = sorted(t for t, r in run.top_level().items() if r == "fail")
        if items[pkg]["first"] != "fail" or not failed or run.cut_short():
            continue
        print(f"== {pkg}: retrying {len(failed)} failed test(s), each alone")
        second_path = os.path.join(args.scratch, f"{args.part}-retry.json")
        again_pass = True
        for test in failed:
            retry_rc = run_to_file(["go", "test", "-p", "1", "-count=1", "-timeout=20m", "-json", "-run", f"^{re.escape(test)}$", "./" + pkg], second_path)
            again = parse_go_json(second_path, module).get(pkg)
            outcome = again.tests.get(test, "none") if again else "none"
            package_outcome = again.result if again and again.result else "none"
            # Only a pass clears a failure: the test passes alone, the
            # package's own result (a TestMain epilogue, a leak check) is a
            # pass too, and the run was not cut short.
            clean = outcome == "pass" and package_outcome == "pass" and not again.cut_short() and not again.guards
            tests[f"{pkg} {test}"].update(final="pass" if clean else "fail", second=outcome, retried=True)
            print(f"   {test}: first try fail, second try alone {outcome} (package {package_outcome}, exit {retry_rc})")
            again_pass = again_pass and clean
        items[pkg]["retried"] = True
        # A guard report of the first run stays: the retry of one test does
        # not run what the guard saw.
        if again_pass and not run.guards:
            items[pkg]["final"] = "pass"

    retried = retry_lines(tests)
    counts = counts_of(tests)
    write_record(args.out, args.part, "packages", items, retried, counts=counts)
    print(f"packages: {len(items)} of {len(pkgs)}; top-level tests passed: {counts['passed']}, failed: {counts['failed']}, skipped: {counts['skipped']}")
    print("== packages by time")
    for pkg, run in sorted(runs.items(), key=lambda x: -x[1].elapsed)[:12]:
        print(f"   {run.elapsed:7.1f} s  {run.result}  {pkg}")
    report_retries(retried)
    bad = [p for p, i in sorted(items.items()) if i["final"] not in ("pass", "skip")]
    print("== packages not green")
    guards = GuardPrinter()
    for pkg in bad:
        run = runs[pkg]
        names = sorted(t for t, r in run.top_level().items() if r == "fail")
        print(f"   {pkg} ({run.elapsed:.0f} s): {names or 'no failed test named'}")
        for t in names:
            print(f"== {pkg} {t}\n" + "".join(run.output.get(t, []))[-2500:])
        # Why it is red: the guard's report, the text from the crash line on
        # (a panic, a timeout), or the end of the package's own output. The
        # output is gone with the machine, so the reason must be in the log.
        if run.guards:
            guards.show(f"== {pkg}, guard report", run.guards)
        if run.crash_text:
            print(f"== {pkg}, from the crash line on\n" + "".join(run.crash_text)[:CRASH_SHOWN])
        if run.guards or not (names or run.crash_text):
            print(f"== {pkg}, end of its output\n" + "".join(run.package_output)[-TAIL_SHOWN:])
    guards.finish()
    summary(f"- {args.part}: {len(items)} packages, passed {counts['passed']}, failed {counts['failed']}, skipped {counts['skipped']}")
    if bad or missing:
        sys.exit(1)


# ---------------------------------------------------------------- cmd/gc


RESULT_LINE = re.compile(r"^--- (PASS|FAIL|SKIP): (\S+)")
SKIP_REASON = re.compile(r"^\s+[a-zA-Z0-9_]+\.go:[0-9]+: (.*)$")
TEST_NAME = re.compile(r"^(Test|Fuzz|Example)")


def parse_gc_output(path):
    """Top-level results of the test program's -test.v output; whether it
    was cut short; why tests were skipped."""
    results, crash, reasons = {}, False, collections.Counter()
    last_log, pending_skip = "", False
    with open(path, encoding="utf-8", errors="replace") as src:
        for line in src:
            line = line.rstrip("\n")
            log = SKIP_REASON.match(line)
            if pending_skip:
                # The reason is the log line after the result line (a test
                # with subtests) or the one before it.
                reasons[log.group(1) if log else last_log] += 1
                pending_skip = False
            if log:
                last_log = log.group(1)
            m = RESULT_LINE.match(line)
            if m:
                results[m.group(2)] = m.group(1).lower()
                pending_skip = m.group(1) == "SKIP"
            elif CRASH_MARKER.search(line):
                crash = True
            if line.startswith("=== RUN"):
                last_log = "(no reason logged)"
    if pending_skip:
        reasons[last_log] += 1
    return results, crash, reasons


def chunks(names):
    """The names in lists whose -test.run expression fits one argument."""
    group, size = [], 0
    for name in names:
        if group and size + len(name) + 1 > RUN_EXPRESSION_LIMIT:
            yield group
            group, size = [], 0
        group.append(name)
        size += len(name) + 1
    if group:
        yield group


def run_expression(names):
    # The name=value form matters: a test that runs one of the program's
    # commands reads the test program's own words.
    return "-test.run=^(" + "|".join(names) + ")$"


def gc_run(args, names, path, timeout):
    return run_to_file(
        [args.binary, run_expression(names), "-test.count=1", f"-test.timeout={timeout}", "-test.v"], path, cwd=args.workdir
    )


def cmd_run_gc(args):
    """Runs this group's share of cmd/gc's tests: the names the test program
    lists, sorted, every gc_groups-th one."""
    groups = read_json(args.plan)["gc_groups"]
    listing = subprocess.run(
        [args.binary, "-test.list", "."], cwd=args.workdir, stdout=subprocess.PIPE, text=True, check=True
    ).stdout
    listed = sorted(n for n in listing.splitlines() if TEST_NAME.match(n))
    mine = [n for i, n in enumerate(listed, 1) if i % groups == args.group]
    print(f"{len(listed)} tests in all, {len(mine)} in this group")

    results, reasons, crash, rc = {}, collections.Counter(), False, 0
    # Chunks the judging of results alone would pass or misjudge: a guard
    # reported a violation (cmd/gc's TestMain turns it into exit status 1,
    # so every result line can say PASS, and a failed test that passes alone
    # would hide it), or the test program exited nonzero with no `--- FAIL`
    # to explain it.
    guarded, unexplained = [], []
    guards = GuardPrinter()
    t0 = time.time()
    for i, names in enumerate(chunks(mine)):
        out = os.path.join(args.scratch, f"{args.part}-{i}.txt")
        rc_i = gc_run(args, names, out, "45m")
        got, cut, why = parse_gc_output(out)
        results.update(got)
        reasons.update(why)
        crash = crash or cut
        rc = rc or rc_i
        n = collections.Counter(got.values())
        with open(out, encoding="utf-8", errors="replace") as src:
            text = src.read()
        reports = guard_reports(text)
        if reports:
            guarded.append(i)
        if rc_i != 0 and not n["fail"] and not cut and not reports:
            unexplained.append(i)
        print(f"chunk {i}: {len(names)} tests given, exit {rc_i}, passed {n['pass']}, failed {n['fail']}, skipped {n['skip']}")
        for name in sorted(k for k, v in got.items() if v == "fail"):
            at = text.find(f"--- FAIL: {name}")
            print(f"== around the failure of {name}\n" + text[max(0, at - 4000) : at + 600])
        # The reason of a red chunk goes into the log: the output stays on
        # this machine, which is gone when the job ends.
        if cut:
            print(f"== why chunk {i} was cut short (from the crash line on)\n" + from_crash(text))
        guards.show(f"== guard report in chunk {i}", reports)
        if i in unexplained:
            print(f"== end of the output of chunk {i}\n" + text[-TAIL_SHOWN:])
    print(f"{args.part}: exit {rc} after {int(time.time() - t0)} s")

    items = {n: {"first": results[n], "final": results[n], "retried": False} for n in mine if n in results}
    lost = [n for n in mine if n not in results]
    extra = sorted(set(results) - set(mine))
    for n in lost:
        print(f"::error title=fork unit::{n} has no result")
    for n in extra:
        print(f"::error title=fork unit::{n} ran, but is not in this group")
    for i in guarded:
        print(f"::error title=fork unit::chunk {i}: a guard reported a violation (its report is printed above)")
    for i in unexplained:
        print(f"::error title=fork unit::chunk {i}: the test program exited nonzero, and no test failed: the end of its output is printed above")
    # One second try for the failed tests of a run that came to its end.
    failed = sorted(n for n, v in items.items() if v["first"] == "fail")
    if failed and not lost and not crash:
        print(f"== retrying {len(failed)} failed test(s), each alone")
        for name in failed:
            out = os.path.join(args.scratch, f"{args.part}-retry.txt")
            retry_rc = gc_run(args, [re.escape(name)], out, "20m")
            got, cut, _ = parse_gc_output(out)
            second = got.get(name, "none")
            with open(out, encoding="utf-8", errors="replace") as src:
                again_reports = guard_reports(src.read())
            guards.show(f"== guard report in the second try of {name}", again_reports)
            # Only a pass with exit status 0 clears a failure: a skip, a
            # run that was cut short, or a guard failing the run does not.
            clean = second == "pass" and retry_rc == 0 and not cut and not again_reports
            items[name].update(final="pass" if clean else "fail", second=second, retried=True)
            print(f"   {name}: first try fail, second try alone {second} (exit {retry_rc})")
    guards.finish()
    retried = retry_lines(items)
    counts = write_record(args.out, args.part, "gc", items, retried, listed=listed, assigned=mine)
    print(f"group {args.group}: tests given {len(mine)}, passed {counts['passed']}, failed {counts['failed']}, skipped {counts['skipped']}")
    report_retries(retried)
    print("== skipped, by reason")
    for reason, n in reasons.most_common(12):
        print(f"{n:6d} {reason}")
    summary(f"- {args.part}: {len(mine)} tests, passed {counts['passed']}, failed {counts['failed']}, skipped {counts['skipped']}")
    if lost or extra or crash or guarded or unexplained or counts["failed"] or counts["other"]:
        sys.exit(1)


# ---------------------------------------------------------------- Bazel


def bep_statuses(path):
    """label -> test status (the worst one, should a label appear twice) in a
    build event file."""
    worst = {}
    if not os.path.exists(path):
        return worst
    with open(path, encoding="utf-8", errors="replace") as src:
        for line in src:
            try:
                e = json.loads(line)
            except ValueError:
                continue
            label = e.get("id", {}).get("testSummary", {}).get("label")
            if not label:
                continue
            status = e.get("testSummary", {}).get("overallStatus", "NO_STATUS")
            if label not in worst or (worst[label] in BAZEL_PASS and status not in BAZEL_PASS):
                worst[label] = status
    return worst


def retryable(statuses):
    """The targets whose tests failed, when everything built; none at all
    when a target did not build."""
    if any(s == "FAILED_TO_BUILD" for s in statuses.values()):
        return []
    return sorted(t for t, s in statuses.items() if s not in BAZEL_PASS and s != "NO_STATUS")


def cmd_run_bazel(args):
    plan = read_json(args.plan)
    targets = plan["jobs"][args.key]
    if not targets:
        print("no targets in this part")
        write_record(args.out, args.part, "bazel", {}, [])
        return
    first_bep = os.path.join(args.scratch, f"{args.part}-bep.json")
    retry_bep = os.path.join(args.scratch, f"{args.part}-retry-bep.json")
    log = os.path.join(args.scratch, f"{args.part}-out.txt")
    t0 = time.time()
    rc = run_to_file(["bazel", "test", *BAZEL_TEST_FLAGS, f"--build_event_json_file={first_bep}", "--", *targets], log)
    print(f"exit {rc} after {int(time.time() - t0)} s")
    first = bep_statuses(first_bep)
    # Bazel exits 3 when everything built and some tests failed.
    again, to_retry = {}, retryable(first) if rc == 3 else []
    if to_retry:
        print(f"== retrying {len(to_retry)} failed target(s), one at a time: " + " ".join(to_retry))
        retry_rc = run_to_file(
            ["bazel", "test", *BAZEL_TEST_FLAGS, "--local_test_jobs=1", f"--build_event_json_file={retry_bep}", "--", *to_retry],
            log + ".retry",
        )
        print(f"the retry exited {retry_rc}")
        again = bep_statuses(retry_bep)
    items = {}
    for target, status in sorted(first.items()):
        final = again.get(target, status) if target in to_retry else status
        items[target] = {
            "first": status.lower(),
            "final": "pass" if final in BAZEL_PASS else final.lower(),
            "retried": target in to_retry,
        }
    for target, v in items.items():
        print(f"{target}: first try {v['first']}" + (f", second try alone {v['final']}" if v["retried"] else ""))
    retried = retry_lines(items)
    counts = write_record(args.out, args.part, "bazel", items, retried)
    report_retries(retried)
    summary(f"- {args.part}: {len(items)} of {len(targets)} targets with a result, passed {counts['passed']}")
    missing = [t for t in targets if t not in items]
    for t in missing:
        print(f"::error title=fork unit::{t} has no result")
    bad = [t for t, v in items.items() if v["final"] != "pass"]
    # A pass on the second try brings Bazel's own exit code down to the
    # retry's; rc is only checked when nothing was retried.
    if bad or missing or (rc != 0 and not to_retry):
        print("== end of the output")
        with open(log, encoding="utf-8", errors="replace") as src:
            print("".join(src.readlines()[-200:]))
        sys.exit(1)


# ---------------------------------------------------------------- verify


def load_records(directory):
    records = {}
    for root, _, files in os.walk(directory):
        for name in sorted(files):
            if name.endswith(".json"):
                record = read_json(os.path.join(root, name))
                if "part" in record:
                    records[record["part"]] = record
    return records


def check_needs(needs):
    """Every job before this one must have succeeded: skipped and canceled
    count as failed."""
    return [f"{job} {v.get('result')}" for job, v in sorted(needs.items()) if v.get("result") != "success"]


def exactly_once(problems, what, kind, records, want):
    seen = collections.defaultdict(list)
    for part, rec in sorted(records.items()):
        if rec["kind"] == kind:
            for name in rec["items"]:
                seen[name].append(part)
    for name in sorted(set(want) - set(seen)):
        problems.append(f"{what} {name} did not run")
    for name in sorted(set(seen) - set(want)):
        problems.append(f"{what} {name} ran, but is not in the list")
    for name, parts in sorted(seen.items()):
        if len(parts) > 1:
            problems.append(f"{what} {name} ran {len(parts)} times: {', '.join(parts)}")


def check_parts(plan, records):
    """What ran against what the plan lists. Returns the problems found."""
    problems = []
    expected_parts = (
        [f"packages-{g}" for g in range(len(plan["jobs"]["package_groups"]))]
        + [f"gc-{g}" for g in range(plan["gc_groups"])]
        + ["sims", "metrics", "web"]
    )
    for part in expected_parts:
        if part not in records:
            problems.append(f"{part} left no record: it did not run to its end")
    for part in sorted(set(records) - set(expected_parts)):
        problems.append(f"{part} left a record, but is no part of the plan")

    exactly_once(problems, "package", "packages", records, plan["expected"]["packages"])
    exactly_once(problems, "Bazel target", "bazel", records, plan["expected"]["bazel"])
    # cmd/gc: the names the test program lists. Every group lists them
    # itself, so the groups must agree.
    gc = {part: rec for part, rec in records.items() if rec["kind"] == "gc"}
    listings = {tuple(rec["listed"]) for rec in gc.values()}
    if len(listings) > 1:
        problems.append("the groups of cmd/gc disagree on the tests the test program lists")
    listed = set(next(iter(listings))) if listings else set()
    if gc and not listed:
        problems.append("the test program of cmd/gc lists no tests")
    exactly_once(problems, "cmd/gc test", "gc", records, listed)
    for part, rec in sorted(records.items()):
        for name, v in sorted(rec["items"].items()):
            if v["final"] not in ("pass", "skip"):
                problems.append(f"{part}: {name} ended {v['final']}")
    return problems


def cmd_verify(args):
    records = load_records(args.ran) if os.path.isdir(args.ran) else {}
    problems = []
    try:
        needs = json.loads(os.environ.get("NEEDS", "{}"))
    except ValueError:
        needs = {}
    if not needs:
        problems.append("the job was given no list of the jobs before it")
    problems += [f"job {line}" for line in check_needs(needs)]
    if os.path.exists(args.plan):
        plan = read_json(args.plan)
        problems += check_parts(plan, records)
    else:
        problems.append("there is no plan: the first job did not hand one over, so nothing can be compared")

    def total(kind):
        t = collections.Counter()
        for rec in records.values():
            if rec["kind"] == kind:
                t.update({k: v for k, v in rec["counts"].items() if isinstance(v, int)})
        return t

    gc, pk, bz = total("gc"), total("packages"), total("bazel")
    lines = [
        "### fork unit: what ran",
        f"- cmd/gc: {gc['passed']} passed, {gc['skipped']} skipped, {gc['failed']} failed",
        f"- the other Go packages: {pk['passed']} passed, {pk['skipped']} skipped, {pk['failed']} failed (top-level tests)",
        f"- Bazel targets: {bz['passed']} passed, {bz['failed']} not passed",
    ]
    retried = [(part, line) for part, rec in sorted(records.items()) for line in rec.get("retried_tests", [])]
    if retried:
        lines.append(f"- needed a second try ({len(retried)}):")
        lines += [f"  - {part}: {line[2:]}" for part, line in retried]
    print("\n".join(lines))
    summary(*lines)
    if problems:
        text = ["### fork unit: not complete"] + [f"- {p}" for p in problems]
        print("\n".join(text))
        summary(*text)
        for p in problems:
            print(f"::error title=fork unit::{p}")
        sys.exit(1)
    done = "every part succeeded, and what ran is exactly the list of the plan and of the cmd/gc test program"
    print(done)
    summary(done[0].upper() + done[1:] + ".")


# ---------------------------------------------------------------- main


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="command", required=True)

    p = sub.add_parser("plan")
    p.add_argument("--query", required=True)
    p.add_argument("--packages", required=True)
    p.add_argument("--seconds", required=True)
    p.add_argument("--module", required=True)
    p.add_argument("--base-sha", required=True)
    p.add_argument("--out", required=True)
    p.set_defaults(func=cmd_plan)

    p = sub.add_parser("run-packages")
    p.add_argument("--plan", required=True)
    p.add_argument("--group", type=int, required=True)
    p.add_argument("--part", required=True)
    p.add_argument("--scratch", required=True)
    p.add_argument("--out", required=True)
    p.set_defaults(func=cmd_run_packages)

    p = sub.add_parser("run-gc")
    p.add_argument("--plan", required=True)
    p.add_argument("--binary", required=True)
    p.add_argument("--workdir", required=True)
    p.add_argument("--group", type=int, required=True)
    p.add_argument("--part", required=True)
    p.add_argument("--scratch", required=True)
    p.add_argument("--out", required=True)
    p.set_defaults(func=cmd_run_gc)

    p = sub.add_parser("run-bazel")
    p.add_argument("--plan", required=True)
    p.add_argument("--key", required=True, choices=["sims", "metrics", "web"])
    p.add_argument("--part", required=True)
    p.add_argument("--scratch", required=True)
    p.add_argument("--out", required=True)
    p.set_defaults(func=cmd_run_bazel)

    p = sub.add_parser("verify")
    p.add_argument("--plan", required=True)
    p.add_argument("--ran", required=True)
    p.set_defaults(func=cmd_verify)

    args = parser.parse_args(argv)
    args.func(args)


if __name__ == "__main__":
    main()
