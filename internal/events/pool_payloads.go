package events

import "time"

// Which cap cut a pool's new sessions (PoolDemandPayload.Scope).
const (
	// PoolDemandScopeWorkspace: the city's [workspace] max_active_sessions,
	// shared by every pool of the city.
	PoolDemandScopeWorkspace = "workspace"
	// PoolDemandScopeRig: the max_active_sessions of the rig the template
	// belongs to (PoolDemandPayload.Rig), shared by the rig's pools.
	PoolDemandScopeRig = "rig"
)

// Why a wait under a cap ended (PoolDemandPayload.Cause, pool.demand_served).
const (
	// PoolDemandCausePlaced: the template's work got every place it asked
	// for.
	PoolDemandCausePlaced = "placed"
	// PoolDemandCauseOwnCap: the template still got fewer places than its
	// work asks for, but its own max_active_sessions (or a rig of its that
	// does not resolve) now holds it back, not a shared cap.
	PoolDemandCauseOwnCap = "own_cap"
	// PoolDemandCauseGone: no new work waits for the template any more. It
	// was claimed, closed or routed elsewhere, or its demand is held back by
	// something else (a suspended agent, a claim guard).
	PoolDemandCauseGone = "gone"
)

// PoolDemandHolder is one template that holds places under the cap that holds
// another template's work back (Places), or keeps places there for its own
// min_active_sessions (Kept), and how many.
type PoolDemandHolder struct {
	Template string `json:"template"`
	Places   int    `json:"places"`
	Kept     int    `json:"kept,omitempty"`
}

// PoolDemandPayload is the typed payload of the pool demand cap watch's facts
// (pool.demand_capped, pool.demand_served). Template is the pool template whose
// work waits (its qualified name, also the envelope's Subject). Scope, Rig and
// Max name the cap. Current is how many of its places sessions hold at the end
// of the controller's demand pass, and Kept how many more are kept for other
// templates' min_active_sessions; together they reach Max, which is why the
// cap is full. HeldBy names who holds or keeps them, most places first. Wanted
// is how many new sessions the template's work asked for and Placed how many
// it got. WorkBeads are the routed beads that got no place, as far as the
// template's demand names them (a custom scale_check count names none). Since
// is when the wait began. On pool.demand_served, Cause says how it ended,
// Wanted and Placed are from the pass that ended it (both 0 for cause gone),
// and the other fields are the wait's last reading.
type PoolDemandPayload struct {
	Template  string             `json:"template"`
	Scope     string             `json:"scope"`
	Rig       string             `json:"rig,omitempty"`
	Max       int                `json:"max"`
	Current   int                `json:"current"`
	Kept      int                `json:"kept"`
	Wanted    int                `json:"wanted"`
	Placed    int                `json:"placed"`
	WorkBeads []string           `json:"work_beads"`
	HeldBy    []PoolDemandHolder `json:"held_by"`
	Since     time.Time          `json:"since"`
	Cause     string             `json:"cause,omitempty"`
}

// IsEventPayload marks PoolDemandPayload as an events.Payload variant.
func (PoolDemandPayload) IsEventPayload() {}

func init() {
	RegisterPayload(PoolDemandCapped, PoolDemandPayload{})
	RegisterPayload(PoolDemandServed, PoolDemandPayload{})
}
