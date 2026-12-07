# Drain-ack release boundary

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
