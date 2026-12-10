package pidutil

import (
	"fmt"
	"os"
	"slices"
	"sync"
)

// maxAncestorDepth bounds the ancestry walk against malformed /proc data.
const maxAncestorDepth = 64

// DetectOrphanSubreaperPID returns the process that adopts an orphan of a process
// this process spawned, when that is not pid 1: the nearest ancestor that set
// PR_SET_CHILD_SUBREAPER, such as the `systemd --user` manager, Bazel's
// process-wrapper or a container init. It returns zero on a host
// where such orphans go to pid 1, and on any platform without the Linux
// subreaper model.
//
// The adopter is observed, not inferred. The caller orphans a probe process
// (a shell's background child, whose shell exits at once), reads the probe's
// parent while the probe blocks on a pipe, then closes the pipe so the probe
// exits. The kernel picks the adopter by walking up from the probe's dead
// parent, which is the caller's child, so it is the process that adopts
// an orphan of a direct child of the caller. An ancestor that
// never set the flag is never the adopter, so its own children stay owned.
// The caller itself is never returned: when the caller is the subreaper it
// is the live parent of the agents it spawns.
//
// The result is remembered for this process's ancestry, so a sweep pays for
// one probe per change of ancestry, not one per call: an ancestor's exit
// reparents its child and so changes the chain. A failed probe is not
// remembered; it returns zero with the error, and the next call
// probes again. An orphan adopted by an intermediate descendant subreaper
// is conservatively omitted; ancestry alone never proves adoption.
func DetectOrphanSubreaperPID() (int, error) {
	return processAdopter.detect(os.Getpid(), ParentPID, probeOrphanAdopter)
}

// processAdopter holds the last successful detection for this process.
var processAdopter adopterCache

// adopterCache remembers the subreaper PID detected for one ancestry.
type adopterCache struct {
	mu      sync.Mutex
	valid   bool
	chain   []int
	adopter int
}

// detect returns the subreaper PID for self, whose ancestry parentOf reads,
// running probe (which reports the observed adopter of an orphan of self's
// child) only when the ancestry differs from the remembered one.
func (c *adopterCache) detect(self int, parentOf func(int) (int, error), probe func() (int, error)) (int, error) {
	chain := ancestry(self, parentOf)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.valid && slices.Equal(c.chain, chain) {
		return c.adopter, nil
	}
	adopter, err := validatedAdopter(self, chain, probe)
	if err != nil {
		return 0, err
	}
	c.valid, c.chain, c.adopter = true, chain, adopter
	return adopter, nil
}

// ancestry returns self's ancestors above pid 1, nearest first. A parent that
// cannot be read, a loop, or the depth bound ends the walk.
func ancestry(self int, parentOf func(int) (int, error)) []int {
	var chain []int
	pid := self
	for depth := 0; depth < maxAncestorDepth; depth++ {
		ppid, err := parentOf(pid)
		if err != nil || ppid <= 1 || ppid == self || slices.Contains(chain, ppid) {
			break
		}
		chain = append(chain, ppid)
		pid = ppid
	}
	return chain
}

// validatedAdopter runs probe and validates the adopter it observed. The
// kernel reparents an orphan to pid 1, to the caller when the caller is a
// subreaper, or to a subreaper ancestor; any other answer means the probe
// did not measure what it should, and fails closed.
func validatedAdopter(self int, chain []int, probe func() (int, error)) (int, error) {
	adopter, err := probe()
	if err != nil {
		return 0, fmt.Errorf("probing the orphan adopter of pid %d: %w", self, err)
	}
	switch {
	case adopter == 1 || adopter == self:
		return 0, nil
	case adopter <= 0:
		return 0, fmt.Errorf("probe orphan of pid %d has no visible parent", self)
	case !slices.Contains(chain, adopter):
		return 0, fmt.Errorf("probe orphan of pid %d was adopted by pid %d, which is not one of its ancestors %v", self, adopter, chain)
	}
	return adopter, nil
}
