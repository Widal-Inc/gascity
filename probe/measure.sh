#!/bin/sh
# measure.sh TOOLS WHICH OUT WORKSPACE: one run of TestCPUProof for the gc build in TOOLS/WHICH, in a clean environment.
# Run it in a systemd scope of its own: the test reads the CPU time of its cgroup.
set -eu
tools=$1 which=$2 out=$3 workspace=$4
other=c
if [ "$which" = c ]; then other=a; fi
# A private address only: the test's database server has no password.
address=$(hostname -I | tr ' ' '\n' | grep -E '^(10\.|192\.168\.|172\.(1[6-9]|2[0-9]|3[01])\.)' | head -n 1)
[ -n "$address" ] || { echo "no private address on this machine" >&2; exit 1; }
mkdir -p "$tools/home-$which"
echo "gc: $("$tools/$which/gc" version) | bd: $("$tools/$which/bd" version | head -n 1) | $("$tools/bin/dolt" version | head -n 1)"
echo "cgroup: $(cat /proc/self/cgroup)"
cd "$workspace/test/acceptance"
exec env -i \
  PATH="$tools/$which:$tools/bin:/usr/local/bin:/usr/bin:/bin" HOME="$tools/home-$which" LANG=C.UTF-8 TERM=xterm TMPDIR=/tmp \
  GC_ACCEPTANCE_GC_BIN="$tools/$which/gc" GC_ACCEPTANCE_BD_BIN="$tools/$which/bd" GC_PROOF_OTHER_GC="$tools/$other/gc" \
  GC_PROOF_DOLT_HOST="$address" GC_PROOF_OUT="$out" GC_PROOF_SAMPLERS="$workspace/probe" GC_PROOF_MODE="${GC_PROOF_MODE:-cycle}" \
  GC_PROOF_RECORDS="${GC_PROOF_RECORDS:-0}" GC_PROOF_SETTLE="${GC_PROOF_SETTLE:-600}" GC_PROOF_STEADY="${GC_PROOF_STEADY:-1800}" \
  "$tools/acceptance.test" -test.count=1 -test.timeout 95m -test.run '^TestCPUProof$' -test.v
