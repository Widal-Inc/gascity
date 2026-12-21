package herdr

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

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
