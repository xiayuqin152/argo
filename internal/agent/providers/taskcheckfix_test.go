package providers

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// FT115-02: the text 「让它按复核结果接着修」 proposes is fixed: the command,
// how it ended and the last 40 lines of Argo's own check.log (never a path
// from the record), cleaned; a check that did not fail has nothing to send.
func TestCheckFixText(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	code := 3
	write := func(id string, check *TaskCheck, log string) {
		t.Helper()
		writeTaskFixture(t, TaskMeta{ID: id, CLI: "claude", Engine: "claude", Status: TaskDone, Outcome: OutcomeReportedDone, Workdir: "/w", Created: time.Now(), Check: check}, "p")
		path, _ := TaskFile(id, "check.log")
		if err := os.WriteFile(path, []byte(log), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var log strings.Builder
	for i := 1; i <= 50; i++ {
		fmt.Fprintf(&log, "line %d\n", i)
	}
	log.WriteString("FAIL\tloom/x \x1b[31m红\x1b[0m\n")
	write("failed", &TaskCheck{Command: "go test ./x", State: CheckStateFailed, ExitCode: &code, Log: "/etc/hostname"}, log.String())
	got, err := CheckFixText("failed")
	want := "Argo 在你的目录里跑了 `go test ./x`，退出码 3，最后 40 行如下：\n```\n"
	if err != nil || !strings.HasPrefix(got, want) || !strings.HasSuffix(got, "```\n请修到这条命令通过再汇报。") {
		t.Fatalf("text %q %v", got, err)
	}
	if !strings.Contains(got, "\nline 12\n") || strings.Contains(got, "line 11\n") || !strings.Contains(got, "FAIL\tloom/x 红\n") || strings.Contains(got, "\x1b") {
		t.Fatalf("tail: %q", got)
	}
	if host, _ := os.ReadFile("/etc/hostname"); len(host) > 0 && strings.Contains(got, strings.TrimSpace(string(host))) {
		t.Fatal("read the log path from the record")
	}

	// A log longer than the read window, cut inside a multibyte character:
	// the partial first line is dropped, the rest is valid UTF-8.
	big := strings.Repeat("中", 30000) + "\n尾行\n" // 90 KB, the 64 KiB window starts mid-rune
	write("big", &TaskCheck{Command: "make `x`", State: CheckStateTimedOut, Log: ""}, big)
	got, err = CheckFixText("big")
	if err != nil || !utf8.ValidString(got) || strings.Contains(got, "�") || !strings.Contains(got, "跑了 `` make `x` ``，超时没有跑完，最后 1 行如下：\n```\n尾行\n```") {
		t.Fatalf("cut window: %q %v", clipRunes(got, 200), err)
	}

	write("empty", &TaskCheck{Command: "true", State: CheckStateFailed, ExitCode: &code}, "")
	if got, err := CheckFixText("empty"); err != nil || !strings.Contains(got, "退出码 3，没有输出。\n请修到") {
		t.Fatalf("empty log: %q %v", got, err)
	}
	write("passed", &TaskCheck{Command: "true", State: CheckStatePassed}, "ok\n")
	write("none", nil, "")
	for _, id := range []string{"passed", "none"} {
		if _, err := CheckFixText(id); err == nil {
			t.Fatalf("%s: a check that did not fail produced a text", id)
		}
	}
}
