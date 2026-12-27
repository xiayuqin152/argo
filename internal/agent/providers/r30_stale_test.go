package providers

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/procid"
)

func TestDialogShownPromptlessHardening(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		engine string
		lines  []string
		want   bool
	}{
		{"claude evicted prose do you want to", "claude", []string{"● Done. Do you want to update the tests?"}, false},
		{"codex evicted prose do you want to", "codex", []string{"Do you want to proceed with refactoring?"}, false},
		{"claude promptless selection choice row", "claude", []string{"Do you want to proceed?", "❯ 1. Yes", "  2. No"}, true},
		{"codex promptless selection choice row", "codex", []string{"› 1. Yes, proceed (y)", "  2. No"}, true},
		{"claude promptless enter to confirm footer", "claude", []string{"Press Enter to confirm"}, true},
		{"claude promptless esc to cancel footer", "claude", []string{"Esc to cancel · Tab to amend"}, true},
		{"claude prompt present keeps do you want to below prompt", "claude", []string{"❯ run command", "Do you want to proceed?"}, true},
		{"codex prompt present keeps do you want to below prompt", "codex", []string{"› run command", "Do you want to proceed?"}, true},
	} {
		if got := DialogShown(tc.engine, tc.lines); got != tc.want {
			t.Errorf("%s: DialogShown = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !HasPromptRow("claude", []string{"hello", "❯ "}) || HasPromptRow("claude", []string{"hello", "no prompt"}) {
		t.Fatal("HasPromptRow(claude) mismatch")
	}
	if !HasPromptRow("codex", []string{"hello", "› "}) || HasPromptRow("codex", []string{"hello", "❯ "}) {
		t.Fatal("HasPromptRow(codex) mismatch")
	}
}

func TestCodexAndClaudeEmptyWithDim(t *testing.T) {
	t.Parallel()
	rule := strings.Repeat("─", 60)

	// CodexInputBoxEmpty & CodexInputBoxEmptyWithDim
	for _, tc := range []struct {
		name    string
		lines   []string
		dimRows []int
		want    bool
	}{
		{"borderless Ask Codex to do anything", []string{"", "› Ask Codex to do anything", "", "  ? for shortcuts"}, nil, true},
		{"borderless Ask Codex anything", []string{"", "› Ask Codex anything", "", "  ? for shortcuts"}, nil, true},
		{"borderless empty", []string{"", "› ", "", "  ? for shortcuts"}, nil, true},
		{"borderless empty newer codex status bar", []string{"", "› ", "", "  GPT-6.2-Sol max · 475K window · Context 51% used · 718K used · Standard ·"}, nil, true},
		{"borderless placeholder newer codex status bar", []string{"", "› Ask Codex anything", "", "  GPT-6.2-Sol max · 475K window · Context 51% used · 718K used · Standard ·"}, nil, true},
		{"borderless custom model % used footer", []string{"", "› ", "", "  acme-model · 51% used · Standard"}, nil, true},
		{"borderless context window footer", []string{"", "› ", "", "  acme-model · 475K window · Context loading"}, nil, true},
		{"boxed empty", []string{rule, "› ", rule, "  ? for shortcuts"}, nil, true},
		{"boxed placeholder", []string{rule, "› Ask Codex anything", rule, "  ? for shortcuts"}, nil, true},
		{"dim custom placeholder", []string{"", "› Try asking about tests", "", "  ? for shortcuts"}, []int{1}, true},
		{"wrapped dim placeholder", []string{"", "› Try asking about", "  tests in server", "", "  ? for shortcuts"}, []int{1, 2}, true},
		{"real single-line draft rejected", []string{"", "› fix the bug", "", "  ? for shortcuts"}, nil, false},
		{"real single-line draft with newer footer rejected", []string{"", "› fix the bug", "", "  GPT-6.2-Sol max · 475K window · Context 51% used · 718K used · Standard ·"}, nil, false},
		{"real continuation row rejected", []string{"", "› Try asking about", "  real user line", "", "  ? for shortcuts"}, []int{1}, false},
		{"multi-line draft mentioning context window rejected", []string{"› ", "  check context window", "", "  ? for shortcuts"}, nil, false},
		{"multi-line draft mentioning percent used rejected", []string{"› ", "  usage is 50% used", "", "  ? for shortcuts"}, nil, false},
		{"multi-line draft mentioning context window before real footer rejected", []string{"› why does the", "  context window overflow", "", "  GPT-6.2-Sol max · 475K window · Context 51% used · 718K used · Standard ·"}, nil, false},
		{"dialog rejected", []string{"› Ask Codex anything", "› 1. Yes", "Esc to cancel"}, nil, false},
	} {
		if got := CodexInputBoxEmptyWithDim(tc.lines, tc.dimRows); got != tc.want {
			t.Errorf("CodexInputBoxEmptyWithDim(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !CodexInputBoxEmpty([]string{"", "› Ask Codex anything", "", "  ? for shortcuts"}) {
		t.Fatal("CodexInputBoxEmpty rejected Ask Codex anything")
	}
	if CodexInputBoxEmpty([]string{"", "› real draft", "", "  ? for shortcuts"}) {
		t.Fatal("CodexInputBoxEmpty accepted real draft")
	}

	// ClaudeInputBoxEmptyWithDim
	for _, tc := range []struct {
		name    string
		lines   []string
		dimRows []int
		want    bool
	}{
		{"single empty row", []string{rule, "❯ ", rule, "  status"}, nil, true},
		{"single dim ghost row", []string{rule, "❯ Try \"fix lint\"", rule, "  status"}, []int{1}, true},
		{"wrapped dim ghost rows", []string{rule, "❯ Try \"fix lint in", "  internal/server\"", rule, "  status"}, []int{1, 2}, true},
		{"clear tokens hint without dim", []string{rule, "❯ new task? /clear to save 831.3k tokens", rule, "  status"}, nil, true},
		{"right-aligned clear tokens hint without dim", []string{rule, "❯                             /clear to save 831.3k tokens", rule, "  status"}, nil, true},
		{"wrapped clear tokens hint without dim", []string{rule, "❯ new task? /clear to save", "  831.3k tokens", rule, "  status"}, nil, true},
		{"wrapped clear tokens hint with trailing user line rejected", []string{rule, "❯ new task? /clear to save 831.3k tokens", "  real user draft", rule, "  status"}, nil, false},
		{"clear to save tokens without count rejected without panic", []string{rule, "❯ /clear to save tokens", rule, "  status"}, nil, false},
		{"clear to save token without count rejected without panic", []string{rule, "❯ /clear to save token", rule, "  status"}, nil, false},
		{"new task clear to save tokens without count rejected without panic", []string{rule, "❯ new task? /clear to save tokens", rule, "  status"}, nil, false},
		{"new task clear to save token without count rejected without panic", []string{rule, "❯ new task? /clear to save token", rule, "  status"}, nil, false},
		{"plain /clear draft rejected", []string{rule, "❯ /clear", rule, "  status"}, nil, false},
		{"multi-line blank Shift+Enter draft still rejected", []string{rule, "❯ ", "  ", rule, "  status"}, nil, false},
		{"real draft rejected", []string{rule, "❯ fix lint", rule, "  status"}, nil, false},
		{"real second line after dim first rejected", []string{rule, "❯ Try \"fix\"", "  my note", rule, "  status"}, []int{1}, false},
	} {
		if got := ClaudeInputBoxEmptyWithDim(tc.lines, tc.dimRows); got != tc.want {
			t.Errorf("ClaudeInputBoxEmptyWithDim(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestComposerDraftFullHardening(t *testing.T) {
	t.Parallel()
	rule := strings.Repeat("─", 60)
	roundedBot := "╰" + strings.Repeat("─", 58) + "╯"
	for _, tc := range []struct {
		name         string
		engine       string
		lines        []string
		x, y         int
		cursorHidden bool
		dimRows      []int
		want         bool
	}{
		{"hidden cursor parked on prompt text is not draft", "claude", []string{rule, "❯ some text", rule}, 10, 1, true, nil, false},
		{"cursor parked right of empty prompt", "claude", []string{rule, "❯ ", rule}, 20, 1, false, nil, false},
		{"cursor on dim ghost prompt row", "claude", []string{rule, "❯ Try \"fix lint\"", rule}, 16, 1, false, []int{1}, false},
		{"cursor on codex placeholder right of col+2", "codex", []string{"› Ask Codex anything", "", "  ? for shortcuts"}, 12, 0, false, nil, false},
		{"cursor on rounded bottom border", "claude", []string{"╭───╮", "❯ ", roundedBot, "  status"}, 10, 2, false, nil, false},
		{"cursor on codex footer", "codex", []string{"› hello", "  ? for shortcuts"}, 10, 1, false, nil, false},
		{"cursor on codex model footer", "codex", []string{"› hello", "  gpt-5.4 high · 95% left"}, 10, 1, false, nil, false},
		{"cursor on composer status row", "codex", []string{"› hello", "  working…"}, 10, 1, false, nil, false},
		{"cursor on modal overlay hint", "claude", []string{"❯ hello", "  Enter to select · Esc to close"}, 10, 1, false, nil, false},
		{"cursor on non-indented row below prompt", "claude", []string{"❯ hello", "unindented output"}, 10, 1, false, nil, false},
		{"cursor on codex slash menu row", "codex", []string{"› /mod", "  /model  Choose model"}, 10, 1, false, nil, false},
		{"wrapped dim ghost suggestion on narrow PTY", "claude", []string{rule, "❯ Try \"fix lint", "  errors now\"", rule}, 12, 2, false, []int{1, 2}, false},
		{"real single-line draft", "claude", []string{rule, "❯ real draft", rule}, 12, 1, false, nil, true},
		{"real multi-line draft", "claude", []string{rule, "❯ line 1", "  line 2", rule}, 8, 2, false, nil, true},
		{"codex multi-line draft mentioning context window", "codex", []string{"› why does the", "  context window overflow"}, 25, 1, false, nil, true},
		{"codex multi-line draft mentioning percent used", "codex", []string{"› why is memory", "  90% used right now"}, 20, 1, false, nil, true},
		{"codex multi-line draft mentioning context window above real footer", "codex", []string{"› why does the", "  context window overflow", "", "  GPT-6.2-Sol max · 475K window · Context 51% used · 718K used · Standard ·"}, 25, 1, false, nil, true},
		{"cursor on codex custom percent used footer with middle dot", "codex", []string{"› hello", "  acme-model · 51% used · Standard"}, 10, 1, false, nil, false},
		{"claude draft /clear to save tokens without panic", "claude", []string{rule, "❯ /clear to save tokens", rule}, 23, 1, false, nil, true},
		{"claude draft /clear to save token without panic", "claude", []string{rule, "❯ /clear to save token", rule}, 22, 1, false, nil, true},
		{"claude draft new task? /clear to save tokens without panic", "claude", []string{rule, "❯ new task? /clear to save tokens", rule}, 33, 1, false, nil, true},
		{"claude draft new task? /clear to save token without panic", "claude", []string{rule, "❯ new task? /clear to save token", rule}, 32, 1, false, nil, true},
	} {
		if got := ComposerDraftFull(tc.engine, tc.lines, tc.x, tc.y, tc.cursorHidden, tc.dimRows); got != tc.want {
			t.Errorf("%s: ComposerDraftFull = %v, want %v", tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct {
		name  string
		lines []string
		x, y  int
	}{
		{"codex multi-line context window", []string{"› why does the", "  context window overflow"}, 25, 1},
		{"codex multi-line percent used", []string{"› why is memory", "  90% used right now"}, 20, 1},
	} {
		if !ComposerInBox("codex", tc.lines, tc.x, tc.y) {
			t.Errorf("%s: ComposerInBox = false, want true", tc.name)
		}
	}
	if !PromptEmptyCursor("claude", []string{rule, "❯ Try \"ghost\"", rule}, 2, 1) {
		t.Fatal("PromptEmptyCursor rejected empty caret col=2")
	}
	if PromptEmptyCursor("claude", []string{rule, "❯ real", rule}, 6, 1) {
		t.Fatal("PromptEmptyCursor accepted caret past col+2")
	}
}

func TestR30ComposerNewHelpersZeroAllocs(t *testing.T) {
	lines := make([]string, 80)
	cjk := strings.Repeat("中文日志输出状态检查提示内容", 5)
	for i := range lines {
		lines[i] = cjk
	}
	lines[75] = strings.Repeat("─", 80)
	lines[76] = "❯ 尝试运行测试"
	lines[77] = strings.Repeat("─", 80)
	lines[78] = "  ⏵⏵ auto mode on"

	codexLines := make([]string, 80)
	copy(codexLines, lines)
	codexLines[75] = ""
	codexLines[76] = "› Ask Codex anything"
	codexLines[77] = ""
	codexLines[78] = "  ? for shortcuts"

	codexNewFooterLines := make([]string, 80)
	copy(codexNewFooterLines, codexLines)
	codexNewFooterLines[78] = "  GPT-6.2-Sol max · 475K window · Context 51% used · 718K used · Standard ·"

	codexCustomFooterLines := make([]string, 80)
	copy(codexCustomFooterLines, codexLines)
	codexCustomFooterLines[78] = "  acme-model · 475K window · Context 51% used · 718K used"

	claudeClearHintLines := make([]string, 80)
	copy(claudeClearHintLines, lines)
	claudeClearHintLines[76] = "❯ new task? /clear to save 831.3k tokens"

	claudeAcceptHintLines := make([]string, 80)
	copy(claudeAcceptHintLines, lines)
	claudeAcceptHintLines[76] = "❯ Run go test ./...      tab to accept · ↵ send"

	promptless := make([]string, 80)
	copy(promptless, lines)
	promptless[76] = "● Done. Do you want to run tests?"

	dim := []int{76}
	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"HasPromptRow", func() { _ = HasPromptRow("claude", lines) }},
		{"DialogShown(promptless)", func() { _ = DialogShown("claude", promptless) }},
		{"ClaudeInputBoxEmptyWithDim", func() { _ = ClaudeInputBoxEmptyWithDim(lines, dim) }},
		{"ClaudeInputBoxEmptyWithDim(clearHint,nilDim)", func() { _ = ClaudeInputBoxEmptyWithDim(claudeClearHintLines, nil) }},
		{"CodexInputBoxEmptyWithDim", func() { _ = CodexInputBoxEmptyWithDim(codexLines, dim) }},
		{"CodexInputBoxEmptyWithDim(newFooter)", func() { _ = CodexInputBoxEmptyWithDim(codexNewFooterLines, nil) }},
		{"CodexInputBoxEmptyWithDim(customFooter)", func() { _ = CodexInputBoxEmptyWithDim(codexCustomFooterLines, nil) }},
		{"SuggestionBoxIdleWithoutDim(claude,cursor)", func() { _ = SuggestionBoxIdleWithoutDim("claude", lines, 2, 76) }},
		{"SuggestionBoxIdleWithoutDim(claude,acceptHint)", func() { _ = SuggestionBoxIdleWithoutDim("claude", claudeAcceptHintLines, 0, 78) }},
		{"SuggestionBoxIdleWithoutDim(codex,newFooter)", func() { _ = SuggestionBoxIdleWithoutDim("codex", codexNewFooterLines, 2, 76) }},
		{"ComposerDraftFull", func() { _ = ComposerDraftFull("claude", lines, 2, 76, false, dim) }},
		{"PromptEmptyCursor", func() { _ = PromptEmptyCursor("claude", lines, 2, 76) }},
	} {
		if allocs := testing.AllocsPerRun(50, tc.fn); allocs != 0 {
			t.Errorf("%s allocs = %v, want 0", tc.name, allocs)
		}
	}
}

func TestCodexResumeArgs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		argv []string
		want []string
	}{
		{"direct resume id", []string{"codex", "resume", "0195c123-4567-7890-abcd-ef0123456789"}, []string{"0195c123-4567-7890-abcd-ef0123456789"}},
		{"flags before and after resume", []string{"codex", "-m", "gpt-5.4", "-c", "a=b", "--profile=work", "resume", "--cd", "/tmp", "sess_abc-1", "extra prompt"}, []string{"sess_abc-1"}},
		{"node wrapper", []string{"node", "/usr/local/bin/codex.js", "-s", "workspace-write", "resume", "thread-42"}, []string{"thread-42"}},
		{"resume with --last rejected", []string{"codex", "resume", "--last"}, nil},
		{"resume with --last and prompt rejected", []string{"codex", "resume", "--last", "fix_it"}, nil},
		{"resume with path rejected", []string{"codex", "resume", "/tmp/rollout.jsonl"}, nil},
		{"resume with no id", []string{"codex", "resume"}, nil},
		{"non-resume subcommand", []string{"codex", "exec", "resume", "thread-42"}, nil},
		{"flag -- before resume", []string{"codex", "--", "resume", "thread-42"}, nil},
	} {
		got := codexResumeArgs(tc.argv)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: codexResumeArgs(%q) = %q, want %q", tc.name, tc.argv, got, tc.want)
		}
	}
}

func TestBindManualSessionProbeAndCodexArgvFallback(t *testing.T) {
	cwd := t.TempDir()
	codexHome := filepath.Join(t.TempDir(), ".codex")
	sid := "0195c123-4567-7890-abcd-ef0123456789"
	sessionDir := filepath.Join(codexHome, "sessions", "2026", "12", "08")
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(sessionDir, "rollout-2026-12-08T00-00-00-"+sid+".jsonl")
	metaLine := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q}}`+"\n", sid, cwd)
	if err := os.WriteFile(rollout, []byte(metaLine), 0o600); err != nil {
		t.Fatal(err)
	}
	// Spawn a real child with CODEX_HOME in its kernel process environment so
	// procid.Env (which reads /proc/<pid>/environ) observes CODEX_HOME.
	cmd := exec.Command("/bin/sh", "-c", "sleep 30")
	cmd.Env = append(os.Environ(), "CODEX_HOME="+codexHome)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	childPID := cmd.Process.Pid
	childStart := procid.Start(childPID)
	origObserve := observeProcessFDs
	t.Cleanup(func() { observeProcessFDs = origObserve })

	// 1. Degraded FD probe (fdsOK=false, valid cwd) with `codex resume <id>` binds via argv-session!
	observeProcessFDs = func(pid int) (string, string, []string, bool, bool) {
		return childStart, cwd, nil, false, true
	}
	procResume := ForegroundProcess{
		PID:   childPID,
		Start: childStart,
		CWD:   cwd,
		Argv:  []string{"codex", "-m", "gpt-5.4", "resume", sid},
	}
	ms, ok, degraded := BindManualSessionProbe("codex", []ForegroundProcess{procResume})
	if !ok || degraded || ms.ID != sid || ms.Transcript != rollout || ms.Binding != "argv-session" {
		t.Fatalf("codex resume argv fallback = (%+v, ok=%v, degraded=%v), want id=%s binding=argv-session", ms, ok, degraded, sid)
	}

	// 2. Degraded FD probe without resume argv returns ok=false, probeDegraded=true.
	procPlain := ForegroundProcess{
		PID:   childPID,
		Start: childStart,
		CWD:   cwd,
		Argv:  []string{"codex"},
	}
	ms, ok, degraded = BindManualSessionProbe("codex", []ForegroundProcess{procPlain})
	if ok || !degraded {
		t.Fatalf("degraded probe without argv = (%+v, ok=%v, degraded=%v), want ok=false degraded=true", ms, ok, degraded)
	}

	// 3. Clean FD probe (fdsOK=true, no matching .jsonl) returns ok=false, probeDegraded=false.
	observeProcessFDs = func(pid int) (string, string, []string, bool, bool) {
		return childStart, cwd, []string{"/dev/pts/0"}, true, true
	}
	ms, ok, degraded = BindManualSessionProbe("codex", []ForegroundProcess{procPlain})
	if ok || degraded {
		t.Fatalf("clean probe without fd = (%+v, ok=%v, degraded=%v), want ok=false degraded=false", ms, ok, degraded)
	}
}

func TestCompactedHookLogPreservesIdlePromptAt(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := model.Manifest{
		ID:            store.NewID(),
		Version:       1,
		Created:       time.Now().UTC(),
		RootSessionID: "root",
		Profile:       model.Profile{Name: "Claude", Engine: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	dir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	idleAt := base.Add(10 * time.Second)
	events := []HookEvent{
		{Received: base, Event: "UserPromptSubmit", SessionID: "root"},
		{Received: idleAt, Event: "Notification", SessionID: "root", NotificationType: "idle_prompt"},
		// A later UserPromptSubmit folds earlier root events out of h.tail in compactOnly mode.
		{Received: base.Add(20 * time.Second), Event: "UserPromptSubmit", SessionID: "root"},
		{Received: base.Add(30 * time.Second), Event: "Stop", SessionID: "root"},
	}
	var buf strings.Builder
	for _, ev := range events {
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(buf.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	hl := &hookLog{compactOnly: true}
	snap := model.Snapshot{Agents: []model.Agent{{ID: "root", Kind: "claude", Status: model.Active, StatusAt: base}}}
	readHooksWith(m, &snap, hl, map[string]map[string]bool{})
	if !snap.IdlePromptAt.Equal(idleAt) {
		t.Fatalf("compacted hookLog IdlePromptAt = %v, want %v", snap.IdlePromptAt, idleAt)
	}
}
