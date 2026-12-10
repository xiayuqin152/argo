package review

import (
	"fmt"
	"path/filepath"
	"strings"

	"loom/internal/redact"
)

// Send modes (v1.12).
const (
	SendAsk = "ask" // 问 Agent: File/Lines/Code/Question + how to answer
	SendFix = "fix" // 让 Agent 改: File/Lines/Comment groups (v1.11 format)
)

// DefaultFixInstruction is v1.11's default instruction for a batch of
// review comments.
const DefaultFixInstruction = "请按这些评审意见修改，改完告诉我"

// maxCodeLines is where the Code: block is cut (v1.12).
const maxCodeLines = 80

func linesLabel(n Note) string {
	l := fmt.Sprintf("%d", n.StartLine)
	if n.EndLine > n.StartLine {
		l = fmt.Sprintf("%d-%d", n.StartLine, n.EndLine)
	}
	if n.Side == SideOld {
		l += " (旧版本)"
	}
	return l
}

// lastQuestion is the latest user message, the question to ask.
func lastQuestion(n Note) string {
	for i := len(n.Messages) - 1; i >= 0; i-- {
		if n.Messages[i].Author == AuthorUser {
			return n.Messages[i].Body
		}
	}
	return n.Messages[0].Body
}

func replyHint(id string) string {
	return fmt.Sprintf("请用 `argo review reply %s --body <回答>`（长文本用 --body-file）把回答写回这条评论。", id)
}

// AskText is the 问 Agent message for one thread. Paths are absolute so
// any terminal's Agent can open them.
func AskText(n Note) string {
	var b strings.Builder
	fmt.Fprintf(&b, "File: %s\n", filepath.Join(n.Repo, n.Path))
	fmt.Fprintf(&b, "Lines: %s\n", linesLabel(n))
	if code := n.Anchor.Selected; code != "" {
		lines := strings.Split(redact.Text(code), "\n")
		cut := ""
		if len(lines) > maxCodeLines {
			cut = fmt.Sprintf("\n…（已截断，共 %d 行，只附前 %d 行）", len(lines), maxCodeLines)
			lines = lines[:maxCodeLines]
		}
		fmt.Fprintf(&b, "Code:\n```\n%s\n```%s\n", strings.Join(lines, "\n"), cut)
	}
	if len(n.Messages) > 1 {
		b.WriteString("Thread:\n")
		for _, m := range n.Messages[:len(n.Messages)-1] {
			fmt.Fprintf(&b, "- %s: %s\n", m.Author, oneLine(m.Body, 400))
		}
	}
	fmt.Fprintf(&b, "Question: %s\n", lastQuestion(n))
	b.WriteString(replyHint(n.ID))
	return redact.Text(b.String())
}

// FixText is the 让 Agent 改 message for several threads (v1.11 format),
// with the MR link when they belong to one.
func FixText(notes []Note, instruction string) string {
	if strings.TrimSpace(instruction) == "" {
		instruction = DefaultFixInstruction
	}
	var b strings.Builder
	b.WriteString(instruction + "\n")
	mr := ""
	for _, n := range notes {
		if n.MR != nil && n.MR.URL != "" {
			mr = n.MR.URL
		}
	}
	if mr != "" {
		fmt.Fprintf(&b, "MR: %s\n", mr)
	}
	for _, n := range notes {
		fmt.Fprintf(&b, "\nFile: %s\nLines: %s\nComment: %s\n", filepath.Join(n.Repo, n.Path), linesLabel(n), lastQuestion(n))
		fmt.Fprintf(&b, "（改完用 `argo review reply %s --body <说明>` 回复这条评论）\n", n.ID)
	}
	return redact.Text(b.String())
}

// ReadOnlyPrefix starts the prompt of a 「新开一个只读解答」 task.
const ReadOnlyPrefix = "这是一个只读解答任务：只阅读代码回答问题，不要修改、创建或删除任何文件，不要执行会改动仓库的命令。\n\n"

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(redact.Text(s)), " ")
	return clip(s, n)
}
