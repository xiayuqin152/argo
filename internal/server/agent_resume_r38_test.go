package server

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/ptyd"
)

// Bug #17: (*Server).composerIdle must recognize dim ghost placeholders,
// parked/hidden cursors, and stale long-idle screens (via repaintAndRescreen),
// while still rejecting running turns (including parked-cursor running banners
// and borderless Codex footer interrupt banners), dialogs, permissions, and
// real unsent drafts.
func TestComposerIdleDimParkedRepaintAndRunningGuards(t *testing.T) {
	rule := strings.Repeat("─", 40)
	claudeProfile := model.Profile{Engine: "claude", Command: "claude"}
	codexProfile := model.Profile{Engine: "codex", Command: "codex"}

	origScreen := resumeScreen
	origRepaint := repaintTerminal
	origSettle := repaintSettleMax
	origCooldown := repaintCooldown
	t.Cleanup(func() {
		resumeScreen = origScreen
		repaintTerminal = origRepaint
		repaintSettleMax = origSettle
		repaintCooldown = origCooldown
	})

	s := new(Server)

	cases := []struct {
		name    string
		profile model.Profile
		screen  ptyd.Screen
		want    bool
	}{
		{
			name:    "claude-dim-placeholder-parked-cursor",
			profile: claudeProfile,
			screen: ptyd.Screen{
				Lines:        []string{rule, `❯ Try "fix typecheck errors"`, rule, "status"},
				DimRows:      []int{1},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: true,
		},
		{
			name:    "claude-empty-box-parked-cursor",
			profile: claudeProfile,
			screen: ptyd.Screen{
				Lines:        []string{rule, "❯ ", rule, "status"},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: true,
		},
		{
			name:    "codex-dim-placeholder-parked-cursor",
			profile: codexProfile,
			screen: ptyd.Screen{
				Lines:        []string{"", "› Summarize recent commits", "", "  ? for shortcuts"},
				DimRows:      []int{1},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: true,
		},
		{
			name:    "claude-running-with-parked-cursor-above-prompt",
			profile: claudeProfile,
			screen: ptyd.Screen{
				Lines:        []string{"✻ Thinking… (esc to interrupt)", rule, "❯ ", rule, "status"},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: false,
		},
		{
			name:    "claude-running-footer-with-parked-cursor",
			profile: claudeProfile,
			screen: ptyd.Screen{
				Lines:        []string{rule, "❯ ", rule, "esc to interrupt · 12s"},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: false,
		},
		{
			name:    "codex-borderless-running-footer-with-parked-cursor",
			profile: codexProfile,
			screen: ptyd.Screen{
				Lines:        []string{"", "› Ask Codex to do anything", "", "  esc to interrupt"},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: false,
		},
		{
			name:    "claude-real-draft-parked-cursor",
			profile: claudeProfile,
			screen: ptyd.Screen{
				Lines:        []string{rule, "❯ user typed real draft", rule, "status"},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: false,
		},
		{
			name:    "claude-permission-dialog",
			profile: claudeProfile,
			screen: ptyd.Screen{
				Lines: []string{
					"Do you want to run bash?",
					"❯ 1. Yes",
					"  2. No",
					"Esc to cancel",
				},
				CursorX: 0,
				CursorY: 0,
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resumeScreen = func(*Server, string) (ptyd.Screen, error) { return tc.screen, nil }
			if got := s.composerIdle("t1", tc.profile); got != tc.want {
				t.Fatalf("composerIdle(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// Bug #17: composerIdle recovers a blank/stale long-idle screen via
// repaintAndRescreen before judging idle state.
func TestComposerIdleRepaintsStaleBlankScreen(t *testing.T) {
	if isolate(t) {
		return
	}
	origScreen := resumeScreen
	origRepaint := repaintTerminal
	origSettle := repaintSettleMax
	origCooldown := repaintCooldown
	t.Cleanup(func() {
		resumeScreen = origScreen
		repaintTerminal = origRepaint
		repaintSettleMax = origSettle
		repaintCooldown = origCooldown
	})
	repaintSettleMax = 100 * time.Millisecond
	repaintCooldown = time.Millisecond

	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond, KnownEnterDelay: time.Millisecond})
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": a, "command": []string{"/bin/sh", "-c", "sleep 60"}}, &term)

	rule := strings.Repeat("─", 40)
	var repainted atomic.Bool
	repaintTerminal = func(_ *Server, _ string) error {
		repainted.Store(true)
		return nil
	}
	resumeScreen = func(_ *Server, _ string) (ptyd.Screen, error) {
		if !repainted.Load() {
			return ptyd.Screen{Lines: []string{"", "", ""}}, nil
		}
		return ptyd.Screen{
			Lines:        []string{rule, `❯ Try "explain this file"`, rule},
			DimRows:      []int{1},
			CursorX:      0,
			CursorY:      0,
			CursorHidden: true,
		}, nil
	}

	if !e.s.composerIdle(term.ID, model.Profile{Engine: "claude", Command: "claude"}) {
		t.Fatal("composerIdle did not recover blank stale screen via repaintAndRescreen")
	}
	if !repainted.Load() {
		t.Fatal("expected repaintTerminal to be triggered for blank screen")
	}
}

// Bug #17: writeTerminalInput automatic submit (unmanaged /model, /compact,
// wakes, debate) must allow parked-cursor empty/dim-placeholder boxes while
// still refusing real user drafts on parked-cursor boxes.
func TestWriteTerminalInputAutomaticSubmitAllowsParkedEmptyBox(t *testing.T) {
	if isolate(t) {
		return
	}
	origScreen := resumeScreen
	t.Cleanup(func() { resumeScreen = origScreen })

	e := newEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond, KnownEnterDelay: time.Millisecond})
	a, _ := e.repos()
	ws := e.workspace(a)
	term, fake := e.handSide(ws, a)
	fake.turn("实现", "完成")
	waitUnmanaged(t, e, term.ID, func(u *terminalUnmanaged) bool { return u.State == "done" })

	rule := strings.Repeat("─", 40)
	// 1. Real user draft with parked cursor must be rejected.
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		return ptyd.Screen{
			Lines:        []string{rule, "❯ unsent draft", rule, "status"},
			CursorX:      0,
			CursorY:      0,
			CursorHidden: true,
		}, nil
	}
	origin := wakeOrigin(t, e, term.ID)
	data, user := string(bracketedPaste("wake-should-reject")), false
	if err := e.s.writeTerminalInput(term.ID, terminalInput{Data: &data, User: &user, Submit: true, Guard: true, automatic: true, origin: origin}); err == nil {
		t.Fatal("automatic submit accepted non-empty parked-cursor draft")
	}
	fake.quiet(0, 80*time.Millisecond)

	// 2. Empty / dim-placeholder box with parked hidden cursor must succeed.
	resumeScreen = func(*Server, string) (ptyd.Screen, error) {
		return ptyd.Screen{
			Lines:        []string{rule, `❯ Try "run tests"`, rule, "status"},
			DimRows:      []int{1},
			CursorX:      0,
			CursorY:      0,
			CursorHidden: true,
		}, nil
	}
	data = string(bracketedPaste("wake-parked-empty"))
	if err := e.s.writeTerminalInput(term.ID, terminalInput{Data: &data, User: &user, Submit: true, Guard: true, automatic: true, origin: origin}); err != nil {
		t.Fatalf("automatic submit rejected parked empty/dim box: %v", err)
	}
	// Verify the server also allows HTTP unmanaged /compact with parked empty box.
	if w := e.do(http.MethodPost, "/api/terminals/"+term.ID+"/compact", nil, bearer); w.Code != http.StatusOK && w.Code != http.StatusAccepted {
		// /compact may reject if fake.turn didn't emit a fresh state after our write,
		// so only require it didn't fail with composerIdle/parked-cursor refusal.
		if strings.Contains(w.Body.String(), "没有停在输入框") {
			t.Fatalf("/compact hit parked-cursor rejection: %d %s", w.Code, w.Body)
		}
	}
}

// R05: (*Server).composerIdle must never fall through to
// ClaudeInputBoxEmptyWithDim / CodexInputBoxEmptyWithDim during an active turn
// when >=2 non-blank rows, >=2 blank rows, or a bordered block separate the
// interrupt spinner from the empty input box (both unparked and parked cursor),
// or when a borderless Codex footer shows a workflow/progress banner.
func TestComposerIdleRejectsActiveTurnsPastNarrowBannerBand(t *testing.T) {
	rule := strings.Repeat("─", 40)
	claudeProfile := model.Profile{Engine: "claude", Command: "claude"}
	codexProfile := model.Profile{Engine: "codex", Command: "codex"}

	origScreen := resumeScreen
	t.Cleanup(func() { resumeScreen = origScreen })

	s := new(Server)

	cases := []struct {
		name    string
		profile model.Profile
		screen  ptyd.Screen
		want    bool
	}{
		{
			name:    "claude-2-nonblank-rows-unparked",
			profile: claudeProfile,
			screen: ptyd.Screen{
				Lines: []string{
					"✻ Thinking… (12s · esc to interrupt)",
					"  ⎿  Running go test ./...",
					"◐ medium · /effort",
					rule,
					"❯ ",
					rule,
					"status",
				},
				CursorX: 2,
				CursorY: 4,
			},
			want: false,
		},
		{
			name:    "claude-2-nonblank-rows-parked",
			profile: claudeProfile,
			screen: ptyd.Screen{
				Lines: []string{
					"✻ Thinking… (12s · esc to interrupt)",
					"  ⎿  Running go test ./...",
					"◐ medium · /effort",
					rule,
					"❯ ",
					rule,
					"status",
				},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: false,
		},
		{
			name:    "claude-2-blank-rows-unparked",
			profile: claudeProfile,
			screen: ptyd.Screen{
				Lines: []string{
					"✻ Working… (ctrl+c to interrupt)",
					"",
					"",
					rule,
					"❯ ",
					rule,
					"status",
				},
				CursorX: 2,
				CursorY: 4,
			},
			want: false,
		},
		{
			name:    "claude-2-blank-rows-parked",
			profile: claudeProfile,
			screen: ptyd.Screen{
				Lines: []string{
					"✻ Working… (ctrl+c to interrupt)",
					"",
					"",
					rule,
					"❯ ",
					rule,
					"status",
				},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: false,
		},
		{
			name:    "claude-bordered-block-between-spinner-and-box-unparked",
			profile: claudeProfile,
			screen: ptyd.Screen{
				Lines: []string{
					"✻ Working… (12s · esc to interrupt)",
					"╭────────────────────╮",
					"│ running tests      │",
					"╰────────────────────╯",
					rule,
					"❯ ",
					rule,
				},
				CursorX: 2,
				CursorY: 5,
			},
			want: false,
		},
		{
			name:    "claude-bordered-block-between-spinner-and-box-parked",
			profile: claudeProfile,
			screen: ptyd.Screen{
				Lines: []string{
					"✻ Working… (12s · esc to interrupt)",
					"╭────────────────────╮",
					"│ running tests      │",
					"╰────────────────────╯",
					rule,
					"❯ ",
					rule,
				},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: false,
		},
		{
			name:    "codex-2-nonblank-rows-unparked",
			profile: codexProfile,
			screen: ptyd.Screen{
				Lines: []string{
					"• Working (13s • esc to interrupt)",
					"  Ran go test ./...",
					"  queued output",
					"› Ask Codex to do anything",
					"",
					"  ? for shortcuts",
				},
				CursorX: 2,
				CursorY: 3,
			},
			want: false,
		},
		{
			name:    "codex-2-nonblank-rows-parked",
			profile: codexProfile,
			screen: ptyd.Screen{
				Lines: []string{
					"• Working (13s • esc to interrupt)",
					"  Ran go test ./...",
					"  queued output",
					"› Ask Codex to do anything",
					"",
					"  ? for shortcuts",
				},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: false,
		},
		{
			name:    "codex-2-blank-rows-parked",
			profile: codexProfile,
			screen: ptyd.Screen{
				Lines: []string{
					"• Working (13s • esc to interrupt)",
					"",
					"",
					"› Ask Codex to do anything",
					"",
					"  ? for shortcuts",
				},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: false,
		},
		{
			name:    "codex-bordered-block-between-spinner-and-prompt-unparked",
			profile: codexProfile,
			screen: ptyd.Screen{
				Lines: []string{
					"• Working (13s • esc to interrupt)",
					"╭────────────────────╮",
					"│ diff preview       │",
					"╰────────────────────╯",
					"› Ask Codex to do anything",
					"",
					"  ? for shortcuts",
				},
				CursorX: 2,
				CursorY: 4,
			},
			want: false,
		},
		{
			name:    "codex-borderless-workflow-banner-footer",
			profile: codexProfile,
			screen: ptyd.Screen{
				Lines: []string{
					"",
					"› Ask Codex to do anything",
					"",
					"  ? for shortcuts",
					"  1 agent running in the background",
				},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: false,
		},
		{
			name:    "codex-borderless-workflow-progress-footer-unparked",
			profile: codexProfile,
			screen: ptyd.Screen{
				Lines: []string{
					"",
					"› Ask Codex to do anything",
					"",
					"  ? for shortcuts",
					"  ○ my-workflow 1/3 · 17m17s",
				},
				CursorX: 2,
				CursorY: 1,
			},
			want: false,
		},
		{
			name:    "claude-dialog-footer-above-empty-box",
			profile: claudeProfile,
			screen: ptyd.Screen{
				Lines: []string{
					"Enter to confirm · Esc to cancel",
					"",
					"",
					rule,
					"❯ ",
					rule,
				},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: false,
		},
		{
			name:    "claude-earlier-turn-above-previous-prompt-is-idle",
			profile: claudeProfile,
			screen: ptyd.Screen{
				Lines: []string{
					"✻ Thinking… (esc to interrupt)",
					"❯ earlier prompt",
					"● Done.",
					rule,
					"❯ ",
					rule,
					"status",
				},
				CursorX:      0,
				CursorY:      0,
				CursorHidden: true,
			},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resumeScreen = func(*Server, string) (ptyd.Screen, error) { return tc.screen, nil }
			if got := s.composerIdle("t1", tc.profile); got != tc.want {
				t.Fatalf("composerIdle(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}
