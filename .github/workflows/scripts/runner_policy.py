#!/usr/bin/env python3
"""Select GitHub Actions runners for Gas City workflows."""

from __future__ import annotations

import os
from pathlib import Path


ALLOWLIST_PATH = Path(".github/blacksmith-allowlist.txt")

# GitHub's numeric id of the gastownhall organisation. Blacksmith runners exist
# only there; any other repository owner (a fork) gets GitHub-hosted runners,
# which are free for a public repository and always exist.
UPSTREAM_OWNER_ID = "255961667"

BLACKSMITH_RUNNERS = {
    "runner_2vcpu": "blacksmith-2vcpu-ubuntu-2404",
    "runner_8vcpu": "blacksmith-8vcpu-ubuntu-2404",
    "runner_16vcpu": "blacksmith-16vcpu-ubuntu-2404",
    "runner_32vcpu": "blacksmith-32vcpu-ubuntu-2404",
    "runner_macos": "blacksmith-6vcpu-macos-15",
    # Windows Server 2025 (Blacksmith public beta): the only Windows jobs are
    # the credential-provider process-tree tests (rbe-west has no Windows
    # workers).
    "runner_windows": "blacksmith-4vcpu-windows-2025",
}

# Pinned to ubuntu-24.04, not the moving ubuntu-latest: a newer image cannot
# load the pinned LLVM runtime's libxml2 (the Bazel link step fails).
GITHUB_RUNNERS = {
    "runner_2vcpu": "ubuntu-24.04",
    "runner_8vcpu": "ubuntu-24.04",
    "runner_16vcpu": "ubuntu-24.04",
    "runner_32vcpu": "ubuntu-24.04",
    "runner_macos": "macos-15",
    "runner_windows": "windows-latest",
}


def load_allowlist(path: Path = ALLOWLIST_PATH) -> set[str]:
    """Load the Blacksmith pull request author allowlist."""
    allowlist: set[str] = set()
    if not path.exists():
        return allowlist
    for raw_line in path.read_text(encoding="utf-8").splitlines():
        line = raw_line.split("#", 1)[0].strip()
        if line:
            allowlist.add(line.lower())
    return allowlist


def select_runners(
    event_name: str,
    author: str,
    allowlist: set[str],
    *,
    force_blacksmith: bool = False,
    owner_id: str = UPSTREAM_OWNER_ID,
) -> tuple[bool, str, dict[str, str]]:
    """Return whether to use Blacksmith, the reason, and runner labels.

    Blacksmith for every event and author in the upstream organisation:
    Blacksmith donates compute to this OSS repository, and GitHub-hosted jobs
    queue behind the organisation's concurrent-job cap (fork and push jobs
    waited p90 4-9 minutes on 2026-10-02/03, Blacksmith jobs 7-9 seconds). A
    repository owned by anyone else has no Blacksmith runners, so its jobs
    would wait for ever: it gets GitHub-hosted runners. The other arguments
    stay for the callers and tests; the allowlist no longer selects runners.
    """
    del event_name, author, allowlist, force_blacksmith
    if owner_id != UPSTREAM_OWNER_ID:
        return (
            False,
            "GitHub-hosted for a repository outside the upstream organisation (no Blacksmith runners)",
            GITHUB_RUNNERS,
        )
    return True, "Blacksmith for every event (OSS repository)", BLACKSMITH_RUNNERS


def append_outputs(use_blacksmith: bool, reason: str, runners: dict[str, str]) -> None:
    """Append selected policy fields to GITHUB_OUTPUT."""
    output_path = os.environ["GITHUB_OUTPUT"]
    with open(output_path, "a", encoding="utf-8") as output:
        output.write(f"use_blacksmith={str(use_blacksmith).lower()}\n")
        output.write(f"reason={reason}\n")
        for name, runner in runners.items():
            output.write(f"{name}={runner}\n")


def append_summary(use_blacksmith: bool, reason: str, event_name: str, author: str) -> None:
    """Append a human-readable runner policy summary."""
    summary_path = os.environ.get("GITHUB_STEP_SUMMARY")
    if not summary_path:
        return
    backend = "Blacksmith" if use_blacksmith else "GitHub-hosted"
    with open(summary_path, "a", encoding="utf-8") as summary:
        summary.write("## Runner policy\n\n")
        summary.write(f"- backend: `{backend}`\n")
        summary.write(f"- use_blacksmith: `{str(use_blacksmith).lower()}`\n")
        summary.write(f"- reason: {reason}\n")
        if event_name == "pull_request":
            summary.write(f"- author: `{author or '<unknown>'}`\n")


def main() -> None:
    event_name = os.environ["EVENT_NAME"]
    author = os.environ.get("PR_AUTHOR", "").strip()
    force_blacksmith = os.environ.get("FORCE_BLACKSMITH", "").strip().lower() == "true"
    use_blacksmith, reason, runners = select_runners(
        event_name,
        author,
        load_allowlist(),
        force_blacksmith=force_blacksmith,
        owner_id=os.environ["GITHUB_REPOSITORY_OWNER_ID"].strip(),
    )
    append_outputs(use_blacksmith, reason, runners)
    append_summary(use_blacksmith, reason, event_name, author)


if __name__ == "__main__":
    main()
