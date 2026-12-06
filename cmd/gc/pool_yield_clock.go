package main

// The pool yield's wait clock ([workspace] pool_yield_after, markPoolYield).
//
// The yield measures how long a pool has waited for a place under a full
// shared cap from the first controller pass that saw it waiting, not from
// when its work was created: a workflow's later step is created with the
// workflow and becomes ready much later, so its age says nothing about its
// wait. The clock keeps that first-seen time per template between passes.
// It lives in memory: a controller restart starts every wait again, which
// only delays a yield, never brings one early.

import (
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/config"
)

// poolYieldClock keeps, for one city, since when each pool template has
// waited (poolYield.Since).
type poolYieldClock struct {
	mu    sync.Mutex
	since map[string]time.Time
}

// poolYieldClocks maps a normalized city path to its clock. The pass that
// binds sessions reaches it by city path, as the claim guards are reached.
var poolYieldClocks sync.Map // normalized city path → *poolYieldClock

// poolYieldClockFor is cityPath's clock, made on first use, or nil for an
// empty path.
func poolYieldClockFor(cityPath string) *poolYieldClock {
	if strings.TrimSpace(cityPath) == "" {
		return nil
	}
	c, _ := poolYieldClocks.LoadOrStore(normalizePathForCompare(cityPath), &poolYieldClock{})
	return c.(*poolYieldClock)
}

// begin is the pass's yield for cfg, or nil when [workspace] pool_yield_after
// is off. With the yield off it also forgets every wait, so turning the yield
// on later counts each wait from then.
func (c *poolYieldClock) begin(cfg *config.City) *poolYield {
	if c == nil || cfg == nil {
		return nil
	}
	after := cfg.Workspace.PoolYieldAfterDuration()
	c.mu.Lock()
	defer c.mu.Unlock()
	if after <= 0 {
		c.since = nil
		return nil
	}
	return &poolYield{After: after, Since: maps.Clone(c.since)}
}

// end keeps the waits the pass recorded (poolYield.Waiting) for the next
// pass. A template that no longer waits is dropped, so its next wait is
// counted afresh.
func (c *poolYieldClock) end(y *poolYield) {
	if c == nil || y == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.since = maps.Clone(y.Waiting)
}
