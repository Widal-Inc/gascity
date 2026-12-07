# Baseline refresh at upstream 113c77838

The new baseline starts from upstream main
`113c77838c3e31a25d60c9402a3a2a44c34e3c09` (6 December 2026).
It carries 22 of the 23 non-merge commits on `baseline/her-551-a8aa15f`:
the original 17, four from fork PR 14, the PR 15 backport, and the
baseline adaptation of PR 16 (published through fork PR 20).
It also carries six follow-up source commits from fork PRs 22, 23, 24 and 26:
three review repairs and the foreground-provider/setup correction.

The review branch is `polecat/wgc-h7s.1`, targeting the new
`baseline/her-710-113c778`. The target was created at the exact upstream
commit above. This replay does not replace the previous baseline or move
the factory pin; the factory takes the new baseline in a separate pin
change after review. The repairs to the previous baseline are separate PRs.

## Patch inventory

Upstream PR states below were rechecked on 7 December 2026. “Ours only” means
the carried change has no matching merged upstream patch or identified
published upstream PR. It does not imply a decision to keep it private.
Fork-only follow-ups remain necessary for correctness or regression coverage
of the carried changes. Unpublished drafts still follow the operator's
upstream review process; this refresh publishes nothing upstream.

| Source commit | Replay commit | Patch | Upstream status and reason |
|---|---|---|---|
| `c3dfeef8f` | `be4190934` | perf(dispatch): backport upstream idle and cross-rig fixes | Upstream PRs open: [#3894](https://github.com/gastownhall/gascity/pull/3894), [#9073](https://github.com/gastownhall/gascity/pull/9073). Combined backport of the two published dispatcher/core optimizations. |
| `c64f287d9` | `f46c62871` | fix(drain-ack): hold a draining seat's claims until its runtime has stopped | Upstream PR open: [#9743](https://github.com/gastownhall/gascity/pull/9743). Legacy half of the published hold-until-stop fix. |
| `c45e24968` | `1066d8072` | fix(core): keep suspended rigs out of cross-rig-deps' batched read | Ours only. Suspended-rig exclusion follow-up to #9073; not in its published diff. |
| `06c827c13` | `a796f583d` | test(core): cover a cross-rig lookback made only of order records | Ours only. Fork regression for an all-order-tracking lookback. |
| `8cab827c4` | `b49b28b54` | fix(drain-ack): keep the execution backstop off a claim held for a pending stop | Upstream PR open: [#9743](https://github.com/gastownhall/gascity/pull/9743). Execution-backstop part of the published drain fix. |
| `fcdb49451` | `5908e38c1` | fix(drain-ack): hold a draining seat's claims for the stop under the v2 reconciler too | Upstream PR open: [#9743](https://github.com/gastownhall/gascity/pull/9743). V2 half of the published hold-until-stop fix. |
| `d62d40908` | `748ec5c2d` | fix(sessions): judge a session's claim stamp against its bead | Upstream PR open: [#9792](https://github.com/gastownhall/gascity/pull/9792). Published handoff/claim-ownership fix. |
| `e49300965` | `ebf38bfc8` | fix(core): walk each bead when cross-rig-deps' batched read skips one | Ours only. Per-bead fallback when a batch omits IDs or crosses class boundaries. |
| `bd2a0d906` | `6376bf0de` | test(reconciler): stamp the veto tests' claim on the row under test | Ours only. Fork veto-fixture correction: stamp only the session under test. |
| `70f84cc8a` | `d4ca6c499` | fix(sessions): follow-ups to gc hook current's claim check | Upstream PR open: [#9792](https://github.com/gastownhall/gascity/pull/9792). Published hook-current diagnostic follow-up. |
| `84e8fdf4e` | `73e36c73d` | fix(core): cross-rig-deps reads only the skipped beads and logs its fallback | Ours only. Skipped-ID-only fallback and temporary-capture cleanup. |
| `fd5fd812e` | `710093b00` | test(dispatch): run the serve loop's real wake wait through work-query failure events | Ours only. Real serve-loop wake regression for work-query failures. |
| `1188d06f8` | `d3292fd4f` | test(reconciler): review follow-ups to the veto tests' claim stamp | Ours only. Veto-fixture comment and runtime-name follow-up. |
| `88a00c1b8` | `156c555d8` | test(census): bank the cross-rig-deps kill test's subprocess call | Ours only. Source-resource ledger for the fork kill-test subprocess. |
| `c68b47c49` | `713b1c663` | fix(wait): a session waits asleep for itself where no controller answers | Ours only. No-controller self-wait support; no corresponding upstream PR found. |
| `fb54057fc` | `58ddd3572` | test(wait): seed and read the box test's session rows through the session store | Ours only. Box self-wait fixture uses the session store. |
| `e63ea01f6` | `a9839f118` | fix(wait): accept a no-controller self-wait only for a session a controller started | Ours only. Controller-start generation proof for the self-wait exception. |
| `e80995b6e` | `48f182fba` | perf: reduce idle store subprocesses | Ours only. Mixed-tier list capability probe, nudge-read reuse and quiet-event read elimination; upstream draft remains unpublished. |
| `d198c6d84` | `3f0505f46` | perf: skip reads before cached exec clocks are due | Ours only. Cached exec-order cooldown and bounded client-filtered list follow-up. |
| `57690319a` | `8132df209` | fix(storage): preserve optional bd pins in managed probes | Ours only. Managed optional-PATH pin compatibility fix. |
| `bc8422d15` | `829c419bd` | fix(beads): retain pinned rows in combined tier reads | Ours only. Pinned/custom-status parity fix for combined tier lists. |
| `838d38b60` | Dropped | fix(session): keep fresh workers alive after anchor handoff | Merged upstream: [#9506](https://github.com/gastownhall/gascity/pull/9506). Dropped: stable patch-id a393a46a112e5876e2ff404d9d0af659a9c8fed1 matches upstream 77143ecd18ff6f0199dfee3a412825f1fd9fa8a2. |
| `6c853d97c` | `924f098c1` | perf(reconciler): carry census reuse onto baseline | Upstream PR open: [#9625](https://github.com/gastownhall/gascity/pull/9625). Adapted census-reuse subset; upstream read-attribution machinery is not carried. |
| `f6e1c49f3` | `6c8eb1c4f` | fix(drain-ack): retain work started during a stop | Ours only. Review repair for the inherited race in `fcdb49451` / `5908e38c1`, published first as fork [PR 23](https://github.com/Widal-Inc/gascity/pull/23) into the previous baseline. No upstream post made. |
| `64131f191` | `2afb5c839` | fix(beads): preserve per-tier default status visibility | Ours only. Review repair for the mixed-tier default-status broadening in `bc8422d15` / `829c419bd`, merged first through fork [PR 24](https://github.com/Widal-Inc/gascity/pull/24) into the previous baseline. No upstream post made. |
| `8869530f8` | `354825186` | fix(drain-ack): retain legacy claims started after census | Ours only. Factory-first legacy release repair in fork [PR 26](https://github.com/Widal-Inc/gascity/pull/26); no merged upstream equivalent or published upstream PR identified. |
| `5aa6a18fe` | `f71a3a2ce` | fix(drain-ack): preserve legacy early-exit releases | Ours only. Required PR 26 follow-up for an acknowledged runtime that exits before stop-pending is persisted. |
| `9f21080f1` | `d9ae29b60` | fix(codex): keep tool execution within the worker session | Ours only. Existing factory fix from fork [PR 22](https://github.com/Widal-Inc/gascity/pull/22); current upstream has no matching foreground builtin-provider change. |
| `800ede9dd` | `6cb39d473` | fix(codex): align setup with foreground execution arguments | Ours only. PR 22 compatibility follow-up: tested CLI pin and auth-free launch/resume/exec parser checks; no upstream equivalent identified. |

## Review repairs

### Started work during a v2 stop

Independent review of fork PR 21 reproduced an inherited race: a hook can
record that work started after stop planning but before the provider stop
completes. Releasing held claims from the planned session row then reopens
and unassigns started work.

The repair reads the authoritative session row after stop confirmation,
bypassing the census cache. Release requires the same session incarnation
and a pending stop. Unreadable or changed evidence retains the claims; the
execution-stalled fallback cannot release a held claim from its older
snapshot.

Because the previous baseline also contained this defect, the repair was
first committed there as
`f6e1c49f34c7883b6fc9133d313c0810c9feb7b8` and published in fork PR 23,
targeting `baseline/her-551-a8aa15f`. The unchanged patch was then carried
here as `6c8eb1c4f792915fe4b903694d763277701ea8d3`. Both have stable
patch-id `a9ab4556da2f73ab0dadf900b098532e94875b44`.

The production stop-transaction regression performs a real work-start CAS
after planning. Its eight cases cover orphaned and execution-stalled stops,
shared and split stores, and raw and primed stale session caches. Eight
additional cases retain claims when session evidence is unavailable or
changes. The factory repair's exact source head passed 193 top-level CLI
tests, 376 XML cases, with no failures or skips. The baseline carry also
passed the normal pre-commit lint for all 74 CLI targets, generation and
docs sync. Final baseline-head commands, results and named-test coverage
are recorded with the work bead separately from the initial replay evidence
below.

### Default status visibility in mixed-tier reads

The second review found that preserving ephemeral pinned and custom statuses
with a combined `bd list --all` also exposed durable and no-history rows that
the previous default reads omitted. Raw pinned and custom statuses normalize
to open, so filtering the normalized rows cannot restore the original
visibility or ordered limits.

The repair retains the existing parallel per-tier reads for default queries,
letting `bd` own its configured status categories. Explicit-status and
all-status queries retain the single-read optimization. The expanded real-bd
fixture compares both adapters across durable, no-history and ephemeral rows,
including custom done, frozen and active statuses and ascending and descending
client limits.

This repair landed first in the previous baseline through fork
[PR 24](https://github.com/Widal-Inc/gascity/pull/24), source
`64131f191e1f59dbee026a68639d914e174aa1da`, and was carried unchanged here
as `2afb5c83988344e6624637d59b5cfa3cd9b6b548`. Their stable patch-id is
`8edb5b7ac4d2c6b8d7bd199afdb9d35767602f68`. All fourteen real-bd
status-and-limit cases passed there. Explicit configured custom-status
selectors remain outside that parity claim: the pinned `bd query` rejects
them before comparison. No new live performance measurement is claimed.

### Started work during a legacy stop

The second review's stale-census candidate was reproduced through the
production legacy finalizer: a real work-start CAS after the census caused
the stopped session's started claim to reopen and lose its assignee. The
fresh-census control retained that claim.

The complete factory-first repair merged through fork
[PR 26](https://github.com/Widal-Inc/gascity/pull/26), merge
`bfa10b3d9ca2eca14c0136c9ef59748611d076e8`. Both source commits are carried
in order, unchanged:
`8869530f85151d67f9d76a88a500f17e8a020cc2` → `3548251864c76b8437b69f3d96ff0a3c6d2b3d43`, then
`5aa6a18fe05f27124c5ca7169ef2511611696ad9` → `f71a3a2ce56cb0998a8663748d6754dba39544c5`.
The combined stable patch-id on both baselines is
`f3af9dbd731541e413c8a38682aa23168e400e5f`.

After runtime-stop confirmation, both reconcilers read authoritative session
evidence, bypassing stale census caches. Release requires the same session,
generation, runtime token and name, lifecycle state and reason. Missing,
unreadable or changed evidence retains the claim, and started work is judged
from the live row. The legacy path also handles an acknowledged agent that
exits before its row is marked stop-pending; v2 retains its own pending-stop
prerequisite at the release boundary. The second source commit preserves that
early-exit behavior and its production-path regressions.

The original diagnostic's passing control and failing stale-census assertion
are retained with the work bead. Its interrupted remaining nogo work is
failure evidence, not a lint pass. Final baseline validation covers the
carried production-path race, stale-cache, moved-evidence and early-exit cases.

### Foreground provider and compatible setup

Fork [PR 22](https://github.com/Widal-Inc/gascity/pull/22) merged into the
previous baseline after the original replay inventory was made. Its existing
fixes are carried here too:
`9f21080f18008837f8a022dd81145b8d5ef8b9d5` → `d9ae29b6030ba4f70688f14372500c0b1515f291`, then
`800ede9ddba114d4949a142c0db96865b9482f69` → `6cb39d473ecb8fe3001c31e3e0e872fc061e1d0c`.
Each source/replay pair has the same stable patch-id.

The builtin Codex provider passes `--no-daemon` so its tool executor shares
the worker session's lifetime. Explicit launch and resume overrides continue
to own their arguments. Setup pins the tested 0.174.0 CLI and checks the
launch, resume and exec parser forms without model calls, for new installs,
existing binaries and version overrides. An incompatible binary reports an
upgrade command. The configuration, worker-boundary and setup regressions
travel with the production changes. This replay does not reconfigure running
sessions or retroactively revoke existing detached executors.

The four newly carried source commits were checked against upstream main
`0d8474215a9e36b4f28113f3374f5b1a1ee75b8b` on 7 December 2026:
`git cherry` found no patch-equivalent commit, and the upstream histories of
the builtin profile and setup script contain no `--no-daemon` change. The
review target remains frozen at `113c77838`.

## Dropped patch and overlap checks

Only `838d38b60626c1e98c34697cc8bb64f58f0a1cd7` was dropped.
Its stable patch-id, `a393a46a112e5876e2ff404d9d0af659a9c8fed1`, matches
upstream `77143ecd18ff6f0199dfee3a412825f1fd9fa8a2`
([PR 9506](https://github.com/gastownhall/gascity/pull/9506)).
The Git patch-equivalence audit reports that one equivalent patch and
22 non-equivalent patches.

Upstream already includes
[PR 8776](https://github.com/gastownhall/gascity/pull/8776), which shares
creation waves across independent legacy pools. That is separate from the
carried per-tick session census reuse. It does not replace the census patch,
and no carried patch was dropped on that basis.

## Replay resolutions

- `work_release.go`: preserve upstream's configured named-identity claim
  protection and describe the carried stop hold under both reconcilers.
  Both conflicts in this file were comment conflicts.
- `cmd_nudge_test.go`: retain upstream's unopened-store status regressions
  and the carried observation-read regressions. Both sides appended tests
  at the end of the file; no production logic was changed to resolve it.
- `TestBdStoreCityOptionsDetectUnifiedListFromPinnedBinary`: request explicit
  open status when exercising the pinned binary's combined-list capability.
  The default query deliberately uses separate reads after the status repair.
  The original fixture failed in final validation; `292b741dd` changes only
  that fixture, retaining its capability, flag, row and one-call assertions.
  The same fixture correction for the previous baseline is tracked by
  `wgc-lu9`; production behavior is unchanged.
- Bazel source declarations were regenerated with `make bazel-sync` after
  all replays; it produced no additional diff.
- The new CLI instruction-routing row took root `AGENTS.md` from 19,999 to
  20,034 bytes, exceeding its 20,000-byte policy. Shortening the shared
  introduction preserves both the routing row and the local-instructions
  rule, bringing the file to 19,978 bytes. Docs sync then passed.

## Pending fork work

Fork PRs 17, 18 and 19 were still open and unmerged on 7 December 2026. They are
not part of this baseline replay, and their branches were left untouched.
In particular, PR 17's session-cap fairness work remains pending and needs
its own review and integration decision. No claim is made that upstream's
creation-wave change implements that fairness behavior.

## Initial replay validation

The production replay at
`924f098c1a248bbd70cb3cb19b075a76b3ca127f` passed the checks below.
Its original audit commit,
`e8737d11824c44da4a1a13201d5de20dd1772d94`, changed contributor
documentation only. These results predate the follow-up carries above.

| Check | Result |
|---|---|
| Bazel production build, `//cmd/gc:gc` | Pass; the built binary also answered `gc version` with `dev` |
| Filtered `//cmd/gc:gc_test`, `//internal/beads:beads_test`, `//internal/bootstrap/packs/core:core_test`, `//internal/session:session_test`, with nogo enabled | All four targets pass; 1,397 top-level tests pass, four top-level unit-lane skips; 1,134.155 seconds including build and lint |
| Every retained patch's named regression functions | Pass across the unit and real-bd integration runs; renamed tests are matched to their final names |
| Upstream drain-ack and work-release controls | 54 top-level tests pass, no skips, including configured named-identity protection |
| Real-bd combined-list status parity | All ten TierBoth/TierWisps cases pass, no skips; 40.56 seconds of test execution |
| Unfiltered bd boundary, metadata, events, test-policy, schema freshness and docs-sync targets | 14 of 15 pass initially; the root instruction-budget failure above was corrected and docs sync passes afterward |
| Source-resource census | Pass; no ledger regeneration or policy relaxation required |
| Shell guards, hook ownership, formatting and whitespace | Pass |
| CLI/config reference regeneration from the Bazel-built generators | Pass, no generated diff |

The main filter selects the functions in every carried test file. Its full
expanded command, selection, named-test coverage check, XML and raw logs are
recorded with the work bead. The ordinary unit-lane skips cover two managed
Dolt listener fixtures, one real-Dolt workflow fixture and the pinned-bd
source-build fixture. Host-binary probe subcases and unsupported conditional
close-notification subcases also skip. No required carried regression is
counted as passing through a skip.

The census regression reports two session-census reads and five total bd
runner calls on an ordinary patrol tick, including relocated sessions. This
is a deterministic test result, not a new live CPU measurement.

An intermediate partial-tree pre-commit lint run was interrupted after
996.145 seconds and is not a pass. Conflict-resolution commits used the
manual beads hook chain while repeated lint was deferred; the completed
production tree's normal Bazel validation, including nogo, passed afterward.

Full `make check` / `bazel test //...`, acceptance, full integration tiers
and split-strict were not run for this refresh. No hosted-CI or independent
review pass is claimed; those remain with the refinery. No upstream-main
failure needed an out-of-scope product fix in the completed scoped checks.

## Final carry validation evidence

The final baseline build, named regressions for the original 22 retained
patches, legacy/v2 stop-release controls, provider packages, setup checks,
policy gates and real-bd parity are recorded with work bead `wgc-h7s.1` and
fork PR 21. That record names the exact validated full head, commands,
results, skipped cases and checks not run. The original replay results above
are historical evidence and do not substitute for that final-head run.

The carry evidence directory is
`/data/widal-city-home/codex-sessions/wc-wisp-j39bp/scratchpad/h7s-r4-evidence`.
It contains source/replay stable patch identities, expanded commands, raw
logs, XML and the required-regression coverage report. Independent review and
merge disposition remain the refinery's responsibility.
