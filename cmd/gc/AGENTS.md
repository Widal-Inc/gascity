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

# Control dispatcher reads

A control-ready scan never cuts the ready list: neither the in-process leg read
nor the shell fallback (`--limit=0`) carries a row limit, because the rows
dropped first are the newest control steps. The per-name and per-route limit
applies after the pick, not to the read.

Before it reads the list, a scan over a scope that has a ledger token asks the
scope's database one small question (`controlReadyOpenItemsQuery`): the id,
assignee, type and metadata of every open, unblocked item, in `issues` and
`wisps`. The picking stays in Go, with the same names and routes as
`evaluateControlReady`. The question may show too much, never too little: do
not filter it by anything the full read can remove later without also proving
that the full read returns nothing the question dropped (deferral, labels and
the half-made mark are deliberately not in it). Nothing shown means an empty
queue; something shown, a failed question or a scope without a token means the
full read. The epic type is skipped, as both pickings skip it, and no other
type. Only the shell fallback of the full read can return an item in a custom
status of bd's "active" category (gc's own reader drops every status but open,
and gc creates none), and the question does not read it: the ten-minute read
finds such an item and names it in the log. An item of the dispatcher's own that
stays open and unblocked but that the full read drops (held, labelled for a
person, far-deferred, half made) is shown by every question, so each look then
costs the question plus the whole read until the item moves on; remembering the
shown ids that evaluated to an empty queue would end that, and is not done yet.
A question that fails is logged and not asked again for a minute, and a
metadata value that is not a JSON object counts as empty metadata, so one odd row
does not fail it. One look in ten minutes reads the full list whatever the
question shows, works on any item the question missed (asking the question once
more first, so a step that became ready during the read is no miss) and says so
in the log. Do not ask `bd` once per name or
route: that costs more than one full read.

# Native Beads preflight

A provider-owned direct Dolt scope can enter the native store with an
unavailable `bd context` only when read-only SQL independently confirms the
scope's project identity and compatible schema. The probe and runtime env
must resolve the same provider-owned endpoint and scope database. The probe
opens the database, and the projection and reopen checks compare, with the one
password the shared auth projection selects for that endpoint (`GC_DOLT_PASSWORD`,
else bd's credentials file at its default path), carried beside the target and
never in `contract.DoltConnectionTarget`; a session whose password is only in
that file gets the native store, and a wrong or missing one fails the login and
falls back through bd without the password in any message. Preserve
bd's config and ownership journal, and let unsupported authentication or
conflicting selectors fall back through bd without inheriting another scope's
provider-owned endpoint or credentials. A native handle pins the provider-owned
direct binding and project through reconnect. Recheck the database identity and
both schema lanes against the projected target before each open, including a
reconnect. A changed binding requires fresh store admission. A bd-owned port mirror
is a connection selector even when no local PID exists. Native admission
must account for the provider's port mirror, listener, project and user
configuration before projecting a persisted endpoint. A refused scope's CLI
fallback leaves provider-local selectors intact and follows the existing
explicit GC override and inherited environment scrubbing rules. The ownership
journal establishes provider ownership of direct server scopes even when
metadata lacks a complete host/port pair. A refused journaled scope must use
its own provider selectors and stay outside GC-managed Dolt recovery.
Provider-owned direct BdStore subprocesses, including context-bound reads,
must preserve inherited credential-helper inputs while removing inherited
scope selectors. Agent and order subprocess environments retain their
existing inherited-secret filtering. A scope's `.beads/.env` blocks native
admission unless it is empty or holds only the `GT_ROOT` line gc writes when
it adds a rig; bd uses `GT_ROOT` to find formulas, never to choose a database
or login.

Request-scoped bd stores retain their backing store's dependency witness and
observed read capabilities through `beads.WithBdStoreReadStateFrom`. Keep the
request-bound runner and bead-policy wrapper. A scoped clone inherits only an
observed mixed-tier capability; it must not start a background-context probe.
