package convoy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/coordclass"
)

// TrackingDepType is the dependency type used for convoy membership edges.
const TrackingDepType = "tracks"

const trackedStatusUnknown = "unknown"

// IsTerminalStatus reports whether a tracked item should count as complete for
// convoy progress and auto-close decisions.
func IsTerminalStatus(status string) bool {
	return status == "closed" || status == "tombstone"
}

// TrackItemIn records that convoyID tracks itemID without changing itemID's
// parent-child relationship.
//
// The convoy bead and the tracks dependency edge live in classes.Convoy; the
// item is resolved across every class the caller named. Ownership is proven
// before anything is written: a member owned by a class other than the convoy's
// own fails with ErrMemberNotCoResident and writes nothing, because a dep row
// cannot reference an id its own store cannot resolve. Two residences are a
// *DuplicateResidenceError, never a first-match winner.
func TrackItemIn(classes MemberClasses, convoyID, itemID string) error {
	if err := classes.requireConvoyHandle(); err != nil {
		return fmt.Errorf("tracking %s in convoy %s: %w", itemID, convoyID, err)
	}
	_, owner, err := classes.resolveMember(itemID)
	if err != nil {
		return fmt.Errorf("getting tracked item %s: %w", itemID, err)
	}
	if !owner.sameAs(workHandle("convoy", classes.Convoy)) {
		return fmt.Errorf("tracking %s in convoy %s: member is owned by the %s class store: %w",
			itemID, convoyID, owner.class, ErrMemberNotCoResident)
	}
	if err := classes.Convoy.DepAdd(convoyID, itemID, TrackingDepType); err != nil {
		return fmt.Errorf("adding %s dependency %s -> %s: %w", TrackingDepType, convoyID, itemID, err)
	}
	return nil
}

// UntrackItem removes a convoy membership edge from convoyID to itemID.
func UntrackItem(store beads.WorkStore, convoyID, itemID string) error {
	deps, err := store.DepList(convoyID, "down")
	if err != nil {
		return fmt.Errorf("listing convoy %s dependencies: %w", convoyID, err)
	}
	hasTrack := false
	var mixedTypes []string
	for _, dep := range deps {
		if dep.IssueID != convoyID || dep.DependsOnID != itemID {
			continue
		}
		if dep.Type == TrackingDepType {
			hasTrack = true
			continue
		}
		mixedTypes = append(mixedTypes, dep.Type)
	}
	if !hasTrack {
		return nil
	}
	if len(mixedTypes) > 0 {
		return fmt.Errorf("not removing ambiguous %s dependency %s -> %s with other dependency types: %v", TrackingDepType, convoyID, itemID, mixedTypes)
	}
	if err := store.DepRemove(convoyID, itemID); err != nil {
		return fmt.Errorf("removing %s dependency %s -> %s: %w", TrackingDepType, convoyID, itemID, err)
	}
	return nil
}

// MembersIn returns beads tracked by a convoy. It supports both the current
// tracks dependency relation and legacy parent-child convoy membership.
// Unresolved tracks dependencies are returned with unknown status so completion
// paths never mistake missing dependency details for completed work.
//
// The convoy's own membership (legacy parent-child List and the tracks DepList)
// is read from classes.Convoy, which owns those edges. Each tracked member bead
// is resolved across the classes the caller named, and the partial-result rule
// decides what an absent member means:
//
//   - A class the caller did not name contributes nothing. A member owned by
//     an unnamed class is reported as an unresolved placeholder — an empty
//     result for a lookup that never spanned it — and the read succeeds.
//   - A class the caller did name contributes its failures. If a named class
//     cannot be read, the error is returned with that class as provenance
//     instead of degrading the member to a placeholder, so an unreachable
//     store never looks like a deleted bead.
func MembersIn(classes MemberClasses, convoyID string, includeClosed bool) ([]beads.Bead, error) {
	if err := classes.requireConvoyHandle(); err != nil {
		return nil, fmt.Errorf("listing members of convoy %s: %w", convoyID, err)
	}
	return membersFrom(classes.Convoy, convoyID, includeClosed, func(id string) (beads.Bead, error) {
		item, _, err := classes.resolveMember(id)
		return item, err
	})
}

// CancellationScope is a separate store that may hold dependents of this convoy.
type CancellationScope struct {
	Name   string
	Reader beads.LiveReader
	Edges  beads.DependencyBatchLister
}

// CancellationPlan records the rows and order confirmed for a manual convoy.
type CancellationPlan struct {
	store   beads.WorkStore
	convoy  beads.Bead
	members []beads.Bead
	scopes  []CancellationScope
}

// PlanCancellation checks the membership and inbound edges before any writes.
func PlanCancellation(store beads.WorkStore, convoy beads.Bead, scopes []CancellationScope) (CancellationPlan, error) {
	if IsSynthetic(convoy) {
		return CancellationPlan{}, fmt.Errorf("convoy %s is managed by a formula workflow; select that workflow's root", convoy.ID)
	}
	members, err := trackedConvoyCloseOrder(store, convoy, scopes)
	if err != nil {
		return CancellationPlan{}, err
	}
	return CancellationPlan{store: store, convoy: convoy, members: members, scopes: scopes}, nil
}

// Members gives the unfinished members in dependent-first close order.
func (p CancellationPlan) Members() []string {
	ids := make([]string, 0, len(p.members))
	for _, member := range p.members {
		ids = append(ids, member.ID)
	}
	return ids
}

// Apply confirms the membership again and commits the selected closes and their
// audit metadata together, guarded by the revisions seen before confirmation.
func (p CancellationPlan) Apply() error {
	if len(p.members) == 0 && IsTerminalStatus(p.convoy.Status) {
		return nil
	}
	batcher, ok := beads.As[beads.GuardedBatcher](p.store)
	if !ok {
		return fmt.Errorf("the store for convoy %s cannot close the selected work atomically", p.convoy.ID)
	}
	convoy, err := p.store.Get(p.convoy.ID)
	if err != nil {
		return fmt.Errorf("rechecking convoy %s: %w", p.convoy.ID, err)
	}
	current, err := PlanCancellation(p.store, convoy, p.scopes)
	if err != nil {
		return err
	}
	if !slices.Equal(current.Members(), p.Members()) || convoy.Revision != p.convoy.Revision {
		return fmt.Errorf("convoy %s changed during cancellation; preview it again", convoy.ID)
	}

	status := "closed"
	metadata := map[string]string{
		beadmeta.OutcomeMetadataKey: beadmeta.OutcomeSkipped,
		"close_reason":              "canceled tracked convoy " + convoy.ID,
	}
	batch := beads.GuardedBatch{Reason: metadata["close_reason"]}
	for _, member := range append(slices.Clone(p.members), p.convoy) {
		if IsTerminalStatus(member.Status) {
			continue
		}
		batch.Items = append(batch.Items, beads.GuardedItem{Update: &beads.GuardedUpdate{
			ID:               member.ID,
			ExpectedRevision: &member.Revision,
			Opts:             beads.UpdateOpts{Status: &status, Metadata: metadata},
		}})
	}
	if len(batch.Items) > beads.MaxGuardedItems {
		return fmt.Errorf("convoy %s needs %d closes, but the store can close at most %d in one batch", convoy.ID, len(batch.Items), beads.MaxGuardedItems)
	}
	if _, err := batcher.ApplyGuarded(context.Background(), batch); err != nil {
		return fmt.Errorf("canceling convoy %s: %w", convoy.ID, err)
	}
	return nil
}

// Tracked work is closed dependent first. The convoy itself is closed last and
// is subject to the same inbound checks as its members.
func trackedConvoyCloseOrder(store beads.WorkStore, convoy beads.Bead, scopes []CancellationScope) ([]beads.Bead, error) {
	members, err := cancellationMembers(store, convoy.ID)
	if err != nil {
		return nil, err
	}
	open := make(map[string]beads.Bead, len(members))
	for _, b := range members {
		if IsUnresolvedTrackedItem(b) {
			return nil, fmt.Errorf("cannot resolve tracked bead %s", b.ID)
		}
		if IsTerminalStatus(b.Status) {
			continue
		}
		if b.Type == "convoy" {
			return nil, fmt.Errorf("tracked bead %s is a convoy; cancel it separately first", b.ID)
		}
		if class := coordclass.Classify(b); class != coordclass.ClassWork {
			return nil, fmt.Errorf("tracked bead %s belongs to the %s class and cannot be canceled as convoy work", b.ID, class)
		}
		open[b.ID] = b
	}

	local := CancellationScope{Reader: beads.HandlesFor(store).Live}
	var order []beads.Bead
	visiting := make(map[string]bool, len(open))
	planned := make(map[string]bool, len(open))
	var visit func(string) error
	visit = func(id string) error {
		if visiting[id] {
			return fmt.Errorf("dependency cycle at tracked bead %s", id)
		}
		member, selected := open[id]
		if !selected || planned[id] {
			return nil
		}
		visiting[id] = true
		dependents, err := cancellationDependents(local, id, convoy.ID, open)
		if err != nil {
			return err
		}
		for _, dependent := range dependents {
			if err := visit(dependent); err != nil {
				return err
			}
		}
		delete(visiting, id)
		planned[id] = true
		order = append(order, member)
		return nil
	}
	for _, b := range members {
		if err := visit(b.ID); err != nil {
			return nil, err
		}
	}
	if !IsTerminalStatus(convoy.Status) {
		if _, err := cancellationDependents(local, convoy.ID, "", open); err != nil {
			return nil, err
		}
	}
	for _, scope := range scopes {
		if err := checkExternalDependents(scope, convoy, open); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// Look at outgoing raw edges on foreign rows. A reverse query by target can
// resolve to the owner's store instead of finding a foreign external: edge.
func checkExternalDependents(scope CancellationScope, convoy beads.Bead, selected map[string]beads.Bead) error {
	if len(selected) == 0 && IsTerminalStatus(convoy.Status) {
		return nil
	}
	if scope.Edges == nil {
		return fmt.Errorf("cannot verify dependencies in %s: raw dependency reads are unavailable", scope.Name)
	}
	rows, err := scope.Reader.List(beads.ListQuery{AllowScan: true, TierMode: beads.TierBoth})
	if err != nil {
		return fmt.Errorf("listing possible dependents in %s: %w", scope.Name, err)
	}
	var ids []string
	for _, row := range rows {
		if !IsTerminalStatus(row.Status) {
			ids = append(ids, row.ID)
		}
	}
	for group := range slices.Chunk(ids, 64) {
		edges, err := scope.Edges.DepListBatch(group)
		if err != nil {
			return fmt.Errorf("inventorying dependencies in %s: %w", scope.Name, err)
		}
		for _, id := range group {
			list, found := edges[id]
			if !found {
				// Some stores omit edge-free rows from the batch map.
				row, err := scope.Reader.Get(id)
				if err != nil {
					return fmt.Errorf("confirming dependency anchor %s in %s: %w", id, scope.Name, err)
				}
				if row.ID != id {
					return fmt.Errorf("dependency inventory for %s in %s is incomplete", id, scope.Name)
				}
			}
			for _, dep := range list {
				target, capability := beads.ExternalBlockerTarget(dep.DependsOnID)
				if capability {
					continue
				}
				_, member := selected[target]
				root := target == convoy.ID && !IsTerminalStatus(convoy.Status)
				if (member || root) && (beads.IsReadyBlockingDependencyType(dep.Type) || dep.Type == "parent-child" || dep.Type == TrackingDepType) {
					return fmt.Errorf("tracked bead %s has an open dependent outside the convoy: %s in %s", target, id, scope.Name)
				}
			}
		}
	}
	return nil
}

func cancellationDependents(scope CancellationScope, id, trackingConvoy string, selected map[string]beads.Bead) ([]string, error) {
	var internal []string
	for _, target := range []string{id, "external:" + id} {
		deps, err := scope.Reader.DepList(target, "up")
		if err != nil {
			return nil, fmt.Errorf("reading dependents of %s in %s: %w", id, scope.Name, err)
		}
		for _, dep := range deps {
			if dep.IssueID == trackingConvoy && dep.Type == TrackingDepType {
				continue
			}
			tracks := dep.Type == TrackingDepType
			if !tracks && !beads.IsReadyBlockingDependencyType(dep.Type) && dep.Type != "parent-child" {
				continue
			}
			if _, ok := selected[dep.IssueID]; ok && !tracks {
				internal = append(internal, dep.IssueID)
				continue
			}
			other, err := scope.Reader.Get(dep.IssueID)
			if err != nil {
				return nil, fmt.Errorf("checking dependent %s of %s: %w", dep.IssueID, id, err)
			}
			if IsTerminalStatus(other.Status) {
				continue
			}
			if tracks {
				return nil, fmt.Errorf("tracked bead %s is shared with open convoy %s", id, other.ID)
			}
			return nil, fmt.Errorf("tracked bead %s has an open dependent outside the convoy: %s", id, other.ID)
		}
	}
	return internal, nil
}

// cancellationMembers inventories the convoy and its co-resident members.
// When available, read raw edges: bd's per-ID dependency listing joins target
// rows and drops any tracking edge whose member disappeared.
func cancellationMembers(store beads.WorkStore, convoyID string) ([]beads.Bead, error) {
	reader := cancellationMembershipReader{WorkStore: store}
	return membersFrom(reader, convoyID, true, store.Get)
}

type cancellationMembershipReader struct {
	beads.WorkStore
}

func (r cancellationMembershipReader) DepList(id, direction string) ([]beads.Dep, error) {
	if batch, ok := beads.As[beads.DependencyBatchLister](r.WorkStore); ok {
		edges, err := batch.DepListBatch([]string{id})
		return edges[id], err
	}
	return r.WorkStore.DepList(id, direction)
}

// MembersOn is MembersIn over one read-only leg of a convoy federation (a
// storeref plan leg): the convoy's own store is the only class it spans, as
// MembersIn's is when the caller names the convoy's class alone. A member is
// resolved with one read of the leg; a read failure carries the convoy class
// as provenance, and an absent member is an unresolved placeholder, as
// MembersIn reports them.
func MembersOn(leg beads.FederatedReader, convoyID string, includeClosed bool) ([]beads.Bead, error) {
	if beads.IsNilStore(leg) {
		return nil, fmt.Errorf("listing members of convoy %s: %w", convoyID, ErrNoConvoyClass)
	}
	return membersFrom(leg, convoyID, includeClosed, func(id string) (beads.Bead, error) {
		item, err := leg.Get(id)
		switch {
		case err == nil:
			return item, nil
		case errors.Is(err, beads.ErrNotFound):
			return beads.Bead{}, fmt.Errorf("resolving %s across convoy: %w", id, err)
		default:
			return beads.Bead{}, fmt.Errorf("reading %s from the convoy class store: %w", id, err)
		}
	})
}

// convoyReads are the reads a convoy's own store answers for its membership.
type convoyReads interface {
	Get(id string) (beads.Bead, error)
	List(query beads.ListQuery) ([]beads.Bead, error)
	DepList(id, direction string) ([]beads.Dep, error)
}

// membersFrom is MembersIn's and MembersOn's walk: the legacy children and the
// tracks edges read from store, each tracked member resolved by resolve.
func membersFrom(store convoyReads, convoyID string, includeClosed bool, resolve func(id string) (beads.Bead, error)) ([]beads.Bead, error) {
	legacyChildren, err := store.List(beads.ListQuery{
		ParentID:      convoyID,
		IncludeClosed: includeClosed,
		Sort:          beads.SortCreatedAsc,
	})
	if err != nil {
		return nil, fmt.Errorf("listing legacy convoy children of %s: %w", convoyID, err)
	}

	seen := make(map[string]bool, len(legacyChildren))
	members := make([]beads.Bead, 0, len(legacyChildren))
	add := func(b beads.Bead) {
		if seen[b.ID] {
			return
		}
		if !includeClosed && IsTerminalStatus(b.Status) {
			return
		}
		seen[b.ID] = true
		members = append(members, b)
	}
	for _, child := range legacyChildren {
		add(child)
	}

	deps, err := store.DepList(convoyID, "down")
	if err != nil {
		return nil, fmt.Errorf("listing convoy %s dependencies: %w", convoyID, err)
	}
	for _, dep := range deps {
		if dep.Type != TrackingDepType {
			continue
		}
		item, err := resolve(dep.DependsOnID)
		if err != nil {
			if errors.Is(err, beads.ErrNotFound) || errors.Is(err, beads.ErrMetadataParse) {
				// Convoy membership is an edge inventory. Keep the edge visible
				// even when the target bead cannot be projected into a Bead.
				add(unresolvedTrackedItem(dep.DependsOnID))
				continue
			}
			return nil, fmt.Errorf("getting tracked item %s: %w", dep.DependsOnID, err)
		}
		add(item)
	}

	sortMembers(members)
	return members, nil
}

func unresolvedTrackedItem(id string) beads.Bead {
	return beads.Bead{
		ID:     id,
		Title:  id,
		Type:   "task",
		Status: trackedStatusUnknown,
	}
}

// IsUnresolvedTrackedItem reports whether b is a synthetic placeholder for a
// dangling tracks dependency whose target bead is unavailable.
func IsUnresolvedTrackedItem(b beads.Bead) bool {
	return b.Status == trackedStatusUnknown && b.Type == "task" && b.Title == b.ID
}

// HasTrack reports whether convoyID has a tracks dependency to itemID.
//
// This spans exactly one class: membership edges are owned by the convoy's own
// class store, and the edge alone answers the question without materializing
// the member bead. It therefore takes no member classes — a caller cannot name
// a class here and be misled into thinking it was consulted.
func HasTrack(store beads.WorkStore, convoyID, itemID string) (bool, error) {
	deps, err := store.DepList(convoyID, "down")
	if err != nil {
		return false, fmt.Errorf("listing convoy %s dependencies: %w", convoyID, err)
	}
	for _, dep := range deps {
		if dep.Type == TrackingDepType && dep.IssueID == convoyID && dep.DependsOnID == itemID {
			return true, nil
		}
	}
	return false, nil
}

// TrackingConvoysForItem returns convoy beads that track itemID via a tracks
// dependency. Dangling dependency sources are ignored.
//
// This spans exactly one class: the tracking edges and the convoy beads they
// point at are both owned by the convoy's class store, so that handle answers
// the whole lookup. It takes no member classes for the same reason HasTrack
// does not — the member's own store holds no part of this answer, and a
// parameter that is accepted but never read would let a caller believe a class
// participated when it did not.
func TrackingConvoysForItem(store beads.WorkStore, itemID string) ([]beads.Bead, error) {
	return trackingConvoys(store, itemID)
}

// TrackingConvoysOn is TrackingConvoysForItem over one read-only leg of a
// convoy federation (a storeref plan leg), with the same answer and errors.
func TrackingConvoysOn(leg beads.FederatedReader, itemID string) ([]beads.Bead, error) {
	if beads.IsNilStore(leg) {
		return nil, fmt.Errorf("listing dependents of item %s: %w", itemID, ErrNoConvoyClass)
	}
	return trackingConvoys(leg, itemID)
}

// trackingConvoys is TrackingConvoysForItem's walk over store.
func trackingConvoys(store convoyReads, itemID string) ([]beads.Bead, error) {
	deps, err := store.DepList(itemID, "up")
	if err != nil {
		return nil, fmt.Errorf("listing dependents of item %s: %w", itemID, err)
	}

	seen := make(map[string]bool, len(deps))
	convoys := make([]beads.Bead, 0, len(deps))
	for _, dep := range deps {
		if dep.Type != TrackingDepType || seen[dep.IssueID] {
			continue
		}
		b, err := store.Get(dep.IssueID)
		if err != nil {
			if errors.Is(err, beads.ErrNotFound) {
				continue
			}
			return nil, fmt.Errorf("getting tracking convoy %s: %w", dep.IssueID, err)
		}
		if b.Type != "convoy" {
			continue
		}
		seen[b.ID] = true
		convoys = append(convoys, b)
	}
	sortMembers(convoys)
	return convoys, nil
}

func sortMembers(items []beads.Bead) {
	sort.SliceStable(items, func(i, j int) bool {
		left := items[i]
		right := items[j]
		if left.CreatedAt.Equal(right.CreatedAt) {
			return left.ID < right.ID
		}
		return left.CreatedAt.Before(right.CreatedAt)
	})
}
