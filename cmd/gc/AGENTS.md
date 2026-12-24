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

The orphan sweep's route-away exception preserves a claim marked for release
at its actual open holder's stop. Store-scoped ownership still determines
whether the mark belongs to the claim's holder. Recheck the marker in the
existing live assignee-scoped work list before the release write, so a mark
changed after the census defers release to a fresh sweep.

A route-away release bypassing a live owner requires a same-row revision CAS.
Use the census revision, or validate the authoritative row and use its revision
when the list has none. Keep the claim if the revision is unavailable, the
write is unsupported, or the row changed. The status/assignee-only release
paths remain available for actual dead or confirmed stopped owners.
