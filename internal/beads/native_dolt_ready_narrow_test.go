package beads

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/issueops"
)

// The small question a ready read that names metadata asks first
// (native_dolt_ready_narrow.go) has its picking done in Go. These tests pin that
// picking and the requests it may answer; the question against a real database
// is native_dolt_ready_narrow_integration_test.go.

// Kills a picking in Go that is narrower than the database's comparison, and a
// request the question may not answer.
func TestNativeReadyNarrowPicking(t *testing.T) {
	str := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	req := func(fields map[string]string) issueops.ReadyRequest {
		return issueops.ReadyRequest{Unassigned: true, MetadataFields: fields}
	}
	tests := []struct {
		name     string
		req      issueops.ReadyRequest
		assignee sql.NullString
		metadata sql.NullString
		want     bool
		wantErr  bool
	}{
		{"an equal string", req(map[string]string{"k": "v"}), sql.NullString{}, str(`{"k":"v"}`), true, false},
		{"another key", req(map[string]string{"k": "v"}), sql.NullString{}, str(`{"j":"v"}`), false, false},
		{"another value", req(map[string]string{"k": "v"}), sql.NullString{}, str(`{"k":"w"}`), false, false},
		{"case differs", req(map[string]string{"k": "Pool/A"}), sql.NullString{}, str(`{"k":"pool/a"}`), true, false},
		{"trailing blank differs", req(map[string]string{"k": "v "}), sql.NullString{}, str(`{"k":"v"}`), true, false},
		{"a stored number is no string", req(map[string]string{"k": "v"}), sql.NullString{}, str(`{"k":5}`), false, false},
		{"no metadata", req(map[string]string{"k": "v"}), sql.NullString{}, sql.NullString{}, false, false},
		{"blank metadata", req(map[string]string{"k": "v"}), sql.NullString{}, str("  "), false, false},
		{"every key must match", req(map[string]string{"k": "v", "j": "w"}), sql.NullString{}, str(`{"k":"v","j":"x"}`), false, false},
		{"assigned when unassigned is asked", req(map[string]string{"k": "v"}), str("worker-1"), str(`{"k":"v"}`), false, false},
		{"an empty assignee is unassigned", req(map[string]string{"k": "v"}), str(""), str(`{"k":"v"}`), true, false},
		{"the named assignee", issueops.ReadyRequest{Assignee: "worker-1", MetadataFields: map[string]string{"k": "v"}}, str("worker-1"), str(`{"k":"v"}`), true, false},
		{"another assignee", issueops.ReadyRequest{Assignee: "worker-1", MetadataFields: map[string]string{"k": "v"}}, str("worker-2"), str(`{"k":"v"}`), false, false},
		{"no assignee when one is named", issueops.ReadyRequest{Assignee: "worker-1", MetadataFields: map[string]string{"k": "v"}}, sql.NullString{}, str(`{"k":"v"}`), false, false},
		{"any assignee", issueops.ReadyRequest{MetadataFields: map[string]string{"k": "v"}}, str("worker-2"), str(`{"k":"v"}`), true, false},
		{"an array is no object", req(map[string]string{"k": "v"}), sql.NullString{}, str(`[]`), false, false},
		{"a number is no object", req(map[string]string{"k": "v"}), sql.NullString{}, str(`5`), false, false},
		{"null is no object", req(map[string]string{"k": "v"}), sql.NullString{}, str(`null`), false, false},
		{"metadata that is not JSON", req(map[string]string{"k": "v"}), sql.NullString{}, str(`not json`), false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := nativeReadyRowMatches(tt.req, tt.assignee, tt.metadata, "gc-1")
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, want error: %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("matches = %v, want %v", got, tt.want)
			}
		})
	}

	eligible := []struct {
		name string
		req  issueops.ReadyRequest
		want bool
	}{
		{"a route", req(map[string]string{"gc.routed_to": "pool/a"}), true},
		{"no metadata", issueops.ReadyRequest{Unassigned: true}, false},
		{"a value that is JSON text", req(map[string]string{"k": "true"}), false},
		{"a number as a value", req(map[string]string{"k": "42"}), false},
		{"a key outside the grammar", req(map[string]string{"k-1": "v"}), false},
		{"deferred rows asked for", issueops.ReadyRequest{IncludeDeferred: true, MetadataFields: map[string]string{"k": "v"}}, false},
	}
	for _, tt := range eligible {
		if got := nativeReadyNarrowEligible(tt.req); got != tt.want {
			t.Errorf("%s: eligible = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// Kills a question asked of a handle that has no database, or one whose answer
// cannot be trusted: with no database of its own the handle is left to the
// ordinary read.
func TestNativeReadyNothingMatchesNeedsADatabase(t *testing.T) {
	req := issueops.ReadyRequest{Unassigned: true, MetadataFields: map[string]string{"gc.routed_to": "pool/a"}}
	for name, c := range map[string]struct {
		storage any
		req     issueops.ReadyRequest
	}{
		"a handle with no database":        {struct{}{}, req},
		"a handle whose database is nil":   {nilDB{}, req},
		"a request that names no metadata": {nilDB{}, issueops.ReadyRequest{Unassigned: true}},
	} {
		nothing, err := nativeReadyNothingMatches(t.Context(), c.storage, c.req)
		if nothing || err != nil {
			t.Errorf("%s: answered (%v, %v), want (false, nil): the ordinary read runs, and nothing failed", name, nothing, err)
		}
	}
}

type nilDB struct{}

func (nilDB) DB() *sql.DB { return nil }

// failingConnector is a driver.Connector whose every connection attempt fails.
// It needs no registered driver name, so the test can run more than once in a
// process.
type failingConnector struct{}

func (failingConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, errors.New("connection refused")
}

func (failingConnector) Driver() driver.Driver { return failingDriver{} }

type failingDriver struct{}

func (failingDriver) Open(string) (driver.Conn, error) { return nil, errors.New("connection refused") }

type failingDB struct{ db *sql.DB }

func (f failingDB) DB() *sql.DB { return f.db }

// Kills a failed small question that is silent or that answers "nothing": the
// ordinary read runs, and the first failure is logged, then at most one a minute.
func TestNativeReadyNarrowFailureIsReportedOnceAMinute(t *testing.T) {
	db := sql.OpenDB(failingConnector{})
	t.Cleanup(func() { _ = db.Close() })
	var out bytes.Buffer
	store := &NativeDoltStore{logger: slog.New(slog.NewTextHandler(&out, nil))}
	req := issueops.ReadyRequest{Unassigned: true, MetadataFields: map[string]string{"gc.routed_to": "pool/a"}}
	for i := 0; i < 3; i++ {
		if store.readyNarrowedToNothing(t.Context(), failingDB{db}, req) {
			t.Fatal("a failed question answered \"nothing matches\"")
		}
	}
	if got := strings.Count(out.String(), "narrow ready question failed"); got != 1 {
		t.Fatalf("the failure was reported %d times in a row, want once:\n%s", got, out.String())
	}
	store.readyNarrowFailLogged.Store(time.Now().Add(-2 * nativeReadyNarrowLogInterval).UnixNano())
	store.readyNarrowedToNothing(t.Context(), failingDB{db}, req)
	if got := strings.Count(out.String(), "narrow ready question failed"); got != 2 {
		t.Fatalf("the failure was reported %d times after the interval passed, want twice", got)
	}
}
