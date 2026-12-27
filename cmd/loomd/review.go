package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"loom/internal/control"
	"loom/internal/review"
)

const reviewHelp = `argo review — open Argo's review view and work with review comments

  argo review [open] [--repo PATH] [--base REF] [--head REF] [--mode merge-base|direct] [--title T]
      With no refs or mode, review uncommitted changes. Use --base to review
      the current branch against REF, or --head to compare two refs.
      Without --base, --head uses the default base for this checkout.
  argo review [open] --mr <link|group/repo!N> [--repo PATH] [--fetch] [--title T]
      Open an MR; --fetch fetches its commits when they are missing locally.
  argo review reply <id> --body TEXT | --body-file FILE(- for stdin)
      Write your answer back to a review comment.
  argo review list [--repo PATH] [--open]
      List the review comments of a repository (--open: not resolved).
  argo review comment [--mr M] [--repo PATH] --path FILE --line A[-B] [--side old|new] --body TEXT
      Add your review comment as a local draft; the user decides whether to
      send or publish it.

  argo review debate start|status|stop
      Adversarial review (对抗审阅): the author Agent and a read-only reviewer
      Agent argue over its changes, side by side in Argo. Run it from the
      Agent that wrote the changes; argo review debate --help has the options.

Exit status: 0 ok, 1 failed, 2 bad arguments, 3 Argo client not connected.
`

// reviewCommand is `loomd review`; errors carry control exit codes.
func reviewCommand(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help", "help":
			fmt.Print(reviewHelp)
			return nil
		case "open":
			return reviewOpen(args[1:])
		case "reply":
			return reviewReply(args[1:])
		case "list", "ls":
			return reviewList(args[1:])
		case "comment":
			return reviewComment(args[1:])
		case "debate":
			return argoReviewDebate(args[1:], os.Stdin, os.Stdout, os.Stderr)
		}
	}
	return reviewOpen(args)
}

func reviewUsageErr(format string, a ...any) error {
	return &control.Error{Msg: fmt.Sprintf(format, a...), Code: control.CodeUsage}
}

func flagSet(name string) *flag.FlagSet {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	return f
}

// cli-parse-exception: review keeps its own help text and usage mapping here.
func parseFlags(f *flag.FlagSet, args []string) error {
	if err := f.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return flag.ErrHelp
		}
		return reviewUsageErr("%v\n\n%s", err, reviewHelp)
	}
	return nil
}

func reviewCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 5*time.Minute)
}

func reviewOpen(args []string) error {
	f := flagSet("argo review")
	var p review.OpenParams
	f.StringVar(&p.Repo, "repo", "", "repository path (default: current directory)")
	f.StringVar(&p.MR, "mr", "", "MR link or group/repo!N")
	f.StringVar(&p.Base, "base", "", "base ref")
	f.StringVar(&p.Head, "head", "", "head ref")
	f.StringVar(&p.Mode, "mode", "", "merge-base or direct")
	f.StringVar(&p.Title, "title", "", "view title")
	f.BoolVar(&p.Fetch, "fetch", false, "fetch missing MR commits")
	if err := parseFlags(f, args); err != nil {
		return err
	}
	if f.NArg() > 0 {
		return reviewUsageErr("多余的参数 %q\n\n%s", f.Arg(0), reviewHelp)
	}
	if p.Mode != "" && p.Mode != review.ModeMergeBase && p.Mode != review.ModeDirect {
		return reviewUsageErr("--mode 只能是 merge-base 或 direct")
	}
	for _, ref := range []string{p.Base, p.Head} {
		if ref != "" && !review.ValidRef(ref) {
			return reviewUsageErr("引用 %q 不合法", ref)
		}
	}
	if p.MR != "" && (p.Base != "" || p.Head != "") {
		return reviewUsageErr("--mr 不能和 --base/--head 一起用")
	}
	p.CWD, _ = os.Getwd()
	ctx, cancel := reviewCtx()
	defer cancel()
	var res review.OpenResult
	if err := control.Call(ctx, review.MethodOpen, p, &res); err != nil {
		return err
	}
	fmt.Printf("已向 Argo 发送审阅请求：%s\n", firstNonEmptyStr(res.Repo, res.MR))
	if res.NeedFetch {
		fmt.Println("本地缺少 MR 的提交，请加 --fetch 重新运行以拉取。")
	}
	return nil
}

func readBody(body, file string) (string, error) {
	switch {
	case body != "" && file != "":
		return "", reviewUsageErr("--body 和 --body-file 只能用一个")
	case file == "-":
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		return string(b), err
	case file != "":
		b, err := os.ReadFile(file)
		return string(b), err
	}
	return body, nil
}

func reviewReply(args []string) error {
	f := flagSet("argo review reply")
	body := f.String("body", "", "answer (Markdown)")
	file := f.String("body-file", "", "read the answer from this file (- for stdin)")
	// The id may come before or after the flags.
	var id string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		id, args = args[0], args[1:]
	}
	if err := parseFlags(f, args); err != nil {
		return err
	}
	if id == "" && f.NArg() > 0 {
		id = f.Arg(0)
	} else if f.NArg() > 0 {
		return reviewUsageErr("多余的参数 %q", f.Arg(0))
	}
	if id == "" {
		return reviewUsageErr("用法：argo review reply <id> --body <回答>")
	}
	text, err := readBody(*body, *file)
	if err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" {
		return reviewUsageErr("回答不能为空（--body 或 --body-file）")
	}
	ctx, cancel := reviewCtx()
	defer cancel()
	var n review.Note
	if err := control.Call(ctx, review.MethodReply, review.ReplyParams{ID: id, Body: text}, &n); err != nil {
		return err
	}
	fmt.Printf("已回复讨论串 %s（%s:%d）\n", n.ID, n.Path, n.StartLine)
	return nil
}

func reviewList(args []string) error {
	f := flagSet("argo review list")
	var p review.ListParams
	f.StringVar(&p.Repo, "repo", "", "repository path (default: current directory)")
	f.BoolVar(&p.Open, "open", false, "only threads that are not resolved")
	if err := parseFlags(f, args); err != nil {
		return err
	}
	if f.NArg() > 0 {
		return reviewUsageErr("多余的参数 %q", f.Arg(0))
	}
	p.CWD, _ = os.Getwd()
	ctx, cancel := reviewCtx()
	defer cancel()
	var list []review.Note
	if err := control.Call(ctx, review.MethodList, p, &list); err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Println("没有评论")
		return nil
	}
	for _, n := range list {
		state := map[string]string{review.StatusPending: "待回答", review.StatusAnswered: "已回答", review.StatusResolved: "已解决"}[n.Status]
		if n.Outdated {
			state += "·已过时"
		}
		lines := strconv.Itoa(n.StartLine)
		if n.EndLine > n.StartLine {
			lines += "-" + strconv.Itoa(n.EndLine)
		}
		fmt.Printf("%s  %s  %s:%s\n", n.ID, state, n.Path, lines)
		for _, m := range n.Messages {
			fmt.Printf("    %s: %s\n", m.Author, strings.ReplaceAll(strings.TrimSpace(m.Body), "\n", "\n      "))
		}
	}
	return nil
}

// parseLines reads A or A-B.
func parseLines(s string) (int, int, error) {
	a, b, ok := strings.Cut(s, "-")
	start, err := strconv.Atoi(a)
	if err != nil || start < 1 {
		return 0, 0, reviewUsageErr("--line 必须是 A 或 A-B（正整数）")
	}
	end := start
	if ok {
		if end, err = strconv.Atoi(b); err != nil || end < start {
			return 0, 0, reviewUsageErr("--line 必须是 A 或 A-B（B ≥ A）")
		}
	}
	return start, end, nil
}

func reviewComment(args []string) error {
	f := flagSet("argo review comment")
	var p review.CommentParams
	f.StringVar(&p.MR, "mr", "", "MR link or group/repo!N")
	f.StringVar(&p.Repo, "repo", "", "repository path (default: current directory)")
	f.StringVar(&p.Path, "path", "", "file")
	line := f.String("line", "", "A or A-B")
	f.StringVar(&p.Side, "side", "new", "old or new")
	body := f.String("body", "", "comment")
	file := f.String("body-file", "", "read the comment from this file (- for stdin)")
	if err := parseFlags(f, args); err != nil {
		return err
	}
	if f.NArg() > 0 {
		return reviewUsageErr("多余的参数 %q", f.Arg(0))
	}
	if p.Path == "" || *line == "" {
		return reviewUsageErr("需要 --path 和 --line\n\n%s", reviewHelp)
	}
	var err error
	if p.StartLine, p.EndLine, err = parseLines(*line); err != nil {
		return err
	}
	if p.Body, err = readBody(*body, *file); err != nil {
		return err
	}
	if strings.TrimSpace(p.Body) == "" {
		return reviewUsageErr("评论不能为空（--body 或 --body-file）")
	}
	p.CWD, _ = os.Getwd()
	ctx, cancel := reviewCtx()
	defer cancel()
	var n review.Note
	if err := control.Call(ctx, review.MethodComment, p, &n); err != nil {
		return err
	}
	fmt.Printf("已添加评审意见草稿 %s（%s:%d），由用户决定发给谁或发布\n", n.ID, n.Path, n.StartLine)
	return nil
}

// reviewMain runs `loomd review` and exits with the control exit status.
func reviewMain(args []string) {
	err := reviewCommand(args)
	if err == nil {
		return
	}
	if errors.Is(err, flag.ErrHelp) {
		fmt.Print(reviewHelp)
		return
	}
	var ce *control.Error
	if errors.As(err, &ce) {
		fmt.Fprintln(os.Stderr, "argo review:", ce.Msg)
	} else {
		fmt.Fprintln(os.Stderr, "argo review:", err)
	}
	os.Exit(control.ExitCode(err))
}
