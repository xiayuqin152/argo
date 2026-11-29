package main

import (
	"encoding/json"
	"loom/internal/browser"
	"strconv"
	"strings"
)

func parseReplayStep(words []string) (browserStep, error) {
	st := browserStep{params: browser.Params{Op: "replay"}}
	a := browser.ReplayArgs{Vars: map[string]string{}}
	file := ""
	for i := 0; i < len(words); i++ {
		w := words[i]
		switch w {
		case "--dry-run":
			a.DryRun = true
		case "--from", "--to", "--var", "--tab":
			if i+1 >= len(words) {
				return st, usageErr("%s 需要一个值", w)
			}
			i++
			v := words[i]
			switch w {
			case "--tab":
				st.params.Tab = v
			case "--var":
				name, value, ok := strings.Cut(v, "=")
				if !ok || name == "" {
					return st, usageErr("--var 应为 name=value")
				}
				a.Vars[name] = value
			default:
				n, err := strconv.Atoi(v)
				if err != nil || n < 1 {
					return st, usageErr("%s 应为正整数", w)
				}
				if w == "--from" {
					a.From = n
				} else {
					a.To = n
				}
			}
		default:
			if strings.HasPrefix(w, "--") || file != "" {
				return st, usageErr("replay 不接受参数 %q", w)
			}
			file = w
		}
	}
	if file == "" {
		return st, usageErr("replay 需要 demo.json 路径或 demo:<id|名称>")
	}
	// FT127-02: a library demo is loaded by loomd for the caller's workspace.
	if strings.HasPrefix(file, "demo:") {
		a.Ref = file
		st.params.Args, _ = json.Marshal(a)
		return st, nil
	}
	d, err := browser.LoadDemo(file)
	if err != nil {
		return st, err
	}
	a.Demo = d
	if err := a.Validate(); err != nil {
		return st, err
	}
	st.params.Args, _ = json.Marshal(a)
	return st, nil
}
