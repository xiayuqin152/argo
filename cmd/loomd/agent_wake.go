package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const agentWakeHelp = `argo agent wake (--in 30m | --at RFC3339或本地YYYY-MM-DDTHH:MM) "消息" [--json]
argo agent wake --when "terminal:<id> exit|idle|text:<RE2>" --max 2h "消息" [--json]
argo agent wake list [--json]
argo agent wake cancel <消息id> [--json]
只写当前主机上自己的 run / 未托管终端（含已绑定的 tmux 会话）；最多待发 3 条，最长 7 天。
--when 仅适用于 Argo 终端；原生 tmux 会话请用 --in/--at。
条件仅观察本主机同工作区终端；--max 必填，范围 1s–7d，不代跑 shell。
用 --when 代替前台 sleep：登记即返回，命中或超时再唤醒原生会话。
text 只匹配登记后的脱敏输出（RE2 ≤1024 字节），不支持 --since；不回传匹配正文。
忙碌或等用户回答时继续等；条件结果最多保留 7 天，换会话/源终端关闭后弃送。
普通未托管定时消息到点未发会继续保留；已结束记录保留近 7 天内最近 1000 条（这台机器上所有终端合计），仍需的 60 秒投递冷却回执额外保留。
`

const agentQueueHelp = `argo agent queue list [--run RUN]
argo agent queue show <消息id> [--run RUN]
argo agent queue add --text TEXT [--submit] [--not-before RFC3339] [--when auto|queue|now|steer|interrupt] [--run RUN]
argo agent queue edit <消息id> [--text TEXT] [--submit=true|false] [--run RUN]
argo agent queue move --order '["id1","id2"]' [--run RUN]
argo agent queue send <消息id> [--run RUN]
argo agent queue withdraw <消息id> [--run RUN]
argo agent queue flush [--run RUN]
均支持 --json；Agent 只能管理自己的 run，输出保留 later/hold/pasted/ended。
`

func wakeTime(in, at string, now time.Time) (time.Time, error) {
	if (in == "") == (at == "") {
		return time.Time{}, usageError(fmt.Errorf("--in 和 --at 必须且只能给一个"))
	}
	var out time.Time
	var err error
	if in != "" {
		var d time.Duration
		d, err = time.ParseDuration(in)
		out = now.Add(d)
	} else {
		out, err = time.Parse(time.RFC3339Nano, at)
		if err != nil {
			out, err = time.ParseInLocation("2006-01-02T15:04", at, now.Location())
		}
	}
	if err != nil {
		return time.Time{}, usageError(fmt.Errorf("无效的定时时间：%w", err))
	}
	if !out.After(now) || out.Sub(now) > 7*24*time.Hour {
		return time.Time{}, usageError(fmt.Errorf("定时须在未来 7 天内"))
	}
	return out, nil
}

func wakeConditionArgs(spec, maxWait string) (map[string]any, error) {
	spec = strings.TrimLeftFunc(spec, unicode.IsSpace)
	i := strings.IndexFunc(spec, unicode.IsSpace)
	if i < 0 || !strings.HasPrefix(spec[:i], "terminal:") {
		return nil, usageError(fmt.Errorf("--when 需要 terminal:<id> exit|idle|text:<RE2>"))
	}
	id := strings.TrimPrefix(spec[:i], "terminal:")
	kind, pattern := strings.TrimLeftFunc(spec[i:], unicode.IsSpace), ""
	if p, ok := strings.CutPrefix(kind, "text:"); ok {
		kind, pattern = "text", p
		if pattern == "" || len(pattern) > 1024 {
			return nil, usageError(fmt.Errorf("RE2 正则不能为空，最长 1024 字节"))
		}
		if _, err := regexp.Compile(pattern); err != nil {
			return nil, usageError(fmt.Errorf("RE2 正则无效：%v", err))
		}
	} else {
		kind = strings.TrimSpace(kind)
	}
	if id == "" || strings.ContainsAny(id, ":/@\\") || (kind != "exit" && kind != "idle" && kind != "text") || kind == "text" && pattern == "" {
		return nil, usageError(fmt.Errorf("条件需要本主机终端 id 和 exit / idle / text:<RE2>"))
	}
	var d time.Duration
	var err error
	if strings.HasSuffix(maxWait, "d") {
		var days int64
		days, err = strconv.ParseInt(strings.TrimSuffix(maxWait, "d"), 10, 64)
		if days < 1 || days > 7 {
			err = fmt.Errorf("天数超出范围")
		}
		if err == nil {
			d = time.Duration(days) * 24 * time.Hour
		}
	} else {
		d, err = time.ParseDuration(maxWait)
	}
	if err != nil || d < time.Second || d > 7*24*time.Hour {
		return nil, usageError(fmt.Errorf("--max 必填，范围 1s–7d"))
	}
	out := map[string]any{"terminal": id, "kind": kind, "maxWaitMs": d.Milliseconds()}
	if kind == "text" {
		out["pattern"] = pattern
	}
	return out, nil
}

func argoAgentWake(args []string, stdout, stderr io.Writer) error {
	f := flag.NewFlagSet("argo agent wake", flag.ContinueOnError)
	f.SetOutput(stderr)
	f.Usage = func() { fmt.Fprint(stdout, agentWakeHelp) }
	in := f.String("in", "", "延迟，如 30m、2h")
	at := f.String("at", "", "RFC3339 或本地 YYYY-MM-DDTHH:MM")
	whenSpec := f.String("when", "", "条件：terminal:<id> exit|idle|text:<RE2>")
	maxWait := f.String("max", "", "等待上限，必填，1s–7d")
	f.Bool("json", false, "JSON")
	pos, err := parseInterleaved(f, args, terminalUsage)
	if err != nil {
		return err
	}
	action := "add"
	if *in == "" && *at == "" && *whenSpec == "" && len(pos) > 0 && (pos[0] == "list" || pos[0] == "cancel") {
		action, pos = pos[0], pos[1:]
	}
	var when time.Time
	var condition map[string]any
	if action == "add" {
		if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
			return usageError(fmt.Errorf("需要一条消息；%s", agentWakeHelp))
		}
		if *whenSpec != "" {
			if *in != "" || *at != "" {
				return usageError(fmt.Errorf("--when 与 --in/--at 互斥"))
			}
			condition, err = wakeConditionArgs(*whenSpec, *maxWait)
		} else {
			if *maxWait != "" {
				return usageError(fmt.Errorf("--max 只用于 --when"))
			}
			when, err = wakeTime(*in, *at, time.Now())
		}
		if err != nil {
			return err
		}
	} else if *in != "" || *at != "" || *whenSpec != "" || *maxWait != "" || action == "list" && len(pos) != 0 || action == "cancel" && len(pos) != 1 {
		return usageError(fmt.Errorf("无效参数；%s", agentWakeHelp))
	}
	var current struct {
		Run, Terminal string
		External      *struct {
			Engine, Session, Workspace string
			Expected                   json.RawMessage
		}
	}
	if err := argoControl("cli.context", nil, &current); err != nil {
		return err
	}
	if condition != nil && current.External != nil && current.Run == "" && current.Terminal == "" {
		return usageError(fmt.Errorf("--when 仅适用于 Argo 终端；原生 tmux 会话请用 --in/--at"))
	}
	if current.Run != "" && current.Terminal == "" && (condition != nil || action == "list" || action == "cancel" && strings.HasPrefix(pos[0], "cw-")) {
		raw, err := argoRequest("GET", "/api/agents/"+url.PathEscape(current.Run), nil)
		if err != nil {
			return err
		}
		var a struct{ Terminal string }
		if err := json.Unmarshal(raw, &a); err != nil {
			return err
		}
		current.Terminal = a.Terminal
	}
	base := ""
	conditional := condition != nil || action == "cancel" && strings.HasPrefix(pos[0], "cw-")
	if conditional && current.Terminal != "" {
		base = "/api/terminals/" + url.PathEscape(current.Terminal) + "/wakes"
	} else if current.Run != "" {
		base = "/api/agents/" + url.PathEscape(current.Run) + "/queue"
	} else if current.Terminal != "" {
		base = "/api/terminals/" + url.PathEscape(current.Terminal) + "/wakes"
	} else if current.External != nil {
		base = "/api/sessions/" + url.PathEscape(current.External.Session) + "/wakes"
	} else {
		return fmt.Errorf("当前进程未绑定 Argo run / 终端或支持发送的 tmux 会话，无法自唤醒")
	}
	method := "GET"
	var body any
	switch action {
	case "add":
		method = "POST"
		text := pos[0]
		if current.Run != "" && condition == nil {
			text = "[Argo 定时] " + text
		}
		body = map[string]any{"text": text, "notBefore": when, "submit": true, "source": "wake"}
		if condition != nil {
			body = map[string]any{"text": text, "condition": condition}
		}
		if current.External != nil && current.Run == "" && current.Terminal == "" {
			body.(map[string]any)["expected"] = current.External.Expected
		}
	case "cancel":
		method, base = "DELETE", base+"/"+url.PathEscape(pos[0])
	}
	if current.External != nil && current.Run == "" && current.Terminal == "" {
		base += "?" + url.Values{"ws": {current.External.Workspace}, "engine": {current.External.Engine}}.Encode()
	}
	raw, err := argoRequest(method, base, body)
	if err != nil {
		return err
	}
	if action == "list" && current.Run != "" && current.Terminal != "" {
		extra, err := argoRequest("GET", "/api/terminals/"+url.PathEscape(current.Terminal)+"/wakes", nil)
		if err != nil {
			return err
		}
		var queue map[string]json.RawMessage
		var wakes struct{ Items []json.RawMessage }
		if err := json.Unmarshal(raw, &queue); err != nil {
			return err
		}
		if err := json.Unmarshal(extra, &wakes); err != nil {
			return err
		}
		queue["conditions"], err = json.Marshal(wakes.Items)
		if err != nil {
			return err
		}
		merged, err := json.Marshal(queue)
		if err != nil {
			return err
		}
		return argoPrint(stdout, merged)
	}
	return argoPrint(stdout, raw)
}

func argoAgentQueue(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		_, err := fmt.Fprint(stdout, agentQueueHelp)
		return err
	}
	action := args[0]
	f := flag.NewFlagSet("argo agent queue "+action, flag.ContinueOnError)
	f.SetOutput(stderr)
	f.Usage = func() { fmt.Fprint(stdout, agentQueueHelp) }
	run := f.String("run", "", "run（默认当前可信上下文）")
	f.Bool("json", false, "JSON")
	values := map[string]any{}
	switch action {
	case "add", "edit":
		values["text"] = f.String("text", "", "消息")
		values["submit"] = f.Bool("submit", action == "add", "按回车")
		if action == "add" {
			values["notBefore"] = f.String("not-before", "", "RFC3339")
			values["when"] = f.String("when", "auto", "投递方式")
			values["source"] = f.String("source", "cli", "来源")
		}
	case "move":
		values["order"] = f.String("order", "", "全部待发 id 的 JSON 数组")
	case "list", "show", "send", "withdraw", "flush":
	default:
		return usageError(fmt.Errorf("未知 queue 命令 %s；%s", action, agentQueueHelp))
	}
	pos, err := parseInterleaved(f, args[1:], terminalUsage)
	if err != nil {
		return err
	}
	need := 0
	if action == "show" || action == "edit" || action == "send" || action == "withdraw" {
		need = 1
	}
	if len(pos) != need {
		return usageError(fmt.Errorf("queue %s 需要 %d 个消息 id", action, need))
	}
	body := map[string]any{}
	f.Visit(func(v *flag.Flag) {
		key := v.Name
		if key == "not-before" {
			key = "notBefore"
		}
		switch p := values[key].(type) {
		case *string:
			body[key] = *p
		case *bool:
			body[key] = *p
		}
	})
	if action == "add" {
		if _, ok := body["text"]; !ok {
			return usageError(fmt.Errorf("queue add 需要 --text"))
		}
		if _, ok := body["submit"]; !ok {
			body["submit"] = true
		}
	}
	if action == "move" {
		var order []string
		raw, _ := body["order"].(string)
		if err := json.Unmarshal([]byte(raw), &order); err != nil || order == nil {
			return usageError(fmt.Errorf("--order 必须是消息 id 的 JSON 数组"))
		}
		body["order"] = order
	}
	if *run == "" {
		var current struct{ Run string }
		if err := argoControl("cli.context", nil, &current); err != nil {
			return err
		}
		*run = current.Run
	}
	if *run == "" {
		return usageError(fmt.Errorf("没有当前 run；未托管终端请用 agent wake list / cancel，用户可用 --run RUN 管理托管队列"))
	}
	base, method := "/api/agents/"+url.PathEscape(*run)+"/queue", "GET"
	if need == 1 && action != "show" {
		base += "/" + url.PathEscape(pos[0])
	}
	switch action {
	case "add":
		method = "POST"
	case "edit", "move":
		method = "PUT"
	case "withdraw":
		method = "DELETE"
	case "send":
		method, base = "POST", base+"/send"
	case "flush":
		method, base = "POST", base+"/flush"
	}
	var payload any
	if len(body) > 0 {
		payload = body
	}
	raw, err := argoRequest(method, base, payload)
	if err != nil {
		return err
	}
	if action == "show" {
		var v struct{ Items, Later []json.RawMessage }
		if err := json.Unmarshal(raw, &v); err != nil {
			return err
		}
		for _, item := range append(v.Items, v.Later...) {
			var it struct{ ID string }
			if err := json.Unmarshal(item, &it); err != nil {
				return err
			}
			if it.ID == pos[0] {
				return argoPrint(stdout, item)
			}
		}
		return fmt.Errorf("找不到排队消息 %s", pos[0])
	}
	return argoPrint(stdout, raw)
}
