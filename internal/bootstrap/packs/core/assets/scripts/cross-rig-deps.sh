#!/usr/bin/env bash
# cross-rig-deps — convert satisfied cross-rig blocks to related.
#
# Replaces the deacon patrol cross-rig-deps step. When an issue in one
# rig closes, dependent issues in other rigs stay blocked because
# computeBlockedIDs doesn't resolve across rig boundaries. This script
# converts satisfied cross-rig blocks deps to related, preserving the
# audit trail while removing blocking semantics.
#
# Uses a fixed lookback window (15 minutes) to find recently closed
# issues. Idempotent — converting an already-related dep is a no-op.
#
# Becomes unnecessary when beads supports cross-rig computeBlockedIDs.
#
# Runs as an exec order (no LLM, no agent, no wisp).
set -euo pipefail

# Trace bd invocations to $GC_BD_TRACE when set (no-op otherwise).
__SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC1091
. "$__SCRIPT_DIR/_bd_trace.sh" "cross-rig-deps"
# shellcheck disable=SC1091
. "$__SCRIPT_DIR/order_outcome.sh"

CITY="${GC_CITY:-.}"
LOOKBACK="${CROSS_RIG_LOOKBACK:-15m}"

# Step 1: Find recently closed issues.
# Use a fixed lookback window rather than tracking patrol time.
SINCE=$(date -u -d "-${LOOKBACK%m} minutes" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || \
        date -u -v-"${LOOKBACK%m}"M +%Y-%m-%dT%H:%M:%SZ 2>/dev/null) || exit 0

# Use the query language rather than --closed-after: HTTP-backed stores
# (e.g. maintainer-city) don't serve the listIssues ClosedAfter filter, but
# they do serve bd query. Dolt/local rigs support both; query gives one
# shape that works everywhere. --limit 0 asks for every match: bd before
# v1.3.1 caps an unflagged query at 50 rows even when piped, and the
# cross-rig dependents of any close past the cap would stay blocked with
# nothing logged.
#
# No `|| exit 0` here: a real bd refusal must fail the order with bd's own
# exit code (and its message must reach stderr), not look like "nothing
# closed recently". The one refusal that is not a failure is a city whose
# beads provider is not bd (file- or exec-backed): there is nothing for this
# order to do there, so the run is declared skipped. Only a genuine empty
# result exits 0 otherwise.
#
# Each capture of gc's stderr is removed however the script ends: an order
# that outlives its timeout is ended by a signal to its process group, which
# can land while gc runs.
QUERY_ERR_FILE=$(mktemp)
trap 'rm -f "$QUERY_ERR_FILE"' EXIT
QUERY_RC=0
CLOSED=$(gc bd query "status=closed AND closed>\"$SINCE\"" --json --limit 0 2>"$QUERY_ERR_FILE") || QUERY_RC=$?
QUERY_ERR=$(cat "$QUERY_ERR_FILE")
rm -f "$QUERY_ERR_FILE"
if [ "$QUERY_RC" -ne 0 ]; then
    case "$QUERY_ERR" in
        *"only supported for bd-backed beads providers"*)
            echo "cross-rig-deps: city is not a bd bead store; nothing to resolve there"
            order_outcome_scope_skipped city "not a bd bead store"
            order_outcome_set skipped "not a bd bead store"
            order_outcome_write
            exit 0
            ;;
    esac
fi
[ -z "$QUERY_ERR" ] || printf '%s\n' "$QUERY_ERR" >&2
[ "$QUERY_RC" -eq 0 ] || exit "$QUERY_RC"
if [ -z "$CLOSED" ] || [ "$CLOSED" = "[]" ]; then
    exit 0
fi

# Step 2: For each closed issue, check for cross-rig dependents.
# Capture jq output into variables (instead of piping into the loops) so
# producer failures still trip pipefail+set -e fail-loud, and the loop
# bodies run in the parent shell — RESOLVED is incremented in scope and
# survives to the summary echo below.
#
# Order-tracking beads are left out. Every order run creates one and closes
# it, so in a busy city they are nearly all of the lookback's closes (82 of 83
# in a 20-minute sample of one city), and none is ever a blocker: a dependency
# lookup per tracking bead on every run is pure cost. A bead with no label
# list is kept, and a row whose id is empty is dropped.
#
# Match beads.ReadinessWorkOutcome before either dependency read. A blocked
# close keeps its edges unless a formula step passed.
RESOLVED=0
CLOSED_IDS=$(echo "$CLOSED" | jq -r '.[]
    | select(((.labels // []) | if type == "array" then index("order-tracking") else null end) == null)
    | (.metadata // {}) as $m
    | select($m["gc.work_outcome"] != "blocked" or
             (($m["gc.step_ref"] // "") != "" and $m["gc.outcome"] == "pass"))
    | .id // empty
    | select(. != "")' 2>/dev/null)
[ -n "$CLOSED_IDS" ] || exit 0
# Bead-id prefixes of suspended rigs. A suspended rig is left cold: any bd
# read restarts its retired proxy, so its beads wait for it to resume.
SUSPENDED_PREFIXES=$(gc rig list --json 2>/dev/null \
    | jq -r '(.rigs // [])[] | select(.hq != true and .suspended == true) | .prefix' 2>/dev/null) || SUSPENDED_PREFIXES=""
if [ -n "$SUSPENDED_PREFIXES" ]; then
    CLOSED_IDS=$(printf '%s\n' "$CLOSED_IDS" | while IFS= read -r closed_id; do
        grep -qxF -- "${closed_id%%-*}" <<<"$SUSPENDED_PREFIXES" || printf '%s\n' "$closed_id"
    done)
    [ -n "$CLOSED_IDS" ] || exit 0
fi

# One batched dependents read answers the common case, a lookback where no
# closed bead has an external dependent, in a single bd call. It does not say
# which closed bead each dependent hangs off, so when it finds an external
# dependent the per-bead walk below reads every closed bead to do the
# conversion. The walk also reads every closed bead when the batched read gives
# no usable answer (a bd without multi-id dep list, a proxied bd that cannot
# read one of the ids, or gc refusing a batch that holds a bead the class
# binding owns), and the run says so. gc's stderr goes on to the order log
# either way.
#
# Given more than one id, bd skips an id it cannot resolve, or one with no
# issue, and still exits 0. It warns on stderr, once per id:
# "warning: resolving <id>: <error> (skipped)" or
# "warning: no issue found: <id> (skipped)". The answer says nothing about a
# skipped bead's dependents, so the walk reads the skipped beads. The error can
# run over more than one line, so a line that opens such a warning or one that
# closes it shows a skip. The batch answered for the other beads, so the walk
# reads only the skipped ones when every line of the batch's stderr is a
# one-line warning about a bead this run asked for, and every closed bead
# otherwise.
CLOSED_ID_LIST=()
while IFS= read -r closed_id; do
    CLOSED_ID_LIST+=("$closed_id")
done <<< "$CLOSED_IDS"
BATCH_ERR_FILE=$(mktemp)
trap 'rm -f "$BATCH_ERR_FILE"' EXIT
BATCH_RC=0
ALL_DEPS=$(gc bd dep list "${CLOSED_ID_LIST[@]}" --direction=up --type=blocks --json 2>"$BATCH_ERR_FILE") || BATCH_RC=$?
BATCH_ERR=$(cat "$BATCH_ERR_FILE")
rm -f "$BATCH_ERR_FILE"
[ -z "$BATCH_ERR" ] || printf '%s\n' "$BATCH_ERR" >&2

# skipped_ids prints the ids the batch skipped, one per line. It fails unless
# each line of the batch's stderr is a one-line skip warning about a bead in
# CLOSED_IDS.
skipped_ids() {
    local line id
    while IFS= read -r line; do
        case "$line" in
            "warning: resolving "*": "*" (skipped)")
                id=${line#"warning: resolving "}
                id=${id%%": "*}
                ;;
            "warning: no issue found: "*" (skipped)")
                id=${line#"warning: no issue found: "}
                id=${id%" (skipped)"}
                ;;
            *) return 1 ;;
        esac
        grep -qxF -- "$id" <<< "$CLOSED_IDS" || return 1
        printf '%s\n' "$id"
    done <<< "$BATCH_ERR"
}

# BATCH_ANSWER is "external" when the batch lists an external dependent,
# "local" when it lists none, and empty when its answer cannot be read.
BATCH_ANSWER=""
if [ "$BATCH_RC" -eq 0 ]; then
    BATCH_ANSWER=$(printf '%s' "$ALL_DEPS" | jq -r 'if type != "array" then empty
        elif any(.[]; (.id // "") | startswith("external:")) then "external"
        else "local" end' 2>/dev/null) || BATCH_ANSWER=""
fi
WALK_IDS=$CLOSED_IDS
case "$BATCH_ANSWER" in
    external) ;;
    local)
        grep -Eq '^warning: (resolving |no issue found: )|\(skipped\)$' <<< "$BATCH_ERR" || exit 0
        if SKIPPED_IDS=$(skipped_ids) && [ -n "$SKIPPED_IDS" ]; then
            WALK_IDS=$SKIPPED_IDS
            echo "cross-rig-deps: the batched dependents read skipped a bead; reading the skipped beads"
        else
            echo "cross-rig-deps: the batched dependents read skipped a bead; reading each closed bead"
        fi
        ;;
    *)
        echo "cross-rig-deps: the batched dependents read gave no usable answer (exit $BATCH_RC); reading each closed bead"
        ;;
esac

# WALK_IDS holds no bead of a suspended rig: the filter above took them out.
while IFS= read -r closed_id; do
    # Find beads that have a blocks dep on this closed issue.
    DEPS=$(gc bd dep list "$closed_id" --direction=up --type=blocks --json 2>/dev/null) || continue
    if [ -z "$DEPS" ] || [ "$DEPS" = "[]" ]; then
        continue
    fi

    # Filter for external (cross-rig) deps. The select() filter may yield
    # zero matches, in which case we skip rather than feed an empty
    # here-string into `read` (which would produce one bogus iteration
    # with dep_id="").
    EXTERNAL_DEPS=$(echo "$DEPS" | jq -r '.[] | select(.id | startswith("external:")) | .id' 2>/dev/null)
    if [ -z "$EXTERNAL_DEPS" ]; then
        continue
    fi
    while IFS= read -r dep_id; do
        if [ -n "$SUSPENDED_PREFIXES" ] && grep -qxF -- "${dep_id%%-*}" <<<"$SUSPENDED_PREFIXES"; then
            continue
        fi
        # Convert blocks → related: remove blocking semantics, keep audit trail.
        gc bd dep remove "$dep_id" "external:$closed_id" 2>/dev/null || true
        gc bd dep add "$dep_id" "external:$closed_id" --type=related 2>/dev/null || true
        RESOLVED=$((RESOLVED + 1))
    done <<< "$EXTERNAL_DEPS"
done <<< "$WALK_IDS"

if [ "$RESOLVED" -gt 0 ]; then
    echo "cross-rig-deps: resolved $RESOLVED cross-rig dependencies"
fi
