package providers

import (
	"fmt"
	"os"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/control"
)

// FT115-02: when Argo's check of a task failed, 「让它按复核结果接着修」 on
// the card proposes one fixed message for `task send`: the command, how it
// ended and the end of the check log. The user previews and edits it before
// it is sent; nothing here sends anything.

const (
	checkFixLines   = 40
	checkFixWindow  = 64 << 10 // bytes read from the end of check.log
	checkFixLineMax = 400      // runes per line
)

// CheckFixText is that message for task id. Only a failed or timed-out check
// has one. The log is always the task's own check.log, never a path read
// from the record.
func CheckFixText(id string) (string, error) {
	t, err := ReadTask(id)
	if err != nil {
		return "", err
	}
	c := t.Check
	if c == nil || (c.State != checkFailed && c.State != checkTimedOut) {
		return "", &control.Error{Msg: "这个任务的 Argo 复核没有失败，没有可以交回的结果", Code: control.CodeUsage}
	}
	path, err := TaskFile(t.ID, "check.log")
	if err != nil {
		return "", err
	}
	ended := "超时没有跑完"
	if c.State == checkFailed && c.ExitCode != nil {
		ended = fmt.Sprintf("退出码 %d", *c.ExitCode)
	} else if c.State == checkFailed {
		ended = "失败"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Argo 在你的目录里跑了 %s，%s，", inlineCode(c.Command), ended)
	if lines := checkFixTail(path); len(lines) == 0 {
		b.WriteString("没有输出。\n")
	} else {
		fmt.Fprintf(&b, "最后 %d 行如下：\n```\n%s\n```\n", len(lines), strings.Join(lines, "\n"))
	}
	b.WriteString("请修到这条命令通过再汇报。")
	return b.String(), nil
}

// checkFixTail is the last checkFixLines lines of the log, terminal controls
// removed. When the read window starts inside the file, its first line is
// partial (possibly mid-character) and is dropped.
func checkFixTail(path string) []string {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	text := string(readTaskTail(path, checkFixWindow))
	if info.Size() > checkFixWindow {
		if _, rest, ok := strings.Cut(text, "\n"); ok {
			text = rest
		} else {
			text = ""
		}
	}
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if len(lines) > checkFixLines {
		lines = lines[len(lines)-checkFixLines:]
	}
	for i, l := range lines {
		lines[i] = clipRunes(model.Clean(strings.TrimRight(l, "\r")), checkFixLineMax)
	}
	return lines
}

// inlineCode is s as Markdown inline code; a backtick inside widens the fence.
func inlineCode(s string) string {
	if !strings.Contains(s, "`") {
		return "`" + s + "`"
	}
	return "`` " + s + " ``"
}
