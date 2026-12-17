# Baseline refresh through upstream c51cccfae

The release branch starts at `288739ac767d09658012a574ac68cda321f4597c`.
The port follows upstream through `c51cccfae5ecf9939a40c1298d0e3c061530814b`
by fast-forward. The source of the fork changes is
the merged change from `113c77838c3e31a25d60c9402a3a2a44c34e3c09` to
`91862a0de84f7275ff048dbad31a3193ffb9d8a7` (fork PR 21). The comparison
against the shipped line ends at `bfa10b3d9ca2eca14c0136c9ef59748611d076e8`.
The table covers merged changes only. The port does not change downstream
pins or include the proposed workflow-root census change.

## Reconciliation

Compare the two series with
`git range-diff a8aa15f07..bfa10b3d9 113c77838..91862a0de`.
Of 29 shipped non-merge commits, 25 have patch equivalents in the history
of PR 21, including one already upstream. For the other four, the range
diff shows the two release-policy comment adaptations around the named
session rule, changed test and order cursor context, and the instruction
index beside the new runtime entry. PR 21 carries all four.

The table groups the PR 21 commits by behavior. The test column identifies
coverage to run on this base. It does not report previous runs as passes.

| Disposition | PR 21 commits | Behavior and representative tests |
|---|---|---|
| Adjusted | `be4190934`, `710093b00` | Retain deep idle timing and failure backoff. The control scan reads Ready on each leg. See `TestFollowSleepDurationDeepIdleCap` and `TestControlReadyScanHonorsTheWorkOutcomeVeto`. |
| Adjusted | `be4190934`, `1066d8072`, `a796f583d`, `ebf38bfc8`, `73e36c73d`, `156c555d8` | Retain batching, suspended rig and order exclusions, skipped-ID fallback and cleanup. Filter blocked closes before batching or walking. See `TestCrossRigDepsRespectsBlockedWorkOutcomes` and `TestCrossRigDepsReadsTheBeadsTheBatchSkipped`. |
| Kept | `f46c62871`, `b49b28b54`, `5908e38c1`, `6376bf0de`, `d3292fd4f` | Both reconcilers hold claims until confirmed stop. See `TestDrainingSeatKeepsItsClaimUntilItsRuntimeHasStopped` and `TestExecutionBackstopLeavesAClaimHeldForAPendingStop`. |
| Kept | `6c8eb1c4f`, `354825186`, `f71a3a2ce` | Preserve the stop race and early exit repairs from PRs 23 and 26. See `TestSignaledStopKeepsWorkStartedAfterPlanning`, `TestLegacyDrainAckFinalizeKeepsWorkStartedAfterCensus` and `TestLegacyDrainAckExitBeforeStopPendingReleasesHeldClaim`. |
| Kept | `748ec5c2d`, `d4ca6c499` | Validate hook ownership after handoff. See `TestDoHookCurrentRefusesAClaimThatLeftTheSession`. |
| Kept | `713b1c663`, `58ddd3572`, `a9839f118` | Allow self-wait with controller generation evidence. See `TestSessionWaitSleepAllowed` and `TestCmdSessionWaitSleepWhereNoControllerAnswers`. |
| Kept | `48f182fba`, `3f0505f46`, `924f098c1` | Reuse census and quiet order reads while preserving fresh gates. See `TestReconcileTickSessionCensusBDReadBudget` and `TestOrderDispatchQuietEventCheckRechecksCursorBeforeFiring`. |
| Adjusted | `48f182fba`, `8132df209`, `829c419bd`, `2afb5c839`, `292b741dd` | Keep optional pin handling, explicit-status probing and PR 24 tier visibility. Strip both migration consent variables from the list probe. See `TestProbeBDListWithholdsMigrationConsent` and integration test `TestBdStoreUnifiedListStatusVisibilityAgainstRealBd`. |
| Kept | `d9ae29b60`, `6cb39d473` | Preserve PR 22 foreground execution and setup checks. See `TestCodexLaunchAndResumeKeepTheExecutorInTheSession` and `TestWorkerInferenceCodexSetup`. |
| Replaced | `e8737d118`, `dbf023da3`, `a07787320`, `3525f5837`, `4ab575968` | This inventory supersedes the previous baseline report. Keep the instruction budget edit and `TestRootAgentsFileWithinBudget`. |

The shipped handoff change `838d38b60` needs no replay. Upstream ancestor
`77143ecd18` has the same stable patch ID
`a393a46a112e5876e2ff404d9d0af659a9c8fed1`.

## Fork runner selection

The fork selects GitHub-hosted Ubuntu 24.04 runners for Linux jobs and
native runners for Windows and macOS. The policy jobs select these labels
without running code from the pull request. A worker image pin change
still runs the local lanes in the fork. See `TestHostedForkRunnerPolicy`,
`TestHostedForkMacIntegrationCredentials` and
`TestBazelForkRepositoryFromEventContext`. The upstream nightly coverage
job retains its eight-CPU runner. Docs Autofix and permissions are unchanged.

## Upstream boundaries

Upstream `a052e2287` (#8566) is already in the release base. Ready batches
lookups by blocker ID and checks missing IDs in the ephemeral tier.
`TestCachedReadyOverBdBackingHonorsAnEvictedBlockersWorkOutcome` checks
that a reconcile uses one batch and avoids a closed-history scan.
Upstream `c51cccfae` (#10090) shares dependency observations within each
start pass. `TestDependencyProbe_ProbesEachDependencyOncePerPass` compares
one and five dependents, and `TestDependencyProbe_PlannerWaitsOnAWedgedDependencyOnce`
checks the wait bound when the provider stalls.

Control dispatch keeps the store's blocked-work veto. The cross-rig order
uses the same exception as `beads.ReadinessWorkOutcome`. A passing formula
step can satisfy a dependency even if its work outcome is blocked. A pass
on ordinary work leaves a blocked close blocking.

The supported bd range remains at least 1.4.0 and below 1.5.0. The list
probe detects a flag only. Run `TestDoStartRefusesAnOutOfRangePinnedBd`,
`TestReconcileCitiesRefusesOutOfRangeBD` and
`TestBDVersionRangeDoctorCheckJudgesTheCitysPinnedBD` with the upstream
guard in effect.
