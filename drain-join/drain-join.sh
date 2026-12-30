#!/usr/bin/env bash
# drain-join.sh FOLDER
#
# One real workflow on a real gc: a drain over some work items, then a step that joins the results.
# gc makes the city, slings the formula, expands the drain and finalizes the workflow, with its own
# control dispatcher. A loop plays the worker: it claims steps with `gc hook --claim` and closes them.
# No model, no API key, no network. The first call of gc in a new home takes half a minute.
#
#   SHAPE=launch      the drain works through the convoy the workflow was slung on (`implement --on <convoy>`)
#   SHAPE=repointed   a first step plans the items and points the root's gc.input_convoy_id at them, the way
#                     build-basic's decompose step does; the convoy it was slung on stays open
#   STORAGE=split|single   CONTEXT=separate|shared   ITEMS=3
#   LATER=0           steps after the join, to time claims after the drain. Before every second one the last item is
#                     opened again: that claim's check ends at the items and never asks for the drain's record.
#   ROOTED=1          once the last item is done, every claim is `gc hook --claim --root <workflow>`: the worker stays
#                     with this workflow. A check that fails is an error there, a plain claim keeps the step.
#
# Needs gc, bd, dolt, tmux, git and jq on PATH, and a FOLDER that does not exist yet.
# Prints every claim, then the state of every step. Exit 0: the join was handed out and the workflow passed.
set -uo pipefail

mkdir "${1:?a folder that does not exist yet}" && cd "$1" || exit 2
W=$PWD SHAPE=${SHAPE:-launch} STORAGE=${STORAGE:-split} CONTEXT=${CONTEXT:-separate} ITEMS=${ITEMS:-3} LATER=${LATER:-0} ROOTED=${ROOTED:-0}
export HOME=$W/home LANG=C.UTF-8 DOLT_DISABLE_EVENT_FLUSH=1
unset GC_CITY GC_CITY_PATH GC_AGENT GC_ALIAS GC_TEMPLATE GC_SESSION_ID GC_SESSION_NAME BEADS_DIR BEADS_ACTOR
mkdir home
git config --global user.name demo && git config --global user.email demo@example.com
dolt config --global --add user.name demo >/dev/null && dolt config --global --add user.email demo@example.com >/dev/null

fail() { echo "STOPPED: $1"; tail -n 5 "$W/err"; exit 2; }
one() { jq -Rsr '[match("\\{(?:[^{}]|\\{(?:[^{}]|\\{[^{}]*\\})*\\})*\\}"; "g").string | fromjson?] | last // {}'; }
bead() { gc bd show "$1" --json 2>/dev/null </dev/null | jq -c 'if type == "array" then .[0] else . end'; }
middle() { sort -n | awk '{v[NR] = $1} END {print NR ? v[int((NR + 1) / 2)] : "-"}'; }
convoy_of() { # TITLE N: N work items and a convoy over them; prints the convoy
  local ids=() id
  for i in $(seq "$2"); do
    id=$(gc bd create "$1 $i" --type task --json 2>"$W/err" </dev/null | jq -r .id) && [ -n "$id" ] || return 1
    ids+=("$id")
  done
  gc convoy create "$1, all" "${ids[@]}" --json 2>"$W/err" </dev/null | one | jq -r '.convoy_id // empty'
}

gc init --template empty --no-start --skip-provider-readiness --yes --name demo --storage "$STORAGE" city >out 2>err </dev/null || fail "gc init"
cd city || exit 2
gc agent add --name worker >../out 2>../err </dev/null || fail "gc agent add"
printf 'provider = "stand-in"\n' > agents/worker/agent.toml
printf '\n[providers.stand-in]\ncommand = "sleep"\nargs = ["3600"]\n' >> city.toml

{
  printf 'formula = "parts-then-join"\ndescription = "Work on every item of a convoy, then join the results."\n'
  printf '\n[requires]\nformula_compiler = ">=2.0.0"\n'
  a_step() { printf '\n[[steps]]\nid = "%s"\ntitle = "%s"\nmetadata = { "gc.run_target" = "worker" }\n' "$1" "$2"; [ -z "${3:-}" ] || printf 'needs = ["%s"]\n' "$3"; }
  if [ "$SHAPE" = repointed ]; then a_step plan "Plan the items"; a_step parts "Work on each item" plan; else a_step parts "Work on each item"; fi
  printf '\n[steps.drain]\ncontext = "%s"\nformula = "one-part"\n' "$CONTEXT"
  [ "$CONTEXT" != shared ] || printf '\n[steps.drain.item]\nsingle_lane = true\n'
  a_step join "Join the results" parts
  before=join
  for i in $(seq "$LATER"); do a_step "later-$i" "Later step $i" "$before"; before=later-$i; done
} > formulas/parts-then-join.toml

cat > formulas/one-part.toml <<'TOML'
formula = "one-part"
description = "Do one item of the convoy."

[requires]
formula_compiler = ">=2.0.0"

[[steps]]
id = "do"
title = "Do one item"
description = "The item is {{issue}}."
TOML

echo "gc $(gc version 2>/dev/null | head -n 1), $(bd version | cut -d' ' -f1-3), $(dolt version | head -n 1); shape $SHAPE, storage $STORAGE, drain context $CONTEXT, $ITEMS items$([ "$ROOTED" = 0 ] || echo ", claims after the drain with --root")"
if [ "$SHAPE" = repointed ]; then launch=$(convoy_of request 1); else launch=$(convoy_of item "$ITEMS"); fi
[ -n "$launch" ] || fail "the convoy to sling"
root=$(gc sling worker "$launch" --on parts-then-join --json 2>../err </dev/null | one | jq -r '.workflow_id // empty')
[ -n "$root" ] || fail "gc sling"
echo "slung on convoy $launch, workflow $root"

# gc's own dispatcher, started the way gc starts it for a city.
name=core.control-dispatcher
GC_CITY=$PWD GC_CITY_PATH=$PWD GC_AGENT=$name GC_ALIAS=$name GC_TEMPLATE=$name GC_SESSION_ID=$name GC_SESSION_NAME=$name \
  gc convoy control --serve --follow $name >../dispatcher.log 2>&1 </dev/null &
dispatcher=$!
trap 'kill $dispatcher 2>/dev/null; bd dolt stop >/dev/null 2>&1' EXIT

# The worker's session, registered by gc. Its provider is `sleep`: the loop below works in its name.
session=$(gc session new worker --no-attach --json 2>../err </dev/null | one | jq -r '.session_id // empty')
[ -n "$session" ] || fail "gc session new"
sname=$(bead "$session" | jq -r .metadata.session_name)
export GC_CITY=$PWD GC_CITY_PATH=$PWD GC_SESSION_ID=$session GC_SESSION_NAME=$sname GC_TEMPLATE=worker GC_AGENT=$sname GC_ALIAS=$sname BEADS_ACTOR=$sname

start=$SECONDS joined=no join_ms=- items_done=0 refused=0
: > ../item.ms; : > ../later.ms; : > ../later-no-lookup.ms; settled=yes
while [ $((SECONDS - start)) -lt $((90 + 25 * (ITEMS + LATER))) ]; do
  t=$(date +%s%N)
  scope=(); [ "$ROOTED" = 0 ] || [ $items_done -lt "$ITEMS" ] || scope=(--root "$root")
  gc hook --claim "${scope[@]}" --json >../claim 2>../claim.err </dev/null
  ms=$((($(date +%s%N) - t) / 1000000))
  grep -h 'input convoy' ../claim.err | sed "s/^/$((SECONDS - start)) s: /"
  if [ ${#scope[@]} -gt 0 ] && [ -z "$(one < ../claim | jq -r '.action // empty')" ]; then
    refused=$((refused + 1)); echo "$((SECONDS - start)) s: a claim with --root failed after $ms ms: $(tail -n 1 ../claim.err)"
  fi
  step=$(one < ../claim | jq -r 'select(.action == "work") | .bead_id // empty')
  if [ -z "$step" ]; then
    [ "$(bead "$root" | jq -r .status)" != closed ] || break
    sleep 1; continue
  fi
  bead "$step" > ../step
  title=$(jq -r .title ../step)
  echo "$((SECONDS - start)) s: claimed \"$title\"${scope[0]:+ with --root} in $ms ms"
  case $title in
    "Plan the items")
      parts=$(convoy_of item "$ITEMS") && [ -n "$parts" ] || fail "the planned convoy"
      gc bd update "$root" --set-metadata "gc.input_convoy_id=$parts" >../out 2>../err </dev/null || fail "pointing the root at the planned items" ;;
    "Do one item")
      echo "$ms" >> ../item.ms; items_done=$((items_done + 1))
      item=$(jq -r '.description | capture("item is (?<id>[^ ]+)[.]$").id' ../step)
      gc bd close "$item" --reason done >../out 2>../err </dev/null || fail "closing the item" ;;
    "Join the results") joined=yes join_ms=$ms ;;
    "Later step"*)
      if [ $settled = yes ]; then
        echo "$ms" >> ../later.ms; settled=no; gc bd reopen "$item" >../out 2>../err </dev/null || fail "opening the item again"
      else
        echo "$ms" >> ../later-no-lookup.ms; settled=yes; gc bd close "$item" --reason done >../out 2>../err </dev/null || fail "closing the item"
      fi ;;
  esac
  { gc bd update "$step" --set-metadata gc.outcome=pass && gc bd close "$step" --reason done; } >../out 2>../err </dev/null || fail "closing the step"
done

echo "after $((SECONDS - start)) s, the workflow's own beads:"
for state in open in_progress blocked closed; do   # gc's own reader over the city's store and the graph's
  gc ready --metadata-field "gc.root_bead_id=$root" --status $state --json --limit 0 2>/dev/null </dev/null
done | jq -s add > ../steps
jq -r '.[] | "  \(.metadata["gc.kind"] // "step") | \(.title) | \(.status) \(.metadata["gc.outcome"] // "-") | \(.close_reason // "")"' ../steps | sort
bead "$root" > ../root
jq -r '"  root | \(.title) | \(.status) \(.metadata["gc.outcome"] // "-") | \(.close_reason // "")", "  the root: gc.input_convoy_id=\(.metadata["gc.input_convoy_id"]), slung on \(.metadata["gc.var.convoy_id"])"' ../root
echo "  convoy $launch, the one it was slung on: $(bead "$launch" | jq -r .status)"
jq -r '.[] | select(.metadata["gc.kind"] == "drain") | "  the record gc wrote on the drain step: gc.drain_state=\(.metadata["gc.drain_state"]) gc.drain_parent_convoy_id=\(.metadata["gc.drain_parent_convoy_id"]) gc.drain_count=\(.metadata["gc.drain_count"])"' ../steps
[ "$ROOTED" = 0 ] || echo "  claims with --root that failed: $refused"
echo "CLAIMS shape=$SHAPE storage=$STORAGE context=$CONTEXT items=$ITEMS rooted=$ROOTED refused=$refused an_item_ms=$(middle < ../item.ms) the_join_ms=$join_ms a_later_step_ms=$(middle < ../later.ms) without_the_lookup_ms=$(middle < ../later-no-lookup.ms)"
[ $joined = yes ] && [ "$(jq -r '.metadata["gc.outcome"]' ../root)" = pass ] && { echo "RESULT: the join ran, the workflow passed"; exit 0; }
echo "RESULT: the join never ran"
exit 1
