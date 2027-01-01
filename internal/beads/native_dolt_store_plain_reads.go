package beads

import (
	"context"
	"errors"
	"reflect"
	"slices"

	beadslib "github.com/steveyegge/beads"
	"github.com/steveyegge/beads/issueops"
)

// The plain-search door for the two reads that dominate an idle city: the
// unkeyed listing (the cache refresh, the controller's open read) and the
// ready frontier.
//
// WHY A SECOND DOOR. The reader role answers a listing with one packed query
// that joins labels, every dependency as JSON, the parent and three counts into
// each row, and gc discards the counts. The library's plain search beside it
// (SearchIssues, GetReadyWork) hydrates labels and, when asked, edges in
// batches and returns the same rows for a third to a half of what the packed
// query costs. gc used it before the role became the one door
// (nativeListReadRequest), and moved off it for one reason: a served city (the
// v0 wire) refuses every plain filter but two. The role is the one path every
// backend answers.
//
// So the plain search is an addition for the backends that answer it, never a
// replacement. It is tried only for the two request shapes below, only on a
// storage handle that also offers the edge reads it needs, and a backend that
// refuses it with *beadslib.ErrUnsupported latches it off for the life of the
// store: every later read goes straight to the role. Nothing else changes
// hands, so a keyed listing, a bounded one, a typed one and every other read
// keep the role's own answer.
//
// WHAT THE PLAIN ANSWER MUST BE. The same rows as the role's, in the same
// order, with the same labels, edges, ParentID and Revision. The order is the
// library's own default for both doors (priority, then created_at newest first,
// then id), so nothing is sorted here. ParentID is derived from the edges the
// way every row's is: the plain rows carry their edges in id order, so the first
// parent-child edge is the lowest target id, which is the value the role
// computes for its parent column. The differential tests compare the two doors
// on one store, with closed, pinned, custom-status, deferred, blocked,
// no-history and wisp rows in it.

// nativeAllEdgesReader is the edge read an unkeyed listing pairs with the plain
// search: every stored edge of both tiers in one query.
type nativeAllEdgesReader interface {
	GetAllDependencyRecords(ctx context.Context) (map[string][]*beadslib.Dependency, error)
}

// nativeEdgesForIssuesReader is the edge read a ready page pairs with the plain
// ready search: the stored edges of the named rows, both tiers.
type nativeEdgesForIssuesReader interface {
	GetDependencyRecordsForIssues(ctx context.Context, issueIDs []string) (map[string][]*beadslib.Dependency, error)
}

// nativePlainListEligible reports whether req is the unkeyed shape the plain
// search answers: exactly nativeListReadRequest with no limit and, at most, one
// of the three statuses gc pushes by name. Any other field set (a parent, an
// assignee, a label, metadata, a type, a bound, a sort) is a keyed or bounded
// read the role answers cheaply and exactly, and a field added to the request
// later makes this false until someone decides what the plain search should do
// with it.
func nativePlainListEligible(req issueops.ListRequest) bool {
	if req.Limit == nil || *req.Limit != 0 {
		return false
	}
	switch req.Status {
	case "", "open", "in_progress", "closed":
	default:
		return false
	}
	want := nativeListReadRequest()
	want.Limit = req.Limit
	want.Status = req.Status
	return reflect.DeepEqual(req, want)
}

// nativePlainListExclusions names the raw statuses the database may leave out
// of the plain listing for query: exactly the rows ApplyListQuery drops anyway,
// so the closed history, which grows without bound, is never read just to be
// thrown away.
//
//   - A named status is already pushed (req.Status), and nothing is left out.
//   - gc's "not closed" default (no status, closed not included) drops the
//     closed rows: ListQuery.Matches compares the folded status, and only the
//     raw status closed folds to closed.
//   - gc's "open" (a non-live read: a live "open" is pushed raw) is every raw
//     status but closed and in_progress, because mapBdStatus folds every other
//     one, pinned, blocked, deferred and any custom status, into open.
//
// No status name is listed beyond those two, so a custom or unknown status is
// never left out. Pinned rows stay in: the plain search applies no pinned
// default.
func nativePlainListExclusions(query ListQuery, req issueops.ListRequest) []beadslib.Status {
	if req.Status != "" {
		return nil
	}
	switch {
	case query.Status == "" && !query.IncludeClosed:
		return []beadslib.Status{beadslib.StatusClosed}
	case query.Status == "open":
		return []beadslib.Status{beadslib.StatusClosed, beadslib.StatusInProgress}
	}
	return nil
}

// nativePlainReadRefused reports whether err is the backend declining the plain
// search as a request kind it does not serve.
func nativePlainReadRefused(err error) bool {
	var unsupported *beadslib.ErrUnsupported
	return errors.As(err, &unsupported)
}

// plainListIssues answers an eligible listing request through the plain
// search. handled is false when the plain door is not available for this read
// (latched off, a served store, whose rows the role's own readers shape, a
// handle without the edge read, an ineligible request, or the backend refusing
// it now); the caller then asks the role.
//
// Rows are read first and the edges after, so an edge added in between reaches
// a row that was already read, and a row created in between has no entry here
// at all: the other order would hand a new row back without its parent.
func (s *NativeDoltStore) plainListIssues(ctx context.Context, storage beadslib.Storage, req issueops.ListRequest, exclude []beadslib.Status) (issues []*beadslib.Issue, handled bool, err error) {
	// A full scan that leaves closed rows out asks the role to leave them out
	// (native_list_remote_active_scan.go); the plain search is told the same
	// through exclude, so that one exclusion does not make the request
	// ineligible.
	if len(req.ExcludeStatus) == 1 && req.ExcludeStatus[0] == nativeListActiveScanExcludedStatus && slices.Contains(exclude, beadslib.StatusClosed) {
		req.ExcludeStatus = nil
	}
	if s.libraryExtension || s.servedRows || s.plainReadsOff.Load() || !nativePlainListEligible(req) {
		return nil, false, nil
	}
	edges, ok := storage.(nativeAllEdgesReader)
	if !ok {
		return nil, false, nil
	}
	filter := beadslib.IssueFilter{ExcludeStatus: exclude}
	if req.Status != "" {
		status := beadslib.Status(req.Status)
		filter.Status = &status
	}
	issues, err = storage.SearchIssues(ctx, "", filter)
	if err == nil {
		var byIssue map[string][]*beadslib.Dependency
		if byIssue, err = edges.GetAllDependencyRecords(ctx); err == nil {
			for _, issue := range issues {
				issue.Dependencies = byIssue[issue.ID]
			}
		}
	}
	if err != nil {
		if nativePlainReadRefused(err) {
			s.plainReadsOff.Store(true)
			return nil, false, nil
		}
		return nil, false, err
	}
	return issues, true, nil
}

// nativePlainReadyEligible reports whether req is the ready shape the plain
// search answers: nativeReadyRequestFromReadyQuery's own, unbounded and in the
// hybrid policy. A bounded or re-sorted read (ReadyOrdered) is the role's.
func nativePlainReadyEligible(req issueops.ReadyRequest) bool {
	if req.Limit == nil || *req.Limit != 0 || req.Sort != "hybrid" {
		return false
	}
	want := issueops.ReadyRequest{
		Limit:            req.Limit,
		Sort:             req.Sort,
		IncludeEphemeral: req.IncludeEphemeral,
		Assignee:         req.Assignee,
		Unassigned:       req.Unassigned,
		MetadataFields:   req.MetadataFields,
	}
	return reflect.DeepEqual(req, want)
}

// plainReadyIssues answers an eligible ready request through the plain ready
// search, with the edges of the rows it returns. handled is false under the
// same conditions as plainListIssues.
func (s *NativeDoltStore) plainReadyIssues(ctx context.Context, storage beadslib.Storage, req issueops.ReadyRequest) (issues []*beadslib.Issue, handled bool, err error) {
	if s.libraryExtension || s.servedRows || s.plainReadsOff.Load() || !nativePlainReadyEligible(req) {
		return nil, false, nil
	}
	edges, ok := storage.(nativeEdgesForIssuesReader)
	if !ok {
		return nil, false, nil
	}
	filter := beadslib.WorkFilter{
		Status:           beadslib.StatusOpen,
		SortPolicy:       beadslib.SortPolicy(req.Sort),
		IncludeEphemeral: req.IncludeEphemeral,
		Unassigned:       req.Unassigned,
		MetadataFields:   req.MetadataFields,
	}
	// BuildReadyFilter lets Unassigned win over a stale Assignee.
	if req.Assignee != "" && !req.Unassigned {
		assignee := req.Assignee
		filter.Assignee = &assignee
	}
	issues, err = storage.GetReadyWork(ctx, filter)
	if err == nil && len(issues) > 0 {
		ids := make([]string, len(issues))
		for i, issue := range issues {
			ids[i] = issue.ID
		}
		var byIssue map[string][]*beadslib.Dependency
		if byIssue, err = edges.GetDependencyRecordsForIssues(ctx, ids); err == nil {
			for _, issue := range issues {
				issue.Dependencies = byIssue[issue.ID]
			}
		}
	}
	if err != nil {
		if nativePlainReadRefused(err) {
			s.plainReadsOff.Store(true)
			return nil, false, nil
		}
		return nil, false, err
	}
	return issues, true, nil
}
