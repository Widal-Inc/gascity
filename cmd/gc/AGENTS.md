# Reconciler read boundaries

After legacy session reconciliation folds its writes into the tick's session
snapshot, observational nudge consumers reuse an open-only projection with
rebuilt name indexes. Never retain snapshots across ticks. Keep each snapshot
within its originating sessions store, scope and effective environment.

Startup, standalone wake dispatch and v2 maintenance keep their own census
reads. Claim, wake, delivery and fresh-cycle guards remain live. A missing or
degraded census cannot prove absence.
