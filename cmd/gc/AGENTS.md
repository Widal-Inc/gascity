# Reconciler read boundaries

After legacy session reconciliation folds its writes into the tick's session
snapshot, observational nudge consumers reuse an open-only projection with
rebuilt name indexes. Never retain snapshots across ticks. Keep each snapshot
within its originating sessions store, scope and effective environment.

Startup, standalone wake dispatch and v2 maintenance keep their own census
reads. Claim, wake, delivery and fresh-cycle guards remain live. A missing or
degraded census cannot prove absence.

A confirmed stop releases drain-ack-held claims only after reading the session
again through the sessions store's authoritative live reader, bypassing its
cache. Keep claims if that read fails or the row closed, changed incarnation
or runtime name, or changed lifecycle state or reason. Legacy finalization also
handles an acknowledged runtime that exits before its row becomes stop-pending;
v2 stop effects require the row to remain stop-pending. Judge started work from
that fresh row, never the stop plan's snapshot. Both paths share the live evidence
check; a fresh claim read cannot replace a fresh session row. The
execution-stalled fallback leaves marked claims to this release path, including
claims it keeps.

City retirement waits for sessions and all off-tick store work to drain.
Rig retirement waits for its sessions and its own cache and ledger-feed work,
counted by physical store root; city and other-rig work must not delay it.
Keep cache primes, reconciles, journal reads and row refreshes counted until
their logical operation finishes, including gaps between bd calls: retiring
a pair during such a gap lets the remaining read restart it after suspension.
