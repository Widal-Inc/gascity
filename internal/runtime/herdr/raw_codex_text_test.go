package herdr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// A Codex session launched through a wrapper script (a per-session CODEX_HOME
// is the reason one exists) is a Raw launch with no herdr kind, so its command
// does not say it is Codex; its provider's launch family does. It must get the
// startup file and the one-line kickoff all the same, with the wrapper still
// the process the pane execs. A Raw launch of any other family is typed as it
// is.
func TestRawCodexWrapperSessionsGetTheStartupFile(t *testing.T) {
	const (
		name    = "gastown__worker"
		wrapper = "/opt/city/scripts/codex-session.sh"
		beacon  = "[gastown] gastown/worker-1 • 2026-09-28T10:00:00"
		role    = "# GC Role Worker\n\nRun the claim block first."
		claim   = "Run gc hook --claim --json now."
	)
	primed := beacon + "\n\n" + role
	for _, tc := range []struct {
		name    string
		cfg     runtime.Config
		pointer bool
		// startup is the text the Codex session must find in its startup file.
		startup string
	}{
		{
			name:    "codex family wrapper",
			cfg:     runtime.Config{Command: wrapper, ProviderName: "codex", PromptSuffix: shellquote.Quote(primed), Nudge: claim},
			pointer: true,
			startup: primed + "\n\n" + claim,
		},
		{
			name:    "codex family wrapper resuming",
			cfg:     runtime.Config{Command: wrapper + " resume 7f3c2a1e", ProviderName: "codex", Nudge: primed + "\n\n---\n\n" + claim},
			pointer: true,
			startup: primed + "\n\n---\n\n" + claim,
		},
		{
			name: "claude family wrapper",
			cfg:  runtime.Config{Command: "/opt/city/scripts/claude-session.sh", ProviderName: "claude", PromptSuffix: shellquote.Quote(primed)},
		},
		{
			name: "wrapper with no provider family",
			cfg:  runtime.Config{Command: wrapper, PromptSuffix: shellquote.Quote(primed)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, state := newFakeHerdrProvider(t)
			listenHerdrSocket(t, p)
			if err := p.Start(context.Background(), name, tc.cfg); err != nil {
				t.Fatalf("Start: %v", err)
			}
			calls := fakeCalls(t, state)
			if !strings.Contains(calls, "pane run %5 exec /bin/sh -c ") || !strings.Contains(calls, strings.Fields(tc.cfg.Command)[0]) || strings.Contains(calls, "agent start") {
				t.Fatalf("the wrapper was not exec'd through the pane shell as a Raw launch:\n%s", calls)
			}
			path := filepath.Join(p.metaDir, sanitize(name), claudeStartupPromptKey)
			if !tc.pointer {
				if !strings.Contains(calls, "Run the claim block first.") {
					t.Fatalf("a non-Codex Raw launch did not get its startup text as it is:\n%s", calls)
				}
				if _, err := os.Stat(path); err == nil {
					t.Fatalf("a non-Codex Raw launch got a startup file")
				}
				return
			}
			if strings.Contains(calls, "Run the claim block first.") || strings.Contains(calls, "--append-system-prompt-file") {
				t.Fatalf("the Codex wrapper got a system-prompt argument or its startup text in its pane:\n%s", calls)
			}
			kickoff := beacon + " Your Gas City instructions for this session are in " + path + ". Read that file and follow it now, starting with the first action it names."
			if !regexp.MustCompile(`(?m)^agent prompt %5 ` + regexp.QuoteMeta(kickoff) + ` --wait `).MatchString(calls) {
				t.Fatalf("the Codex wrapper's first turn is not the one-line kickoff naming the startup file:\n%s", calls)
			}
			if b, err := os.ReadFile(path); err != nil || string(b) != tc.startup {
				t.Fatalf("startup file = %q, %v; want %q", b, err, tc.startup)
			}
			if kind, err := p.GetMeta(name, metaAgentKind); err != nil || kind != "" {
				t.Fatalf("codex wrapper life left agent kind %q (%v); only Claude's nudges become file pointers", kind, err)
			}
		})
	}
}

// A wrapper script can delay Codex's boot. The first turn must wait for the
// detected agent to be ready, or its submit key can be swallowed.
func TestRawCodexWrapperFirstTurnWaitsForTheDetectedAgent(t *testing.T) {
	const name = "gastown__worker"
	multiline := "# GC Role Worker\n\nRun the claim block first."
	for _, tc := range []struct {
		name string
		cfg  runtime.Config
		// detectAfter is how many reads of the pane answer "no agent" before
		// herdr detects one; zero leaves the pane without a detected agent.
		detectAfter int
		readyAfter  int
		wantWait    bool
	}{
		{
			name:        "codex wrapper whose agent herdr detects late",
			cfg:         runtime.Config{Command: "/opt/city/scripts/codex-session.sh --no-daemon", ProviderName: "codex", Nudge: multiline},
			detectAfter: 3,
			readyAfter:  2,
			wantWait:    true,
		},
		{
			name:     "codex wrapper whose agent herdr never detects",
			cfg:      runtime.Config{Command: "/opt/city/scripts/codex-session.sh", ProviderName: "codex", Nudge: multiline},
			wantWait: true,
		},
		{
			name: "wrapper of another family is not waited on",
			cfg:  runtime.Config{Command: "/opt/city/scripts/other-session.sh", ProviderName: "gemini", Nudge: multiline},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, state := newFakeHerdrProvider(t)
			listenHerdrSocket(t, p)
			if tc.detectAfter > 0 {
				p.agentDetectTimeout = 2 * time.Second
				if err := os.WriteFile(filepath.Join(state, "detect_after_polls"), []byte(strconv.Itoa(tc.detectAfter)), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(state, "ready_after_polls"), []byte(strconv.Itoa(tc.readyAfter)), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := p.Start(context.Background(), name, tc.cfg); err != nil {
				t.Fatalf("Start: %v", err)
			}
			calls := fakeCalls(t, state)
			prompted, pollsBefore := false, 0
			for _, line := range strings.Split(calls, "\n") {
				if strings.HasPrefix(line, "agent prompt %5 ") {
					prompted = true
					break
				}
				if line == "agent get %5" {
					pollsBefore++
				}
			}
			if !prompted {
				t.Fatalf("the first turn was never delivered:\n%s", calls)
			}
			if !tc.wantWait {
				if pollsBefore != 0 {
					t.Fatalf("a wrapper of another family was polled for a detected agent %d times", pollsBefore)
				}
				return
			}
			if tc.detectAfter > 0 && pollsBefore <= tc.detectAfter+tc.readyAfter {
				t.Fatalf("the first turn went out after %d reads of the pane; the detected agent becomes ready on read %d:\n%s",
					pollsBefore, tc.detectAfter+tc.readyAfter+1, calls)
			}
			if pollsBefore == 0 {
				t.Fatalf("the first turn did not wait for herdr to detect the wrapped agent:\n%s", calls)
			}
			if tc.detectAfter > 0 {
				if _, err := os.Stat(filepath.Join(state, "prompted")); err != nil {
					t.Fatalf("herdr did not confirm native prompt delivery: %v\n%s", err, calls)
				}
			}
		})
	}
}

// A live wrapper may never be detected by herdr. The readiness wait must
// leave enough of Start's deadline for setup and the raw pane fallback.
func TestRawCodexWrapperUndetectedWithStartupDeadline(t *testing.T) {
	for _, tc := range []struct {
		name          string
		acceptDialogs bool
		deadline      time.Duration
		blankOnDetect bool
		realSettle    bool
		skipDetection bool
	}{
		{name: "ready dialog pass", acceptDialogs: true, deadline: 10 * time.Second},
		{name: "dialogs disabled", deadline: 10 * time.Second},
		{name: "full dialog polling budget", acceptDialogs: true, deadline: 12 * time.Second, blankOnDetect: true, realSettle: true},
		{name: "short deadline with real paste settle", deadline: 2 * time.Second, realSettle: true, skipDetection: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, state := newFakeHerdrProvider(t)
			listenHerdrSocket(t, p)
			setState(t, state, "ready_prompt")
			if tc.blankOnDetect {
				// The first dialog pass sees a ready prompt. Once detection starts,
				// the pane is blank and the second pass needs its full poll budget.
				setState(t, state, "blank_on_detection")
			}
			if tc.realSettle {
				p.c.settleDelay = submitSettleDelay
			}
			// Use the production detection bound; the shorter parent deadline
			// is the input under test.
			p.agentDetectTimeout = 0
			p.agentDetectPoll = 0
			ctx, cancel := context.WithTimeout(context.Background(), tc.deadline)
			defer cancel()
			const name = "gastown__worker"
			cfg := runtime.Config{
				Command:              "/opt/city/scripts/codex-session.sh",
				ProviderName:         "codex",
				Nudge:                "do work",
				AcceptStartupDialogs: &tc.acceptDialogs,
				SessionSetup:         []string{"echo session_setup >> " + shellquote.Quote(filepath.Join(state, "calls.log"))},
			}
			if err := p.Start(ctx, name, cfg); err != nil {
				t.Fatalf("Start: %v", err)
			}
			calls := fakeCalls(t, state)
			poll := strings.LastIndex(calls, "agent get %5")
			setup := strings.Index(calls, "session_setup\n")
			paste := strings.Index(calls, "pane run %5 do work\n")
			enter := strings.Index(calls, "pane send-keys %5 Enter\n")
			if setup < 0 || paste <= setup || enter <= paste {
				t.Fatalf("expected setup, fallback paste and Enter in order:\n%s", calls)
			}
			if tc.skipDetection {
				if poll >= 0 {
					t.Fatalf("the short deadline must be reserved for fallback delivery:\n%s", calls)
				}
			} else if poll < 0 || setup <= poll {
				t.Fatalf("expected detection before setup:\n%s", calls)
			}
			if tc.blankOnDetect && strings.Count(calls[poll:setup], "pane read %5") < 10 {
				t.Fatalf("the second dialog pass did not poll the blank pane:\n%s", calls)
			}
			if ctx.Err() != nil {
				t.Fatalf("Start consumed its entire deadline: %v", ctx.Err())
			}
			if v, err := p.GetMeta(name, metaStartupUnconfirmed); err != nil || v != "" {
				t.Fatalf("fallback delivery recorded an unconfirmed marker: %q (%v)", v, err)
			}
		})
	}
}

func TestRawCodexWrapperCanceledWhileWaitingForDetection(t *testing.T) {
	p, state := newFakeHerdrProvider(t)
	listenHerdrSocket(t, p)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.agentDetectTimeout = 0
	onVerbInFlight(t, state, "agent_get_pane_entered", cancel)
	cfg := runtime.Config{Command: "/opt/city/scripts/codex-session.sh", ProviderName: "codex", Nudge: "do work"}
	if err := p.Start(ctx, "gastown__worker", cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start = %v, want context.Canceled", err)
	}
	if calls := fakeCalls(t, state); !strings.Contains(calls, "agent get %5") || strings.Contains(calls, "agent prompt") || strings.Contains(calls, "pane run %5 do work") {
		t.Fatalf("cancellation must stop the startup turn after detection begins:\n%s", calls)
	}
}

func TestRawCodexWrapperDetectionEndsOnLateDialog(t *testing.T) {
	p, state := newFakeHerdrProvider(t)
	listenHerdrSocket(t, p)
	setState(t, state, "ready_prompt")
	setState(t, state, "trust_on_detection")
	if err := os.WriteFile(filepath.Join(state, "detect_after_polls"), []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}
	p.agentDetectTimeout = 0
	cfg := runtime.Config{Command: "/opt/city/scripts/codex-session.sh", ProviderName: "codex", ProcessNames: []string{"codex"}, Nudge: "do work"}
	if err := p.Start(startDeadlineCtx(t), "gastown__worker", cfg); err != nil {
		t.Fatalf("Start: %v", err)
	}
	calls := fakeCalls(t, state)
	detect := strings.Index(calls, "agent get %5")
	enter := strings.Index(calls, "pane send-keys %5 enter")
	prompt := strings.Index(calls, "agent prompt %5 do work")
	if detect < 0 || enter <= detect || prompt <= enter {
		t.Fatalf("the late dialog must be accepted after detection and before the first turn:\n%s", calls)
	}
	if polls := strings.Count(calls[:enter], "agent get %5\n"); polls != 3 {
		t.Fatalf("detection must stop on the third poll, when the agent reports blocked, got %d polls:\n%s", polls, calls)
	}
	if _, err := os.Stat(filepath.Join(state, "prompted")); err != nil {
		t.Fatalf("herdr did not confirm native prompt delivery: %v\n%s", err, calls)
	}
}
