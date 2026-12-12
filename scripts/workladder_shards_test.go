package scripts_test

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// workladderSuite is the unit lane's //internal/workladder:workladder_test,
// whose property sims each run for seconds to minutes.
var workladderSuite = shardedGoTest{
	build:      "internal/workladder/BUILD.bazel",
	rule:       "workladder_test",
	dir:        "internal/workladder",
	heavyTests: "internal/workladder/heavy_tests.txt",
	tags:       map[string]bool{"linux": true, "amd64": true},
}

// The helper's exact-once check is useful only if the gating target actually
// schedules every partition of each simulation with the right original seed range.
func TestWorkladderSchedulesEverySequencePartition(t *testing.T) {
	root := repoRoot(t)
	build := readFile(t, root, workladderSuite.build)
	rule := goTestRule(t, build, workladderSuite.build, workladderSuite.rule)
	files := goTestSrcs(t, rule, workladderSuite.build, workladderSuite.rule)
	order := goTestOrder(t, root, workladderSuite.dir, files, workladderSuite.tags)
	var source strings.Builder
	for _, file := range files {
		source.WriteString(readFile(t, root, workladderSuite.dir+"/"+file))
	}
	parts := regexp.MustCompile(`const sequenceParts = (\d+)`).FindStringSubmatch(source.String())
	if parts == nil {
		t.Fatal("cannot determine sequence partition count")
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil || n < 1 {
		t.Fatalf("invalid sequence partition count %q", parts[1])
	}
	for family, check := range map[string]string{
		"TestLadderInvariants":             "runSequence",
		"TestPropertyNoNudgeWhileMarked":   "runMarkedSequence",
		"TestPropertyProgressNeedsService": "runProgressSequence",
	} {
		count := 0
		for _, name := range order {
			if strings.HasPrefix(name, family+"Part") {
				count++
			}
		}
		if count != n {
			t.Errorf("%s schedules %d partitions, want %d", family, count, n)
		}
		for part := range n {
			name := fmt.Sprintf("%sPart%d", family, part)
			pattern := fmt.Sprintf(`(?m)^func %s\(t \*testing.T\) \{\s*forEachPartition\(t, sequences\(\), %d, %s\)\s*\}`, name, part, check)
			if !regexp.MustCompile(pattern).MatchString(source.String()) {
				t.Errorf("%s must run partition %d with %s", name, part, check)
			}
		}
	}
}

// TestWorkladderShardsKeepHeavyTestsApart guards workladder_test's shards
// against the medium timeout (300 s): with two or three of the sims in
// internal/workladder/heavy_tests.txt in one shard, a loaded worker ran that
// shard past 300 s (ga-9yad1bw0).
func TestWorkladderShardsKeepHeavyTestsApart(t *testing.T) {
	checkHeavyTestsApart(t, workladderSuite)
}

// Each simulation uses several CPUs even though Bazel's default test resource
// estimate is one. Reserve its worker ceiling so local builds do not schedule
// other shards and compiles onto those same CPUs during the 300 s budget.
func TestWorkladderShardsReserveWorkerCPUs(t *testing.T) {
	root := repoRoot(t)
	source := readFile(t, root, "internal/workladder/property_test.go")
	workers := regexp.MustCompile(`workers := min\(runtime.GOMAXPROCS\(0\), (\d+)\)`).FindStringSubmatch(source)
	if workers == nil {
		t.Fatal("cannot determine property simulation worker ceiling")
	}
	build := readFile(t, root, workladderSuite.build)
	rule := goTestRule(t, build, workladderSuite.build, workladderSuite.rule)
	reservation := regexp.MustCompile(`"resources:cpu:(\d+)"`).FindStringSubmatch(rule)
	if reservation == nil {
		t.Fatal("workladder_test must reserve CPU for all simulation workers")
	}
	if reservation[1] != workers[1] {
		t.Fatalf("workladder_test reserves %s CPUs for up to %s simulation workers", reservation[1], workers[1])
	}
}
