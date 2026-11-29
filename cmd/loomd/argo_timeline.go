package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// argo-cli timeline：读取 GET /api/activity 的跨 Agent 活动时间线
// （feat/activity-timeline）。默认输出精简文本，最近 50 条；--json 打印
// 接口原始响应。接口本身是 read 级，只读不写。
func argoTimeline(args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("argo-cli timeline", flag.ContinueOnError)
	f.SetOutput(stderr)
	asJSON := f.Bool("json", false, "输出接口的原始 JSON")
	limit := f.Int("limit", 50, "最多显示几条（1..500；文本模式默认 50）")
	from := f.String("from", "", "起始时间（RFC3339），默认最近 2 小时")
	to := f.String("to", "", "结束时间（RFC3339），默认现在")
	today := f.Bool("today", false, "只看今天（本地时区 00:00 至现在）")
	ws := f.String("workspace", "", "只看这个工作区 id")
	run := f.String("run", "", "只看这个 Agent run id")
	typ := f.String("type", "", "逗号分隔的事件类型：message,tool,change,git,ask,effect,approval,browser,notify")
	query := f.String("q", "", "关键字（匹配摘要、路径、Agent 名）")
	cursor := f.String("cursor", "", "上一页返回的 nextCursor，向更早时间翻页")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usageError(fmt.Errorf("用法：argo-cli timeline [--today|--from T --to T] [--limit N] [--workspace ID] [--run ID] [--type …] [--q 关键字] [--json]"))
	}
	if *limit < 1 || *limit > 500 {
		return usageError(fmt.Errorf("--limit 必须在 1..500 之间"))
	}
	q := url.Values{}
	q.Set("limit", strconv.Itoa(*limit))
	if *today {
		if *from != "" || *to != "" {
			return usageError(fmt.Errorf("--today 不能与 --from/--to 同时使用"))
		}
		now := time.Now()
		q.Set("from", time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Format(time.RFC3339))
	} else {
		if *from != "" {
			t, err := time.Parse(time.RFC3339, *from)
			if err != nil {
				return usageError(fmt.Errorf("--from 需要 RFC3339 时间：%v", err))
			}
			q.Set("from", t.Format(time.RFC3339))
		}
		if *to != "" {
			t, err := time.Parse(time.RFC3339, *to)
			if err != nil {
				return usageError(fmt.Errorf("--to 需要 RFC3339 时间：%v", err))
			}
			q.Set("to", t.Format(time.RFC3339))
		}
	}
	if *ws != "" {
		q.Set("ws", *ws)
	}
	if *run != "" {
		q.Set("run", *run)
	}
	if *typ != "" {
		q.Set("type", *typ)
	}
	if *query != "" {
		q.Set("q", *query)
	}
	if *cursor != "" {
		q.Set("cursor", *cursor)
	}
	raw, err := argoRequest("GET", "/api/activity?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	if *asJSON {
		return argoPrint(stdout, raw)
	}
	var payload struct {
		Items []struct {
			At     time.Time `json:"at"`
			Type   string    `json:"type"`
			Agent  string    `json:"agent"`
			Text   string    `json:"text"`
			Path   string    `json:"path"`
			Kind   string    `json:"kind"`
			Failed bool      `json:"failed"`
			WS     string    `json:"ws"`
			Run    string    `json:"run"`
		} `json:"items"`
		HasMore    bool   `json:"hasMore"`
		NextCursor string `json:"nextCursor"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("守护进程返回了无法解析的响应：%w", err)
	}
	if len(payload.Items) == 0 {
		fmt.Fprintln(stdout, "这个时间窗内没有匹配的活动。")
		return nil
	}
	now := time.Now()
	for _, ev := range payload.Items {
		fmt.Fprintf(stdout, "%s  %s  %s  %s%s\n",
			timelineClock(ev.At, now), timelineTypeLabel(ev.Type), timelineName(ev.Agent, ev.Run),
			timelineText(ev.Text, ev.Path, ev.Kind), timelineFail(ev.Failed))
	}
	if payload.HasMore {
		fmt.Fprintf(stdout, "\n还有更早的事件：argo-cli timeline --cursor %s …（带上本次的过滤参数）\n", payload.NextCursor)
	}
	return nil
}

// timelineClock 用本地时区显示时间：今天只显示 HH:MM，跨天加月日。
func timelineClock(t, now time.Time) string {
	lt, ln := t.Local(), now.Local()
	if lt.Year() == ln.Year() && lt.YearDay() == ln.YearDay() {
		return lt.Format("15:04")
	}
	return lt.Format("01-02 15:04")
}

func timelineTypeLabel(typ string) string {
	switch typ {
	case "message":
		return "用户消息"
	case "tool":
		return "工具调用"
	case "change":
		return "文件改动"
	case "git":
		return "提交/分支"
	case "ask":
		return "提问"
	case "effect":
		return "外部操作"
	case "approval":
		return "审批卡片"
	case "browser":
		return "浏览器"
	case "notify":
		return "通知外发"
	default:
		return typ
	}
}

func timelineName(agent, run string) string {
	name := strings.TrimSpace(agent)
	if name == "" {
		name = run
	}
	if name == "" {
		return "-"
	}
	return name
}

func timelineText(text, path, kind string) string {
	s := strings.TrimSpace(text)
	if s == "" {
		s = strings.TrimSpace(path)
	}
	if kind != "" {
		s = "[" + kind + "] " + s
	}
	return s
}

func timelineFail(failed bool) string {
	if failed {
		return "  （失败）"
	}
	return ""
}
