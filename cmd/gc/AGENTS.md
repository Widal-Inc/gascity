# Drain-ack release boundary

A confirmed stop releases drain-ack-held claims only after reading the session
again through the sessions store's authoritative live reader, bypassing its
cache. Keep claims if that read fails or the row closed, changed incarnation
or runtime name, or left stop-pending. Judge started work
from that fresh row, never the stop plan's snapshot. Legacy finalization and
v2 stop effects share this evidence check; a fresh claim read cannot replace
a fresh session row. The execution-stalled
fallback leaves marked claims to this release path, including claims it keeps.
