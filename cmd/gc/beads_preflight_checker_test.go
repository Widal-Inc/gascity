package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/beads/proxyendpoint"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/doltauth"
)

// TestNewBeadsPreflightCheckerWiresDatabaseSchemaCursors pins the
// constructor's wiring: newBeadsPreflightChecker, the production
// contract.PreflightChecker constructor, must wire a non-nil
// DatabaseSchemaCursors reader. A mutation that un-wires that field (deletes
// its line from the constructor, or wires it to nil) must fail this test — the
// resulting checker would silently skip the schema gate for every city it
// composes, exactly as if the database could never answer.
func TestNewBeadsPreflightCheckerWiresDatabaseSchemaCursors(t *testing.T) {
	checker := newBeadsPreflightChecker("/city", "", nil)

	if checker.DatabaseSchemaCursors == nil {
		t.Fatal("newBeadsPreflightChecker left DatabaseSchemaCursors nil: the schema gate would never run")
	}
	if checker.DatabaseProjectID == nil {
		t.Fatal("newBeadsPreflightChecker left DatabaseProjectID nil")
	}
	if checker.DeferIdentityToNativeOpen == nil {
		t.Fatal("newBeadsPreflightChecker left DeferIdentityToNativeOpen nil")
	}
	if checker.AllowSchemaBehindMigrate == nil {
		t.Fatal("newBeadsPreflightChecker left AllowSchemaBehindMigrate nil")
	}
	if checker.SchemaLatestIgnoredVersion != beads.SchemaCursorIgnored {
		t.Fatalf("SchemaLatestIgnoredVersion = %d, want beads.SchemaCursorIgnored (%d)", checker.SchemaLatestIgnoredVersion, beads.SchemaCursorIgnored)
	}
	if checker.BDContext == nil {
		t.Fatal("newBeadsPreflightChecker left BDContext nil")
	}
	// PHASE3 P3-03: the opt-in never crosses the linked beads series.
	if checker.SchemaSeriesFloor != beads.SchemaCursorSeriesFloor {
		t.Fatalf("SchemaSeriesFloor = %d, want beads.SchemaCursorSeriesFloor (%d)", checker.SchemaSeriesFloor, beads.SchemaCursorSeriesFloor)
	}
	if checker.SchemaSeries != beads.SchemaCursorSeries {
		t.Fatalf("SchemaSeries = %q, want beads.SchemaCursorSeries (%q)", checker.SchemaSeries, beads.SchemaCursorSeries)
	}
}

// TestPreflightSchemaCursorsFromReportUsesTheClampedIgnoredValue pins the
// ignored-lane mapping: preflightSchemaCursorsFromReport (and so
// preflightDatabaseSchemaCursorsReader, which delegates to it) must report the
// CLAMPED ignored-lane cursor (CursorReality.EffectiveIgnored), not the raw
// on-disk counter, whenever the reality is Limited and its Floor sits below
// the raw value. A mutation that compares/returns the raw
// report.Cursors.Ignored instead must fail this test.
func TestPreflightSchemaCursorsFromReportUsesTheClampedIgnoredValue(t *testing.T) {
	const rawIgnored = 42
	const floor = 7

	report := proxyendpoint.CursorReportForTest(
		proxyendpoint.Cursors{Main: 5, Ignored: rawIgnored},
		proxyendpoint.CursorReality{Limited: true, Floor: floor, Missing: "dolt_ignore"},
	)

	got := preflightSchemaCursorsFromReport(report)

	if got.Main != 5 {
		t.Errorf("Main = %d, want 5", got.Main)
	}
	if got.Ignored != floor {
		t.Errorf("Ignored = %d, want the clamped floor %d (raw was %d): a schema gate that reads the raw counter trusts a cursor the live schema does not corroborate", got.Ignored, floor, rawIgnored)
	}
	if !got.IgnoredChecked {
		t.Error("IgnoredChecked = false, want true: CursorReportForTest marks the reality checked")
	}
}

// TestPreflightSchemaCursorsFromReportTrustsAnUnlimitedRealityAsIs guards the
// other half of EffectiveIgnored's contract: when nothing was missing
// (Limited=false), the raw counter IS the believed one, so clamping must be a
// no-op rather than always substituting Floor.
func TestPreflightSchemaCursorsFromReportTrustsAnUnlimitedRealityAsIs(t *testing.T) {
	const rawIgnored = 42

	report := proxyendpoint.CursorReportForTest(
		proxyendpoint.Cursors{Main: 5, Ignored: rawIgnored},
		proxyendpoint.CursorReality{},
	)

	got := preflightSchemaCursorsFromReport(report)

	if got.Ignored != rawIgnored {
		t.Errorf("Ignored = %d, want the raw value %d unchanged: nothing was missing", got.Ignored, rawIgnored)
	}
}

// writeAllowSchemaBehindMigrateCity writes a city with one rig registered
// outside the city's directory tree, the shape in which a store's scope root
// is not the city path. extraTOML is placed between the city.toml's
// [workspace] header and its [[rigs]] entry.
func writeAllowSchemaBehindMigrateCity(t *testing.T, extraTOML string) (cityDir, rigDir string) {
	t.Helper()
	cityDir = t.TempDir()
	rigDir = filepath.Join(t.TempDir(), "my-rig")
	for _, scope := range []struct{ dir, config string }{
		{dir: cityDir, config: "issue_prefix: gc\ngc.endpoint_origin: city_canonical\ngc.endpoint_status: verified\ndolt.host: city-db.example.com\ndolt.port: 3307\n"},
		{dir: rigDir, config: "issue_prefix: myrig\ngc.endpoint_origin: explicit\ngc.endpoint_status: verified\ndolt.host: rig-db.example.com\ndolt.port: 4407\n"},
	} {
		if err := os.MkdirAll(filepath.Join(scope.dir, ".beads"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(scope.dir, ".beads", "config.yaml"), []byte(scope.config), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cityTOML := "[workspace]\nname = \"demo\"\n\n" + extraTOML + "\n[[rigs]]\nname = \"my-rig\"\npath = \"" + rigDir + "\"\nprefix = \"mr\"\n"
	if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(cityTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	return cityDir, rigDir
}

// TestNativeOpenEnvCarriesTheCityAllowSchemaBehindMigrateDecision pins the
// beads.allow_schema_behind_migrate opt-in to one answer across its two
// readers, the native-store preflight and the native open env, for the city's
// own scope and for a rig outside the city's directory tree. A behind schema
// the preflight passes on the opt-in must open with BD_ALLOW_REMOTE_MIGRATE
// set, or the linked library refuses the migration the preflight admitted;
// without the opt-in the open must withhold it, whatever the ambient or
// workspace environment carries.
func TestNativeOpenEnvCarriesTheCityAllowSchemaBehindMigrateDecision(t *testing.T) {
	for _, tc := range []struct {
		name      string
		extraTOML string
		// configInHand passes the loaded city config to both readers, as a
		// store open does; otherwise they get nil and read it themselves, as
		// the native reopen hook does.
		configInHand bool
		ambient      string
		want         bool
	}{
		{name: "config opt-in, config in hand", extraTOML: "[beads]\nallow_schema_behind_migrate = true\n", configInHand: true, want: true},
		{name: "config opt-in, config reloaded", extraTOML: "[beads]\nallow_schema_behind_migrate = true\n", want: true},
		{name: "workspace env break-glass", extraTOML: "[workspace.env]\nGC_BEADS_ALLOW_SCHEMA_BEHIND_MIGRATE = \"1\"\n", want: true},
		{name: "no opt-in withholds an inherited unlock", extraTOML: "[workspace.env]\nBD_ALLOW_REMOTE_MIGRATE = \"1\"\n", ambient: "1", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ambient == "" {
				unsetTestEnv(t, "BD_ALLOW_REMOTE_MIGRATE")
			} else {
				t.Setenv("BD_ALLOW_REMOTE_MIGRATE", tc.ambient)
			}
			cityDir, rigDir := writeAllowSchemaBehindMigrateCity(t, tc.extraTOML)
			var cfg *config.City
			if tc.configInHand {
				loaded, err := loadCityConfig(cityDir, io.Discard)
				if err != nil {
					t.Fatalf("loadCityConfig: %v", err)
				}
				cfg = loaded
			}
			for _, scope := range []struct{ name, root string }{
				{name: "city scope", root: cityDir},
				{name: "out-of-tree rig scope", root: rigDir},
			} {
				if got := newBeadsPreflightChecker(cityDir, "", cfg).AllowSchemaBehindMigrate(scope.root); got != tc.want {
					t.Errorf("%s: preflight AllowSchemaBehindMigrate = %v, want %v", scope.name, got, tc.want)
				}
				env, err := nativeDoltOpenEnvForScope(cityDir, cfg, scope.root)
				if err != nil {
					t.Fatalf("%s: nativeDoltOpenEnvForScope: %v", scope.name, err)
				}
				got, set := env["BD_ALLOW_REMOTE_MIGRATE"]
				if tc.want && got != "1" {
					t.Errorf("%s: open env BD_ALLOW_REMOTE_MIGRATE = %q (set=%v), want %q: the open must honor the opt-in the preflight admitted", scope.name, got, set, "1")
				}
				if !tc.want && set {
					t.Errorf("%s: open env carries BD_ALLOW_REMOTE_MIGRATE = %q, want it absent: without the city's opt-in the open must withhold the unlock", scope.name, got)
				}
			}
		})
	}
}

// TestNativeOpenEnvNeverCarriesBDAllowMigrate pins that gc never hands the
// linked library bd's general migrate consent (PHASE3 P3-03, OD-P3-1).
// beads.allow_schema_behind_migrate projects BD_ALLOW_REMOTE_MIGRATE and
// nothing else; a BD_ALLOW_MIGRATE from the workspace env or the ambient
// process env is dropped from the open env with or without the opt-in, for
// the city's own scope and for an out-of-tree rig.
func TestNativeOpenEnvNeverCarriesBDAllowMigrate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		extraTOML string
	}{
		{name: "no opt-in", extraTOML: "[workspace.env]\nBD_ALLOW_MIGRATE = \"1\"\n"},
		{name: "config opt-in", extraTOML: "[beads]\nallow_schema_behind_migrate = true\n\n[workspace.env]\nBD_ALLOW_MIGRATE = \"1\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BD_ALLOW_MIGRATE", "1")
			cityDir, rigDir := writeAllowSchemaBehindMigrateCity(t, tc.extraTOML)
			for _, scope := range []struct{ name, root string }{
				{name: "city scope", root: cityDir},
				{name: "out-of-tree rig scope", root: rigDir},
			} {
				env, err := nativeDoltOpenEnvForScope(cityDir, nil, scope.root)
				if err != nil {
					t.Fatalf("%s: nativeDoltOpenEnvForScope: %v", scope.name, err)
				}
				if got, set := env["BD_ALLOW_MIGRATE"]; set {
					t.Errorf("%s: open env carries BD_ALLOW_MIGRATE = %q, want it absent: gc never consents to a migration on an operator's behalf", scope.name, got)
				}
			}
		})
	}
}

// captureAllowSchemaBehindMigrateWarnings redirects the unresolved-opt-in
// warning to a buffer and resets its per-process dedupe so each test sees its
// own line.
func captureAllowSchemaBehindMigrateWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := allowSchemaBehindMigrateWarnOut
	allowSchemaBehindMigrateWarnOut = &buf
	allowSchemaBehindMigrateWarned.Clear()
	t.Cleanup(func() {
		allowSchemaBehindMigrateWarnOut = old
		allowSchemaBehindMigrateWarned.Clear()
	})
	return &buf
}

// TestCityAllowSchemaBehindMigrateWithoutConfigInHand pins how the opt-in
// resolves when the caller has no config in hand. An unreadable city.toml, or
// one naming an include that is missing, leaves the opt-in off and says so
// once per city and error, however many opens ask; only a city with no
// city.toml has no config opt-in and no warning, and it still honors the
// break-glass override from the environment.
func TestCityAllowSchemaBehindMigrateWithoutConfigInHand(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cityTOML string // "" writes no city.toml
		ambient  string // GC_BEADS_ALLOW_SCHEMA_BEHIND_MIGRATE; "" leaves it unset
		want     bool
		warns    bool
	}{
		{name: "unreadable city.toml", cityTOML: "[workspace\n", warns: true},
		{
			name:     "city.toml opts in but its include is missing",
			cityTOML: "include = [\"missing.toml\"]\n\n[workspace]\nname = \"test\"\n\n[beads]\nallow_schema_behind_migrate = true\n",
			warns:    true,
		},
		{name: "no city.toml"},
		{name: "no city.toml, break-glass override", ambient: "1", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warnings := captureAllowSchemaBehindMigrateWarnings(t)
			if tc.ambient != "" {
				t.Setenv("GC_BEADS_ALLOW_SCHEMA_BEHIND_MIGRATE", tc.ambient)
			}
			cityDir := t.TempDir()
			if tc.cityTOML != "" {
				if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(tc.cityTOML), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			checker := newBeadsPreflightChecker(cityDir, "", nil)
			for call := 1; call <= 2; call++ {
				if got := checker.AllowSchemaBehindMigrate(cityDir); got != tc.want {
					t.Errorf("call %d: AllowSchemaBehindMigrate = %v, want %v", call, got, tc.want)
				}
			}
			line := "gc: warning: resolving beads.allow_schema_behind_migrate for " + cityDir + ": "
			wantLines := 0
			if tc.warns {
				wantLines = 1
			}
			if got := strings.Count(warnings.String(), line); got != wantLines {
				t.Errorf("warning %q printed %d times, want %d; output:\n%s", line, got, wantLines, warnings.String())
			}
		})
	}
}

// Provider-owned direct workspaces keep bd's metadata and empty config on
// disk even when the city root is not a Git repository.
func TestProviderOwnedDirectPreflightTarget(t *testing.T) {
	for _, tc := range []struct {
		name        string
		binding     string
		env         map[string]string
		unjournaled bool
		dotEnv      string
		want        bool
	}{
		{name: "gc-written GT_ROOT only", binding: `,"dolt_server_host":"127.0.0.1","dolt_server_port":4406`, dotEnv: "GT_ROOT=/city\n", want: true},
		{name: "GT_ROOT with blank lines", binding: `,"dolt_server_host":"127.0.0.1","dolt_server_port":4406`, dotEnv: "\nGT_ROOT=/city\n\n", want: true},
		{name: "GT_ROOT with a credential", binding: `,"dolt_server_host":"127.0.0.1","dolt_server_port":4406`, dotEnv: "GT_ROOT=/city\nBEADS_DOLT_PASSWORD=other\n"},
		{name: "comment only dot env", binding: `,"dolt_server_host":"127.0.0.1","dolt_server_port":4406`, dotEnv: "# provider-local configuration\n"},
		{name: "blank only dot env", binding: `,"dolt_server_host":"127.0.0.1","dolt_server_port":4406`, dotEnv: "\n\n"},
		{name: "persisted without journal", binding: `,"dolt_server_host":"127.0.0.1","dolt_server_port":4406`, unjournaled: true, want: true},
		{name: "unowned environment only", env: map[string]string{"GC_DOLT_HOST": "127.0.0.1", "GC_DOLT_PORT": "4406"}, unjournaled: true},
		{name: "beads environment only", env: map[string]string{"BEADS_DOLT_SERVER_HOST": "127.0.0.1", "BEADS_DOLT_SERVER_PORT": "4406"}, want: true},
		{name: "password mismatch", binding: `,"dolt_server_host":"127.0.0.1","dolt_server_port":4406`, env: map[string]string{"BEADS_DOLT_PASSWORD": "different"}},
		{name: "persisted", binding: `,"dolt_server_host":"127.0.0.1","dolt_server_port":4406`, want: true},
		{name: "environment only", env: map[string]string{"GC_DOLT_HOST": "127.0.0.1", "GC_DOLT_PORT": "4406"}, want: true},
		{name: "conflicting bd config env port", binding: `,"dolt_server_host":"127.0.0.1","dolt_server_port":4406`, env: map[string]string{"BD_DOLT_PORT": "5506"}},
		{name: "conflicting bd config env host", binding: `,"dolt_server_host":"127.0.0.1","dolt_server_port":4406`, env: map[string]string{"BD_DOLT_HOST": "stale.example"}},
		{name: "conflicting host", binding: `,"dolt_server_host":"127.0.0.1","dolt_server_port":4406`, env: map[string]string{"GC_DOLT_HOST": "different.example"}},
		{name: "conflicting database", binding: `,"dolt_server_host":"127.0.0.1","dolt_server_port":4406`, env: map[string]string{"BEADS_DOLT_SERVER_DATABASE": "wrong"}},
		{name: "credential command", binding: `,"dolt_server_host":"127.0.0.1","dolt_server_port":4406`, env: map[string]string{"BEADS_DOLT_CREDENTIAL_COMMAND": "unused"}},
		{name: "TLS", binding: `,"dolt_server_host":"127.0.0.1","dolt_server_port":4406,"dolt_server_tls":true`},
		{name: "partial metadata", binding: `,"dolt_server_host":"127.0.0.1"`, env: map[string]string{"GC_DOLT_HOST": "127.0.0.1", "GC_DOLT_PORT": "4406"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearProviderOwnedDirectTestEnv(t)
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			city := t.TempDir()
			if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte("[workspace]\nname = \"fixture\"\n[beads]\nprovider = \"bd\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"hq", "one", "two"} {
				scope := city
				if name != "hq" {
					scope = filepath.Join(city, "rigs", name)
				}
				dir := filepath.Join(scope, ".beads")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "config.yaml"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				meta := `{"database":"dolt","backend":"dolt","dolt_mode":"server","dolt_database":"` + name + `","project_id":"id-` + name + `"` + tc.binding + `}`
				if err := os.WriteFile(filepath.Join(dir, "metadata.json"), []byte(meta), 0o600); err != nil {
					t.Fatal(err)
				}
				if tc.dotEnv != "" {
					if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(tc.dotEnv), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if !tc.unjournaled {
					journalCityScopeOwnership(t, city, scope, providerScopeIntent{Transport: "direct", Target: "external"})
				}
				if _, ok, err := canonicalScopeDoltTarget(city, scope); err != nil || ok {
					t.Fatalf("canonical target: ok=%v err=%v", ok, err)
				}
				target, ok, err := providerOwnedTCPProbeTarget(city, scope)
				if err != nil || ok != tc.want {
					t.Fatalf("provider-owned target: ok=%v err=%v, want %v", ok, err, tc.want)
				}
				if ok && (target.Host != "127.0.0.1" || target.Port != "4406" || target.Database != name) {
					t.Fatalf("wrong scope target: %+v", target)
				}
				if ok {
					env, err := nativeDoltOpenEnvForScope(city, &config.City{}, scope)
					if err != nil {
						t.Fatalf("native projection: %v", err)
					}
					if env["BEADS_DOLT_SERVER_HOST"] != target.Host || env["BEADS_DOLT_SERVER_PORT"] != target.Port || env["BEADS_DOLT_SERVER_DATABASE"] != name || env["BEADS_DOLT_SERVER_USER"] != target.User {
						t.Fatal("native open would select a different endpoint or database")
					}
				}
				if newBeadsPreflightChecker(city, "bd", nil).DeferIdentityToNativeOpen(scope) {
					t.Fatal("provider-owned direct scope must independently verify identity and schema")
				}
				if data, err := os.ReadFile(filepath.Join(dir, "config.yaml")); err != nil || len(data) != 0 {
					t.Fatalf("provider config rewritten: %q, %v", data, err)
				}
			}
		})
	}
}

func TestProviderOwnedDirectPortSelectors(t *testing.T) {
	for _, tc := range []struct {
		name, path, contents string
		metadataExtra        string
		global, want         bool
	}{
		{name: "matching port mirror", path: "dolt-server.port", contents: "4406\n", want: true},
		{name: "conflicting port mirror without PID", path: "dolt-server.port", contents: "5506\n"},
		{name: "matching listener", path: "dolt/config.yaml", contents: "listener:\n  port: 4406\n", want: true},
		{name: "conflicting listener", path: "dolt/config.yaml", contents: "listener:\n  port: 5506\n"},
		{name: "conflicting custom listener", path: "custom-dolt/config.yaml", contents: "listener:\n  port: 5506\n", metadataExtra: `,"dolt_data_dir":"custom-dolt"`},
		{name: "flat project port", path: "config.yaml", contents: "dolt.port: 5506\n"},
		{name: "nested project port", path: "config.yaml", contents: "dolt:\n  port: 5506\n"},
		{name: "local project port", path: "config.local.yaml", contents: "dolt.port: 5506\n"},
		{name: "global port", path: ".config/bd/config.yaml", contents: "dolt.port: 5506\n", global: true},
		{name: "global shared server", path: ".config/bd/config.yaml", contents: "dolt:\n  shared-server: true\n", global: true},
		{name: "unrelated config", path: "config.yaml", contents: "issue-prefix: fixture\n", want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearProviderOwnedDirectTestEnv(t)
			city := t.TempDir()
			if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte("[workspace]\nname = \"fixture\"\n[beads]\nprovider = \"bd\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			writeProviderOwnedDirectTestScope(t, city, "hq", "fixture-project", "4406", tc.metadataExtra)
			journalCityScopeOwnership(t, city, city, providerScopeIntent{Transport: "direct", Target: "external"})
			root := filepath.Join(city, ".beads")
			if tc.global {
				root = os.Getenv("HOME")
			}
			path := filepath.Join(root, tc.path)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.contents), 0o600); err != nil {
				t.Fatal(err)
			}
			_, ok, err := providerOwnedTCPProbeTarget(city, city)
			if err != nil || ok != tc.want {
				t.Fatalf("native probe admission = %v, %v; want %v", ok, err, tc.want)
			}
			if !tc.want {
				env, err := bdRuntimeEnvWithErrorNoRecovery(city)
				if err != nil {
					t.Fatal(err)
				}
				wantPort := ""
				// A port in the primary project config already has legacy GC
				// canonical authority. Preserve that existing projection.
				if tc.path == "config.yaml" {
					wantPort = "5506"
				}
				if env["BEADS_DOLT_SERVER_PORT"] != wantPort {
					t.Fatalf("CLI fallback port = %q, want %q", env["BEADS_DOLT_SERVER_PORT"], wantPort)
				}
			}
		})
	}
}

func TestProviderOwnedDirectFallbackAmbientParity(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		ambient                    map[string]string
		host, port, user, password string
	}{
		{name: "scrub inherited bd endpoint and auth", ambient: map[string]string{
			"BEADS_DOLT_SERVER_HOST": "stale.example", "BEADS_DOLT_SERVER_PORT": "6606",
			"BEADS_DOLT_SERVER_USER": "stale-user", "BEADS_DOLT_PASSWORD": "stale-password",
		}},
		{name: "ignore local GC target", ambient: map[string]string{"GC_DOLT_HOST": "127.0.0.1", "GC_DOLT_PORT": "6606"}},
		{name: "retain external GC override and explicit auth", ambient: map[string]string{
			"GC_DOLT_HOST": "override.example", "GC_DOLT_PORT": "6606", "GC_DOLT_USER": "caller", "GC_DOLT_PASSWORD": "caller-password",
		}, host: "override.example", port: "6606", user: "caller", password: "caller-password"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearProviderOwnedDirectTestEnv(t)
			city := t.TempDir()
			rig := filepath.Join(city, "rigs", "external")
			if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte("[workspace]\nname = \"fixture\"\n[beads]\nprovider = \"bd\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, scope := range []string{city, rig} {
				writeProviderOwnedDirectTestScope(t, scope, filepath.Base(scope), "fixture-project", "4406", "")
				journalCityScopeOwnership(t, city, scope, providerScopeIntent{Transport: "direct", Target: "external"})
				if err := os.WriteFile(filepath.Join(scope, ".beads", "dolt-server.port"), []byte("5506\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for key, value := range tc.ambient {
				t.Setenv(key, value)
			}
			hqEnv, err := bdRuntimeEnvWithErrorNoRecovery(city)
			if err != nil {
				t.Fatal(err)
			}
			rigEnv, err := bdRuntimeEnvForRigWithErrorNoRecovery(city, &config.City{}, rig)
			if err != nil {
				t.Fatal(err)
			}
			for _, env := range []map[string]string{hqEnv, rigEnv} {
				effective := runtimeEnvEntriesToMap(mergeRuntimeEnv(processEnvSnapshotExcludingNativeDoltOpen(), env))
				for key, want := range map[string]string{
					"BEADS_DOLT_SERVER_HOST": tc.host, "BEADS_DOLT_SERVER_PORT": tc.port,
					"BEADS_DOLT_SERVER_USER": tc.user, "BEADS_DOLT_PASSWORD": tc.password,
				} {
					if effective[key] != want {
						t.Errorf("%s projection = %q, want %q", key, effective[key], want)
					}
				}
			}
		})
	}
}

func clearProviderOwnedDirectTestEnv(t *testing.T) {
	t.Helper()
	clearInheritedBeadsEnv(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// doltauth.DefaultCredentialsPath looks at APPDATA first on Windows, so a
	// test that writes bd's credentials file must not reach a person's own.
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("BEADS_CENTRAL_CONFIG", "")
	for _, key := range []string{"GC_DOLT_HOST", "GC_DOLT_PORT", "GC_DOLT_USER", "GC_DOLT_PASSWORD", "GC_DOLT_CRED_CMD", "BEADS_DOLT_SERVER_HOST", "BEADS_DOLT_SERVER_PORT", "BEADS_DOLT_PORT", "BEADS_DOLT_SERVER_DATABASE", "BEADS_DOLT_SERVER_USER", "BEADS_DOLT_PASSWORD", "BEADS_DOLT_SERVER_SOCKET", "BEADS_DOLT_SERVER_TLS", "BEADS_DOLT_CREDENTIAL_COMMAND", "BEADS_CREDENTIALS_FILE", "BEADS_DOLT_PROXIED_SERVER", "BEADS_DOLT_SERVER_MODE", "BEADS_DOLT_DATA_DIR", "BD_DOLT_PORT", "BD_DOLT_HOST", "BEADS_DOLT_SHARED_SERVER", "BD_DOLT_SHARED_SERVER", "BEADS_DB", "BD_DB"} {
		t.Setenv(key, "")
	}
	t.Setenv("GC_BEADS", "bd")
}

func writeProviderOwnedDirectTestScope(t *testing.T, scope, database, projectID, port, extra string) {
	t.Helper()
	dir := filepath.Join(scope, ".beads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	metadata := fmt.Sprintf(`{"database":"dolt","backend":"dolt","dolt_mode":"server","dolt_database":%q,"project_id":%q,"dolt_server_host":"127.0.0.1","dolt_server_port":%s%s}`, database, projectID, port, extra)
	if err := os.WriteFile(filepath.Join(dir, "metadata.json"), []byte(metadata), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestProviderOwnedDirectRigFallbackKeepsLocalBinding(t *testing.T) {
	clearProviderOwnedDirectTestEnv(t)
	city := t.TempDir()
	rig := filepath.Join(city, "rigs", "external")
	if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte("[workspace]\nname = \"fixture\"\n[beads]\nprovider = \"bd\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeProviderOwnedDirectTestScope(t, city, "hq", "hq-project", "4406", `,"dolt_server_user":"hq-user"`)
	writeProviderOwnedDirectTestScope(t, rig, "external", "rig-project", "5506", `,"dolt_server_user":"rig-user"`)
	for _, scope := range []string{city, rig} {
		journalCityScopeOwnership(t, city, scope, providerScopeIntent{Transport: "direct", Target: "external"})
	}
	if err := os.WriteFile(filepath.Join(rig, ".beads", ".env"), []byte("BEADS_DOLT_PASSWORD=rig-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := providerOwnedTCPProbeTarget(city, city); err != nil || !ok {
		t.Fatalf("HQ must be projectable: ok=%v err=%v", ok, err)
	}
	if _, ok, err := providerOwnedTCPProbeTarget(city, rig); err != nil || ok {
		t.Fatalf("rig with scope-local credentials must decline the native probe: ok=%v err=%v", ok, err)
	}
	env, err := bdRuntimeEnvForRigWithErrorNoRecovery(city, &config.City{}, rig)
	if err != nil {
		t.Fatal(err)
	}
	// bd must be allowed to resolve its persisted rig endpoint and auth. HQ's
	// endpoint/user must never override the rig even if native admission fails.
	for _, key := range []string{"BEADS_DOLT_SERVER_HOST", "BEADS_DOLT_SERVER_PORT", "BEADS_DOLT_SERVER_USER"} {
		if env[key] != "" {
			t.Errorf("rig fallback overrides provider-owned %s", key)
		}
	}
	if _, overridden := env["BEADS_DOLT_PASSWORD"]; overridden {
		t.Fatal("rig fallback overrides the password bd reads from its .env")
	}
	for _, entry := range mergeRuntimeEnv(processEnvSnapshotExcludingNativeDoltOpen(), env) {
		if strings.HasPrefix(entry, "BEADS_DOLT_PASSWORD=") {
			t.Fatal("explicit password, even if empty, would suppress bd's scope-local .env")
		}
	}
	if managedBDRecoveryAllowed(city, rig, env) {
		t.Fatal("rig fallback may not recover the provider's server")
	}
	if env["BEADS_DIR"] != filepath.Join(rig, ".beads") {
		t.Fatal("rig fallback lost its scope")
	}
}

func TestProviderOwnedDirectFallbackPreservesCredentialHelper(t *testing.T) {
	clearProviderOwnedDirectTestEnv(t)
	city := t.TempDir()
	rig := filepath.Join(city, "rigs", "external")
	if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte("[workspace]\nname = \"fixture\"\n[beads]\nprovider = \"bd\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeProviderOwnedDirectTestScope(t, city, "hq", "hq-project", "4406", "")
	writeProviderOwnedDirectTestScope(t, rig, "external", "rig-project", "5506", "")
	for _, scope := range []string{city, rig} {
		journalCityScopeOwnership(t, city, scope, providerScopeIntent{Transport: "direct", Target: "external"})
	}
	t.Setenv("EXTERNAL_GATEWAY_TOKEN", "synthetic-helper-input")
	t.Setenv("BEADS_DOLT_CREDENTIAL_COMMAND", `test "$EXTERNAL_GATEWAY_TOKEN" = synthetic-helper-input`)
	t.Setenv("BEADS_DOLT_SERVER_HOST", "stale.example")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "6606")
	t.Setenv("BEADS_DOLT_SERVER_USER", "stale-user")
	t.Setenv("BEADS_DOLT_PASSWORD", "stale-password")
	// Like bd, the shim runs the configured helper in a child shell. It
	// reports only success or failure, and never prints credential inputs.
	bdPath := filepath.Join(t.TempDir(), "bd")
	if err := os.WriteFile(bdPath, []byte(`#!/bin/sh
sh -c "$BEADS_DOLT_CREDENTIAL_COMMAND" || exit 1
if [ "$1" = legacy ]; then exit 0; fi
[ -z "${BEADS_DOLT_SERVER_HOST+x}${BEADS_DOLT_SERVER_PORT+x}${BEADS_DOLT_SERVER_USER+x}${BEADS_DOLT_PASSWORD+x}" ] || exit 2
[ "$BEADS_DIR" -ef .beads ] || exit 3
`), 0o700); err != nil {
		t.Fatal(err)
	}
	legacyRunner := beads.ExecCommandRunnerWithEnv(map[string]string{"BD_BIN": bdPath})
	if _, err := legacyRunner(rig, "bd", "legacy"); err != nil {
		t.Fatalf("legacy bd helper invocation: %v", err)
	}
	for _, scope := range []string{city, rig} {
		t.Run(filepath.Base(scope), func(t *testing.T) {
			var env map[string]string
			var err error
			if scope == city {
				env, err = bdRuntimeEnvWithErrorNoRecovery(city)
			} else {
				env, err = bdRuntimeEnvForRigWithErrorNoRecovery(city, &config.City{}, rig)
			}
			if err != nil {
				t.Fatal(err)
			}
			env["BD_BIN"] = bdPath
			runner, err := bdCommandRunnerForProjectedEnv(city, env)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := runner(scope, "bd", "ready"); err != nil {
				t.Fatalf("projected bd helper or scope selection failed: %v", err)
			}
			scopedRunner, err := beadsCommandRunnerWithContextForHostedCity(context.Background(), city, env)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := scopedRunner(scope, "bd", "ready"); err != nil {
				t.Fatalf("context-bound bd helper or scope selection failed: %v", err)
			}
		})
	}
	if _, present := runtimeEnvEntriesToMap(mergeRuntimeEnv(os.Environ(), nil))["EXTERNAL_GATEWAY_TOKEN"]; present {
		t.Fatal("curated runtime environment must still filter inherited helper inputs")
	}
}

func TestProviderOwnedDirectFallbackWithoutPersistedEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name, target, binding string
	}{
		{name: "external with host only", target: "external", binding: `,"dolt_server_host":"127.0.0.1"`},
		{name: "external with port only", target: "external", binding: `,"dolt_server_port":5506`},
		{name: "external without endpoint", target: "external"},
		{name: "direct local", target: "local", binding: `,"dolt_server_host":"127.0.0.1"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearProviderOwnedDirectTestEnv(t)
			city := t.TempDir()
			rig := filepath.Join(city, "rigs", "second")
			if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte("[workspace]\nname = \"fixture\"\n[beads]\nprovider = \"bd\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			writeProviderOwnedDirectTestScope(t, city, "hq", "hq-project", "4406", "")
			journalCityScopeOwnership(t, city, city, providerScopeIntent{Transport: "direct", Target: "external"})
			writeProviderOwnedDirectTestScope(t, rig, "second", "rig-project", "5506", "")
			metadata := `{"database":"dolt","backend":"dolt","dolt_mode":"server","dolt_database":"second","project_id":"rig-project"` + tc.binding + `}`
			if err := os.WriteFile(scopeMetadataJSONPath(rig), []byte(metadata), 0o600); err != nil {
				t.Fatal(err)
			}
			journalCityScopeOwnership(t, city, rig, providerScopeIntent{Transport: "direct", Target: tc.target})
			if err := os.WriteFile(filepath.Join(rig, ".beads", "dolt-server.port"), []byte("5506\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			hqEnv, err := bdRuntimeEnvWithErrorNoRecovery(city)
			if err != nil || hqEnv["BEADS_DOLT_SERVER_PORT"] != "4406" {
				t.Fatalf("HQ projection: port=%q err=%v", hqEnv["BEADS_DOLT_SERVER_PORT"], err)
			}
			if _, ok, err := providerOwnedTCPProbeTarget(city, rig); err != nil || ok {
				t.Fatalf("incomplete rig binding must decline native admission: ok=%v err=%v", ok, err)
			}
			env, err := bdRuntimeEnvForRigWithErrorNoRecovery(city, &config.City{}, rig)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := bdCommandRunnerForProjectedEnv(city, env); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"GC_DOLT_HOST", "GC_DOLT_PORT", "BEADS_DOLT_SERVER_HOST", "BEADS_DOLT_SERVER_PORT"} {
				if value, present := env[key]; present {
					t.Errorf("rig fallback overrides local selector %s=%q", key, value)
				}
			}
			if managedBDRecoveryAllowed(city, rig, env) {
				t.Error("provider-owned rig cannot enter GC-managed Dolt recovery")
			}
			if env["BEADS_DIR"] != filepath.Join(rig, ".beads") {
				t.Error("rig fallback lost its scope")
			}
		})
	}
}

func TestProviderOwnedDirectNativeReopenRevalidatesBinding(t *testing.T) {
	clearProviderOwnedDirectTestEnv(t)
	city := t.TempDir()
	if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte("[workspace]\nname = \"fixture\"\n[beads]\nprovider = \"bd\"\nallow_schema_behind_migrate = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const projectID = "fixture-project"
	port, cleanup := startProjectIDTestServer(t, append(seedDatabaseProjectIDQueries(projectID),
		"CREATE TABLE schema_migrations (version INT PRIMARY KEY)",
		fmt.Sprintf("INSERT INTO schema_migrations VALUES (%d)", beads.SchemaCursorMain),
	)...)
	defer cleanup()
	writeProviderOwnedDirectTestScope(t, city, "hq", projectID, port, "")
	journalCityScopeOwnership(t, city, city, providerScopeIntent{Transport: "direct", Target: "external"})
	ctx := context.Background()
	env, err := nativeDoltOpenEnvForScopeContext(ctx, city, nil, city)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := verifyProviderOwnedDirectNativeOpen(ctx, city, city, env, nil)
	if err != nil || proof == nil {
		t.Fatalf("initial proof: %v", err)
	}
	// A new conflicting local port selector also invalidates an open proof.
	mirror := filepath.Join(city, ".beads", "dolt-server.port")
	if err := os.WriteFile(mirror, []byte(strconv.Itoa(reserveRandomTCPPort(t))), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyProviderOwnedDirectNativeOpen(ctx, city, city, env, proof); err == nil {
		t.Fatal("reconnect accepted conflicting provider port mirror")
	}
	if err := os.Remove(mirror); err != nil {
		t.Fatal(err)
	}
	// A reconnect cannot silently switch to another provider endpoint, even
	// when it advertises the same database and metadata project ID.
	changedPort := strconv.Itoa(reserveRandomTCPPort(t))
	writeProviderOwnedDirectTestScope(t, city, "hq", projectID, changedPort, "")
	freshEnv, err := nativeDoltOpenEnvForScopeContext(ctx, city, nil, city)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifyProviderOwnedDirectNativeOpen(ctx, city, city, freshEnv, proof); err == nil || !strings.Contains(err.Error(), "binding changed") {
		t.Fatalf("reconnect must refuse the changed binding before dialing it: %v", err)
	}
	if err := os.Remove(scopeMetadataJSONPath(city)); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyProviderOwnedDirectNativeOpen(ctx, city, city, env, nil); err == nil {
		t.Fatal("initial open accepted a provider binding lost after projection")
	}
	writeProviderOwnedDirectTestScope(t, city, "hq", projectID, port, "")
	db, err := managedDoltOpenDatabase("127.0.0.1", port, "root", "hq")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM metadata WHERE `key` = '_project_id'"); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyProviderOwnedDirectNativeOpen(ctx, city, city, env, proof); err == nil {
		t.Fatal("reconnect accepted missing database project identity")
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO metadata (`key`, value) VALUES ('_project_id', 'wrong')"); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyProviderOwnedDirectNativeOpen(ctx, city, city, env, proof); err == nil {
		t.Fatal("reconnect accepted wrong database project identity")
	}
	if _, err := db.ExecContext(ctx, "UPDATE metadata SET value = ? WHERE `key` = '_project_id'", projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyProviderOwnedDirectNativeOpen(ctx, city, city, env, proof); err != nil {
		t.Fatalf("reconnect should accept the restored identity: %v", err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO schema_migrations VALUES (?)", beads.SchemaCursorMain+1); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyProviderOwnedDirectNativeOpen(ctx, city, city, env, proof); err == nil {
		t.Fatal("reconnect accepted ahead-of-library schema")
	}
}

// writeProviderOwnedDirectCredentialsFile writes bd's credentials file at its
// default path with one [127.0.0.1:port] section.
func writeProviderOwnedDirectCredentialsFile(t *testing.T, port, password string) string {
	t.Helper()
	path := doltauth.DefaultCredentialsPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	contents := "[127.0.0.1:" + port + "]\npassword=" + password + "\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeProviderOwnedDirectTestCity(t *testing.T, port string) string {
	t.Helper()
	city := t.TempDir()
	if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte("[workspace]\nname = \"fixture\"\n[beads]\nprovider = \"bd\"\nallow_schema_behind_migrate = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeProviderOwnedDirectTestScope(t, city, "hq", "fixture-project", port, "")
	journalCityScopeOwnership(t, city, city, providerScopeIntent{Transport: "direct", Target: "external"})
	return city
}

// A session whose password is only in bd's credentials file gets the native
// store: the probe hands on the password the shared auth projection selects,
// and the native projection carries the same one.
func TestProviderOwnedDirectProbeUsesThePasswordFromTheCredentialsFile(t *testing.T) {
	for _, tc := range []struct {
		name         string
		env          map[string]string
		serverJSON   bool
		sectionPort  string
		wantOK       bool
		wantPassword string
	}{
		{name: "password only in the credentials file", wantOK: true, wantPassword: "file-secret"},
		{name: "password in the environment wins over the file", env: map[string]string{"GC_DOLT_PASSWORD": "env-secret"}, wantOK: true, wantPassword: "env-secret"},
		{name: "no section for this server", sectionPort: "4407", wantOK: true},
		{name: "credentials file path override", env: map[string]string{"BEADS_CREDENTIALS_FILE": "/nonexistent/credentials"}},
		{name: "credential command", env: map[string]string{"BEADS_DOLT_CREDENTIAL_COMMAND": "unused"}},
		{name: "server.json beside the credentials file", serverJSON: true},
		{name: "ambient beads password that the file does not hold", env: map[string]string{"BEADS_DOLT_PASSWORD": "other-secret"}},
		{name: "ambient beads password equal to the file's", env: map[string]string{"BEADS_DOLT_PASSWORD": "file-secret"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearProviderOwnedDirectTestEnv(t)
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			section := tc.sectionPort
			if section == "" {
				section = "4406"
			}
			credentials := writeProviderOwnedDirectCredentialsFile(t, section, "file-secret")
			if tc.serverJSON {
				if err := os.WriteFile(filepath.Join(filepath.Dir(credentials), "server.json"), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			city := writeProviderOwnedDirectTestCity(t, "4406")
			target, password, ok, err := providerOwnedTCPProbeTargetAuth(city, city)
			if err != nil || ok != tc.wantOK {
				t.Fatalf("probe = (%+v, ok=%v, err=%v), want ok=%v", target, ok, err, tc.wantOK)
			}
			if password != tc.wantPassword {
				t.Fatal("probe handed on a different password than the shared projection selects")
			}
			if _, wrapped, err := providerOwnedTCPProbeTarget(city, city); err != nil || wrapped != ok {
				t.Fatalf("providerOwnedTCPProbeTarget ok = %v, err = %v; want %v", wrapped, err, ok)
			}
			if !ok {
				return
			}
			env, err := nativeDoltOpenEnvForScope(city, &config.City{}, city)
			if err != nil {
				t.Fatalf("native projection: %v", err)
			}
			if env["BEADS_DOLT_PASSWORD"] != password {
				t.Fatal("native projection carries a different password than the probe opens with")
			}
			// Resolving the probe and building the projection do not write the
			// password into gc's own environment (the open itself projects it
			// only inside the native-open window, hidden from children).
			for _, key := range []string{"GC_DOLT_PASSWORD", "BEADS_DOLT_PASSWORD"} {
				if got, want := os.Getenv(key), tc.env[key]; got != want {
					t.Fatalf("process environment %s changed", key)
				}
			}
		})
	}
}

// With a real server, a password that is only in bd's credentials file lets
// gc confirm the database's project itself. A wrong password, or none, is
// refused without the password in the error.
func TestProviderOwnedDirectNativeOpenWithPasswordOnlyInCredentialsFile(t *testing.T) {
	clearProviderOwnedDirectTestEnv(t)
	const projectID = "fixture-project"
	port, cleanup := startProjectIDTestServer(t, append(seedDatabaseProjectIDQueries(projectID),
		"CREATE TABLE schema_migrations (version INT PRIMARY KEY)",
		fmt.Sprintf("INSERT INTO schema_migrations VALUES (%d)", beads.SchemaCursorMain),
	)...)
	defer cleanup()
	// The server helper exports its password for the process; this session has
	// it only in the credentials file.
	t.Setenv("GC_DOLT_PASSWORD", "")
	writeProviderOwnedDirectCredentialsFile(t, port, "secret")
	city := writeProviderOwnedDirectTestCity(t, port)
	ctx := context.Background()

	env, err := nativeDoltOpenEnvForScopeContext(ctx, city, nil, city)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := verifyProviderOwnedDirectNativeOpen(ctx, city, city, env, nil)
	if err != nil || proof == nil || proof.projectID != projectID {
		t.Fatalf("proof = %+v, err = %v; want the database's project %q", proof, err, projectID)
	}
	if id, ok, err := preflightDatabaseProjectIDReader(city)(city); err != nil || !ok || id != projectID {
		t.Fatalf("project id reader = (%q, %v, %v)", id, ok, err)
	}
	if cursors, ok, err := preflightDatabaseSchemaCursorsReader(city)(city); err != nil || !ok || cursors.Main != beads.SchemaCursorMain {
		t.Fatalf("schema cursor reader = (%+v, %v, %v)", cursors, ok, err)
	}

	for _, tc := range []struct{ name, contents string }{
		{name: "wrong password", contents: "[127.0.0.1:" + port + "]\npassword=wrong-secret\n"},
		{name: "no password in the section", contents: "[127.0.0.1:" + port + "]\n"},
		{name: "no section for the server", contents: "[127.0.0.1:1]\npassword=secret\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(doltauth.DefaultCredentialsPath(), []byte(tc.contents), 0o600); err != nil {
				t.Fatal(err)
			}
			env, err := nativeDoltOpenEnvForScopeContext(ctx, city, nil, city)
			if err != nil {
				t.Fatal(err)
			}
			_, err = verifyProviderOwnedDirectNativeOpen(ctx, city, city, env, nil)
			if err == nil {
				t.Fatal("native open accepted a database it could not log in to")
			}
			// The refusal comes from the login, not from another gate.
			if !strings.Contains(err.Error(), "Access denied") && !strings.Contains(err.Error(), "1045") {
				t.Fatalf("refusal is not a login failure: %v", err)
			}
			for _, secret := range []string{"secret", "wrong-secret"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error names a password: %v", err)
				}
			}
		})
	}
}

// The native projection must open with the password the probe verified the
// database with: a projection that names another password, user or endpoint is
// refused before anything is dialed.
func TestProviderOwnedDirectNativeOpenRefusesAProjectionThatDisagreesWithTheProbe(t *testing.T) {
	clearProviderOwnedDirectTestEnv(t)
	writeProviderOwnedDirectCredentialsFile(t, "4406", "file-secret")
	city := writeProviderOwnedDirectTestCity(t, "4406")
	env, err := nativeDoltOpenEnvForScopeContext(context.Background(), city, nil, city)
	if err != nil {
		t.Fatal(err)
	}
	if env["BEADS_DOLT_PASSWORD"] != "file-secret" {
		t.Fatal("native projection does not carry the credentials file's password")
	}
	for _, tc := range []struct{ key, value string }{
		{"BEADS_DOLT_PASSWORD", "other-secret"},
		{"BEADS_DOLT_PASSWORD", ""},
		{"BEADS_DOLT_SERVER_USER", "other-user"},
		{"BEADS_DOLT_SERVER_PORT", "4407"},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			changed := map[string]string{}
			for key, value := range env {
				changed[key] = value
			}
			changed[tc.key] = tc.value
			_, err := verifyProviderOwnedDirectNativeOpen(context.Background(), city, city, changed, nil)
			if err == nil || !strings.Contains(err.Error(), "disagrees with probe target") {
				t.Fatalf("a projection with another %s was not refused as disagreeing: %v", tc.key, err)
			}
			if strings.Contains(err.Error(), "file-secret") || strings.Contains(err.Error(), "other-secret") {
				t.Fatalf("error names a password: %v", err)
			}
		})
	}
}

// providerOwnedProjectionDisagrees is the check the native open env builder
// and the open verification share.
func TestProviderOwnedProjectionDisagrees(t *testing.T) {
	target := contract.DoltConnectionTarget{Host: "127.0.0.1", Port: "4406", User: "root", Database: "hq"}
	agree := map[string]string{
		"BEADS_DOLT_SERVER_HOST": "127.0.0.1", "BEADS_DOLT_SERVER_PORT": "4406",
		"BEADS_DOLT_SERVER_USER": "root", "BEADS_DOLT_PASSWORD": "file-secret",
	}
	if providerOwnedProjectionDisagrees(agree, target, "file-secret") {
		t.Fatal("a projection that names the probe's target and password disagrees")
	}
	for key, value := range map[string]string{
		"BEADS_DOLT_SERVER_HOST": "other.example", "BEADS_DOLT_SERVER_PORT": "4407",
		"BEADS_DOLT_SERVER_USER": "other", "BEADS_DOLT_PASSWORD": "other-secret",
	} {
		changed := map[string]string{}
		for k, v := range agree {
			changed[k] = v
		}
		changed[key] = value
		if !providerOwnedProjectionDisagrees(changed, target, "file-secret") {
			t.Errorf("a projection with another %s does not disagree", key)
		}
	}
}

// A city whose provider-owned direct store has its password only in bd's
// credentials file takes the provider-owned route in the city's own env and in
// a rig's env, with that password and not a scrubbed one.
func TestProviderOwnedDirectCityAndRigEnvCarryThePasswordFromTheCredentialsFile(t *testing.T) {
	clearProviderOwnedDirectTestEnv(t)
	writeProviderOwnedDirectCredentialsFile(t, "4406", "file-secret")
	city := t.TempDir()
	rig := filepath.Join(city, "rigs", "external")
	if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte("[workspace]\nname = \"fixture\"\n[beads]\nprovider = \"bd\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{city, rig} {
		writeProviderOwnedDirectTestScope(t, scope, filepath.Base(scope), "fixture-project", "4406", "")
		journalCityScopeOwnership(t, city, scope, providerScopeIntent{Transport: "direct", Target: "external"})
	}
	for scope, probe := range map[string]string{city: "city", rig: "rig"} {
		if _, ok, err := providerOwnedTCPProbeTarget(city, scope); err != nil || !ok {
			t.Fatalf("%s scope: probe ok = %v, err = %v; want ok", probe, ok, err)
		}
	}
	cityEnv, err := bdRuntimeEnvWithErrorNoRecovery(city)
	if err != nil {
		t.Fatal(err)
	}
	rigEnv, err := bdRuntimeEnvForRigWithErrorNoRecovery(city, &config.City{}, rig)
	if err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string]map[string]string{"city": cityEnv, "rig": rigEnv} {
		effective := runtimeEnvEntriesToMap(mergeRuntimeEnv(processEnvSnapshotExcludingNativeDoltOpen(), env))
		for key, want := range map[string]string{
			"BEADS_DOLT_SERVER_HOST": "127.0.0.1", "BEADS_DOLT_SERVER_PORT": "4406",
			"BEADS_DOLT_PASSWORD": "file-secret",
		} {
			if effective[key] != want {
				t.Errorf("%s env %s = %q, want %q", name, key, effective[key], want)
			}
		}
	}
}
