package credentialprovider

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// readTestPIDFile returns zero while the helper is still publishing its PID.
func readTestPIDFile(path string) (int, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	// A successful read can observe creation or only a prefix of the digits.
	// The final newline publishes the complete record, including on Windows.
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		return 0, nil
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0, fmt.Errorf("parse descendant pid %q: %w", raw, err)
	}
	if pid <= 1 {
		return 0, fmt.Errorf("invalid descendant pid %d", pid)
	}
	return pid, nil
}

func TestCredentialProviderWindowsJobPIDPublication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "descendant.pid")
	// Keep one file open, exactly as WriteFile does between create and close.
	// Each read is ordered before the next write, so empty and partial reads
	// are reproduced without relying on scheduling or sleeps.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Errorf("close PID file: %v", err)
		}
	})
	for _, stage := range []struct {
		name  string
		write string
		want  int
	}{
		{name: "empty"},
		{name: "partial valid number", write: "42"},
		{name: "all digits without terminator", write: "17"},
		{name: "complete", write: "\n", want: 4217},
	} {
		t.Run(stage.name, func(t *testing.T) {
			if _, err := file.WriteString(stage.write); err != nil {
				t.Fatal(err)
			}
			pid, err := readTestPIDFile(path)
			if err != nil || pid != stage.want {
				t.Fatalf("read PID during %s = %d, %v; want %d, nil", stage.name, pid, err, stage.want)
			}
		})
	}
}

func TestCredentialProviderWindowsJobPIDPublicationRejectsMalformed(t *testing.T) {
	for _, raw := range []string{"\n", "no-pid\n", "0\n", "1\n", "-42\n", "42\n17\n", "9999999999999999999999999\n"} {
		t.Run(strconv.Quote(raw), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "descendant.pid")
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if pid, err := readTestPIDFile(path); err == nil || pid != 0 {
				t.Fatalf("malformed PID %q = %d, %v; want zero and error", raw, pid, err)
			}
		})
	}
	t.Run("read error", func(t *testing.T) {
		if _, err := readTestPIDFile(t.TempDir()); err == nil {
			t.Fatal("reading a directory must fail")
		}
	})
}
