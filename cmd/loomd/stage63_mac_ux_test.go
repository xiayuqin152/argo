package main

import (
	"errors"
	"strings"
	"testing"

	"loom/internal/argocli"
	"loom/internal/control"
)

func TestEnrichMacRunErrorGuidesSingleQuotedCommandWithSpaces(t *testing.T) {
	t.Parallel()
	rawUsage := &control.Error{Msg: "请使用 Mac 工具名称或绝对路径", Code: control.CodeUsage}
	got := enrichMacRunError(`python3 -c "open('/tmp/demo')"`, rawUsage)
	var ce *control.Error
	if !errors.As(got, &ce) || ce.Code != control.CodeUsage {
		t.Fatalf("control error code lost: %T %v", got, got)
	}
	if !strings.Contains(ce.Msg, "请使用 Mac 工具名称或绝对路径") || !strings.Contains(ce.Msg, "不经过 shell") {
		t.Fatalf("expected split-args hint, got %q", ce.Msg)
	}
	// Idempotent when Mac host already attached the hint.
	again := enrichMacRunError(`python3 -c "open('/tmp/demo')"`, got)
	if again.Error() != got.Error() {
		t.Fatalf("duplicate hint attached: %q", again.Error())
	}

	// Absolute Mac app executable paths legitimately contain spaces and must stay untouched.
	absErr := &control.Error{Msg: "找不到可执行的 Mac 工具：/Applications/My App.app/Contents/MacOS/My App", Code: 1}
	if unchanged := enrichMacRunError("/Applications/My App.app/Contents/MacOS/My App", absErr); unchanged.Error() != absErr.Error() {
		t.Fatalf("absolute path with space should not get split hint: %q", unchanged.Error())
	}

	// Ordinary tool names without whitespace stay untouched.
	plainErr := &control.Error{Msg: "请使用 Mac 工具名称或绝对路径", Code: control.CodeUsage}
	if unchanged := enrichMacRunError("./python3", plainErr); unchanged.Error() != plainErr.Error() {
		t.Fatalf("relative path without space should not get split hint: %q", unchanged.Error())
	}
}

func TestEnrichMacFSErrorDetectsLinuxExpandedTildePath(t *testing.T) {
	t.Parallel()
	notFound := &control.Error{Msg: "不存在：/srv/home/tester/.codex", Code: 1}
	got := enrichMacFSErrorForOS("linux", []string{"/home/tester", "/srv/home/tester"}, "fs.ls", "/srv/home/tester/.codex", notFound)
	var ce *control.Error
	if !errors.As(got, &ce) || ce.Code != 1 {
		t.Fatalf("control error code lost: %T %v", got, got)
	}
	if !strings.Contains(ce.Msg, "不存在：/srv/home/tester/.codex") || !strings.Contains(ce.Msg, "展开为本地路径") {
		t.Fatalf("expected tilde expansion hint, got %q", ce.Msg)
	}

	// Genuine macOS /Users/... paths or darwin callers never attach the Linux shell hint.
	macPathErr := &control.Error{Msg: "不存在：/Users/tester/.codex", Code: 1}
	if unchanged := enrichMacFSErrorForOS("linux", []string{"/home/tester"}, "fs.ls", "/Users/tester/.codex", macPathErr); unchanged.Error() != macPathErr.Error() {
		t.Fatalf("/Users path should stay untouched: %q", unchanged.Error())
	}
	if unchanged := enrichMacFSErrorForOS("darwin", []string{"/home/tester"}, "fs.ls", "/home/tester/.codex", notFound); unchanged.Error() != notFound.Error() {
		t.Fatalf("darwin caller should stay untouched: %q", unchanged.Error())
	}
}

func TestStage63BrowserStepFlagsAliasesAndUnknownFlagGuard(t *testing.T) {
	t.Parallel()
	// snapshot --limit alias maps to max.
	st, err := parseBrowserStep([]string{"snapshot", "--limit", "80"})
	if err != nil {
		t.Fatalf("snapshot --limit: %v", err)
	}
	if !strings.Contains(string(st.params.Args), `"max":80`) {
		t.Fatalf("snapshot --limit args = %s, want max:80", st.params.Args)
	}

	// screenshot -o / --out sets shot path; empty -o "" or conflict with positional is rejected; unknown flag before "--" is rejected!
	shotStep, err := parseBrowserStep([]string{"screenshot", "-o", "/tmp/demo-shot.png"})
	if err != nil || shotStep.shot != "/tmp/demo-shot.png" {
		t.Fatalf("screenshot -o = %+v, %v", shotStep, err)
	}
	if _, err := parseBrowserStep([]string{"screenshot", "-o", "", "/tmp/a.png"}); err == nil || !strings.Contains(err.Error(), "不能同时使用") {
		t.Fatalf("screenshot -o '' /tmp/a.png missed conflict: %v", err)
	}
	if _, err := parseBrowserStep([]string{"screenshot", "-o", ""}); err == nil || !strings.Contains(err.Error(), "不能为空") {
		t.Fatalf("screenshot -o '' missed empty path check: %v", err)
	}
	if _, err := parseBrowserStep([]string{"screenshot", "--badflag"}); err == nil || !strings.Contains(err.Error(), "不支持参数") {
		t.Fatalf("screenshot --badflag was not rejected as unknown flag: %v", err)
	}

	// Negative numeric delta on scroll (scroll 0 -400) must still parse cleanly!
	if _, err := parseBrowserStep([]string{"scroll", "0", "-400"}); err != nil {
		t.Fatalf("scroll 0 -400 broke: %v", err)
	}

	// Synonym hint on unknown verb "key".
	if _, err := parseBrowserStep([]string{"key", "Enter"}); err == nil || !strings.Contains(err.Error(), "press") {
		t.Fatalf("browser key hint = %v, want press guidance", err)
	}
}

func TestStage63SuggestBlocksDangerousShortFalseMatchesAndNestedHelpWorks(t *testing.T) {
	t.Parallel()
	if got := argocli.Suggest("show", nativeSubcommandNames("task")); got != "" {
		t.Fatalf("Suggest(show) = %q, must not suggest destructive 'stop'", got)
	}
	if got := argocli.Suggest("lits", nativeSubcommandNames("task")); got != "list" {
		t.Fatalf("Suggest(lits) = %q, want list", got)
	}
	if err := taskCommand([]string{"show"}); err == nil || !strings.Contains(err.Error(), "status") {
		t.Fatalf("task show error = %v, want status alias suggestion", err)
	}
	if err := DeviceMain([]string{"bridge", "--help"}); err != nil {
		t.Fatalf("device bridge --help returned %v, want nil", err)
	}
	if err := MacMain([]string{"fs", "--help"}); err != nil {
		t.Fatalf("mac fs --help returned %v, want nil", err)
	}
	if code := uiMain([]string{"terminal", "--help"}, ioDiscard{}, ioDiscard{}); code != 0 {
		t.Fatalf("ui terminal --help exit = %d, want 0", code)
	}
}

type ioDiscard struct{}

func (ioDiscard) Write(p []byte) (int, error) { return len(p), nil }
