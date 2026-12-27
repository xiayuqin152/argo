package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strings"
)

// `argo review debate` (对抗审阅): the author Agent starts, reads and stops
// its own debate. Confirming the brief, pausing, resuming and ruling on the
// disputes are the user's, from the Argo page; an Agent cannot do them.

const reviewDebateHelp = `argo review debate — 对抗审阅：作者与只读审阅 Agent 直接对辩，页面里左右并排可见
  argo review debate start --reviewer PROFILE [--max-rounds N] [--quiet-rounds N]
        [--token-budget N] [--argue-suggestions] [--base REF] [--brief-file FILE] [--json]
      对当前 Agent 自己发起。PROFILE 是任一已检测到的 CLI 配置（worker list 可查）。
      选项缺省取页面里的全局默认（最多 3 轮、连续 1 轮无新问题即停、建议不来回争论、不设 token 预算）。
      --base 默认对比作者所在工作目录当前分支的出发点；--brief-file 直接给决策简报，
      不给则请你写一份。审阅方在用户于页面确认简报后才启动。
  argo review debate status [ID] [--json]    当前 Agent 最近一次对抗审阅的状态与争议清单
  argo review debate stop [ID] [--json]      结束并汇总（只能结束自己发起的）
对辩中，对方的回复会以「【对抗审阅 第 N 轮 · 来自审阅方】」开头送进你的对话：
对每个 [F#] 逐条回复 [F#][接受] 已改：… 或 [F#][反驳] 理由，先改代码再回复。
`

// reviewDebateStatusText is the page's word for a debate's status.
var reviewDebateStatusText = map[string]string{
	"briefing": "等作者写决策简报", "brief-ready": "简报等用户确认", "running": "进行中",
	"paused": "已暂停", "stopped": "已结束", "interrupted": "已中断",
}

// debateJSON is the part of a debate this command prints.
type debateJSON struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Round  int    `json:"round"`
	Author struct {
		Run      string `json:"run"`
		Terminal string `json:"terminal"`
	} `json:"author"`
	Reviewer struct {
		Name     string `json:"name"`
		ReadOnly bool   `json:"readonly"`
	} `json:"reviewer"`
	Base struct {
		Label string `json:"label"`
	} `json:"base"`
	Config struct {
		MaxRounds        int   `json:"maxRounds"`
		QuietRounds      int   `json:"quietRounds"`
		ArgueSuggestions bool  `json:"argueSuggestions"`
		TokenBudget      int64 `json:"tokenBudget"`
	} `json:"config"`
	Turn        string `json:"turn"`
	Held        string `json:"held"`
	Notice      string `json:"notice"`
	TokensTotal int64  `json:"tokensTotal"`
	ReasonText  string `json:"reasonText"`
	Summary     struct {
		Accepted    []debateItemJSON `json:"accepted"`
		Withdrawn   []debateItemJSON `json:"withdrawn"`
		Disputed    []debateItemJSON `json:"disputed"`
		Adjudicated []debateItemJSON `json:"adjudicated"`
		Advice      []debateItemJSON `json:"advice"`
		Unmarked    []debateItemJSON `json:"unmarked"`
	} `json:"summary"`
}

type debateItemJSON struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// argoReviewDebate is invoked by reviewMain (`argo review debate ...`), which
// prints top-level reviewHelp on flag.ErrHelp. Subcommands print their own
// debate help, so flag.ErrHelp is absorbed here to avoid double output.
func argoReviewDebate(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if err := runReviewDebate(args, stdin, stdout, stderr); !errors.Is(err, flag.ErrHelp) {
		return err
	}
	return nil
}

// runReviewDebate runs `argo-cli review debate ...` and preserves flag.ErrHelp
// so argoCLI callers and schema tests observe the standard help sentinel.
func runReviewDebate(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		_, err := io.WriteString(stdout, reviewDebateHelp)
		return err
	}
	switch args[0] {
	case "start":
		return reviewDebateStart(args[1:], stdin, stdout, stderr)
	case "status", "stop":
		return reviewDebateShow(args[0], args[1:], stdout, stderr)
	}
	return suggestSubcommandError("review debate", args[0], []string{"start", "status", "stop"})
}

// reviewDebateCaller is who is asking: the Agent's run, or the terminal of a
// hand-started CLI, and the workspace both belong to.
func reviewDebateCaller() (ws string, author map[string]string, err error) {
	var cur map[string]any
	if err := argoControl("cli.context", nil, &cur); err != nil {
		return "", nil, err
	}
	run, _ := cur["run"].(string)
	terminal, _ := cur["terminal"].(string)
	ws, _ = cur["workspace"].(string)
	switch {
	case run != "":
		author = map[string]string{"run": run}
	case terminal != "":
		author = map[string]string{"terminal": terminal}
	default:
		return "", nil, usageError(fmt.Errorf("只能在 Argo 里的 Agent 会话中使用；Argo 之外启动的会话不支持对抗审阅，用户请在页面里发起"))
	}
	if ws == "" {
		return "", nil, usageError(fmt.Errorf("当前进程未绑定 Argo 工作区"))
	}
	return ws, author, nil
}

func reviewDebateFlags(name string, stderr io.Writer) (*flag.FlagSet, *bool) {
	f := flag.NewFlagSet("argo-cli review debate "+name, flag.ContinueOnError)
	f.SetOutput(stderr)
	return f, f.Bool("json", false, "JSON")
}

func reviewDebateStart(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	f, asJSON := reviewDebateFlags("start", stderr)
	reviewer := f.String("reviewer", "", "审阅方的 CLI 配置名")
	maxRounds := f.Int("max-rounds", 0, "最多轮数")
	quietRounds := f.Int("quiet-rounds", 0, "连续无新问题的轮数")
	budget := f.Int64("token-budget", 0, "两边合计的 token 预算")
	argue := f.Bool("argue-suggestions", false, "建议类也来回复核")
	base := f.String("base", "", "对比基线（引用名）")
	briefFile := f.String("brief-file", "", "决策简报文件（- 为标准输入）")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || *reviewer == "" {
		return usageError(fmt.Errorf("用法：argo-cli review debate start --reviewer PROFILE [--max-rounds N] [--quiet-rounds N] [--token-budget N] [--argue-suggestions] [--base REF] [--brief-file FILE] [--json]"))
	}
	ws, author, err := reviewDebateCaller()
	if err != nil {
		return err
	}
	body := map[string]any{"author": author, "reviewer": *reviewer}
	set := map[string]bool{}
	f.Visit(func(v *flag.Flag) { set[v.Name] = true })
	if set["max-rounds"] {
		body["maxRounds"] = *maxRounds
	}
	if set["quiet-rounds"] {
		body["quietRounds"] = *quietRounds
	}
	if set["token-budget"] {
		body["tokenBudget"] = *budget
	}
	if set["argue-suggestions"] {
		body["argueSuggestions"] = *argue
	}
	if *base != "" {
		body["base"] = *base
	}
	if *briefFile != "" {
		b, err := argoReadFile(*briefFile, stdin)
		if err != nil {
			return err
		}
		body["brief"] = string(b)
	}
	raw, err := argoRequest("POST", "/api/workspaces/"+url.PathEscape(ws)+"/review-debates", body)
	if err != nil {
		return err
	}
	return reviewDebatePrint(stdout, raw, *asJSON, true)
}

// reviewDebateShow is status and stop: the debate named, or the caller's
// latest one.
func reviewDebateShow(action string, args []string, stdout, stderr io.Writer) error {
	f, asJSON := reviewDebateFlags(action, stderr)
	pos, err := parseInterleaved(f, args, func(s string, a ...any) error { return usageError(fmt.Errorf(s, a...)) })
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, reviewDebateHelp)
		}
		return err
	}
	if len(pos) > 1 {
		return usageError(fmt.Errorf("用法：argo-cli review debate %s [ID] [--json]", action))
	}
	ws, author, err := reviewDebateCaller()
	if err != nil {
		return err
	}
	base := "/api/workspaces/" + url.PathEscape(ws) + "/review-debates"
	id := ""
	if len(pos) > 0 {
		id = pos[0]
	}
	if id == "" {
		raw, err := argoRequest("GET", base, nil)
		if err != nil {
			return err
		}
		var list struct {
			Items []debateJSON `json:"items"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			return err
		}
		for _, d := range list.Items {
			if author["run"] != "" && d.Author.Run == author["run"] || author["terminal"] != "" && d.Author.Terminal == author["terminal"] {
				id = d.ID
			}
		}
		if id == "" {
			return fmt.Errorf("当前 Agent 没有对抗审阅；用 argo-cli review debate start 发起")
		}
	}
	method, path := "GET", base+"/"+url.PathEscape(id)
	if action == "stop" {
		method, path = "POST", path+"/stop"
	}
	var body any
	if action == "stop" {
		body = map[string]any{}
	}
	raw, err := argoRequest(method, path, body)
	if err != nil {
		return err
	}
	return reviewDebatePrint(stdout, raw, *asJSON, false)
}

// reviewDebatePrint writes the response as JSON, or as the few lines an Agent
// needs: where the debate stands and what it has to do next.
func reviewDebatePrint(w io.Writer, raw json.RawMessage, asJSON, started bool) error {
	if asJSON {
		return argoPrint(w, raw)
	}
	var one struct {
		Item debateJSON `json:"item"`
	}
	if err := json.Unmarshal(raw, &one); err != nil {
		return err
	}
	d := one.Item
	var b strings.Builder
	status := reviewDebateStatusText[d.Status]
	if status == "" {
		status = d.Status
	}
	fmt.Fprintf(&b, "对抗审阅 %s：%s", d.ID, status)
	if d.Status == "running" || d.Status == "paused" {
		fmt.Fprintf(&b, "，第 %d/%d 轮", d.Round, d.Config.MaxRounds)
		switch d.Turn {
		case "author":
			b.WriteString("，轮到你（作者）")
		case "reviewer":
			b.WriteString("，等审阅方")
		}
	}
	b.WriteByte('\n')
	if d.Reviewer.Name != "" {
		level := "只读"
		if !d.Reviewer.ReadOnly {
			level = "未限制权限"
		}
		fmt.Fprintf(&b, "审阅方：%s（%s）", d.Reviewer.Name, level)
		if d.Base.Label != "" {
			fmt.Fprintf(&b, "  基线：%s", d.Base.Label)
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "停止条件：最多 %d 轮，连续 %d 轮无新问题", d.Config.MaxRounds, d.Config.QuietRounds)
	if d.Config.ArgueSuggestions {
		b.WriteString("，建议类也争论")
	}
	if d.Config.TokenBudget > 0 {
		fmt.Fprintf(&b, "，token 预算 %d（已用 %d）", d.Config.TokenBudget, d.TokensTotal)
	} else if d.TokensTotal > 0 {
		fmt.Fprintf(&b, "，已用 token %d", d.TokensTotal)
	}
	b.WriteByte('\n')
	s := d.Summary
	if n := len(s.Accepted) + len(s.Withdrawn) + len(s.Disputed) + len(s.Adjudicated) + len(s.Advice) + len(s.Unmarked); n > 0 {
		fmt.Fprintf(&b, "争议：已接受并修改 %d · 已撤回 %d · 仍有分歧 %d · 用户已裁决 %d · 建议/风险提示 %d · 未标记 %d\n",
			len(s.Accepted), len(s.Withdrawn), len(s.Disputed), len(s.Adjudicated), len(s.Advice), len(s.Unmarked))
	}
	for _, it := range s.Disputed {
		fmt.Fprintf(&b, "  待裁决 [%s] %s\n", it.ID, it.Text)
	}
	if d.ReasonText != "" {
		fmt.Fprintf(&b, "结束原因：%s\n", d.ReasonText)
	}
	if d.Held != "" {
		fmt.Fprintf(&b, "暂缓：%s\n", d.Held)
	}
	if d.Notice != "" {
		fmt.Fprintf(&b, "提示：%s\n", d.Notice)
	}
	switch {
	case started && d.Status == "briefing":
		b.WriteString("已发起：请你的下一条对话里写决策简报（需求、用户已确认的决定含原话、已知取舍、改动范围），只写简报，不要改文件；用户在页面确认后审阅方才启动。\n")
	case started && d.Status == "brief-ready":
		b.WriteString("已发起：简报已给出，等用户在页面确认；审阅方在确认后才启动。\n")
	case d.Status == "stopped" && len(s.Disputed) > 0:
		b.WriteString("仍有分歧的条目待用户在页面里裁决，裁决结果会发给你。\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}
