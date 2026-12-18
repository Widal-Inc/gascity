"""Compare a fork-local unit run with the same checkout's unpartitioned analysis."""

import hashlib
import json
import os
from pathlib import Path
import subprocess

PATTERNS = {"unit": ["//cmd/..."], "unit-rest": ["//...", "-//cmd/..."]}


def identity(target):
    return target["label"], target.get("aspect", ""), target["configuration"]["id"]


def inventory(lines, patterns, *, execute, status="SUCCESS"):
    """Read only top-level targets, validation aspects and terminal test results."""
    expanded = finished = None
    configured, completed, passed = {}, set(), set()
    for line in lines:
        event = json.loads(line)
        key = event["id"]
        if "pattern" in key:
            if expanded is not None or key["pattern"]["pattern"] != patterns or "expanded" not in event:
                raise ValueError("missing or unexpected target pattern expansion")
            expanded = [child["targetConfigured"]["label"] for child in event["children"]]
        elif "targetConfigured" in key:
            target = key["targetConfigured"]
            child, = [c["targetCompleted"] for c in event["children"] if "targetCompleted" in c]
            item = identity(child)
            if item[:2] != (target["label"], target.get("aspect", "")) or item in configured:
                raise ValueError(f"duplicate or inconsistent configured target {item}")
            info = event["configured"]
            configured[item] = (info.get("targetKind"), info.get("testSize"))
        elif "targetCompleted" in key and execute:
            item = identity(key["targetCompleted"])
            if item in completed or event.get("completed", {}).get("success") is not True:
                raise ValueError(f"duplicate or unsuccessful target {item}")
            completed.add(item)
        elif "testSummary" in key and execute:
            item = identity(key["testSummary"])
            if item in passed or event["testSummary"]["overallStatus"] != "PASSED":
                raise ValueError(f"duplicate or unsuccessful test {item}")
            passed.add(item)
        elif "buildFinished" in key:
            if finished is not None:
                raise ValueError("duplicate build result")
            finished = event["finished"]["exitCode"]["name"]

    labels = sorted(label for label, aspect, _ in configured if not aspect)
    if finished != status or not labels or labels != sorted(expanded or []):
        raise ValueError("incomplete build result or target expansion")
    tests = {item for item, (_, size) in configured.items() if size}
    validations = sorted(label for label, aspect, _ in configured if aspect == "ValidateTarget")
    if not tests or validations != labels:
        raise ValueError("missing tests or validation aspects")
    if execute and (configured.keys() != completed or tests != passed):
        raise ValueError("missing or unexpected completions or test summaries")
    return configured


def verify(lane, reference, actual, status="SUCCESS"):
    full = inventory(reference, ["//..."], execute=False, status=status)
    selected = inventory(actual, PATTERNS[lane], execute=True)
    expected = {key: value for key, value in full.items()
                if key[0].startswith(("//cmd/", "//cmd:")) == (lane == "unit")}
    if selected != expected:
        raise ValueError(f"{lane}: configured coverage differs from //... "
                         f"(expected {len(expected)}, got {len(selected)})")
    # Both jobs must see the same complete graph. Only the digest leaves the runner.
    return hashlib.sha256(json.dumps(sorted(full.items())).encode()).hexdigest()


def analyze(reference, fresh):
    args = ["bazel", "test", "--config=ci", "--keep_going", "//..."]
    if fresh:
        args.append("--config=fresh")
    result = subprocess.run(args + ["--nobuild", f"--build_event_json_file={reference}"],
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    print(result.stdout, end="")
    if result.returncode == 0:
        return "SUCCESS"
    # As in rrc-seed, Bazel 9 exits 1 after successful test --nobuild analysis.
    # This exception never applies to the real test command.
    lines = result.stdout.splitlines()
    errors = [s for s in lines if s.startswith("ERROR:")]
    if (result.returncode == 1 and any(s.startswith("INFO: Build completed successfully") for s in lines)
            and errors == ["ERROR: Couldn't start the build. Unable to run tests"]):
        return "BUILD_FAILURE"
    raise SystemExit(result.returncode)


def main():
    lane = os.environ["LANE"]
    temp = Path(os.environ["RUNNER_TEMP"])
    reference = temp / "unit-reference.json"
    status = analyze(reference, os.environ["FRESH"] == "true")
    with reference.open() as full, (temp / "bazel-bep.json").open() as actual:
        digest = verify(lane, full, actual, status)
    output = {"unit": "unit_digest", "unit-rest": "rest_digest"}[lane]
    with open(os.environ["GITHUB_OUTPUT"], "a") as out:
        print(f"{output}={digest}", file=out)


if __name__ == "__main__":
    main()
