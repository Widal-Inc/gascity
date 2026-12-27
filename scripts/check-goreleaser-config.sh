#!/usr/bin/env bash
# check-goreleaser-config.sh <goreleaser> <.goreleaser.yml>
#
# `goreleaser check` over the release configuration: the config loads,
# validates and uses no deprecated keys. GoReleaser refuses to check outside
# a git repository with a remote (its scm release settings resolve the
# repository from it), so the config is checked from a throwaway repository
# whose origin names this one; nothing is fetched.
set -euo pipefail

if [[ $# -ne 2 ]]; then
	echo "usage: $0 <goreleaser> <.goreleaser.yml>" >&2
	exit 2
fi
goreleaser="$(cd "$(dirname "$1")" && pwd)/$(basename "$1")"
config="$2"

work="$(mktemp -d "${TEST_TMPDIR:-${TMPDIR:-/tmp}}/goreleaser-check.XXXXXX")"
trap 'rm -rf "$work"' EXIT
cp "$config" "$work/.goreleaser.yml"

# Release builds run with the Green Tea garbage collector off (#9156: a
# long-running supervisor hit "fatal error: found pointer to free object" under
# it). Every build entry must set GOEXPERIMENT=nogreenteagc in its env.
builds_count="$(awk '/^[^ #]/ { in_builds = ($0 ~ /^builds:/); next } in_builds && /^  - / { n++ } END { print n+0 }' "$config")"
nogreentea_count="$(awk '/^[^ #]/ { in_builds = ($0 ~ /^builds:/); next } in_builds && /^      - GOEXPERIMENT=nogreenteagc$/ { n++ } END { print n+0 }' "$config")"
if [[ "$builds_count" -eq 0 || "$nogreentea_count" -ne "$builds_count" ]]; then
	echo "$config: $nogreentea_count of $builds_count builds set GOEXPERIMENT=nogreenteagc in env, want all (#9156)" >&2
	exit 1
fi

cd "$work"
git init --quiet
git remote add origin https://github.com/gastownhall/gascity.git
HOME="$work" "$goreleaser" check
