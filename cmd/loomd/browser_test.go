package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"loom/internal/browser"
	"loom/internal/control"
)

func TestParseBrowserNavigationTimeout(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"open", "goto", "back", "forward", "reload"} {
		words := []string{op}
		if op == "open" || op == "goto" {
			words = append(words, "https://a.test/")
		}
		for _, ms := range []string{"1", "15000", "45000", "585000"} {
			st, err := parseBrowserStep(append(append([]string{}, words...), "--timeout", ms))
			if err != nil || !strings.Contains(string(st.params.Args), `"timeout":`+ms) {
				t.Errorf("%s --timeout %s: %s %v", op, ms, st.params.Args, err)
			}
			if st.params.TimeoutMS != 0 {
				t.Errorf("%s changed the overall deadline", op)
			}
		}
		for _, ms := range []string{"0", "-1", "585001", "600000", "1.5", "NaN", "99999999999999999999"} {
			if _, err := parseBrowserStep(append(append([]string{}, words...), "--timeout", ms)); err == nil {
				t.Errorf("%s accepted invalid timeout %q", op, ms)
			}
		}
		if _, err := parseBrowserStep(append(append([]string{}, words...), "--timeout")); err == nil {
			t.Errorf("%s accepted missing timeout", op)
		}
		st, err := parseBrowserStep(words)
		if err != nil || strings.Contains(string(st.params.Args), "timeout") {
			t.Errorf("%s default args changed: %s %v", op, st.params.Args, err)
		}
	}
	if !strings.Contains(browserHelp, "1..585000") || !strings.Contains(browserHelp, "默认 15000") {
		t.Fatal("navigation timeout range/default missing from help")
	}
}

func TestSplitWords(t *testing.T) {
	t.Parallel()
	cases := map[string][]string{
		`click @e1`:                        {"click", "@e1"},
		`fill @e2 "你好 世界"`:                 {"fill", "@e2", "你好 世界"},
		`type 'it''s'`:                     {"type", "its"},
		`eval "a \"b\""`:                   {"eval", `a "b"`},
		`press Control+A`:                  {"press", "Control+A"},
		`wait --text "已保存"  --timeout 500`: {"wait", "--text", "已保存", "--timeout", "500"},
	}
	for in, want := range cases {
		got, err := splitWords(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q → %q %v", in, got, err)
		}
	}
	if _, err := splitWords(`fill @e1 "open`); err == nil {
		t.Error("unclosed quote accepted")
	}
}

func TestParseBrowserStep(t *testing.T) {
	t.Parallel()
	ok := map[string]string{
		"open https://a.test":                               `{"url":"https://a.test"}`,
		"open https://a.test --new":                         `{"new":true,"url":"https://a.test"}`,
		"open --new-tab https://a.test":                     `{"new":true,"url":"https://a.test"}`,
		"snapshot -i":                                       `{"interactive":true}`,
		"click 10,20":                                       `{"x":10,"y":20}`,
		"fill ref=e3 -- --not-a-flag":                       `{"ref":"ref=e3","text":"--not-a-flag"}`,
		"wait 500":                                          `{"ms":500}`,
		"wait --load --timeout 2000":                        `{"load":true,"timeout":2000}`,
		"screenshot --full --annotate a.png":                `{"annotate":true,"full":true}`,
		"screenshot --full --dpr 2 a.png":                   `{"dpr":2,"full":true}`,
		"screenshot --selector #main --wait-idle a.png":     `{"selector":"#main","waitIdle":true}`,
		"screenshot --clip 10,20,300,400 --padding 8 a.png": `{"clip":[10,20,300,400],"padding":8}`,
		"screenshot --ref @e3 --padding 8 a.png":            `{"padding":8,"ref":"@e3"}`,
		"screenshot --copy a.png":                           `{"copy":true}`,
		"screenshot --width 1440 a.png":                     `{"width":1440}`,
		"screenshot --height 1080 --selector .card a.png":   `{"height":1080,"selector":".card"}`,
		"screenshot --width 1440 --height 900 --full --scroll-selector #app --hide .nav --hide .sidebar a.png": `{"full":true,"height":900,"hideSelectors":[".nav",".sidebar"],"scrollSelector":"#app","width":1440}`,
		"pdf --paper A4 --landscape o.pdf":               `{"landscape":true,"paper":"A4"}`,
		"scroll 0 -400":                                  `{"dx":0,"dy":-400}`,
		"click @e3 --timeout 2000":                       `{"ref":"@e3","timeout":2000}`,
		"fill @f1e3 新值 --timeout 0":                      `{"ref":"@f1e3","text":"新值","timeout":0}`,
		"press @e3 Enter":                                `{"key":"Enter","ref":"@e3"}`,
		"press Tab":                                      `{"key":"Tab"}`,
		"click @e3 --diff":                               `{"diff":true,"ref":"@e3"}`,
		"goto https://a.test --snapshot":                 `{"snapshot":true,"url":"https://a.test"}`,
		"reload --diff":                                  `{"diff":true}`,
		"reload --hard":                                  `{"hard":true}`,
		"reload --hard --diff":                           `{"diff":true,"hard":true}`,
		"snapshot --diff --viewport --max 80 --root @e4": `{"diff":true,"max":80,"root":"@e4","viewport":true}`,
		"find --role button --name 提交 --exact":           `{"exact":true,"name":"提交","role":"button"}`,
		"find button 提交":                                 `{"name":"提交","role":"button"}`,
		"find --text 已保存 --limit 5":                      `{"limit":5,"text":"已保存"}`,
		"find --testid save":                             `{"testId":"save"}`,
		"find --text 客户 --scroll --scroll-steps 120":     `{"scroll":true,"scrollSteps":120,"text":"客户"}`,
		"console --errors --since 12 --limit 5":          `{"errors":true,"limit":5,"since":12}`,
		"network --failed --filter /api/":                `{"failed":true,"filter":"/api/"}`,
		"dialog":                                         ``,
		"dialog accept --text 张三":                        `{"action":"accept","text":"张三"}`,
		"dialog dismiss":                                 `{"action":"dismiss"}`,
		"upload @e3 /w/a.png /w/b.txt":                   `{"paths":["/w/a.png","/w/b.txt"],"ref":"@e3"}`,
		"upload /w/a.png":                                `{"paths":["/w/a.png"]}`,
		"find --placeholder 搜索 --root @e2":               `{"placeholder":"搜索","root":"@e2"}`,
		"find --role button --frame f2":                  `{"frame":"f2","role":"button"}`,
		"scroll @f2e9 0 300":                             `{"dx":0,"dy":300,"ref":"@f2e9"}`,
		"drag @e1 @f2e7":                                 `{"ref":"@e1","to":"@f2e7"}`,
		"drag @e1 --to @e7 --offset 10,-4 --diff":        `{"diff":true,"offset":[10,-4],"ref":"@e1","to":"@e7"}`,
		"drag @e1 --by 150,0 --timeout 0":                `{"by":[150,0],"ref":"@e1","timeout":0}`,
		"downloads --wait 30 --since 4":                  `{"since":4,"wait":30}`,
	}
	for line, want := range ok {
		st, err := parseBrowserStep(strings.Fields(line))
		if err != nil || string(st.params.Args) != want {
			t.Errorf("%q → %s %v", line, st.params.Args, err)
		}
	}
	if st, _ := parseBrowserStep([]string{"close", "t3"}); st.params.Tab != "t3" {
		t.Errorf("close tab %q", st.params.Tab)
	}
	wantPDF, _ := filepath.Abs("o.pdf")
	if st, err := parseBrowserStep([]string{"pdf", "o.pdf"}); err != nil || st.pdf != wantPDF {
		t.Errorf("pdf output %q %v", st.pdf, err)
	}
	for _, line := range []string{"click", "fill @e1", "wait", "wait --timeout 5", "scroll 1", "screenshot", "cookies", "open a b", "batch x",
		"screenshot --dpr 3 a.png", "screenshot --padding -1 a.png", "screenshot --clip 1,2,3 a.png", "screenshot --clip 1,2,0,4 a.png",
		"screenshot --selector a.png", "screenshot --width 319 a.png", "screenshot --width 3841 a.png", "screenshot --width abc a.png", "screenshot --width 1440.5 a.png",
		"screenshot --height 239 a.png", "screenshot --height 2161 a.png", "screenshot --height abc a.png",
		"screenshot --hide a.png", "screenshot --scroll-selector a.png",
		"pdf", "pdf --paper", "click @e1 --timeout -1", "press @e1 a b",
		"snapshot --max 0", "find --text a b", "find a b c", "console x", "network --limit 0",
		"dialog ok", "dialog accept dismiss", "upload", "upload @e3",
		"drag", "drag @e1 @e2 @e3", "drag @e1 @e2 --to @e3", "drag @e1 --by 1", "drag @e1 --offset a,b", "scroll @e1 1 2 3",
		"downloads x", "downloads --wait", "downloads --since -1", "downloads --limit 3"} {
		if _, err := parseBrowserStep(strings.Fields(line)); err == nil {
			t.Errorf("%q accepted", line)
		}
	}
}

func TestParseBrowserAssistance(t *testing.T) {
	for _, words := range [][]string{{"ask-user", "请登录"}, {"ask-user", "请验证", "--timeout", "3600"}} {
		s, err := parseBrowserStep(words)
		if err != nil || s.params.Op != "ask-user" {
			t.Fatalf("parse %v: %+v %v", words, s, err)
		}
	}
	s, err := parseBrowserStep([]string{"ask-user", "请登录", "--until-url", "https://cloud.example.com/console"})
	if err != nil || !strings.Contains(string(s.params.Args), `"untilUrl":"https://cloud.example.com/console"`) {
		t.Fatalf("--until-url: %+v %v", s, err)
	}
	s, err = parseBrowserStep([]string{"ask-user", "请把责任人改成 USDS 同事", "--point", "@e12", "--timeout", "120"})
	if err != nil || !strings.Contains(string(s.params.Args), `"point":"@e12"`) || !strings.Contains(string(s.params.Args), `"timeout":120`) {
		t.Fatalf("--point: %+v %v", s, err)
	}
	if _, err := parseBrowserStep([]string{"click", "@e1", "--point", "@e2"}); err == nil {
		t.Fatal("--point is accepted by a command other than ask-user")
	}
	for _, words := range [][]string{{"ask-user"}, {"ask-user", "x", "--timeout", "0"}, {"ask-user", "x", "--timeout", "3601"}, {"ask-user", "x", "--timeout", "1.5"}, {"ask-user", "x", "--until-url"}, {"ask-user", "x", "--point"}} {
		if _, err := parseBrowserStep(words); err == nil {
			t.Fatalf("accepted %v", words)
		}
	}
}

func TestParseBrowserHistory(t *testing.T) {
	s, err := parseBrowserStep([]string{"history", "--limit", "7"})
	if err != nil || s.params.Op != "history" || string(s.params.Args) != `{"limit":7}` {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestBatchNoteSaysWhatHappenedAfterTheFirstFailure(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		total, ran, failedAt int
		bail                 bool
		wantNote             string
		wantSkipped          int
	}{
		{"all ok", 3, 3, -1, false, "", 0},
		{"bail stopped", 4, 2, 1, true, "[第 2 条失败，后面 2 条未执行]", 2},
		{"fatal stop without bail", 4, 1, 0, false, "[第 1 条失败，后面 3 条未执行]", 3},
		{"ran on without bail", 4, 4, 1, false, "[第 2 条失败后又执行了 2 条；后面的步骤依赖它时加 --bail，失败后停止，避免在错误的页面状态上继续操作]", 0},
		{"last step failed", 3, 3, 2, false, "", 0},
		{"bail, last step failed", 3, 3, 2, true, "", 0},
	} {
		note, skipped := batchNote(tc.total, tc.ran, tc.failedAt, tc.bail)
		if note != tc.wantNote || skipped != tc.wantSkipped {
			t.Errorf("%s: note %q skipped %d, want %q %d", tc.name, note, skipped, tc.wantNote, tc.wantSkipped)
		}
	}
}

// The help is what an Agent reads first: its usage line used to open with
// [--json], and 750 of 759 commands in a measured session carried it (a quarter
// more tokens for the same result).
func TestBrowserHelpSaysToReadTheTextAndExplainsTheTokenSavers(t *testing.T) {
	usage := strings.SplitN(browserHelp, "\n", 4)[2]
	if !strings.HasPrefix(usage, "用法：argo browser ") || strings.Contains(usage, "--json") {
		t.Errorf("usage line: %q", usage)
	}
	for _, want := range []string{
		"结果默认是紧凑文本，直接读它：不要加 --json",
		"文本比 JSON 少约 26%",
		"205737→151913",
		"“页面同上”",
		"“与上次快照相同的行占 N%”",
		"改为按上次的读法重读",
		"--width",
		"--height",
		"--hide",
		"--scroll-selector",
	} {
		if !strings.Contains(browserHelp, want) {
			t.Errorf("help lacks %q", want)
		}
	}
}

func TestParseBrowserScreenshotWidescreenEdges(t *testing.T) {
	t.Parallel()
	// Empty --hide / --scroll-selector rejected.
	if _, err := parseBrowserStep([]string{"screenshot", "--hide", "   ", "a.png"}); err == nil {
		t.Fatal("blank --hide accepted")
	}
	if _, err := parseBrowserStep([]string{"screenshot", "--scroll-selector", "  ", "a.png"}); err == nil {
		t.Fatal("blank --scroll-selector accepted")
	}
	// 20 --hide entries accepted, 21st rejected.
	words := []string{"screenshot"}
	for i := 0; i < 20; i++ {
		words = append(words, "--hide", ".x")
	}
	if _, err := parseBrowserStep(append(append([]string{}, words...), "a.png")); err != nil {
		t.Fatalf("20 --hide rejected: %v", err)
	}
	words = append(words, "--hide", ".extra", "a.png")
	if _, err := parseBrowserStep(words); err == nil {
		t.Fatal("21 --hide accepted")
	}
}

// Regression for cli-browser-and-channel-help-dispatches-rpcs-and-pluck-corrupts-json-values:
// --json and -h/--help must be parsed in context, respecting "--" end-of-flags
// and values of value-taking flags rather than stripping tokens pre-parse.
func TestParseBrowserStepJSONAndDoubleDashValues(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		words    []string
		wantArgs string
		wantJSON bool
		wantTab  string
	}{
		{"fill after double dash", []string{"fill", "@e1", "--", "--json"}, `{"ref":"@e1","text":"--json"}`, false, ""},
		{"type after double dash", []string{"type", "--", "--json"}, `{"text":"--json"}`, false, ""},
		{"type json flag plus literal json", []string{"type", "--json", "--", "--json"}, `{"text":"--json"}`, true, ""},
		{"find text value is --json", []string{"find", "--text", "--json"}, `{"text":"--json"}`, false, ""},
		{"find text value --json plus trailing --json", []string{"find", "--text", "--json", "--json"}, `{"text":"--json"}`, true, ""},
		{"find text value is --help", []string{"find", "--text", "--help"}, `{"text":"--help"}`, false, ""},
		{"type after double dash is --help", []string{"type", "--", "--help"}, `{"text":"--help"}`, false, ""},
		{"type literal word help", []string{"type", "help"}, `{"text":"help"}`, false, ""},
		{"tabs trailing --json", []string{"tabs", "--json"}, ``, true, ""},
		{"replay trailing --json", []string{"replay", "demo:sample", "--json"}, `{"demo":{"version":0,"url":"","steps":null},"ref":"demo:sample"}`, true, ""},
		{"replay --tab value is --json", []string{"replay", "demo:sample", "--tab", "--json"}, `{"demo":{"version":0,"url":"","steps":null},"ref":"demo:sample"}`, false, "--json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := parseBrowserStep(tc.words)
			if err != nil {
				t.Fatalf("parseBrowserStep(%v): %v", tc.words, err)
			}
			if string(st.params.Args) != tc.wantArgs {
				t.Errorf("args = %s, want %s", st.params.Args, tc.wantArgs)
			}
			if st.asJSON != tc.wantJSON {
				t.Errorf("asJSON = %v, want %v", st.asJSON, tc.wantJSON)
			}
			if tc.wantTab != "" && st.params.Tab != tc.wantTab {
				t.Errorf("tab = %q, want %q", st.params.Tab, tc.wantTab)
			}
		})
	}
	for _, words := range [][]string{
		{"type", "--help"},
		{"type", "-h"},
		{"screenshot", "--help"},
		{"pdf", "-h"},
		{"eval", "--help"},
		{"ask-user", "--help"},
		{"open", "--help"},
		{"find", "--help"},
		{"replay", "--help"},
		{"replay", "demo:sample", "-h"},
	} {
		if _, err := parseBrowserStep(words); !errors.Is(err, flag.ErrHelp) {
			t.Errorf("parseBrowserStep(%v) = %v, want flag.ErrHelp", words, err)
		}
	}
	if _, err := parseBrowserStep([]string{"nope", "--help"}); err == nil || errors.Is(err, flag.ErrHelp) || control.ExitCode(err) != control.CodeUsage {
		t.Errorf("parseBrowserStep(nope --help) = %v, want exit 2 usage error", err)
	}
}

// Regression for cli-browser-and-channel-help-dispatches-rpcs-and-pluck-corrupts-json-values:
// subcommand -h/--help must print help and exit 0 without dispatching live
// control RPCs or creating ./--help files, while literal "--json" payloads and
// trailing "--json" flags dispatch the exact expected RPC payload.
func TestBrowserSubcommandHelpNoRPCAndLiteralJSONPayload(t *testing.T) {
	cliHome(t)
	var rpcCount atomic.Int32
	calls := make(chan browser.Params, 8)
	srv := control.NewServer()
	srv.Handle(browser.Method, func(ctx context.Context, request control.Request) (any, error) {
		rpcCount.Add(1)
		var p browser.Params
		if err := json.Unmarshal(request.Params, &p); err != nil {
			return nil, err
		}
		calls <- p
		return map[string]any{"ok": true}, nil
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Listen(socket); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })

	workDir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	helpCases := [][]string{
		{"type", "--help"},
		{"type", "-h"},
		{"screenshot", "--help"},
		{"pdf", "--help"},
		{"eval", "--help"},
		{"ask-user", "--help"},
		{"open", "--help"},
		{"goto", "-h"},
		{"press", "--help"},
		{"find", "--help"},
		{"click", "--help"},
		{"close", "--help"},
		{"tabs", "--help"},
		{"replay", "--help"},
		{"replay", "demo:x", "-h"},
		{"batch", "--help"},
		{"batch", "--bail", "-h"},
		{"mcp", "--help"},
		{"mcp", "-h"},
		{"--json", "type", "--help"},
	}
	for _, args := range helpCases {
		out, err := capture(t, func() error { return browserCommand(args) })
		if err != nil {
			t.Errorf("browserCommand(%v): err = %v, want nil", args, err)
		}
		if !strings.Contains(out, "argo browser") {
			t.Errorf("browserCommand(%v): stdout lacked browserHelp: %q", args, out)
		}
	}
	if rpcCount.Load() != 0 {
		t.Fatalf("subcommand help dispatched %d live RPCs, want 0", rpcCount.Load())
	}
	if entries, err := os.ReadDir(workDir); err != nil || len(entries) != 0 {
		t.Fatalf("subcommand help wrote files in cwd: entries=%v err=%v", entries, err)
	}

	// Unknown subcommand with --help still returns exit 2 and dispatches 0 RPCs.
	if err := browserCommand([]string{"nope", "--help"}); commandExitCode(err) != control.CodeUsage {
		t.Fatalf("browserCommand(nope --help): exit %d (err %v), want %d", commandExitCode(err), err, control.CodeUsage)
	}
	if rpcCount.Load() != 0 {
		t.Fatalf("unknown subcommand --help dispatched %d RPCs, want 0", rpcCount.Load())
	}

	// End-to-end through browserCommand: literal "--json" after "--" and after "--text" is preserved.
	for _, tc := range []struct {
		args     []string
		wantOp   string
		wantArgs string
		wantJSON bool
	}{
		{[]string{"fill", "@e1", "--", "--json"}, "fill", `{"ref":"@e1","text":"--json"}`, false},
		{[]string{"type", "--", "--json"}, "type", `{"text":"--json"}`, false},
		{[]string{"find", "--text", "--json"}, "find", `{"text":"--json"}`, false},
		{[]string{"tabs", "--json"}, "tabs", ``, true},
		{[]string{"batch", "--bail", "--json", `type -- --json`}, "batch", ``, true},
	} {
		out, err := capture(t, func() error { return browserCommand(tc.args) })
		if err != nil {
			t.Fatalf("browserCommand(%v): %v", tc.args, err)
		}
		p := <-calls
		if p.Op != tc.wantOp {
			t.Errorf("browserCommand(%v): op = %q, want %q", tc.args, p.Op, tc.wantOp)
		}
		if tc.wantArgs != "" && string(p.Args) != tc.wantArgs {
			t.Errorf("browserCommand(%v): args = %s, want %s", tc.args, p.Args, tc.wantArgs)
		}
		if tc.wantOp == "batch" {
			if !p.Bail || len(p.Commands) != 1 || string(p.Commands[0].Args) != `{"text":"--json"}` {
				t.Errorf("batch payload = %+v", p)
			}
		}
		if tc.wantJSON && !strings.HasPrefix(strings.TrimSpace(out), "{") {
			t.Errorf("browserCommand(%v): expected JSON stdout, got %q", tc.args, out)
		}
	}
}
