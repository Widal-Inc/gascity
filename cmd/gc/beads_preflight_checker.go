package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/beads/proxyendpoint"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/doltauth"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/rollout"
	"gopkg.in/yaml.v3"
)

// newBeadsPreflightChecker builds the native-store preflight for a scope of
// the city at cityPath. cfg is that city's config when the caller has it in
// hand, or nil to have the opt-in read city.toml when it is needed.
func newBeadsPreflightChecker(cityPath, provider string, cfg *config.City) contract.PreflightChecker {
	return contract.PreflightChecker{
		FS:                         fsys.OSFS{},
		Provider:                   provider,
		BDContext:                  preflightBDContextReader(cityPath),
		DatabaseProjectID:          preflightDatabaseProjectIDReader(cityPath),
		DeferIdentityToNativeOpen:  preflightIdentityDeferredReader(cityPath),
		DatabaseSchemaCursors:      preflightDatabaseSchemaCursorsReader(cityPath),
		AllowSchemaBehindMigrate:   preflightAllowSchemaBehindMigrateReader(cityPath, cfg),
		SchemaLatestIgnoredVersion: beads.SchemaCursorIgnored,
		SchemaSeriesFloor:          beads.SchemaCursorSeriesFloor,
		SchemaSeries:               beads.SchemaCursorSeries,
	}
}

// preflightCheckerForOpen picks the preflight an open runs: the full one, or
// the one that does not start bd when skipBDContext is set.
func preflightCheckerForOpen(cityPath, provider string, cfg *config.City, skipBDContext bool) contract.PreflightChecker {
	if skipBDContext {
		return newBeadsPreflightCheckerWithoutBDContext(cityPath, provider, cfg)
	}
	return newBeadsPreflightChecker(cityPath, provider, cfg)
}

// errPreflightBDContextNotStarted is what the bd-context reader reports when
// the caller chose not to start bd for the probe.
var errPreflightBDContextNotStarted = errors.New("bd context not started for this open")

// newBeadsPreflightCheckerWithoutBDContext is newBeadsPreflightChecker for an
// open whose caller reads through the store only when it opens natively and
// otherwise leaves the work to bd. Its bd-context reader reports the probe as
// unreachable without starting bd, which the preflight already tolerates (a
// city root bd cannot resolve a repo for): every check that would have read
// bd's answer warns instead of passing, and the scope stays native-eligible
// only when gc itself verified the database's project identity over SQL,
// which it still does. A scope that cannot prove that degrades to the bd
// fallback, as it does today.
func newBeadsPreflightCheckerWithoutBDContext(cityPath, provider string, cfg *config.City) contract.PreflightChecker {
	checker := newBeadsPreflightChecker(cityPath, provider, cfg)
	checker.BDContext = func(string) (contract.PreflightBDContext, error) {
		return contract.PreflightBDContext{}, errPreflightBDContextNotStarted
	}
	return checker
}

// preflightBDContextReader parses `bd context --json` for the fields gc can
// actually trust from it: backend, dolt_mode and bd's own semver. It
// deliberately does NOT read the envelope's "schema_version" field into
// anything schema-related — that field is bd's JSON envelope format version
// (cmd/bd/output.go's JSONSchemaVersion, a constant stamped on every
// response, currently 1), not the database's migration cursor. The real
// schema signal comes from preflightDatabaseSchemaCursorsReader, which reads
// the database directly over SQL. See contract.PreflightBDContext's doc
// comment.
func preflightBDContextReader(cityPath string) func(scope string) (contract.PreflightBDContext, error) {
	return func(scope string) (contract.PreflightBDContext, error) {
		runner := bdCommandRunnerForCity(cityPath)
		_, direct, _ := providerOwnedTCPProbeTarget(cityPath, scope)
		owned, ownershipErr := scopeUsesProviderOwnedDirectEnv(cityPath, scope)
		if ownershipErr != nil {
			return contract.PreflightBDContext{}, ownershipErr
		}
		if (direct || owned) && !samePath(scope, cityPath) {
			// Use the same scope projection as the rig's fallback store.
			cfg, err := loadCityConfigWithoutBuiltinPackRefresh(cityPath, io.Discard)
			if err != nil {
				return contract.PreflightBDContext{}, err
			}
			runner = bdCommandRunnerForRig(cityPath, cfg, scope)
		}
		out, err := runner(scope, "bd", "context", "--json")
		if err != nil {
			return contract.PreflightBDContext{}, err
		}
		var raw struct {
			Backend   string `json:"backend"`
			DoltMode  string `json:"dolt_mode"`
			BDVersion string `json:"bd_version"`
		}
		if err := json.Unmarshal(out, &raw); err != nil {
			return contract.PreflightBDContext{}, fmt.Errorf("parse bd context --json: %w", err)
		}
		return contract.PreflightBDContext{
			Backend:   raw.Backend,
			DoltMode:  raw.DoltMode,
			BDVersion: raw.BDVersion,
		}, nil
	}
}

// preflightDatabaseSchemaCursorsReader reads the beads database's own
// migration cursors directly over SQL — the authoritative schema signal — by
// reusing the same connection-acquisition path as
// preflightDatabaseProjectIDReader and the proxied lane's mature cursor
// reader (internal/beads/proxyendpoint.ReadCursorReportOverConn).
func preflightDatabaseSchemaCursorsReader(cityPath string) func(scope string) (contract.PreflightSchemaCursors, bool, error) {
	return func(scope string) (contract.PreflightSchemaCursors, bool, error) {
		target, password, ok, err := preflightProbeTarget(cityPath, scope)
		if err != nil || !ok {
			return contract.PreflightSchemaCursors{}, false, err
		}
		if target.DoltMode == "proxied-server" {
			// The proxied lane already gates its own schema compatibility
			// (internal/beads.CursorsMatchPinned) before gc ever opens the
			// linked library against it; there is no direct SQL endpoint for
			// this control-plane probe to read here.
			return contract.PreflightSchemaCursors{}, false, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return readPreflightSchemaCursors(ctx, target, password)
	}
}

// openPreflightTargetDatabase opens target with the password the probe
// resolved for it (see providerOwnedTCPProbeTargetAuth), never another one.
func openPreflightTargetDatabase(target contract.DoltConnectionTarget, password string) (*sql.DB, error) {
	// Pooled handle owned by internal/doltpool; do not Close.
	if target.Socket != "" {
		return managedDoltOpenDatabaseSocketWithPassword(target.Socket, target.User, password, target.Database)
	}
	return managedDoltOpenDatabaseWithPassword(target.Host, target.Port, target.User, password, target.Database)
}

func readPreflightSchemaCursors(ctx context.Context, target contract.DoltConnectionTarget, password string) (contract.PreflightSchemaCursors, bool, error) {
	db, err := openPreflightTargetDatabase(target, password)
	if err != nil {
		return contract.PreflightSchemaCursors{}, false, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return contract.PreflightSchemaCursors{}, false, err
	}
	defer conn.Close() //nolint:errcheck // best-effort release of a pooled handle
	if err := conn.PingContext(ctx); err != nil {
		return contract.PreflightSchemaCursors{}, false, err
	}
	report, err := proxyendpoint.ReadCursorReportOverConn(ctx, conn)
	if err != nil {
		return contract.PreflightSchemaCursors{}, false, err
	}
	return preflightSchemaCursorsFromReport(report), true, nil
}

// scopeDoltConnTimeout bounds one control-plane read of a scope's database:
// the dial, the ping, and whatever the caller reads over the connection.
const scopeDoltConnTimeout = 5 * time.Second

// withScopeDoltConn runs fn over a pinned, pinged connection to the database
// scope's canonical Dolt target names, on the pooled handle the managed-Dolt
// open family shares. It reports false, running nothing, for a scope with no
// direct SQL endpoint to read: a scope config that is not authoritative, or
// a proxied-server scope, whose proxied lane gates its own schema
// compatibility (internal/beads.CursorsMatchPinned) before gc ever opens the
// linked library against it.
func withScopeDoltConn(cityPath, scope string, fn func(ctx context.Context, conn *sql.Conn, target contract.DoltConnectionTarget) error) (bool, error) {
	target, ok, err := canonicalScopeDoltTarget(cityPath, scope)
	if err != nil || !ok {
		return false, err
	}
	if target.DoltMode == "proxied-server" {
		return false, nil
	}
	if err := withDoltTargetConn(target, fn); err != nil {
		return false, err
	}
	return true, nil
}

// withDoltTargetConn runs fn over a pinned, pinged connection to target's
// database, on the pooled handle the managed-Dolt open family shares, within
// scopeDoltConnTimeout.
func withDoltTargetConn(target contract.DoltConnectionTarget, fn func(ctx context.Context, conn *sql.Conn, target contract.DoltConnectionTarget) error) error {
	// Pooled handle owned by internal/doltpool; do not Close.
	var (
		db  *sql.DB
		err error
	)
	if target.Socket != "" {
		db, err = managedDoltOpenDatabaseSocket(target.Socket, target.User, target.Database)
	} else {
		db, err = managedDoltOpenDatabase(target.Host, target.Port, target.User, target.Database)
	}
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), scopeDoltConnTimeout)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close() //nolint:errcheck // best-effort release of a pooled handle
	if err := conn.PingContext(ctx); err != nil {
		return err
	}
	return fn(ctx, conn, target)
}

// preflightSchemaCursorsFromReport maps a raw proxyendpoint.CursorReport onto
// the schema gate's own contract.PreflightSchemaCursors. It is factored out of
// preflightDatabaseSchemaCursorsReader so the CLAMPED ignored-lane value is
// unit-testable without a database: Ignored must be
// report.Reality.EffectiveIgnored(report.Cursors.Ignored), the number the
// linked library's migrationSource.atLatest actually asks about, never the
// raw on-disk report.Cursors.Ignored the clamp exists to stop comparing (see
// CursorReality.EffectiveIgnored's doc comment).
func preflightSchemaCursorsFromReport(report proxyendpoint.CursorReport) contract.PreflightSchemaCursors {
	return contract.PreflightSchemaCursors{
		Main:           report.Cursors.Main,
		Ignored:        report.Reality.EffectiveIgnored(report.Cursors.Ignored),
		IgnoredChecked: report.Reality.Checked(),
	}
}

// preflightAllowSchemaBehindMigrateReader reports the city's
// beads.allow_schema_behind_migrate decision for every scope the preflight
// asks about; see cityAllowSchemaBehindMigrate.
func preflightAllowSchemaBehindMigrateReader(cityPath string, cfg *config.City) func(scope string) bool {
	return func(string) bool {
		return cityAllowSchemaBehindMigrate(cityPath, cfg)
	}
}

// cityAllowSchemaBehindMigrate resolves the beads.allow_schema_behind_migrate
// rollout gate (internal/rollout) for the city at cityPath: the city's config
// plus the registered break-glass override GC_BEADS_ALLOW_SCHEMA_BEHIND_MIGRATE,
// looked up in the ambient process environment first and then in the city's
// expanded workspace.env. The ambient value wins because the variable is a
// break-glass override: the operator's live environment outranks what the
// city has checked in.
//
// The opt-in belongs to the city, not to a store scope: a rig's scope root may
// sit outside the city's directory tree, so the decision is keyed by cityPath
// alone. The native-store preflight (preflightAllowSchemaBehindMigrateReader)
// and the native open env (nativeDoltOpenEnvForScopeContext, which hands the
// decision to the linked library as beads.BDAllowRemoteMigrateEnvKey) both
// decide through this function, so a behind schema the preflight passes on the
// opt-in is one the open lets the library migrate.
//
// cfg is the city's config when the caller has it in hand. When it is nil the
// gate is read from city.toml without the side effects of a full config load;
// only a city with no city.toml has no config opt-in. Any other config that
// cannot be read or resolved — including a city.toml whose include, fragment
// or imported pack is missing — leaves the opt-in off and is reported once per
// city and error.
func cityAllowSchemaBehindMigrate(cityPath string, cfg *config.City) bool {
	if cfg == nil {
		cityTOML := filepath.Join(cityPath, "city.toml")
		if _, err := os.Stat(cityTOML); errors.Is(err, os.ErrNotExist) {
			cfg = &config.City{}
		} else {
			loaded, _, err := config.LoadWithIncludesOptions(fsys.OSFS{}, cityTOML, skipRevisionSnapshot)
			if err != nil {
				warnAllowSchemaBehindMigrateUnresolved(cityPath, err)
				return false
			}
			cfg = loaded
		}
	}
	workspaceEnv := expandEnvMap(cfg.Workspace.Env)
	lookup := func(key string) (string, bool) {
		if v, ok := os.LookupEnv(key); ok {
			return v, true
		}
		v, ok := workspaceEnv[key]
		return v, ok
	}
	flags, err := rollout.Resolve(cfg, rollout.ResolveOptions{LookupEnv: lookup})
	if err != nil {
		warnAllowSchemaBehindMigrateUnresolved(cityPath, err)
		return false
	}
	return flags.AllowSchemaBehindMigrate()
}

// allowSchemaBehindMigrateWarnOut receives the unresolved-opt-in warning.
// Tests swap it to capture the line.
var allowSchemaBehindMigrateWarnOut io.Writer = os.Stderr

// allowSchemaBehindMigrateWarned dedupes the warning per city and error: the
// opt-in is resolved on every preflight and native open, and the operator
// needs the line once, not once per open.
var allowSchemaBehindMigrateWarned sync.Map

// warnAllowSchemaBehindMigrateUnresolved reports, once per process, city and
// error, that the city's beads.allow_schema_behind_migrate opt-in could not be
// resolved and is treated as off.
func warnAllowSchemaBehindMigrateUnresolved(cityPath string, err error) {
	key := cityPath + "\x00" + err.Error()
	if _, loaded := allowSchemaBehindMigrateWarned.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	fmt.Fprintf(allowSchemaBehindMigrateWarnOut, "gc: warning: resolving %s for %s: %v; treating the opt-in as off\n", rollout.KeyBeadsAllowSchemaBehindMigrate, cityPath, err) //nolint:errcheck // best-effort stderr
}

// preflightProbeTarget retains the canonical target for GC-owned scopes and
// admits provider-owned direct scopes only when their SQL endpoint is known:
// the one their own metadata names, else, on Windows, the server bd runs for
// the scope (providerOwnedDirectProbeTarget, upstream's platform seam). ok is
// false when there is no endpoint to probe. The password is the one to open
// the target with: the managed pool's, except for a provider-owned direct
// scope whose password the shared projection finds elsewhere.
func preflightProbeTarget(cityPath, scopeRoot string) (contract.DoltConnectionTarget, string, bool, error) {
	target, ok, err := canonicalScopeDoltTarget(cityPath, scopeRoot)
	if err != nil || ok {
		return target, managedDoltPassword(), ok, err
	}
	target, password, ok, err := providerOwnedTCPProbeTargetAuth(cityPath, scopeRoot)
	if err != nil || ok {
		return target, password, ok, err
	}
	target, ok = providerOwnedDirectProbeTarget(cityPath, scopeRoot)
	return target, managedDoltPassword(), ok, nil
}

// providerOwnedTCPProbeTarget resolves the narrow provider-owned direct TCP
// lane that the plaintext identity and schema probes can independently verify.
// The same target is projected for bd and the linked library, without taking
// ownership of bd's config. A conflicting endpoint selector or auth mechanism
// the probe cannot reproduce leaves the scope on its existing bd path.
func providerOwnedTCPProbeTarget(cityPath, scopeRoot string) (contract.DoltConnectionTarget, bool, error) {
	target, _, ok, err := providerOwnedTCPProbeTargetAuth(cityPath, scopeRoot)
	return target, ok, err
}

// providerOwnedTCPProbeTargetAuth is providerOwnedTCPProbeTarget plus the
// password for exactly this target: the one the shared auth projection
// selects (GC_DOLT_PASSWORD, else bd's credentials file at its default path,
// section [host:port]). The password rides beside the target, not in it:
// contract.DoltConnectionTarget is compared and passed around everywhere. It
// is empty when the projection finds none, as for a server without a password.
// The caller must open and compare with this password and never try another.
func providerOwnedTCPProbeTargetAuth(cityPath, scopeRoot string) (contract.DoltConnectionTarget, string, bool, error) {
	var target contract.DoltConnectionTarget
	fs := fsys.OSFS{}
	state, err := contract.ResolveScopeConfigState(fs, cityPath, scopeRoot, "")
	if err != nil || state.Kind == contract.ScopeConfigAuthoritative {
		return target, "", false, err
	}
	if cfg, _, err := contract.ReadConfigState(fs, filepath.Join(scopeRoot, ".beads", "config.yaml")); err != nil || (cfg.DoltMode != "" && cfg.DoltMode != "server") {
		return target, "", false, err
	}
	metadataPath := scopeMetadataJSONPath(scopeRoot)
	data, err := os.ReadFile(metadataPath)
	if errors.Is(err, os.ErrNotExist) {
		return target, "", false, nil
	}
	if err != nil {
		return target, "", false, err
	}
	var metadata struct {
		contract.MetadataState
		ProjectID string `json:"project_id"`
		Host      string `json:"dolt_server_host"`
		Port      int    `json:"dolt_server_port"`
		Socket    string `json:"dolt_server_socket"`
		User      string `json:"dolt_server_user"`
		TLS       bool   `json:"dolt_server_tls"`
		DataDir   string `json:"dolt_data_dir"`
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		return target, "", false, fmt.Errorf("parse direct binding %s: %w", metadataPath, err)
	}
	if metadata.Backend != "dolt" || metadata.DoltMode != "server" || metadata.DoltDatabase == "" || metadata.ProjectID == "" || metadata.Socket != "" || metadata.TLS {
		return target, "", false, nil
	}
	if !cityUsesBdStoreContract(cityPath) || scopeStoreLivesInTheCitysManagedDolt(cityPath, scopeRoot) {
		return target, "", false, nil
	}
	if bound, err := scopeStoreIsExternallyBound(cityPath, scopeRoot); err != nil || bound {
		return target, "", false, err
	}
	entry, owned, err := providerOwnedScopeState(cityPath, scopeRoot)
	if err != nil {
		return target, "", false, err
	}
	if owned && entry.State != providerScopeReady {
		return target, "", false, nil
	}
	binding, persisted, err := contract.ReadPersistedServerBinding(fs, metadataPath)
	if err != nil {
		return target, "", false, err
	}
	if !owned {
		owned, err = scopeIsBdOwnedDirectExternal(cityPath, scopeRoot)
		if err != nil || !owned {
			return target, "", false, err
		}
	}
	env := runtimeEnvEntriesToMap(processEnvSnapshotExcludingNativeDoltOpen())
	if persisted {
		if metadata.Host != binding.DoltHost {
			return target, "", false, nil
		}
		target, err = contract.ResolveDoltConnectionTarget(fs, cityPath, scopeRoot)
		if err != nil || !target.External || target.Host != binding.DoltHost || target.Port != binding.DoltPort || target.Database != metadata.DoltDatabase {
			return contract.DoltConnectionTarget{}, "", false, err
		}
	} else {
		// A partial persisted binding is not an environment-only binding.
		if metadata.Host != "" || metadata.Port != 0 {
			return target, "", false, nil
		}
		target = contract.DoltConnectionTarget{Host: env["GC_DOLT_HOST"], Port: env["GC_DOLT_PORT"], Database: metadata.DoltDatabase, DoltMode: "server", External: true}
		if target.Host == "" {
			target.Host = env["BEADS_DOLT_SERVER_HOST"]
		}
		if target.Port == "" {
			target.Port = env["BEADS_DOLT_SERVER_PORT"]
		}
		if target.Port == "" {
			target.Port = env["BEADS_DOLT_PORT"]
		}
		// A live provider-owned local server or a GC-managed runtime takes
		// precedence over legacy environment-only inference.
		resolved, err := contract.ResolveDoltConnectionTarget(fs, cityPath, scopeRoot)
		if err != nil && !contract.IsManagedRuntimeUnavailable(err) {
			return contract.DoltConnectionTarget{}, "", false, err
		}
		if err == nil && (!resolved.External || resolved.Host != target.Host || resolved.Port != target.Port) {
			return contract.DoltConnectionTarget{}, "", false, nil
		}
	}
	port, err := strconv.Atoi(target.Port)
	if err != nil || port < 1 || port > 65535 || target.Host == "" || strings.ContainsAny(target.Host, " /\t\r\n\x00") || target.Host == "0.0.0.0" {
		return contract.DoltConnectionTarget{}, "", false, nil
	}
	target.User = metadata.User
	if target.User == "" {
		target.User = "root"
	}
	if ok, err := providerOwnedDirectPortSelectorsAgree(scopeRoot, metadata.Database, metadata.DataDir, env, target); err != nil || !ok {
		return contract.DoltConnectionTarget{}, "", false, err
	}
	if user := env["GC_DOLT_USER"]; user != "" {
		if metadata.User != "" && user != metadata.User {
			return contract.DoltConnectionTarget{}, "", false, nil
		}
		target.User = user
	}
	for key, want := range map[string]string{
		"GC_DOLT_HOST": target.Host, "GC_DOLT_PORT": target.Port,
		"BEADS_DOLT_SERVER_HOST": target.Host, "BEADS_DOLT_SERVER_PORT": target.Port,
		"BEADS_DOLT_PORT": target.Port, "BEADS_DOLT_SERVER_DATABASE": target.Database,
		"BEADS_DOLT_SERVER_USER": target.User, "BEADS_DOLT_PASSWORD": managedDoltPassword(),
	} {
		if value := env[key]; value != "" && value != want {
			return contract.DoltConnectionTarget{}, "", false, nil
		}
	}
	for _, key := range []string{"BEADS_DB", "BD_DB", "BEADS_DOLT_SERVER_SOCKET", "BEADS_DOLT_CREDENTIAL_COMMAND", "GC_DOLT_CRED_CMD", "BEADS_CREDENTIALS_FILE"} {
		if env[key] != "" {
			return contract.DoltConnectionTarget{}, "", false, nil
		}
	}
	for _, key := range []string{"BEADS_DOLT_SERVER_TLS", "BEADS_DOLT_PROXIED_SERVER", "BEADS_DOLT_SHARED_SERVER", "BD_DOLT_SHARED_SERVER"} {
		if value := env[key]; value != "" && value != "0" && !strings.EqualFold(value, "false") {
			return contract.DoltConnectionTarget{}, "", false, nil
		}
	}
	if mode := env["BEADS_DOLT_SERVER_MODE"]; mode != "" && mode != "1" && !strings.EqualFold(mode, "true") {
		return contract.DoltConnectionTarget{}, "", false, nil
	}
	// bd's CLI loads workspace selection and credential values from .env;
	// the linked library does not use that same selection loader. The one
	// line gc itself writes there (GT_ROOT) selects neither.
	if carries, err := scopeBeadsEnvCarriesSelectors(filepath.Join(scopeRoot, ".beads", ".env")); err != nil || carries {
		return contract.DoltConnectionTarget{}, "", false, err
	}
	// beadslib also reads central server defaults. Their auth/TLS choices
	// cannot be inferred from the workspace's metadata, so leave them to bd.
	if env["BEADS_CENTRAL_CONFIG"] != "" {
		return contract.DoltConnectionTarget{}, "", false, nil
	}
	if credentials := doltauth.DefaultCredentialsPath(); credentials != "" {
		if _, err := os.Stat(filepath.Join(filepath.Dir(credentials), "server.json")); !errors.Is(err, os.ErrNotExist) {
			return contract.DoltConnectionTarget{}, "", false, nil
		}
	}
	hosted, err := citySelectsHostedBeadsCredentialProvider(cityPath)
	if err != nil || hosted {
		return contract.DoltConnectionTarget{}, "", false, err
	}
	if samePath(cityPath, scopeRoot) {
		if host, port, configured, invalid := resolveConfiguredCityDoltTarget(cityPath); invalid || (configured && (host != target.Host || port != target.Port)) {
			return contract.DoltConnectionTarget{}, "", false, nil
		}
	} else {
		if _, err := os.Stat(filepath.Join(cityPath, "city.toml")); err == nil {
			cfg, err := loadCityConfigWithoutBuiltinPackRefresh(cityPath, io.Discard)
			if err != nil {
				return contract.DoltConnectionTarget{}, "", false, err
			}
			if rig := rigConfigForScopeRoot(cityPath, scopeRoot, cfg.Rigs); rig != nil && (rig.DoltHost != "" || rig.DoltPort != "") {
				host, port := configuredExternalDoltTargetForRig(*rig)
				if host != target.Host || port != target.Port {
					return contract.DoltConnectionTarget{}, "", false, nil
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return contract.DoltConnectionTarget{}, "", false, err
		}
	}
	// Use exactly the auth that the shared projection would select: the
	// password from GC_DOLT_PASSWORD, or else the one bd's credentials file at
	// its default path holds for this host and port. The probe reproduces
	// only that; never try another credential or plaintext when the actual
	// store requires a separate auth path, and leave a credentials file named
	// by an override to bd.
	projected := map[string]string{}
	applyCanonicalDoltTargetEnv(projected, target)
	applyResolvedDoltAuthEnv(projected, scopeRoot, target.User)
	if projected["BEADS_CREDENTIALS_FILE"] != "" {
		return contract.DoltConnectionTarget{}, "", false, nil
	}
	return target, projected["GC_DOLT_PASSWORD"], true, nil
}

// scopeBeadsEnvCarriesSelectors reports whether a scope's .beads/.env holds
// anything bd could use to choose a database or a login. An absent or empty
// file holds nothing. A file whose only content is GT_ROOT assignments, the
// single line gc writes when it adds a rig, holds nothing either: bd reads
// GT_ROOT only to find formulas and molecule templates. Any other line,
// comments included, and a file of blank lines count as selectors.
func scopeBeadsEnvCarriesSelectors(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(data) == 0 {
		return false, nil
	}
	sawGTRoot := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "GT_ROOT=") {
			return true, nil
		}
		sawGTRoot = true
	}
	return !sawGTRoot, nil
}

// providerOwnedDirectPortSelectorsAgree checks for bd's higher-priority port
// sources before GC projects a metadata or environment-derived endpoint.
// A port mirror is a CLI selector even without a running local server or PID.
// For YAML sources, require agreement with the candidate instead of trying
// to reproduce Viper's merged-config precedence and shared-server resolution.
func providerOwnedDirectPortSelectorsAgree(scopeRoot, databasePath, dataDir string, env map[string]string, target contract.DoltConnectionTarget) (bool, error) {
	beadsDir := filepath.Join(scopeRoot, ".beads")
	portPath := filepath.Join(beadsDir, "dolt-server.port")
	data, err := os.ReadFile(portPath)
	if err == nil {
		if strings.TrimSpace(string(data)) != target.Port {
			return false, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if path := env["BEADS_DOLT_DATA_DIR"]; path != "" {
		dataDir = path
	}
	if dataDir == "" {
		dataDir = "dolt"
		if filepath.IsAbs(databasePath) {
			dataDir = databasePath
		}
	}
	if !filepath.IsAbs(dataDir) {
		dataDir = filepath.Join(beadsDir, dataDir)
	}
	listenerPath := filepath.Join(dataDir, "config.yaml")
	data, err = os.ReadFile(listenerPath)
	if err == nil {
		var listener struct {
			Listener struct {
				Port int `yaml:"port"`
			} `yaml:"listener"`
		}
		if err := yaml.Unmarshal(data, &listener); err != nil || strconv.Itoa(listener.Listener.Port) != target.Port {
			return false, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	for key, want := range map[string]string{"BD_DOLT_PORT": target.Port, "BD_DOLT_HOST": target.Host} {
		if value := env[key]; value != "" && value != want {
			return false, nil
		}
	}
	configPaths := []string{filepath.Join(beadsDir, "config.yaml"), filepath.Join(beadsDir, "config.local.yaml")}
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		configPaths = append(configPaths, filepath.Join(home, ".beads", "config.yaml"), filepath.Join(home, ".config", "bd", "config.yaml"))
	}
	if native, err := os.UserConfigDir(); err == nil && filepath.IsAbs(native) {
		configPaths = append(configPaths, filepath.Join(native, "bd", "config.yaml"))
	}
	for _, path := range configPaths {
		if ok, err := providerOwnedDirectConfigAgrees(path, target); err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

func providerOwnedDirectConfigAgrees(path string, target contract.DoltConnectionTarget) (bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var config map[string]any
	if err := yaml.Unmarshal(data, &config); err != nil {
		return false, nil
	}
	// Viper accepts both dotted and nested keys and is case insensitive.
	// Inspect both shapes, including when a file contains both spellings.
	for key, value := range config {
		if strings.EqualFold(key, "dolt") {
			nested, ok := value.(map[string]any)
			if !ok {
				return false, nil
			}
			for field, value := range nested {
				if !providerOwnedDirectConfigFieldAgrees("dolt."+strings.ToLower(field), value, target) {
					return false, nil
				}
			}
		} else if !providerOwnedDirectConfigFieldAgrees(strings.ToLower(key), value, target) {
			return false, nil
		}
	}
	return true, nil
}

func providerOwnedDirectConfigFieldAgrees(key string, value any, target contract.DoltConnectionTarget) bool {
	switch key {
	case "dolt.port":
		return fmt.Sprint(value) == target.Port
	case "dolt.host":
		return fmt.Sprint(value) == target.Host
	case "dolt.shared-server":
		return strings.EqualFold(fmt.Sprint(value), "false")
	default:
		return true
	}
}

// preflightIdentityDeferredReader reports whether a scope resolves to an
// external Dolt endpoint (e.g. a hosted beads-gateway). The direct root/plaintext
// project_id probe cannot authenticate such endpoints, so when it comes back
// unconfirmed the identity check defers to beadslib's native-open verification
// (which authenticates via the credential command and refuses to connect on a
// _project_id mismatch) instead of degrading the scope off the native store.
func preflightIdentityDeferredReader(cityPath string) func(scope string) bool {
	return func(scope string) bool {
		target, ok, err := canonicalScopeDoltTarget(cityPath, scope)
		if err != nil || !ok {
			return false
		}
		return target.External || target.DoltMode == "proxied-server"
	}
}

func preflightDatabaseProjectIDReader(cityPath string) func(scope string) (string, bool, error) {
	return func(scope string) (string, bool, error) {
		target, password, ok, err := preflightProbeTarget(cityPath, scope)
		if err != nil || !ok {
			return "", false, err
		}
		if target.DoltMode == "proxied-server" {
			// Identity is verified by the provider-owned proxied connection;
			// there is no direct SQL endpoint to probe here.
			return "", false, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return readPreflightProjectID(ctx, target, password)
	}
}

func readPreflightProjectID(ctx context.Context, target contract.DoltConnectionTarget, password string) (string, bool, error) {
	db, err := openPreflightTargetDatabase(target, password)
	if err != nil {
		return "", false, err
	}
	if err := db.PingContext(ctx); err != nil {
		return "", false, err
	}
	return readDatabaseProjectID(ctx, db)
}

// providerOwnedProjectionDisagrees reports whether a native open projection
// names another host, port, user or password than the probe target and the
// password the probe resolved for it. The library must open with exactly what
// the probe verified the database with.
func providerOwnedProjectionDisagrees(env map[string]string, target contract.DoltConnectionTarget, password string) bool {
	return env["BEADS_DOLT_SERVER_HOST"] != target.Host || env["BEADS_DOLT_SERVER_PORT"] != target.Port || env["BEADS_DOLT_SERVER_USER"] != target.User || env["BEADS_DOLT_PASSWORD"] != password
}

// providerOwnedDirectOpenProof pins the provider binding and project for the
// lifetime of one native store handle. A reconnect may recover a connection to
// that store, but a changed binding needs a new store admission.
type providerOwnedDirectOpenProof struct {
	target    contract.DoltConnectionTarget
	projectID string
}

// verifyProviderOwnedDirectNativeOpen checks the exact projected target before
// the linked library opens it. The library's identity verifier can skip absent
// metadata or an absent database project ID, so every provider-owned direct
// native open (including reconnects) needs independent evidence.
func verifyProviderOwnedDirectNativeOpen(ctx context.Context, cityPath, scopeRoot string, env map[string]string, previous *providerOwnedDirectOpenProof) (*providerOwnedDirectOpenProof, error) {
	scopeRoot = resolveStoreScopeRoot(cityPath, scopeRoot)
	target, password, ok, err := providerOwnedTCPProbeTargetAuth(cityPath, scopeRoot)
	if err != nil {
		return nil, err
	}
	if !ok {
		// Only the provider-owned direct native projector pins an explicit
		// database in its env map. If the binding disappeared between that
		// projection and this check, opening would skip the required proof.
		if previous != nil || env["BEADS_DOLT_SERVER_DATABASE"] != "" {
			return nil, fmt.Errorf("provider-owned direct binding no longer verifiable for %s", scopeRoot)
		}
		return nil, nil
	}
	if previous != nil && target != previous.target {
		return nil, fmt.Errorf("provider-owned direct binding changed for %s", scopeRoot)
	}
	if providerOwnedProjectionDisagrees(env, target, password) || env["BEADS_DOLT_SERVER_DATABASE"] != target.Database {
		return nil, fmt.Errorf("provider-owned direct native projection disagrees with probe target for %s", scopeRoot)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	checker := contract.PreflightChecker{
		FS: fsys.OSFS{},
		DatabaseProjectID: func(string) (string, bool, error) {
			return readPreflightProjectID(ctx, target, password)
		},
		DatabaseSchemaCursors: func(string) (contract.PreflightSchemaCursors, bool, error) {
			return readPreflightSchemaCursors(ctx, target, password)
		},
		AllowSchemaBehindMigrate: func(string) bool {
			return env[beads.BDAllowRemoteMigrateEnvKey] == "1"
		},
		SchemaLatestIgnoredVersion: beads.SchemaCursorIgnored,
	}
	projectID, err := checker.VerifyDirectDatabase(scopeRoot)
	if err != nil {
		return nil, fmt.Errorf("verify provider-owned direct native store %s: %w", scopeRoot, err)
	}
	if previous != nil && projectID != previous.projectID {
		return nil, fmt.Errorf("provider-owned direct project identity changed for %s", scopeRoot)
	}
	return &providerOwnedDirectOpenProof{target: target, projectID: projectID}, nil
}
