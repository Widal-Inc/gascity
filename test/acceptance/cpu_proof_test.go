//go:build acceptance_a

package acceptance_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	helpers "github.com/gastownhall/gascity/test/acceptance/helpers"
)

// TestCPUProof is a throwaway measurement, not for the repository.
//
// One city on an external Dolt server at a non-loopback address (--beads-target external --beads-transport direct), one
// store, two rigs and a long history of made-up items. It counts bd starts, Dolt queries and CPU seconds per step for
// whichever gc GC_ACCEPTANCE_GC_BIN names.
func TestCPUProof(t *testing.T) {
	host := os.Getenv("GC_PROOF_DOLT_HOST")
	if host == "" {
		t.Skip("set GC_PROOF_DOLT_HOST to a non-loopback address of this machine")
	}
	bdPath, doltPath := helpers.RequireTopologyTooling(t)
	const cityDB = "hq"

	doltDir := filepath.Join(helpers.TempDir(t), "dolt")
	port, doltPID := startProofDolt(t, host, doltDir)
	doltLog := filepath.Join(doltDir, "sql-server.log")
	admin := openProofDB(t, host, port, "")

	// Who owns the endpoint of the stores: bd (the two selectors), or gc itself (the older --dolt-host form, over a database made before).
	shape, projectID := "M3b-direct-external-selector", ""
	if os.Getenv("GC_PROOF_FORM") == "older" {
		shape = "M3a-direct-external-alias"
		work := helpers.TempDir(t)
		made := &helpers.ExternalDolt{Host: host, Port: port, Database: cityDB}
		made.ProvisionBeadsDatabase(t, helpers.TopologyEnv(t, testEnv, work, bdPath, doltPath).WithWrappedBD(), bdPath, filepath.Join(work, "provision"), "ci")
		projectID = made.ProjectID
	}
	var topo helpers.BeadsTopology
	for _, x := range helpers.BeadsTopologies() {
		if x.Name == shape {
			topo = x
		}
	}
	topo.Upstream = false
	topo.Env = map[string]string{
		"GC_DOLT_HOST": host, "GC_DOLT_PORT": port, "GC_DOLT_USER": "root",
		"BEADS_DOLT_SERVER_HOST": host, "BEADS_DOLT_SERVER_PORT": port, "BEADS_DOLT_SERVER_USER": "root",
	}
	topo.InitArgs = func(*helpers.ExternalDolt) []string {
		args := []string{
			"--template", "minimal", "--dolt-host", host, "--dolt-port", port, "--dolt-database", cityDB, "--dolt-user", "root", "--storage", "single",
		}
		if projectID != "" {
			return append(args, "--dolt-project-id", projectID)
		}
		return append(args, "--beads-target", "external", "--beads-transport", "direct")
	}

	t0 := time.Now()
	run := helpers.StartTopology(t, testEnv, topo, bdPath, doltPath)
	t.Logf("init done after %.0f s", time.Since(t0).Seconds())
	city := run.City.Dir

	for _, rig := range []string{"alpha", "beta"} {
		dir := run.RigWorkspace(t, rig)
		if out, err := run.RigAdd(t, dir); err != nil {
			t.Fatalf("gc rig add %s: %v\n%s", rig, err, out)
		}
		if os.Getenv("GC_PROOF_RIG_ENV") == "empty" {
			// No GT_ROOT line in the rig's .beads/.env, as in a rig that was not made with gc rig add.
			if err := os.WriteFile(filepath.Join(dir, ".beads", ".env"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		t.Logf("rig %s added after %.0f s", rig, time.Since(t0).Seconds())
	}

	shapeProofCity(t, run)
	for _, name := range []string{"city/city.toml", "city/.beads/config.yaml", "city/.beads/metadata.json", "alpha/.beads/config.yaml", "alpha/.beads/metadata.json"} {
		data, err := os.ReadFile(filepath.Join(run.Root, name))
		t.Logf("%s (%v):\n%s", name, err, data)
	}
	store := openProofDB(t, host, port, cityDB)
	seedProofHistory(t, run, store)
	t.Logf("history seeded after %.0f s", time.Since(t0).Seconds())

	recorder := helpers.NewRecordingBD(t, bdPath)
	run.Env.With("BD_BIN", recorder.Path)

	out := os.Stdout
	if path := os.Getenv("GC_PROOF_OUT"); path != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close() //nolint:errcheck // probe
		out = f
	}
	measure := func(step string, f func() string) {
		recorder.Reset()
		q0, c0, d0, b0, start := proofDoltStatus(t, admin), proofCgroupCPU(t), proofProcCPU(doltPID), proofHostBusy(), time.Now()
		note := f()
		wall := time.Since(start).Seconds()
		q1 := proofDoltStatus(t, admin)
		by := map[string]int{}
		calls := recorder.Invocations()
		for _, c := range calls {
			name := "?"
			for _, a := range c.Argv {
				if !strings.HasPrefix(a, "-") {
					name = a
					break
				}
			}
			by[name]++
		}
		line, _ := json.Marshal(map[string]any{
			"step": step, "wall_s": round1(wall), "cpu_s": round1(proofCgroupCPU(t) - c0), "dolt_cpu_s": round1(proofProcCPU(doltPID) - d0),
			"bd_starts": len(calls), "bd_by_command": by, "dolt_questions": q1["Questions"] - q0["Questions"],
			"dolt_connections": q1["Connections"] - q0["Connections"], "host_busy_cores": round1((proofHostBusy() - b0) / wall), "note": note,
		})
		fmt.Fprintln(out, string(line)) //nolint:errcheck // probe
		t.Logf("%s", line)
	}
	short := func(s string) string {
		lines := strings.Split(strings.TrimSpace(s), "\n")
		if len(lines) > 4 {
			lines = lines[len(lines)-4:]
		}
		s = strings.Join(lines, " | ")
		if len(s) > 500 {
			s = s[:500]
		}
		return s
	}
	gc := func(args ...string) func() string {
		return func() string {
			o, err := helpers.RunGC(run.Env, city, args...)
			if err != nil {
				return "FAILED: " + err.Error() + ": " + short(o)
			}
			if args[0] == "ready" {
				return fmt.Sprintf("%d bytes", len(o))
			}
			return short(o)
		}
	}
	version, _ := helpers.RunGC(run.Env, "", "version")
	fmt.Fprintf(out, "{\"step\":\"gc version\",\"note\":%q}\n", short(version)) //nolint:errcheck // probe

	measure("doctor beads-store", func() string {
		payload, report := readBeadsStorePayloadWith(t, run.Env, city, "proof", "beads-store")
		return fmt.Sprintf("store=%s gate=%s: %s", payload.Store, payload.PreflightGate, short(report.Message))
	})
	// queriesOf runs f with Dolt's query log on and writes that stretch's queries, by kind, to path.<name>.queries.txt.
	queriesOf := func(name string, f func() string) {
		before, err := os.Stat(doltLog)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec("SET GLOBAL dolt_log_level = 'debug'"); err != nil {
			t.Fatal(err)
		}
		measure(name+", with query log", f)
		if _, err := admin.Exec("SET GLOBAL dolt_log_level = 'info'"); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(doltLog)
		if err != nil {
			t.Fatal(err)
		}
		base := os.Getenv("GC_PROOF_OUT") + "." + strings.ReplaceAll(name, " ", "-")
		if err := os.WriteFile(base+".log", data[before.Size():], 0o644); err != nil {
			t.Fatal(err)
		}
		if o, err := exec.Command("python3", filepath.Join(os.Getenv("GC_PROOF_SAMPLERS"), "qlog.py"), base+".log", base+".queries.txt").CombinedOutput(); err != nil { //nolint:gosec // probe
			t.Errorf("qlog.py: %v: %s", err, o)
		}
	}
	if os.Getenv("GC_PROOF_MODE") == "ready-queries" {
		measure("gc ready, warm-up", gc("ready", "--json"))
		queriesOf("ready this build", gc("ready", "--json"))
		if other := os.Getenv("GC_PROOF_OTHER_GC"); other != "" {
			env := run.Env.Clone().With("GC_ACCEPTANCE_GC_BIN", other)
			queriesOf("ready other build", func() string {
				stdout, _, err := helpers.RunGCStreams(env, city, "ready", "--json")
				return fmt.Sprintf("%d bytes, %v", len(stdout), err)
			})
		}
		return
	}
	for i := 1; i <= 3; i++ {
		measure(fmt.Sprintf("gc ready, city stopped, run %d", i), gc("ready", "--json"))
	}
	measure("gc start", gc("start", city))
	started := time.Now()
	time.Sleep(60 * time.Second)
	measure("start burst, 90 s", func() string { time.Sleep(90 * time.Second); return "" })
	settle, steady := proofSeconds("GC_PROOF_SETTLE", 330), proofSeconds("GC_PROOF_STEADY", 300)
	if mode := os.Getenv("GC_PROOF_MODE"); mode == "cycle" || mode == "busy" {
		settle, steady = proofSeconds("GC_PROOF_SETTLE", 600), proofSeconds("GC_PROOF_STEADY", 1800)
	}
	measure("rest of the start burst", func() string { time.Sleep(settle - time.Since(started)); return "" })
	busy := os.Getenv("GC_PROOF_MODE") == "busy"
	if busy {
		startProofDispatchers(t, run)
		startProofWriter(t, run, steady)
		time.Sleep(45 * time.Second)
	}
	// The settled city, for one full round of the five-minute jobs: CPU per program in this scope, and every query from
	// Dolt's own log (a few dozen lines a second, so the log itself costs next to nothing).
	tools, path := os.Getenv("GC_PROOF_SAMPLERS"), os.Getenv("GC_PROOF_OUT")
	if _, err := admin.Exec("SET GLOBAL dolt_log_level = 'debug'"); err != nil {
		t.Fatal(err)
	}
	step := "settled city"
	if busy {
		step = "busy city"
		if err := os.WriteFile(os.Getenv("GC_PROOF_OUT")+".writer.log.go", nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	measure(step, func() string {
		cmd := exec.Command("python3", filepath.Join(tools, "scopetop.py"), strconv.Itoa(int(steady.Seconds()))) //nolint:gosec // probe
		o, err := cmd.CombinedOutput()
		if err != nil {
			o = append(o, []byte("\n"+err.Error()+"\n")...)
		}
		os.WriteFile(path+".programs.txt", o, 0o644) //nolint:errcheck // probe
		return ""
	})
	if _, err := admin.Exec("SET GLOBAL dolt_log_level = 'info'"); err != nil {
		t.Fatal(err)
	}
	if o, err := exec.Command("python3", filepath.Join(tools, "qlog.py"), doltLog, path+".queries.txt").CombinedOutput(); err != nil { //nolint:gosec // probe
		t.Errorf("qlog.py: %v: %s", err, o)
	}
	if data, err := os.ReadFile(filepath.Join(city, ".gc", "events.jsonl")); err == nil {
		os.WriteFile(path+".events.jsonl", data, 0o644) //nolint:errcheck // probe
	}
	for i := 1; i <= 3; i++ {
		measure(fmt.Sprintf("gc ready, city running, run %d", i), gc("ready", "--json"))
	}
	measure("gc session list", gc("session", "list", "--json"))
	measure("gc status", gc("status"))
	measure("gc stop", gc("stop", city))

	// The same stopped city read by a second gc build: both answers are saved, to compare them field by field.
	if other, path := os.Getenv("GC_PROOF_OTHER_GC"), os.Getenv("GC_PROOF_OUT"); other != "" && path != "" {
		for name, env := range map[string]*helpers.Env{"this": run.Env, "other": run.Env.Clone().With("GC_ACCEPTANCE_GC_BIN", other)} {
			stdout, stderr, err := helpers.RunGCStreams(env, city, "ready", "--json")
			if err != nil {
				t.Errorf("gc ready with the %s build: %v: %s", name, err, short(stderr))
			}
			if err := os.WriteFile(path+".ready-"+name+".json", []byte(stdout), 0o644); err != nil {
				t.Error(err)
			}
			t.Logf("gc ready with the %s build: %d bytes, stderr: %s", name, len(stdout), short(stderr))
		}
	}
}

func proofSeconds(name string, fallback int) time.Duration {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return time.Duration(n) * time.Second
	}
	return time.Duration(fallback) * time.Second
}

func round1(v float64) float64 { r, _ := strconv.ParseFloat(fmt.Sprintf("%.1f", v), 64); return r }

// startProofDolt starts the measurement's own Dolt server, which listens on host alone.
func startProofDolt(t *testing.T, host, dir string) (string, int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatalf("no free port on %s: %v", host, err)
	}
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	l.Close() //nolint:errcheck // probe
	log, err := os.Create(filepath.Join(dir, "sql-server.log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("dolt", "sql-server", "-H", host, "-P", port, "--data-dir", dir) //nolint:gosec // fixed argv
	cmd.Dir = dir
	cmd.Env = append(testEnv.ToolList(), "DOLT_ROOT_HOST=%", "DOLT_DISABLE_EVENT_FLUSH=1")
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Signal(os.Interrupt) //nolint:errcheck // probe
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }() //nolint:errcheck // probe
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			cmd.Process.Kill() //nolint:errcheck // probe
		}
		log.Close() //nolint:errcheck // probe
	})
	for i := 0; i < 300; i++ {
		if c, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), time.Second); err == nil {
			c.Close() //nolint:errcheck // probe
			return port, cmd.Process.Pid
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the proof's Dolt server does not answer")
	return "", 0
}

func openProofDB(t *testing.T, host, port, database string) *sql.DB {
	t.Helper()
	cfg := mysql.NewConfig()
	cfg.User, cfg.Net, cfg.Addr, cfg.DBName = "root", "tcp", net.JoinHostPort(host, port), database
	cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = 15*time.Second, 5*time.Minute, 5*time.Minute
	cfg.AllowNativePasswords = true
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() }) //nolint:errcheck // probe
	if err := db.Ping(); err != nil {
		t.Fatalf("root cannot reach the proof's Dolt server on %s: %v", cfg.Addr, err)
	}
	return db
}

func proofDoltStatus(t *testing.T, db *sql.DB) map[string]int64 {
	t.Helper()
	rows, err := db.Query("SHOW GLOBAL STATUS WHERE Variable_name IN ('Questions','Connections','Com_select')")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close() //nolint:errcheck // probe
	got := map[string]int64{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		got[k], _ = strconv.ParseInt(v, 10, 64)
	}
	return got
}

// proofCgroupCPU is the CPU time of everything in this run's own scope: gc, bd, Dolt, the scripts and this test.
func proofCgroupCPU(t *testing.T) float64 {
	t.Helper()
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	path := strings.TrimPrefix(strings.TrimSpace(string(data)), "0::")
	stat, err := os.ReadFile("/sys/fs/cgroup" + path + "/cpu.stat")
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(stat))
	usec, _ := strconv.ParseFloat(fields[1], 64)
	return usec / 1e6
}

func proofProcCPU(pid int) float64 {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	f := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
	u, _ := strconv.ParseFloat(f[11], 64)
	s, _ := strconv.ParseFloat(f[12], 64)
	return (u + s) / 100
}

func proofHostBusy() float64 {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0
	}
	f := strings.Fields(strings.SplitN(string(data), "\n", 2)[0])[1:9]
	sum := 0.0
	for i, x := range f {
		v, _ := strconv.ParseFloat(x, 64)
		if i != 3 && i != 4 {
			sum += v
		}
	}
	return sum / 100
}

// seedProofHistory fills the city's database with made-up items: 440 plans, 210 of them in progress, 64 steps (56 blocked), 1,480
// records that nobody works on (fewer with GC_PROOF_PARKED), 2,000 kept for later, 7,650 closed ones, 9,450 short-lived records with 30,700 labels, and 7,270
// links. It copies rows that bd itself wrote, so it holds whatever columns this schema has.
func seedProofHistory(t *testing.T, run *helpers.TopologyRun, db *sql.DB) {
	t.Helper()
	createIn := func(rig string, args ...string) string {
		call := []string{"bd"}
		if rig != "" {
			call = append(call, "--rig", rig)
		}
		out, err := run.City.GCStdout(append(append(call, "create"), append(args, "--json")...)...)
		if err != nil {
			t.Fatalf("create %v: %v\n%s", args, err, out)
		}
		var made struct {
			ID string `json:"id"`
		}
		lastJSONLine(t, out, &made)
		if made.ID == "" {
			t.Fatalf("no id from %v: %s", args, out)
		}
		return made.ID
	}
	create := func(args ...string) string { return createIn("", args...) }
	epic := create("proof epic", "--type", "epic")
	first := create("proof step one", "--type", "task", "--labels", "proof-record")
	second := create("proof step two", "--type", "task")
	for _, args := range [][]string{{"bd", "dep", "add", second, first}, {"bd", "dep", "add", first, epic, "--type", "parent-child"}} {
		if out, err := run.City.GCStdout(args...); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	// Workflows that are never finished: GC_PROOF_ROOTS of them in the city's store, GC_PROOF_RIG_ROOTS in the first rig's.
	for _, place := range []struct{ count, rig string }{{"GC_PROOF_ROOTS", ""}, {"GC_PROOF_RIG_ROOTS", "alpha"}} {
		for i := 0; i < proofNumber(place.count, 0); i++ {
			root := createIn(place.rig, fmt.Sprintf("proof workflow %d, never finished", i), "--type", "task", "--metadata", `{"gc.kind":"workflow"}`)
			for _, step := range []string{"first", "second"} {
				createIn(place.rig, "proof workflow's "+step+" step", "--type", "task", "--metadata", fmt.Sprintf(`{"gc.root_bead_id":%q}`, root))
			}
		}
	}
	prefix := epic[:strings.LastIndex(epic, "-")]
	const digits = "(SELECT 0 d UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4 UNION ALL SELECT 5 UNION ALL SELECT 6 UNION ALL SELECT 7 UNION ALL SELECT 8 UNION ALL SELECT 9)"
	numbers := "(SELECT a.d+10*b.d+100*c.d+1000*e.d AS i FROM " + digits + " a, " + digits + " b, " + digits + " c, " + digits + " e) n"

	insert := func(table, where string, count int, extra string, set map[string]string) {
		rows, err := db.Query("SELECT COLUMN_NAME, EXTRA FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION", table)
		if err != nil {
			t.Fatal(err)
		}
		var cols, exprs []string
		for rows.Next() {
			var name string
			var how sql.NullString
			if err := rows.Scan(&name, &how); err != nil {
				t.Fatal(err)
			}
			if h := strings.ToUpper(how.String); strings.Contains(h, "GENERATED") && !strings.Contains(h, "DEFAULT_GENERATED") {
				continue
			}
			cols = append(cols, "`"+name+"`")
			if e, ok := set[name]; ok {
				exprs = append(exprs, e)
			} else {
				exprs = append(exprs, "t.`"+name+"`")
			}
		}
		rows.Close() //nolint:errcheck // probe
		q := "INSERT INTO " + table + " (" + strings.Join(cols, ",") + ") SELECT " + strings.Join(exprs, ",") + " FROM " + table + " t, " + numbers +
			" WHERE " + where + " AND n.i < " + strconv.Itoa(count) + extra
		res, err := db.Exec(q)
		if err != nil {
			t.Fatalf("seed %s: %v\n%s", table, err, q)
		}
		n, _ := res.RowsAffected()
		t.Logf("seeded %d rows of %s", n, table)
	}
	text := func(n int) string {
		return "REPEAT('history of a finished piece of work. ', " + strconv.Itoa(n/39) + ")"
	}
	epicID := "CONCAT('" + prefix + "-proofe', FLOOR(n.i/8))"
	stepID := "CONCAT('" + prefix + "-proofe', FLOOR(n.i/8), '.', 1 + (n.i % 8))"
	prevID := "CONCAT('" + prefix + "-proofe', FLOOR(n.i/8), '.', n.i % 8)"

	daysAgo := func(first, span int) string {
		return "DATE_SUB(NOW(), INTERVAL (" + strconv.Itoa(first) + " + n.i % " + strconv.Itoa(span) + ") DAY)"
	}

	kept := func(n int) string { return "REPEAT('kept with the item. ', " + strconv.Itoa(n) + ")" }
	old := "JSON_OBJECT('gc.root_bead_id', CONCAT('" + prefix + "-proofv', n.i % 1400), 'note.kind', 'history', 'note.text', " + kept(18) + ")"
	record := "JSON_OBJECT('note.kind', 'record', 'note.source', CONCAT('part-', n.i % 40), 'note.text', " + kept(4) + ")"
	id := func(part string) string { return "CONCAT('" + prefix + "-proof" + part + "', n.i)" }

	insert("issues", "t.id='"+epic+"'", 440, "", map[string]string{
		"id": id("e"), "description": "IF(n.i < 210, " + text(4500) + ", " + text(1170) + ")", "status": "IF(n.i < 210, 'in_progress', 'open')", "created_at": daysAgo(1, 14), "updated_at": daysAgo(0, 7),
		"metadata": "JSON_OBJECT('note.kind', 'plan', 'note.text', " + kept(34) + ")",
	})
	insert("issues", "t.id='"+first+"'", 64, "", map[string]string{
		"id": stepID, "description": text(1170), "is_blocked": "IF(n.i % 8 = 0, 0, 1)", "created_at": daysAgo(1, 14), "updated_at": daysAgo(0, 7),
	})
	// GC_PROOF_PARKED of the 1,480 records that nobody works on are kept for later as well, as 2,000 others are.
	parked := proofNumber("GC_PROOF_PARKED", 0)
	records, later := 1480-parked, 2000+parked
	insert("issues", "t.id='"+first+"'", records, "", map[string]string{
		"id": id("r"), "title": "CONCAT('a record that nobody works on, number ', n.i)", "description": text(1300), "is_blocked": "0", "created_at": daysAgo(1, 30), "updated_at": daysAgo(1, 30),
		"metadata": "IF(n.i % 30 = 0, JSON_OBJECT('gc.routed_to', CONCAT('desk/person-', n.i % 9), 'note.kind', 'record'), " + record + ")",
	})
	insert("issues", "t.id='"+first+"'", 90, "", map[string]string{
		"id": id("o"), "issue_type": "'convoy'", "is_blocked": "0", "created_at": daysAgo(1, 30), "updated_at": daysAgo(1, 30),
	})
	insert("issues", "t.id='"+first+"'", later, "", map[string]string{
		"id": id("d"), "title": "CONCAT('a record kept for later, number ', n.i)", "description": text(1320), "status": "'deferred'", "defer_until": "'2099-01-01 00:00:00'",
		"is_blocked": "0", "created_at": daysAgo(1, 30), "updated_at": daysAgo(1, 30), "metadata": record,
	})
	insert("issues", "t.id='"+first+"'", 6250, "", map[string]string{
		"id": id("x"), "description": text(1800), "status": "'closed'", "closed_at": daysAgo(2, 30), "updated_at": daysAgo(2, 30), "created_at": daysAgo(3, 30), "is_blocked": "0", "metadata": old,
	})
	insert("issues", "t.id='"+first+"'", 1400, "", map[string]string{
		"id": id("v"), "status": "'closed'", "closed_at": daysAgo(2, 30), "updated_at": daysAgo(2, 30), "created_at": daysAgo(3, 30), "is_blocked": "0", "issue_type": "'convoy'",
	})
	loose := create("proof record without history", "--type", "task", "--labels", "proof-loose", "--no-history")
	insert("wisps", "t.id='"+loose+"'", 8700, "", map[string]string{
		"id": id("w"), "arrival_seq": "NULL", "issue_type": "IF(n.i % 6 = 0, 'message', 'chore')", "description": text(78), "status": "'closed'", "closed_at": daysAgo(2, 30), "updated_at": daysAgo(2, 30), "created_at": daysAgo(3, 30), "is_blocked": "0", "metadata": old,
	})
	insert("wisps", "t.id='"+loose+"'", 750, "", map[string]string{
		"id": id("m"), "arrival_seq": "NULL", "issue_type": "'message'", "description": text(702), "created_at": daysAgo(1, 30), "updated_at": daysAgo(1, 30), "is_blocked": "0",
		"metadata": "JSON_OBJECT('note.text', " + kept(12) + ")",
	})
	for _, mark := range []struct {
		count     int
		on, label string
	}{{8700, "w", "history"}, {8700, "w", "kept"}, {8700, "w", "old"}, {3700, "w", "more"}, {750, "m", "note"}, {150, "m", "more"}} {
		insert("wisp_labels", "t.issue_id='"+loose+"' AND t.label='proof-loose'", mark.count, "", map[string]string{"issue_id": id(mark.on), "label": "'" + mark.label + "'"})
	}
	for _, mark := range []struct {
		count     int
		on, label string
	}{{later, "d", "later"}, {1300, "x", "history"}, {60, "r", "record"}} {
		insert("labels", "t.issue_id='"+first+"' AND t.label='proof-record'", mark.count, "", map[string]string{"issue_id": id(mark.on), "label": "'" + mark.label + "'"})
	}
	dep := func(where string, count int, extra, kind, from, to string) {
		set := map[string]string{"id": "UUID()", "issue_id": from, "depends_on_issue_id": to, "depends_on_id": to}
		if kind != "" {
			set["type"] = "'" + kind + "'"
		}
		insert("dependencies", where, count, extra, set)
	}
	under, after := "t.issue_id='"+first+"' AND t.type='parent-child'", "t.issue_id='"+second+"' AND t.type='blocks'"
	group := "CONCAT('" + prefix + "-proofv', n.i % 1400)"
	dep(under, 64, "", "", stepID, epicID)
	dep(after, 64, " AND n.i % 8 > 0", "", stepID, prevID)
	dep(under, 850, "", "", id("x"), group)
	dep(under, later, "", "discovered-from", id("d"), id("x"))
	dep(under, min(1000, records), "", "discovered-from", id("r"), id("x"))
	dep(under, 2250, "", "tracks", group, "CONCAT('"+prefix+"-proofx', 2000 + n.i)")
	dep(after, 1050, "", "", "CONCAT('"+prefix+"-proofx', n.i + 1)", id("x"))
	if _, err := db.Exec("CALL DOLT_COMMIT('-Am', 'proof history')"); err != nil {
		t.Fatalf("commit the history: %v", err)
	}
	rows, err := db.Query("SELECT CONCAT(issue_type, ' ', status), COUNT(*) FROM issues GROUP BY 1")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close() //nolint:errcheck // probe
	var got []string
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s %d", k, n))
	}
	sort.Strings(got)
	t.Logf("the city's database now holds: %s", strings.Join(got, ", "))
}

// shapeProofCity gives the city the rhythm of a busy one (shape.py: a patrol of one minute, some twenty scheduled jobs a minute in three stores) and
// GC_PROOF_POOLS worker pools, each with a check of its own that finds nothing.
func shapeProofCity(t *testing.T, run *helpers.TopologyRun) {
	t.Helper()
	out, err := exec.Command("python3", filepath.Join(os.Getenv("GC_PROOF_SAMPLERS"), "shape.py"), run.City.Dir).CombinedOutput() //nolint:gosec // probe
	if err != nil {
		t.Fatalf("shape.py: %v\n%s", err, out)
	}
	for i := 0; i < proofNumber("GC_PROOF_POOLS", 18); i++ {
		name := fmt.Sprintf("worker-%02d", i)
		check := "gc ready --unassigned --metadata-field gc.routed_to=" + name +
			" --exclude-type=epic --exclude-label=hold --exclude-label=waiting --exclude-label=person --json --limit 0 | jq length"
		run.City.WriteV2AgentDir(name, "min_active_sessions = 0", "max_active_sessions = 2", "scale_check_authoritative = true",
			`start_command = "sleep 3600"`, fmt.Sprintf("scale_check = %q", check))
	}
	for _, args := range [][]string{{"config", "show", "--validate"}, {"order", "list"}} {
		o, err := helpers.RunGC(run.Env, run.City.Dir, args...)
		if err != nil {
			t.Fatalf("gc %v: %v\n%s", args, err, o)
		}
		if len(o) > 6000 {
			o = o[:6000]
		}
		t.Logf("gc %v:\n%s", args, o)
	}
}

func proofNumber(name string, fallback int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return n
	}
	return fallback
}

// startProofDispatchers starts the three control dispatchers of a city with two rigs, as their sessions would: the test city
// has no control work, so the controller does not start them itself. Each writes its trace beside the results.
func startProofDispatchers(t *testing.T, run *helpers.TopologyRun) {
	t.Helper()
	city := run.City.Dir
	gcPath, err := helpers.ResolveGCPath(run.Env)
	if err != nil {
		t.Fatal(err)
	}
	for i, rig := range []string{"", "alpha", "beta"} {
		name, dir := "core.control-dispatcher", city
		env := run.Env.Clone()
		if rig != "" {
			name, dir = rig+"/core.control-dispatcher", filepath.Join(run.Root, rig)
			env.With("GC_RIG", rig).With("GC_RIG_ROOT", dir)
		}
		id := "probe-dispatcher-" + strconv.Itoa(i)
		env.With("GC_CITY", city).With("GC_CITY_PATH", city).With("GC_DIR", dir).With("GC_AGENT", name).With("GC_ALIAS", name).
			With("GC_TEMPLATE", name).With("GC_SESSION_ID", id).With("GC_SESSION_NAME", id).
			With("GC_WORKFLOW_TRACE", os.Getenv("GC_PROOF_OUT")+"."+id+".trace.log")
		log, err := os.Create(os.Getenv("GC_PROOF_OUT") + "." + id + ".log")
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(gcPath, "convoy", "control", "--serve", "--follow", name) //nolint:gosec // probe
		cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, env.List(), log, log
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cmd.Process.Kill() //nolint:errcheck // probe
			cmd.Wait()         //nolint:errcheck // probe
			log.Close()        //nolint:errcheck // probe
		})
	}
}

// startProofWriter starts writer.py in a scope of its own, so that its cost is not in this scope, and waits until it has made
// its records. It begins when the file <log>.go appears.
func startProofWriter(t *testing.T, run *helpers.TopologyRun, d time.Duration) {
	t.Helper()
	log := os.Getenv("GC_PROOF_OUT") + ".writer.log"
	args := []string{
		"/usr/bin/systemd-run", "--scope", "--quiet", "--collect", "--uid=" + strconv.Itoa(os.Getuid()), "--gid=" + strconv.Itoa(os.Getgid()),
		"/usr/bin/env", "-i",
	}
	args = append(args, run.Env.List()...)
	args = append(args, "/usr/bin/python3", filepath.Join(os.Getenv("GC_PROOF_SAMPLERS"), "writer.py"), run.City.Dir, strconv.Itoa(int(d.Seconds())), log, os.Getenv("GC_PROOF_RHYTHM"))
	cmd := exec.Command("/usr/bin/sudo", args...) //nolint:gosec // probe
	cmd.Dir = run.City.Dir
	out, err := os.Create(log + ".out")
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait(); out.Close() }) //nolint:errcheck // probe
	for i := 0; i < 1200; i++ {
		if _, err := os.Stat(log + ".ready"); err == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	text, _ := os.ReadFile(log)
	more, _ := os.ReadFile(log + ".out")
	t.Fatalf("the writer is not ready after 4 minutes: %s %s", text, more)
}
