package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/rollout/gate"
	"github.com/gastownhall/gascity/internal/storebinding"
)

// This file answers `gc bd dep list --json <id>` for a bead of the work scope
// without starting bd, when the scope's store opens natively.
//
// The core pack's cascade-nudge-on-blocker-close order asks that question once
// for every bead.closed event (and once more for each dependent a close may
// have freed), so a busy city starts bd for it dozens of times a minute, and
// nearly every answer is an empty list. `gc bd` hands a work bead to bd because
// bd is the work ledger's front door; but the same store opens in process
// through the factory every other one-shot command uses, and reads the same
// rows. cmd_bd_by_id.go already renders this answer for a relocated class's
// beads; this arm reads the work scope through the same closed contract
// (storebinding.GraphStore over the scope's store) and prints the same rows.
//
// It is an optimization and never a different answer. It serves only what it
// can answer exactly as bd would, and leaves every other case to the bd
// passthrough that follows it:
//
//   - only `dep list` with --json, whose argv parseBdByIDOp fully recognizes,
//     for one id that carries an issue prefix (bd's resolver takes a bare hash
//     as a prefix-less abbreviation, which a native read does not);
//   - not on a city that relocates a class, whose edges may cross stores;
//   - only when the factory opens the scope natively: a scope that falls back
//     to the bd store would start bd again to read the same edges;
//   - only when the bead itself is in the scope's store (bd answers an unknown
//     id with an error, and the passthrough still does);
//   - only when every read succeeds: a failure leaves the command to bd, which
//     owns the error text and the exit code.

// bdDepListOpenScopeStore opens the work scope's store for the dependency
// read. It is a variable only so tests can supply a store without a database.
var bdDepListOpenScopeStore = func(scopeRoot, cityPath string, cfg *config.City) (beads.StoreOpenResult, error) {
	// The dependency read falls back to bd on any open that is not native, so
	// the preflight need not start `bd context` to cross-check the backend.
	return openStoreResultAtForCityScopedPreflight(scopeRoot, cityPath, cfg, gate.ModeUnset, false, false, false, false, true, nil)
}

// maybeServeBdDepListFromScopeStore serves a `gc bd dep list --json <id>` of
// the work scope in process. handled=false means nothing was printed and the
// caller proceeds to the bd passthrough unchanged.
func maybeServeBdDepListFromScopeStore(cityPath string, cfg *config.City, target execStoreTarget, bdArgs []string, stdout, stderr io.Writer) (int, bool) {
	op, served := parseBdByIDOp(bdArgs)
	if !served || op.Verb != bdByIDDepList || !op.JSON {
		return 0, false
	}
	if bdNotABeadID(op.ID) || !contract.LooksLikePrefixedID(op.ID) {
		return 0, false
	}
	if cfg == nil || workStoreClassHolds(cfg) != nil {
		return 0, false
	}
	if strings.EqualFold(strings.TrimSpace(cfg.Beads.NormalizedNativeTransport()), string(beads.NativeTransportOff)) {
		// The city pinned the bd store: opening it would only probe.
		return 0, false
	}
	result, err := bdDepListOpenScopeStore(target.ScopeRoot, cityPath, cfg)
	if err != nil || result.Store == nil || result.Diagnostic.Store != beads.BeadsStoreNameNativeDoltStore {
		return 0, false
	}
	graph, err := storebinding.NewBeadsGraphStore(result.Store)
	if err != nil {
		return 0, false
	}
	if _, err := graph.Get(op.ID); err != nil {
		return 0, false
	}
	rows, err := bdByIDDepRows(graph, op)
	if err != nil {
		fmt.Fprintf(stderr, "gc bd: reading dependencies of %s in process failed (%v); asking bd\n", op.ID, err) //nolint:errcheck // best-effort stderr
		return 0, false
	}
	return printBdByIDDepRows(rows, op, stdout, stderr), true
}
