package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/runtime"
)

// noRunningCity writes a city with one active and one suspended rig and
// returns its path.
func noRunningCity(t *testing.T) string {
	t.Helper()
	cityPath := t.TempDir()
	rigsRoot := t.TempDir()
	var siteToml string
	for _, name := range []string{"active-rig", "dormant-rig"} {
		p := filepath.Join(rigsRoot, name)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		siteToml += fmt.Sprintf("[[rig]]\nname = %q\npath = %q\n\n", name, p)
	}
	cityToml := "[workspace]\n\n[[rigs]]\nname = \"active-rig\"\n\n[[rigs]]\nname = \"dormant-rig\"\nsuspended_on_start = true\n"
	writeSchema2RigCity(t, cityPath, "test-city", cityToml, "workspace_name = \"test-city\"\n\n"+siteToml)
	return cityPath
}

// failOnProbe makes any attempt to probe running state fail the test: no
// session provider, no controller socket, no supervisor API client.
func failOnProbe(t *testing.T) {
	t.Helper()
	origSP, origHQ, origAPI := rigListSessionProvider, rigListHQRunning, rigListAPIClient
	rigListSessionProvider = func() (runtime.Provider, error) {
		t.Error("rig list --no-running built a session provider")
		return &fakeAdoptionProvider{}, nil
	}
	rigListHQRunning = func(string) bool {
		t.Error("rig list --no-running asked whether the controller runs")
		return true
	}
	rigListAPIClient = func(string) (*api.Client, string) {
		t.Error("rig list --no-running asked the supervisor API")
		return nil, "unexpected"
	}
	t.Cleanup(func() {
		rigListSessionProvider, rigListHQRunning, rigListAPIClient = origSP, origHQ, origAPI
	})
}

func TestDoRigListProbeWithoutRunningProbesNothing(t *testing.T) {
	cityPath := noRunningCity(t)
	failOnProbe(t)

	var stdout, stderr bytes.Buffer
	if code := doRigListProbe(fsys.OSFS{}, cityPath, true, false, &stdout, &stderr); code != 0 {
		t.Fatalf("doRigListProbe returned %d, stderr: %s", code, stderr.String())
	}
	var got RigListJSON
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode rig list JSON: %v\n%s", err, stdout.String())
	}
	suspended := map[string]bool{}
	for _, rig := range got.Rigs {
		if rig.Running {
			t.Errorf("rig %q running = true, want false when running state is not probed", rig.Name)
		}
		suspended[rig.Name] = rig.Suspended
	}
	if len(got.Rigs) != 3 || !got.Rigs[0].HQ {
		t.Fatalf("want the HQ row and two rigs, got:\n%s", stdout.String())
	}
	if suspended["active-rig"] || !suspended["dormant-rig"] {
		t.Errorf("suspended flags = %v, want only dormant-rig suspended", suspended)
	}
	if got.Summary.Running != 0 || got.Summary.Suspended != 1 || got.Summary.Total != 3 {
		t.Errorf("summary = %+v, want total 3, suspended 1, running 0", got.Summary)
	}
}

func TestCmdRigListNoRunningSkipsControllerAndSessions(t *testing.T) {
	cityPath := noRunningCity(t)
	failOnProbe(t)
	t.Setenv("GC_CITY", cityPath)
	t.Setenv("GC_CITY_PATH", "")
	t.Setenv("GC_CITY_ROOT", "")
	t.Chdir(cityPath)

	var stdout, stderr bytes.Buffer
	if code := cmdRigList(nil, true, true, &stdout, &stderr); code != 0 {
		t.Fatalf("cmdRigList returned %d, stderr: %s", code, stderr.String())
	}
	var got RigListJSON
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("decode rig list JSON: %v\n%s", err, stdout.String())
	}
	if len(got.Rigs) != 3 {
		t.Fatalf("rigs = %d, want 3:\n%s", len(got.Rigs), stdout.String())
	}
}

func TestRigListCommandHasNoRunningFlag(t *testing.T) {
	cmd := newRigListCmd(&bytes.Buffer{}, &bytes.Buffer{})
	flag := cmd.Flags().Lookup("no-running")
	if flag == nil {
		t.Fatal("gc rig list has no --no-running flag")
	}
	if flag.DefValue != "false" {
		t.Errorf("--no-running default = %q, want false", flag.DefValue)
	}
}
