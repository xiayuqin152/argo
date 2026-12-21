package providers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"loom/internal/agent/model"
)

// handoffLimit bounds the diff stat a handoff carries; promptLimit and
// reportLimit bound the original task text and an inlined report file. The
// next CLI may not be allowed to read Argo's state directory (a Claude below
// full, Gemini), so what it needs is in the message itself (BG63-02).
const (
	handoffLimit = 4000
	promptLimit  = 200_000
	reportLimit  = 50_000
)

// clipRunes cuts s at n runes, saying how much was left out.
func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + fmt.Sprintf("\n…（共 %d 字，后面 %d 字没有附上）", len(r), len(r)-n)
}

// handoffPrompt is the first message of `task start --again <id> --handoff`
// (UT-11): another CLI takes over the family of orig in the same checkout.
// It names the original task file, the latest round's report, what is left
// and the worktree's changes so far. The family's latest round must have
// ended: two writers never share the checkout.
func handoffPrompt(orig TaskMeta) (string, error) {
	family := FamilyID(orig)
	tasks, err := ListTasks()
	if err != nil {
		return "", err
	}
	rounds := TaskFamilies(tasks)[family]
	last := rounds[len(rounds)-1]
	if !last.Ended() {
		return "", fmt.Errorf("任务 %s 的最新一轮 %s 还在 %s；结束（或 task stop）后再换 CLI 接手", family, last.ID, last.Status)
	}
	promptFile, err := TaskFile(family, "prompt.md")
	if err != nil {
		return "", fmt.Errorf("读取原任务书失败：%w", err)
	}
	original, err := os.ReadFile(promptFile)
	if err != nil {
		return "", fmt.Errorf("读取原任务书失败：%w", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "这是一次换 CLI 接手：%s 在这个目录上做了 %d 轮（最新一轮 %s，%s / %s），现在由你接着做完。\n", last.CLI, len(rounds), last.ID, last.Status, last.Outcome)
	fmt.Fprintf(&b, "\n原任务书（任务目标和验收以它为准）：\n<<<任务书\n%s\n任务书>>>\n", clipRunes(strings.TrimSpace(string(original)), promptLimit))
	if r := last.Report; r != nil {
		fmt.Fprintf(&b, "\n上一轮汇报（%s）：%s\n", r.Status, model.Clean(r.Summary))
		for _, x := range r.Blockers {
			b.WriteString("- 受阻：" + model.Clean(x) + "\n")
		}
		for _, x := range r.Assumptions {
			b.WriteString("- 假设：" + model.Clean(x) + "\n")
		}
		for _, v := range r.Verified {
			if !v.OK {
				b.WriteString("- 未通过的验证：" + model.Clean(v.Cmd) + "\n")
			}
		}
	} else {
		fmt.Fprintf(&b, "\n上一轮没有完整汇报（%s）。\n", firstNonEmpty(model.Clean(last.ReportError), model.Clean(last.Error), last.Outcome))
	}
	b.WriteString(handoffReport(last, rounds))
	if last.Worktree != nil {
		d, err := DiffTask(last.ID, "stat")
		if err != nil {
			return "", fmt.Errorf("读取工作树改动失败：%w", err)
		}
		stat := strings.TrimSpace(strings.Join([]string{d.Committed, d.Staged, d.Unstaged}, "\n"))
		if len(d.Untracked) > 0 {
			stat += "\n未跟踪：" + strings.Join(d.Untracked, "、")
		}
		if len([]rune(stat)) > handoffLimit {
			stat = string([]rune(stat)[:handoffLimit]) + "\n…（更多见 git diff --stat " + d.BaseCommit + "）"
		}
		fmt.Fprintf(&b, "\n工作树 %s（分支 %s，base %s，%d 个提交）目前的改动：\n%s\n", d.Path, d.Branch, d.Base, len(d.Commits), firstNonEmpty(strings.TrimSpace(stat), "（没有改动）"))
	}
	b.WriteString("\n先核对工作树现状（git status、git log）再继续：已完成的不要重做，上一位的未完成项和未通过的验证先处理。\n")
	return b.String(), nil
}

// handoffReport is the handoff's line about the latest round's report file.
// report_file is written by the worker, so loomd reads it only when it
// resolves (symlinks included) inside one of the family's own task
// directories, which the next CLI may not reach (BG74-01). Any other path is
// named, never read: an absolute reference grants no access
// (taskprotocol.go validateTaskPath), and inlining it would hand a file such
// as ~/.ssh/id_* to another CLI.
func handoffReport(last TaskMeta, rounds []TaskMeta) string {
	path := ReportPath(last)
	if path == "" {
		return ""
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		for _, r := range rounds {
			dir, err := taskDir(r.ID)
			if err != nil {
				continue
			}
			if realDir, err := filepath.EvalSymlinks(dir); err == nil && within(realDir, real) {
				text, err := os.ReadFile(real)
				if err != nil {
					return fmt.Sprintf("上一位 worker 的报告文件 %s 读不了（%v），没有附上。\n", filepath.Base(path), err)
				}
				return fmt.Sprintf("上一位 worker 的报告文件（%s，原文附在下面）：\n<<<报告\n%s\n报告>>>\n", filepath.Base(path), clipRunes(strings.TrimSpace(string(text)), reportLimit))
			}
		}
	}
	return "上一位 worker 的报告文件：" + path + "（Argo 没有读取它的内容）\n"
}
