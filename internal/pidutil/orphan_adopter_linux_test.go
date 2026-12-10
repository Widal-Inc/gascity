//go:build linux

package pidutil

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/gastownhall/gascity/internal/bazeltest"
)

// subreaperHelperEnv selects the role a re-executed test binary plays in
// TestDetectOrphanSubreaperPIDFindsAnAncestorSubreaper and
// TestDetectOrphanSubreaperPIDLeavesANonSubreaperAncestorOut.
const subreaperHelperEnv = "GC_PIDUTIL_SUBREAPER_ROLE"

// runTestAs re-executes this test binary to run only t's test, in role.
func runTestAs(t *testing.T, role string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
	cmd.Env = append(bazeltest.HelperProcessEnv(os.Environ()), subreaperHelperEnv+"="+role)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s role failed: %v\n%s", role, err, out)
	}
	if !strings.Contains(string(out), "--- PASS: "+t.Name()) {
		t.Fatalf("%s role did not run the test:\n%s", role, out)
	}
}

// An orphan is adopted by the nearest subreaper ancestor of its dead parent,
// which need not be pid 1 or a process named systemd: under Bazel's local
// process-wrapper, a container init or any PR_SET_CHILD_SUBREAPER supervisor,
// it is that process. A helper parent marks itself a subreaper and runs the
// scanner below it, the way process-wrapper runs a test action; the scanner
// orphans a grandchild and must recognize the helper as its adopter.
func TestDetectOrphanSubreaperPIDFindsAnAncestorSubreaper(t *testing.T) {
	switch os.Getenv(subreaperHelperEnv) {
	case "":
		runTestAs(t, "subreaper")
	case "subreaper":
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
			t.Fatalf("PR_SET_CHILD_SUBREAPER: %v", err)
		}
		runTestAs(t, "scanner")
	case "scanner":
		orphanPID := startOrphan(t)
		helper := os.Getppid()
		ppid, err := ParentPID(orphanPID)
		if err != nil {
			t.Fatalf("reading parent of orphan %d: %v", orphanPID, err)
		}
		if ppid != helper {
			t.Fatalf("orphan %d has parent %d (%s), want the helper subreaper %d", orphanPID, ppid, Comm(ppid), helper)
		}
		if Comm(helper) == "systemd" {
			t.Fatalf("helper subreaper %d is named systemd; the test no longer models a non-systemd subreaper", helper)
		}
		subreaper, err := DetectOrphanSubreaperPID()
		if err != nil {
			t.Fatalf("DetectOrphanSubreaperPID: %v", err)
		}
		if subreaper != helper {
			t.Fatalf("DetectOrphanSubreaperPID() = %v, want the helper subreaper %d alone", subreaper, helper)
		}
		if !IsReparentedOrphan(ppid, subreaper) {
			t.Fatalf("IsReparentedOrphan(%d, %v) = false for an orphan adopted by the helper subreaper", ppid, subreaper)
		}
	default:
		t.Fatalf("unknown %s=%q", subreaperHelperEnv, os.Getenv(subreaperHelperEnv))
	}
}

// Being an ancestor is no proof of adoption. A helper parent that never set
// PR_SET_CHILD_SUBREAPER runs the scanner below it, the way bash runs gc:
// the kernel passes the helper by when it reparents an orphan, so the helper
// is not the detected adopter, and the scanner itself, the helper's own live child,
// does not read as orphaned. An orphan the scanner makes still reads as one.
func TestDetectOrphanSubreaperPIDLeavesANonSubreaperAncestorOut(t *testing.T) {
	switch os.Getenv(subreaperHelperEnv) {
	case "":
		runTestAs(t, "ancestor")
	case "ancestor":
		runTestAs(t, "scanner")
	case "scanner":
		helper := os.Getppid()
		subreaper, err := DetectOrphanSubreaperPID()
		if err != nil {
			t.Fatalf("DetectOrphanSubreaperPID: %v", err)
		}
		if subreaper == helper {
			t.Fatalf("DetectOrphanSubreaperPID() = %v returned the live non-subreaper ancestor %d", subreaper, helper)
		}
		if IsReparentedOrphan(helper, subreaper) {
			t.Fatalf("IsReparentedOrphan(%d, %v) = true for the helper's own live child", helper, subreaper)
		}

		orphanPID := startOrphan(t)
		ppid, err := ParentPID(orphanPID)
		if err != nil {
			t.Fatalf("reading parent of orphan %d: %v", orphanPID, err)
		}
		if !IsReparentedOrphan(ppid, subreaper) {
			t.Fatalf("orphan %d adopted by %d (%s) does not read as orphaned under %v", orphanPID, ppid, Comm(ppid), subreaper)
		}
	default:
		t.Fatalf("unknown %s=%q", subreaperHelperEnv, os.Getenv(subreaperHelperEnv))
	}
}

// A detection is remembered for an unchanged ancestry: the second call costs
// no probe, so its answer is the first one's.
func TestDetectOrphanSubreaperPIDIsStableAcrossCalls(t *testing.T) {
	first, err := DetectOrphanSubreaperPID()
	if err != nil {
		t.Fatalf("DetectOrphanSubreaperPID: %v", err)
	}
	second, err := DetectOrphanSubreaperPID()
	if err != nil {
		t.Fatalf("DetectOrphanSubreaperPID again: %v", err)
	}
	if first != second {
		t.Fatalf("DetectOrphanSubreaperPID() = %v then %v for one ancestry", first, second)
	}
	if first == os.Getpid() {
		t.Fatalf("DetectOrphanSubreaperPID() = %v returned the caller itself", first)
	}
}

// startOrphan starts a sleep under a shell that exits at once, so the sleep
// is orphaned, and returns the sleep's pid. The kernel reparents the sleep as
// the shell exits, before the shell can be reaped, so the sleep already has
// its adopter when this returns. The sleep is killed at cleanup.
func startOrphan(t *testing.T) int {
	t.Helper()
	out, err := exec.Command("sh", "-c", "sleep 60 </dev/null >/dev/null 2>&1 & echo $!").Output()
	if err != nil {
		t.Fatalf("starting orphan: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 1 {
		t.Fatalf("orphan pid %q: %v", out, err)
	}
	t.Cleanup(func() { _ = unix.Kill(pid, unix.SIGKILL) })
	return pid
}

// When the scanner is itself a subreaper, its owned probe is reaped before
// returning; otherwise every first detection would leave a zombie behind.
func TestOrphanAdopterProbeReapsItsOwnAdoptedChild(t *testing.T) {
	switch os.Getenv(subreaperHelperEnv) {
	case "":
		runTestAs(t, "self")
	case "self":
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
			t.Fatalf("PR_SET_CHILD_SUBREAPER: %v", err)
		}
		adopter, err := probeOrphanAdopter()
		if err != nil || adopter != os.Getpid() {
			t.Fatalf("probe = %d, %v; want self %d", adopter, err, os.Getpid())
		}
		if pid, err := syscall.Wait4(-1, nil, syscall.WNOHANG, nil); !errors.Is(err, syscall.ECHILD) {
			t.Fatalf("remaining child = %d, %v; want no child left to reap", pid, err)
		}
	default:
		t.Fatalf("unknown %s=%q", subreaperHelperEnv, os.Getenv(subreaperHelperEnv))
	}
}
