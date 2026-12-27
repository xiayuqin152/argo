package providers

import (
	"fmt"
	"os"
	"strings"

	"loom/internal/agent/model"
)

// FT56-05: one member's work handed to another member as a reference (most
// often a loser's tests to the winner). The source is the member's branch
// against the race's base commit: branches are kept by a pick, so the
// reference outlives the loser's worktree. Nothing is merged; the text goes
// through the ordinary task send path.

// raceShareMax is the largest diff pasted into the message (bytes). A larger
// one is replaced by the branch, the file list and the command to read it,
// so a reference never floods the receiver's context or is cut mid-line.
var raceShareMax = 64 << 10

// RaceShareText is the reference message and what it covers.
type RaceShareText struct {
	Head  string   `json:"head"` // the source branch commit the text was built from
	Text  string   `json:"text"`
	Files []string `json:"files"`
	Bytes int      `json:"bytes"` // size of the matching diff
	Full  bool     `json:"full"`  // the diff itself is in Text
}

// raceSharePathspecs turns the user's patterns (comma or space separated)
// into git pathspecs. A pattern with * or ? is a git glob (* also crosses
// directories, so *_test.go matches everywhere); anything else is a literal
// path, so a name like x[1].go is not read as a character class.
func raceSharePathspecs(patterns string) ([]string, error) {
	var out []string
	for _, p := range strings.FieldsFunc(patterns, func(r rune) bool { return r == ',' || r == '，' || r == ' ' || r == '\t' || r == '\n' }) {
		if strings.HasPrefix(p, ":") || strings.HasPrefix(p, "-") {
			return nil, raceInvalid("路径范围不能以 : 或 - 开头：%q", model.Clip(p, 80))
		}
		if strings.ContainsAny(p, "*?") {
			out = append(out, p)
		} else {
			out = append(out, ":(literal)"+p)
		}
	}
	return out, nil
}

// RaceShare builds the reference from member from for member to.
func RaceShare(id, from, to, patterns string) (RaceShareText, error) {
	rec, err := LoadRace(id)
	if err != nil {
		return RaceShareText{}, err
	}
	src, ok := rec.member(from)
	if !ok {
		return RaceShareText{}, raceInvalid("同题比较 %s 没有成员 %q", id, from)
	}
	if _, ok := rec.member(to); !ok {
		return RaceShareText{}, raceInvalid("同题比较 %s 没有成员 %q", id, to)
	}
	if from == to {
		return RaceShareText{}, raceInvalid("不能把成员 %s 的改动发给它自己", from)
	}
	specs, err := raceSharePathspecs(patterns)
	if err != nil {
		return RaceShareText{}, err
	}
	head, err := gitTrim(rec.Repo, "rev-parse", "--verify", "--quiet", "--end-of-options", "refs/heads/"+src.Branch+"^{commit}")
	if err != nil || head == "" {
		return RaceShareText{}, raceConflict("成员 %s 的分支 %s 不存在了", from, src.Branch)
	}
	rng := rec.BaseCommit + ".." + head
	args := append([]string{rng, "--"}, specs...)
	names, err := gitText(rec.Repo, append([]string{"diff", "--no-color", "--no-ext-diff", "--no-renames", "--name-only", "-z"}, args...)...)
	if err != nil {
		return RaceShareText{}, fmt.Errorf("读取成员 %s 的分支 %s 失败：%v", from, src.Branch, err)
	}
	out := RaceShareText{Head: head, Files: []string{}}
	for _, n := range strings.Split(names, "\x00") {
		if n != "" {
			out.Files = append(out.Files, n)
		}
	}
	diff := ""
	if len(out.Files) > 0 {
		if diff, err = gitText(rec.Repo, append([]string{"diff", "--no-color", "--no-ext-diff", "--no-renames"}, args...)...); err != nil {
			return RaceShareText{}, fmt.Errorf("读取成员 %s 的分支 %s 失败：%v", from, src.Branch, err)
		}
	}
	out.Bytes = len(diff)
	out.Full = len(out.Files) > 0 && len(diff) <= raceShareMax
	scope := "全部改动"
	if strings.TrimSpace(patterns) != "" {
		scope = "只含路径 " + strings.TrimSpace(patterns)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "这是同题对比 %s 里成员 %s（%s）的改动，只作参考：按需取用适合你这版的部分，不要整段照搬，也不要合并它的分支。\n", rec.ID, src.Name, src.CLI)
	fmt.Fprintf(&b, "分支 %s，相对共同 base %s；%s，共 %d 个文件", src.Branch, rec.BaseCommit[:min(8, len(rec.BaseCommit))], scope, len(out.Files))
	if n := raceUncommitted(src.Path); n > 0 {
		fmt.Fprintf(&b, "（它的工作树里还有 %d 个未提交的文件，不在这里）", n)
	}
	b.WriteString("：\n")
	for _, f := range out.Files {
		b.WriteString("- " + f + "\n")
	}
	cmd := "git diff " + rec.BaseCommit + ".." + src.Branch
	if len(specs) > 0 {
		cmd += " -- " + strings.Join(quoteSpecs(specs), " ")
	}
	switch {
	case len(out.Files) == 0:
		b.WriteString("（这个范围里它没有改动。）\n")
	case out.Full:
		b.WriteString("\n```diff\n" + strings.TrimRight(diff, "\n") + "\n```\n")
	default:
		fmt.Fprintf(&b, "\n改动较大（%d KiB），没有贴出 diff；需要时在仓库里看：%s\n", (len(diff)+1023)/1024, cmd)
	}
	out.Text = b.String()
	return out, nil
}

func quoteSpecs(specs []string) []string {
	out := make([]string, len(specs))
	for i, s := range specs {
		out[i] = "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	}
	return out
}

// raceUncommitted counts the files the member's worktree has not committed;
// 0 when the worktree is gone (a pick removed it, and a pick only removes a
// clean one).
func raceUncommitted(path string) int {
	if path == "" {
		return 0
	}
	if _, err := os.Stat(path); err != nil {
		return 0
	}
	out, err := gitText(path, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return 0
	}
	n := 0
	for _, l := range strings.Split(out, "\n") {
		if strings.TrimSpace(l) != "" {
			n++
		}
	}
	return n
}

// RaceShareSend sends the reference to member to with task send, on the
// target's latest execution (a member the user already continued is
// continued again, not forked from its first round). head is the source
// commit the user previewed: if the branch moved since, or the target is
// running, nothing is sent and the refusal says why.
func RaceShareSend(id, from, to, patterns, head, executable string) (TaskMeta, error) {
	share, err := RaceShare(id, from, to, patterns)
	if err != nil {
		return TaskMeta{}, err
	}
	if share.Head != head {
		return TaskMeta{}, raceConflict("成员 %s 的分支在预览之后又有了新提交；请重新预览再发送", from)
	}
	if len(share.Files) == 0 {
		return TaskMeta{}, raceInvalid("这个范围里成员 %s 没有改动，没有可发送的内容", from)
	}
	rec, err := LoadRace(id)
	if err != nil {
		return TaskMeta{}, err
	}
	dst, _ := rec.member(to)
	// A member continued with --again stays in the same task family without a
	// Prev link, so the latest round must be resolved through family semantics.
	last, err := ResolveTaskRef(TaskRef{Family: dst.Task})
	if err != nil {
		return TaskMeta{}, err
	}
	if fresh, err := RefreshTask(last.ID); err == nil {
		last = fresh
	}
	if !last.Ended() {
		return TaskMeta{}, raceConflict("成员 %s 还在运行（任务 %s，%s）；等它结束再发送", to, last.ID, last.Status)
	}
	return SendTask(last.ID, share.Text, executable)
}
