package beads

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// Read capability evidence shared by scoped clones. Unsupported flags are
// witnessed by a command's own refusal, so an older bd is tried once per flag.
type bdReadFlags struct {
	readyMetadataUnsupported   atomic.Bool
	readyUnassignedUnsupported atomic.Bool
	listIDsUnsupported         atomic.Bool
	ephemeralListKnown         atomic.Bool
	ephemeralListSupported     atomic.Bool
}

// WithBdStoreReadStateFrom retains the same scope's read options and observed
// capabilities when rebuilding a store with a request-bound runner. It never
// copies the runner, its context, or mutable write state. The source and new
// store must address the same directory through the same bd executable/backend.
func WithBdStoreReadStateFrom(source *BdStore) BdStoreOption {
	return func(s *BdStore) {
		if source == nil || scopeGuardKey(source.dir) != scopeGuardKey(s.dir) {
			return
		}
		s.idPrefix = source.idPrefix
		s.listSkipLabelsEnabled = source.listSkipLabelsEnabled
		s.relocatedClasses = append([]RelocatedClass(nil), source.relocatedClasses...)
		s.noticeSink = source.noticeSink
		if source.inlineDeps != nil {
			s.inlineDeps = source.inlineDeps
		}
		if source.readFlags != nil {
			s.readFlags = source.readFlags
			flags := source.readFlags
			// The source's probe may use a background context. A bounded clone
			// inherits only a witnessed answer, never starts that probe itself.
			if flags.ephemeralListKnown.Load() {
				s.ephemeralListProbe = func() (bool, error) {
					return flags.ephemeralListSupported.Load(), nil
				}
			}
		}
	}
}

var bdReadyMetadataKey = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_./]*$`)

// CLI metadata flags split on the first '='; SQL compares JSON_UNQUOTE to
// the value. JSON literals, objects, absent/empty values and non-ASCII values
// stay residual, as they do on readywork's conservative pushdown path.
func bdReadyMetadataPushable(key, value string) bool {
	return bdReadyMetadataKey.MatchString(key) && value != "" &&
		isPrintableASCII(value) && !json.Valid([]byte(value))
}

func readyMatchesNarrowing(b Bead, q ReadyQuery) bool {
	if q.Unassigned && b.Assignee != "" {
		return false
	}
	for key, value := range q.MetadataEquals {
		got, present := b.Metadata[key]
		if !present || got != value {
			return false
		}
	}
	return true
}

func bdUnknownFlag(err error, flag string) bool {
	if err == nil {
		return false
	}
	_, tail, found := strings.Cut(strings.ToLower(err.Error()), "unknown flag: "+flag)
	return found && (tail == "" || strings.ContainsRune(" \t\r\n\"'", rune(tail[0])))
}

func (s *BdStore) readyOutput(q ReadyQuery, includeEphemeral bool) ([]byte, error) {
	for {
		serverQuery := q
		if s.readFlags.readyMetadataUnsupported.Load() {
			serverQuery.MetadataEquals = nil
		}
		if s.readFlags.readyUnassignedUnsupported.Load() {
			serverQuery.Unassigned = false
		}
		args := bdReadyArgs(serverQuery, includeEphemeral)
		out, err := s.runBDTransientRead(args...)
		switch {
		case serverQuery.Unassigned && bdUnknownFlag(err, "--unassigned"):
			s.readFlags.readyUnassignedUnsupported.Store(true)
		case slices.Contains(args, "--metadata-field") && bdUnknownFlag(err, "--metadata-field"):
			s.readFlags.readyMetadataUnsupported.Store(true)
		default:
			return out, err
		}
	}
}

// Leave room for the other flags and environment on platforms with small
// command-line limits. Larger unions retain the legacy client-side ID filter.
const bdIDArgumentLimit = 8 * 1024

// bd list --id is a comma-separated string, trimmed and deduplicated by bd.
// If an input cannot survive that grammar or fit one argument, keep the entire
// union residual rather than truncating the requested IDs.
func bdListIDsPushable(ids []string) bool {
	if len(ids) == 0 {
		return false
	}
	size := len(ids) - 1
	for _, id := range ids {
		if id == "" || strings.TrimSpace(id) != id || strings.ContainsAny(id, ",\x00") {
			return false
		}
		size += len(id)
		if size > bdIDArgumentLimit {
			return false
		}
	}
	return true
}

// Each ID travels in its own query, but shares the argument with every other
// DSL clause. If any complete expression cannot fit, keep the union residual
// instead of fanning out repeated broad reads for its oversized members.
func bdQueryIDsPushable(ids []string, clauses []string) bool {
	if len(ids) == 0 {
		return false
	}
	baseSize := len(strings.Join(clauses, " AND ")) + len(" AND id=")
	for _, id := range ids {
		if !isExactIDQueryable(id) || baseSize+len(quoteBdQueryValue(id)) > bdIDArgumentLimit {
			return false
		}
	}
	return true
}

// bd's DSL implements OR over IDs as a client predicate over a broad search.
// Legacy backends without mixed-tier list therefore need one indexed wisp
// query per ID. Fetch complete pages, then merge in bd's normal list order.
func (s *BdStore) listEphemeralByIDs(query ListQuery) ([]Bead, error) {
	type read struct {
		rows []Bead
		err  error
	}
	reads := make([]read, 0, len(query.IDs))
	ids := make([]string, 0, len(query.IDs))
	seen := make(map[string]bool)
	for _, id := range query.IDs {
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
			reads = append(reads, read{})
		}
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, bdListAssigneeFanOutLimit)
	for i, id := range ids {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			single := query
			single.IDs = []string{id}
			single.Limit = 0
			reads[i].rows, reads[i].err = s.listEphemeral(single)
		}()
	}
	wg.Wait()
	var rows []Bead
	var partial error
	for _, read := range reads {
		if read.err != nil {
			var p *PartialResultError
			if !errors.As(read.err, &p) {
				return nil, read.err
			}
			partial = errors.Join(partial, read.err)
		}
		rows = append(rows, read.rows...)
	}
	if query.Sort == SortDefault {
		sortBeadsNativeListDefaultOrder(rows)
	}
	rows = applyListQuery(rows, query)
	if partial != nil {
		return rows, &PartialResultError{Op: "bd query (ids)", Err: partial}
	}
	return rows, nil
}
