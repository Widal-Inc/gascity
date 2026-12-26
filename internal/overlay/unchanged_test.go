package overlay

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// unchangedOverlayFixture builds an overlay source with a plain file, an
// executable, a canonicalized settings file, a per-provider file and a file
// big enough to span several comparison chunks, and returns the source dir.
func unchangedOverlayFixture(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "AGENTS.md"), "instructions")
	writeFile(t, filepath.Join(src, "sub", "nested.txt"), "nested")
	writeFile(t, filepath.Join(src, "run.sh"), "#!/bin/sh\necho hello")
	if err := os.Chmod(filepath.Join(src, "run.sh"), 0o755); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	writeFile(t, filepath.Join(src, ".claude", "settings.json"), `{"editorMode": "vim"}`)
	writeFile(t, filepath.Join(src, ".codex", "hooks.json"), `{"hooks": {"SessionStart": []}}`)
	writeFile(t, filepath.Join(src, "per-provider", "claude", "CLAUDE.md"), "claude only")
	writeFile(t, filepath.Join(src, "big.txt"), strings.Repeat("0123456789abcdef", 10_000))
	return src
}

// ageTree sets every file's modification time under root to an old instant
// and returns the instants by path, so a later write shows as a newer time.
func ageTree(t *testing.T, root string) map[string]time.Time {
	t.Helper()
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	got := map[string]time.Time{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if err := os.Chtimes(path, old, old); err != nil {
			return err
		}
		got[path] = old
		return nil
	})
	if err != nil {
		t.Fatalf("aging %q: %v", root, err)
	}
	if len(got) == 0 {
		t.Fatalf("nothing staged under %q", root)
	}
	return got
}

func assertTimesUnchanged(t *testing.T, want map[string]time.Time) {
	t.Helper()
	for path, wantTime := range want {
		info, err := os.Stat(path)
		if err != nil {
			t.Errorf("stat %q: %v", path, err)
			continue
		}
		if !info.ModTime().Equal(wantTime) {
			t.Errorf("%q was written again: mtime %v, want %v", path, info.ModTime(), wantTime)
		}
	}
}

// TestStaging_UnchangedOverlayWritesNothing is the round after round case: the
// controller stages an agent's overlay again on every round, also into the
// city's own folder, which its config watcher watches. A second staging of an
// overlay that did not change must not write a file, or the write itself marks
// the configuration dirty and starts the next round.
func TestStaging_UnchangedOverlayWritesNothing(t *testing.T) {
	stages := map[string]func(src, dst string) error{
		"CopyDir": func(src, dst string) error { return CopyDir(src, dst, &bytes.Buffer{}) },
		"CopyDirWithSkip": func(src, dst string) error {
			return CopyDirWithSkip(src, dst, nil, &bytes.Buffer{})
		},
		"CopyDirForProviders": func(src, dst string) error {
			return CopyDirForProviders(src, dst, []string{"claude", "codex"}, &bytes.Buffer{})
		},
		"CopyFileOrDirWithRel": func(src, dst string) error {
			return CopyFileOrDirWithRel(src, dst, ".", &bytes.Buffer{})
		},
	}
	for name, stage := range stages {
		t.Run(name, func(t *testing.T) {
			src := unchangedOverlayFixture(t)
			dst := t.TempDir()
			if err := stage(src, dst); err != nil {
				t.Fatalf("first round: %v", err)
			}
			times := ageTree(t, dst)
			if err := stage(src, dst); err != nil {
				t.Fatalf("second round: %v", err)
			}
			assertTimesUnchanged(t, times)
			assertFileContent(t, filepath.Join(dst, "AGENTS.md"), "instructions")
		})
	}
}

func TestStaging_ChangedSourceFileIsStillCopied(t *testing.T) {
	src := unchangedOverlayFixture(t)
	dst := t.TempDir()
	if err := CopyDir(src, dst, &bytes.Buffer{}); err != nil {
		t.Fatalf("first round: %v", err)
	}
	times := ageTree(t, dst)

	// Same size, different bytes: a size check alone would miss it.
	writeFile(t, filepath.Join(src, "AGENTS.md"), "INSTRUCTIONS")
	// Longer file: different size.
	writeFile(t, filepath.Join(src, "sub", "nested.txt"), "nested, and longer")
	// Same size as the big file, one byte different in the last chunk.
	big := []byte(strings.Repeat("0123456789abcdef", 10_000))
	big[len(big)-1] = 'X'
	if err := os.WriteFile(filepath.Join(src, "big.txt"), big, 0o644); err != nil {
		t.Fatalf("rewrite big: %v", err)
	}
	if err := CopyDir(src, dst, &bytes.Buffer{}); err != nil {
		t.Fatalf("second round: %v", err)
	}
	assertFileContent(t, filepath.Join(dst, "AGENTS.md"), "INSTRUCTIONS")
	assertFileContent(t, filepath.Join(dst, "sub", "nested.txt"), "nested, and longer")
	assertFileContent(t, filepath.Join(dst, "big.txt"), string(big))
	for _, rel := range []string{"AGENTS.md", filepath.Join("sub", "nested.txt"), "big.txt"} {
		path := filepath.Join(dst, rel)
		if info, err := os.Stat(path); err != nil || info.ModTime().Equal(times[path]) {
			t.Errorf("%q was not written (err=%v)", rel, err)
		}
	}
	// What did not change stays as it was.
	for _, rel := range []string{"run.sh"} {
		path := filepath.Join(dst, rel)
		if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(times[path]) {
			t.Errorf("%q was written although it did not change (err=%v)", rel, err)
		}
	}
}

func TestStaging_EditedTargetIsPutBack(t *testing.T) {
	src := unchangedOverlayFixture(t)
	dst := t.TempDir()
	if err := CopyDir(src, dst, &bytes.Buffer{}); err != nil {
		t.Fatalf("first round: %v", err)
	}
	// Somebody edits the target to text of the same size.
	if err := os.WriteFile(filepath.Join(dst, "AGENTS.md"), []byte("edited, 12ch"), 0o644); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if err := CopyDir(src, dst, &bytes.Buffer{}); err != nil {
		t.Fatalf("second round: %v", err)
	}
	assertFileContent(t, filepath.Join(dst, "AGENTS.md"), "instructions")
}

// TestStaging_ExistingTargetKeepsItsMode: staging never changes the mode of a
// target that exists. A private file (say one created under a restrictive
// umask) stays private over an unchanged round, which touches nothing, and
// over a changed one, which writes the new bytes into the same file.
func TestStaging_ExistingTargetKeepsItsMode(t *testing.T) {
	src := unchangedOverlayFixture(t)
	dst := t.TempDir()
	if err := CopyDir(src, dst, &bytes.Buffer{}); err != nil {
		t.Fatalf("first round: %v", err)
	}
	private := []string{"AGENTS.md", "run.sh", "big.txt"}
	for _, rel := range private {
		if err := os.Chmod(filepath.Join(dst, rel), 0o600); err != nil {
			t.Fatalf("chmod %s: %v", rel, err)
		}
	}
	assertPrivate := func(round string) {
		t.Helper()
		for _, rel := range private {
			info, err := os.Stat(filepath.Join(dst, rel))
			if err != nil {
				t.Fatalf("%s: stat %s: %v", round, rel, err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Errorf("%s: %s mode = %o, want 600", round, rel, info.Mode().Perm())
			}
		}
	}

	if err := CopyDir(src, dst, &bytes.Buffer{}); err != nil {
		t.Fatalf("unchanged round: %v", err)
	}
	assertPrivate("unchanged round")

	writeFile(t, filepath.Join(src, "AGENTS.md"), "changed instructions")
	writeFile(t, filepath.Join(src, "run.sh"), "#!/bin/sh\necho changed")
	writeFile(t, filepath.Join(src, "big.txt"), strings.Repeat("fedcba9876543210", 10_000))
	if err := CopyDir(src, dst, &bytes.Buffer{}); err != nil {
		t.Fatalf("changed round: %v", err)
	}
	assertFileContent(t, filepath.Join(dst, "AGENTS.md"), "changed instructions")
	assertFileContent(t, filepath.Join(dst, "run.sh"), "#!/bin/sh\necho changed")
	assertPrivate("changed round")
}

func TestStaging_MergedSettingsUnchangedWritesNothing(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	writeFile(t, filepath.Join(src, ".claude", "settings.json"),
		`{"hooks": {"PreToolUse": [{"matcher": "Bash(*x*)", "hooks": [{"type": "command", "command": "x"}]}]}}`)
	writeFile(t, filepath.Join(dst, ".claude", "settings.json"), `{"editorMode": "vim"}`)
	if err := CopyDir(src, dst, &bytes.Buffer{}); err != nil {
		t.Fatalf("first round: %v", err)
	}
	times := ageTree(t, dst)
	if err := CopyDir(src, dst, &bytes.Buffer{}); err != nil {
		t.Fatalf("second round: %v", err)
	}
	assertTimesUnchanged(t, times)
}
