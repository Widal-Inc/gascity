package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// TestMaterializeProviderOverlays_UnchangedRoundInCityFolderStaysQuiet guards
// the loop an agent without a work_dir can start. Its work folder is the city's
// own folder, which the config watcher watches; the controller stages the
// agent's overlay again on every round. A round that wrote the same bytes again
// marked the configuration dirty and woke the controller, whose next round
// staged again, without end. A second round over an overlay that did not change
// must write no file, mark nothing dirty and wake nothing; a changed overlay
// must still reach the folder and be seen by the watcher.
func TestMaterializeProviderOverlays_UnchangedRoundInCityFolderStaysQuiet(t *testing.T) {
	cityDir := t.TempDir()
	overlayDir := t.TempDir()
	for rel, body := range map[string]string{
		"AGENTS.md":                      "instructions",
		"notes.txt":                      "notes",
		filepath.Join("docs", "a.md"):    "a",
		filepath.Join(".claude", "x.md"): "x",
	} {
		path := filepath.Join(overlayDir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", rel, err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	codexBase := "builtin:codex"
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{{Name: "worker", Provider: "codex", OverlayDir: overlayDir}},
		Providers: map[string]config.ProviderSpec{
			"codex": {Base: &codexBase, Command: "/bin/echo", ResumeCommand: "/bin/echo resume {{.SessionKey}}"},
		},
	}
	bp := newAgentBuildParams("test-city", cityDir, cfg, runtime.NewFake(), time.Now().UTC(), nil, io.Discard)
	cfgAgent := &cfg.Agents[0]
	resolved, err := config.ResolveProvider(cfgAgent, bp.workspace, bp.providers, bp.lookPath)
	if err != nil {
		t.Fatalf("ResolveProvider: %v", err)
	}
	workDir, err := resolveConfiguredWorkDir(bp.cityPath, bp.cityName, "worker", cfgAgent, bp.rigs)
	if err != nil {
		t.Fatalf("resolveConfiguredWorkDir: %v", err)
	}
	if filepath.Clean(workDir) != filepath.Clean(cityDir) {
		t.Fatalf("work dir = %q, want the city folder %q", workDir, cityDir)
	}
	round := func() {
		materializeProviderOverlaysBeforeFingerprint(bp, cfgAgent, resolved, "worker", "", workDir, io.Discard)
	}

	round()
	staged := []string{
		filepath.Join(cityDir, "AGENTS.md"),
		filepath.Join(cityDir, "notes.txt"),
		filepath.Join(cityDir, "docs", "a.md"),
		filepath.Join(cityDir, ".claude", "x.md"),
	}
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	for _, path := range staged {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("first round did not stage %s: %v", path, err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatalf("Chtimes(%s): %v", path, err)
		}
	}

	var dirty atomic.Bool
	pokeCh := make(chan struct{}, 1)
	var stderr bytes.Buffer
	cleanup := watchConfigTargets([]config.WatchTarget{{Path: cityDir}}, testConfigDebounce, &dirty, newLegacyWake(pokeCh, nil), &stderr)
	defer cleanup()

	round()
	// Negative-assertion window: asserts no watcher poke arrives.
	select {
	case <-pokeCh:
		t.Errorf("an unchanged round woke the controller; stderr=%q", stderr.String())
	case <-time.After(250 * time.Millisecond):
	}
	for _, path := range staged {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if !info.ModTime().Equal(old) {
			t.Errorf("%s was written again by an unchanged round: mtime %v, want %v", path, info.ModTime(), old)
		}
	}
	if dirty.Load() {
		t.Errorf("an unchanged round marked the configuration dirty; stderr=%q", stderr.String())
	}

	// A changed source file is still copied, and the watcher still sees it.
	if err := os.WriteFile(filepath.Join(overlayDir, "AGENTS.md"), []byte("new instructions"), 0o644); err != nil {
		t.Fatalf("rewrite overlay: %v", err)
	}
	round()
	awaitClose(t, pokeCh, "watcher poke after a changed overlay file")
	if !dirty.Load() {
		t.Errorf("a changed overlay file did not mark the configuration dirty")
	}
	got, err := os.ReadFile(filepath.Join(cityDir, "AGENTS.md"))
	if err != nil || string(got) != "new instructions" {
		t.Errorf("AGENTS.md = %q, %v; want the changed overlay file", got, err)
	}
}
