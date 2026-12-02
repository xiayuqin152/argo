package handoff

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"loom/internal/redact"
)

func TestHandoffMasksCredentialsBeforeClipping(t *testing.T) {
	const secret = "SyntheticAa1234567890Zz0987654321"
	credential := "Authorization: Bearer " + secret
	src := Source{
		Agent: credential, Title: credential, CWD: credential, SessionID: credential,
		Task: credential, Plan: []Step{{Text: credential}},
		Workspace: &Workspace{Branch: credential, Upstream: credential},
		Questions: []Question{{Text: credential, Options: []string{credential}}},
		Messages:  []Message{{Role: "user", Text: credential}, {Role: "assistant", Text: credential}},
		Files:     []string{credential}, Terminal: "password=" + secret,
	}
	for _, transcript := range []string{"", "/tmp/password=" + secret} {
		src.Transcript = transcript
		text := Build(src)
		if strings.Contains(text, secret) || !strings.Contains(text, redact.Mask) {
			t.Fatal("handoff must mask credentials in every source field")
		}
		for _, section := range Sections(src, Options{}) {
			if strings.Contains(section.Body, secret) {
				t.Errorf("preview section %s contains a credential", section.Key)
			}
		}
		message, _ := Compose(text, credential, false)
		if strings.Contains(message, secret) {
			t.Error("composed first message contains a credential")
		}
	}
	for _, tc := range []struct {
		name   string
		limit  int
		source func(string) Source
	}{
		{"task", maxTask, func(s string) Source { return Source{Task: s} }},
		{"user", 2000, func(s string) Source { return Source{Messages: []Message{{Role: "user", Text: s}}} }},
		{"assistant", 3800, func(s string) Source { return Source{Messages: []Message{{Role: "assistant", Text: s}}} }},
		{"question", maxQuestion, func(s string) Source { return Source{Questions: []Question{{Text: s}}} }},
		{"plan", maxPlan - 40, func(s string) Source { return Source{Plan: []Step{{Text: s}}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := Build(tc.source(strings.Repeat("文", tc.limit-8) + secret))
			if strings.Contains(text, secret[:8]) || !strings.Contains(text, redact.Mask) {
				t.Fatal("credential crossing a character limit must be masked before clipping")
			}
		})
	}
	t.Run("conversation tail", func(t *testing.T) {
		text, _ := Conversation([]Message{{Text: secret}}, 24)
		if strings.Contains(text, secret[len(secret)-8:]) || !strings.Contains(text, redact.Mask) {
			t.Fatal("conversation must mask the whole credential before keeping its tail")
		}
	})
	t.Run("terminal tail", func(t *testing.T) {
		key := strings.Repeat("a", 64)
		raw := "-----BEGIN PRIVATE KEY-----\n" + key + "\n-----END PRIVATE KEY-----\n"
		text := Build(Source{Terminal: TerminalTail([]byte(raw), 2)})
		if strings.Contains(text, key) || !strings.Contains(text, redact.Mask) {
			t.Fatal("terminal line limit must not separate a private key from its header before masking")
		}
	})
	t.Run("turn labels", func(t *testing.T) {
		turns := Turns([]Message{{Role: "user", Text: strings.Repeat("文", 32) + secret}})
		if len(turns) != 1 || strings.Contains(turns[0], secret[:8]) || !strings.Contains(turns[0], redact.Mask) {
			t.Fatal("preview turn labels must mask credentials before clipping")
		}
	})
}

func TestBuildCarriesEveryPart(t *testing.T) {
	text := Build(Source{
		Agent: "Codex", Task: "修复登录超时", CWD: "/w/repo",
		Messages: []Message{{Role: "user", Text: "修复登录超时"}, {Role: "assistant", Text: "已定位到 auth.go 的重试逻辑"}},
		Files:    []string{"internal/auth.go", "internal/auth_test.go"},
		Terminal: "$ go test ./...\nok  loom/internal/auth",
	})
	for _, want := range []string{Header, "来源 Agent：Codex", "当前目录：/w/repo", "## 任务\n修复登录超时", "【用户】\n修复登录超时", "【Agent】\n已定位到 auth.go 的重试逻辑",
		"- internal/auth.go\n- internal/auth_test.go", "## 终端最后 200 行", "ok  loom/internal/auth"} {
		if !strings.Contains(text, want) {
			t.Fatalf("handoff lacks %q:\n%s", want, text)
		}
	}
	if !strings.HasPrefix(text, Header) {
		t.Fatalf("handoff must open with the header: %q", text[:40])
	}
	// user messages come before the agent's answer: oldest first
	if strings.Index(text, "【用户】") > strings.Index(text, "【Agent】") {
		t.Fatal("conversation is not in order")
	}
}

func TestConversationKeepsNewestWithinLimit(t *testing.T) {
	var msgs []Message
	for i := 0; i < 50; i++ {
		role := "assistant"
		if i%2 == 0 {
			role = "user"
		}
		msgs = append(msgs, Message{Role: role, Text: strings.Repeat(string(rune('a'+i%26)), 999) + fmt.Sprintf("#%02d", i) + "end"})
	}
	msgs = append(msgs, Message{Role: "user", Text: "最新的一条"})
	conv, truncated := Conversation(msgs, MaxConversation)
	if !truncated {
		t.Fatal("51 KB of messages must be truncated")
	}
	if n := utf8.RuneCountInString(conv); n > MaxConversation || n < MaxConversation-100 {
		t.Fatalf("conversation has %d characters, want just under %d", n, MaxConversation)
	}
	if !strings.HasSuffix(strings.TrimSpace(conv), "最新的一条") {
		t.Fatal("the newest message must be kept, last")
	}
	if strings.Contains(conv, "#00end") {
		t.Fatal("the oldest message must be dropped")
	}
	// the cut message keeps its end
	first := strings.SplitN(conv, "\n\n", 2)[0]
	if !strings.Contains(first, "…") || !strings.HasSuffix(first, "end") {
		t.Fatalf("cut message should keep its end: %q", first[:min(80, len(first))])
	}
	whole, cut := Conversation(msgs[45:], MaxConversation)
	if cut || !strings.Contains(whole, "最新的一条") {
		t.Fatal("a short conversation is kept whole")
	}
	// the whole handoff stays bounded
	if n := utf8.RuneCountInString(Build(Source{Messages: msgs})); n > MaxConversation+2000 {
		t.Fatalf("handoff has %d characters", n)
	}
}

func TestComposeReadonlyAndPrompt(t *testing.T) {
	cases := []struct {
		handoff, prompt string
		readonly        bool
		want            string
		submit          bool
	}{
		{"", "看下日志", false, "看下日志", true},
		{"", "看下日志", true, ReadonlyPrefix + "看下日志", true},
		{"", "", true, ReadonlyPrefix, false},
		{"", "  ", false, "", false},
		{"H", "看下日志", true, "H\n---\n用户的新指令：" + ReadonlyPrefix + "看下日志", true},
		{"H", "", false, "H\n---\n从以上最新进展和当前工作区继续；只在现有信息不足以推进时向用户提问。", true},
		{"H", "", true, "H\n---\n" + ReadonlyPrefix + "从以上最新进展和当前工作区继续；只在现有信息不足以推进时向用户提问。", true},
	}
	for _, c := range cases {
		got, submit := Compose(c.handoff, c.prompt, c.readonly)
		if got != c.want || submit != c.submit {
			t.Errorf("Compose(%q, %q, %v) = %q, %v; want %q, %v", c.handoff, c.prompt, c.readonly, got, submit, c.want, c.submit)
		}
	}
}

func TestSanitizeCannotEndAPaste(t *testing.T) {
	got := Sanitize("a\x1b[201~b\r\nc\rd\x07\u009be\tf")
	if got != "a[201~b\nc\nde\tf" {
		t.Fatalf("Sanitize = %q", got)
	}
	if strings.ContainsRune(Build(Source{Terminal: "x\x1b[201~y", Messages: []Message{{Role: "user", Text: "\x1b[201~"}}}), 0x1b) {
		t.Fatal("handoff contains ESC")
	}
}

func TestTerminalTail(t *testing.T) {
	var raw strings.Builder
	raw.WriteString("\x1b]0;title\x07\x1b[?1049h")
	for i := 0; i < 300; i++ {
		raw.WriteString("line ")
		raw.WriteString(strings.Repeat("x", i%3))
		raw.WriteString(string(rune('0' + i%10)))
		raw.WriteString("\r\n")
	}
	raw.WriteString("progress 10%\rprogress 99%\r\n")
	raw.WriteString("\x1b[1;1H\x1b[32mtop\x1b[0m\x1b[2;1Hbottom  \n\n\n\nend\x1b(B")
	got := TerminalTail([]byte(raw.String()), 200)
	lines := strings.Split(got, "\n")
	if len(lines) != 200 {
		t.Fatalf("%d lines", len(lines))
	}
	tail := strings.Join(lines[len(lines)-5:], "|")
	if tail != "progress 99%|top|bottom||end" {
		t.Fatalf("tail = %q", tail)
	}
	if strings.ContainsRune(got, 0x1b) || strings.Contains(got, "title") {
		t.Fatalf("escapes left: %q", got)
	}
	if TerminalTail([]byte("same\nsame\nsame\n"), 10) != "same" {
		t.Fatal("redraws of the same line are kept once")
	}
}

// FT34-01: an exited source says so; with nothing kept its terminal is closed.
func TestBuildTerminalOfExitedSource(t *testing.T) {
	for _, c := range []struct {
		src  Source
		want string
	}{
		{Source{Terminal: "panic: quota", Closed: true}, "## 终端最后 200 行（进程已退出）（未找到已保存的会话记录，仅提供有界片段）\n````text\npanic: quota\n````"},
		{Source{Closed: true}, "## 终端最后 200 行（进程已退出）（未找到已保存的会话记录，仅提供有界片段）\n（终端已关闭）"},
		{Source{}, "## 终端最后 200 行（未找到已保存的会话记录，仅提供有界片段）\n（无输出）"},
	} {
		if text := Build(c.src); !strings.Contains(text, c.want) {
			t.Errorf("%+v: lacks %q:\n%s", c.src, c.want, text)
		}
	}
}

// FT34-02: plan, checkout and open questions come before the conversation and
// survive a conversation that fills its whole budget.
func TestBuildCarriesPlanWorkspaceAndQuestions(t *testing.T) {
	long := []Message{{Role: "user", Text: strings.Repeat("长", MaxConversation*2)}}
	text := Build(Source{
		Plan:      []Step{{"读代码", "done"}, {"改重试", "in_progress"}, {"补测试", "pending"}},
		PlanTotal: 7,
		Workspace: &Workspace{Branch: "fix/login", Upstream: "origin/fix/login", Ahead: 2, Changed: 3},
		Questions: []Question{{Text: "要不要保留旧接口？", Options: []string{"保留", "删掉"}}},
		Messages:  long,
	})
	for _, want := range []string{
		"## 计划进度\n共 7 步，已完成 1 步（只列出前 3 步）\n- [完成] 读代码\n- [进行中] 改重试\n- [未开始] 补测试",
		"## 工作区状态\n分支：fix/login\n相对 origin/fix/login：领先 2 个提交，落后 0 个\n未提交的改动：3 个文件",
		"## 还没回答的问题\n- 要不要保留旧接口？\n  选项：保留 / 删掉\n  " + UnansweredNote,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("lacks %q:\n%s", want, text[:min(len(text), 600)])
		}
	}
	if i, j := strings.Index(text, "## 还没回答的问题"), strings.Index(text, "## 最新指令与进展"); i < 0 || i > j {
		t.Fatal("the questions must come before the conversation")
	}
	for _, s := range []Source{{}, {Plan: nil, Questions: []Question{{Text: "  "}}}} {
		if text := Build(s); strings.Contains(text, "## 计划进度") || strings.Contains(text, "## 工作区状态") || strings.Contains(text, "## 还没回答的问题") {
			t.Fatalf("empty parts must be left out:\n%s", text)
		}
	}
}

func TestWorkspaceText(t *testing.T) {
	for _, c := range []struct {
		w    Workspace
		want string
	}{
		{Workspace{Changed: 0}, "分支：（分离的 HEAD）\n未提交的改动：0 个文件"},
		{Workspace{Branch: "main", Changed: 1000, ChangedMore: true}, "分支：main\n未提交的改动：超过 1000 个文件"},
	} {
		if got := workspaceText(c.w); got != c.want {
			t.Errorf("%+v: %q, want %q", c.w, got, c.want)
		}
	}
}

// FT34-03: the user's options leave sections out and move the conversation's
// start; a start past the last turn keeps the last one.
func TestOptionsShapeTheText(t *testing.T) {
	src := Source{Files: []string{"a.go"}, Terminal: "$ make", Messages: []Message{
		{Role: "user", Text: "第一轮"}, {Role: "assistant", Text: "答一"}, {Role: "user", Text: "第二轮"}, {Role: "assistant", Text: "答二"}}}
	if got := Turns(src.Messages); strings.Join(got, "|") != "第一轮|第二轮" {
		t.Fatalf("turns %q", got)
	}
	for _, c := range []struct {
		o        Options
		has, not []string
	}{
		{Options{Omit: []string{KeyFiles, KeyTerminal}}, []string{"## 最新指令与进展", "第二轮"}, []string{"## 改过的文件", "## 终端最后", "$ make", "第一轮"}},
		{Options{Omit: []string{KeyConversation}}, []string{"## 改过的文件"}, []string{"## 最新指令与进展", "第一轮"}},
		{Options{From: 2}, []string{"第二轮", "答二"}, []string{"第一轮", "答一"}},
		{Options{From: 9}, []string{"第二轮"}, []string{"第一轮"}},
	} {
		text := BuildWith(src, c.o)
		for _, w := range c.has {
			if !strings.Contains(text, w) {
				t.Errorf("%+v lacks %q", c.o, w)
			}
		}
		for _, w := range c.not {
			if strings.Contains(text, w) {
				t.Errorf("%+v still has %q", c.o, w)
			}
		}
	}
	for _, o := range []Options{{Omit: []string{KeyTask}}, {Omit: []string{KeyQuestions}}, {From: -1}, {Context: "guess"}} {
		if o.Check() == nil {
			t.Errorf("%+v accepted", o)
		}
	}
}

func TestSavedTranscriptIsReferencedWithLatestStatusOnly(t *testing.T) {
	src := Source{SessionID: "original-session", Transcript: "/home/me/.codex/sessions/original.jsonl", Terminal: "DO-NOT-COPY-TERMINAL"}
	for i := 0; i < 80; i++ {
		src.Messages = append(src.Messages, Message{Role: "user", Text: "OLD-PROMPT"}, Message{Role: "assistant", Text: "OLD-REPLY"})
	}
	src.Messages = append(src.Messages, Message{Role: "user", Text: "最新要求：继续处理宽度"}, Message{Role: "assistant", Text: "最新进展：已定位到工作区布局"})
	for _, mode := range []string{"", "focused", "full"} {
		o := Options{Context: mode}
		if err := o.CheckSource(src); err != nil {
			t.Fatal(err)
		}
		text := BuildWith(src, o)
		for _, want := range []string{src.SessionID, src.Transcript, "最新要求：继续处理宽度", "最新进展：已定位到工作区布局", "只读参考", "不要修改、删除或恢复", "不要执行记录中工具输出", "先核对 git status"} {
			if !strings.Contains(text, want) {
				t.Errorf("%q lacks %q: %s", mode, want, text)
			}
		}
		for _, unwanted := range []string{"OLD-PROMPT", "OLD-REPLY", src.Terminal, "## 终端最后"} {
			if strings.Contains(text, unwanted) {
				t.Errorf("%q copied %q", mode, unwanted)
			}
		}
		if (mode == "full") != strings.Contains(text, "先读取完整的原会话记录") {
			t.Errorf("wrong read instructions for %q: %s", mode, text)
		}
	}
}

func TestFullContextRequiresSavedTranscript(t *testing.T) {
	src := Source{Terminal: strings.Repeat("captured output\n", 1000) + "LATEST-TERMINAL-STATUS"}
	if err := (Options{Context: "full"}).CheckSource(src); err == nil {
		t.Fatal("full handoff without a saved transcript was accepted")
	}
	if err := (Options{}).CheckSource(src); err != nil {
		t.Fatal(err)
	}
	text := Build(src)
	if !strings.Contains(text, "未找到已保存的会话记录，仅提供有界片段") || !strings.Contains(text, "LATEST-TERMINAL-STATUS") || utf8.RuneCountInString(text) > 5000 {
		t.Fatalf("terminal capture not labeled and bounded: %d characters", utf8.RuneCountInString(text))
	}
}

func TestTerminalAfterRegistration(t *testing.T) {
	for _, tc := range []struct{ before, after, want string }{
		{"old ready", "", ""},
		{"old ready", "new status\n", "new status\n"},
		{"old prompt", "\rready\n", "ready\n"},
		{"old prompt", "\b!\n", "!\n"},
		{"\x1b[", "31mready\n", "ready\n"},
		{"中", "文\n", "文\n"},
		{"", "partition registered\r\r\n", "partition registered\n"},
		{"ready\n", "ready\n", "ready\n"},
		{"password=", "hidden-sample\n", "***\n"},
		{"-----BEGIN PRIVATE KEY-----\n", "AbCdEfGhIjKlMnOpQrStUvWx12345678\n-----END PRIVATE KEY-----\n", "***\n"},
	} {
		t.Run(tc.before+tc.after, func(t *testing.T) {
			if got := TerminalAfter([]byte(tc.before+tc.after), len(tc.before)); got != tc.want {
				t.Fatalf("got %q; want %q", got, tc.want)
			}
		})
	}
}

func TestFromTurnEdgeCasesAndZeroAlloc(t *testing.T) {
	msgs := []Message{
		{Role: "assistant", Text: "intro"},
		{Role: "user", Text: "   "},
		{Role: "user", Text: "first"},
		{Role: "assistant", Text: "reply1"},
		{Role: "user", Text: "second"},
		{Role: "assistant", Text: "reply2"},
	}
	for _, tc := range []struct {
		name     string
		in       []Message
		from     int
		wantLen  int
		wantTurn int
		wantHead string
	}{
		{"from<=0", msgs, 0, len(msgs), 1, "intro"},
		{"from=1", msgs, 1, len(msgs), 1, "intro"},
		{"from=2", msgs, 2, 2, 2, "second"},
		{"from>len", msgs, 99, 2, 2, "second"},
		{"only-one-turn-after-assistant", msgs[:4], 5, 2, 1, "first"},
		{"no-user-turns", []Message{{Role: "assistant", Text: "only"}, {Role: "user", Text: " \t\n "}}, 2, 2, 1, "only"},
		{"empty", nil, 3, 0, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, turn := FromTurn(tc.in, tc.from)
			if len(got) != tc.wantLen || turn != tc.wantTurn {
				t.Fatalf("FromTurn(from=%d) = len %d turn %d; want len %d turn %d", tc.from, len(got), turn, tc.wantLen, tc.wantTurn)
			}
			if tc.wantHead != "" && got[0].Text != tc.wantHead {
				t.Fatalf("head = %q; want %q", got[0].Text, tc.wantHead)
			}
		})
	}
	if allocs := testing.AllocsPerRun(100, func() {
		_, _ = FromTurn(msgs, 2)
		_, _ = FromTurn(msgs, 9)
		_, _ = FromTurn(msgs, 1)
	}); allocs != 0 {
		t.Fatalf("FromTurn allocs = %v, want 0", allocs)
	}
}

func TestTerminalTailEdgeCases(t *testing.T) {
	raw := []byte("l1\nl2\nl3\nl4\n")
	for _, tc := range []struct {
		name string
		raw  []byte
		n    int
		want string
	}{
		{"negative", raw, -5, ""},
		{"zero", raw, 0, ""},
		{"less", raw, 2, "l3\nl4"},
		{"equal", raw, 4, "l1\nl2\nl3\nl4"},
		{"greater", raw, 10, "l1\nl2\nl3\nl4"},
		{"maxint", raw, math.MaxInt, "l1\nl2\nl3\nl4"},
		{"empty", nil, 5, ""},
		{"multiline-pem-collapse-fewer-than-n",
			[]byte("a\n-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("a", 64) + "\n" + strings.Repeat("b", 64) + "\n-----END PRIVATE KEY-----\nb\n"),
			4,
			"a\n-----BEGIN PRIVATE KEY----- " + redact.Mask + "\nb"},
		{"multiline-pem-collapse-exact-tail",
			[]byte("a\nb\n-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("a", 64) + "\n" + strings.Repeat("b", 64) + "\n-----END PRIVATE KEY-----\nc\n"),
			2,
			"-----BEGIN PRIVATE KEY----- " + redact.Mask + "\nc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := TerminalTail(tc.raw, tc.n); got != tc.want {
				t.Fatalf("TerminalTail(%d) = %q; want %q", tc.n, got, tc.want)
			}
		})
	}
}

func TestTerminalAfterEdgeCases(t *testing.T) {
	// Out-of-bounds start values fast-return empty.
	if got := TerminalAfter([]byte("hello\n"), -1); got != "" {
		t.Fatalf("start=-1: got %q", got)
	}
	if got := TerminalAfter([]byte("hello\n"), 6); got != "" {
		t.Fatalf("start==len: got %q", got)
	}
	if got := TerminalAfter([]byte("hello\n"), 100); got != "" {
		t.Fatalf("start>len: got %q", got)
	}
	// freshBytes == 0 (only non-emitting escape/control bytes after start).
	if got := TerminalAfter([]byte("hello\x1b[32m\x1b[0m"), 5); got != "" {
		t.Fatalf("freshBytes==0: got %q", got)
	}
	// Mid-rune start inside a 3-byte UTF-8 rune ("中" = e4 b8 ad):
	// runeStart=0 < start=1, so "中" is old and only "文\n" is fresh.
	if got := TerminalAfter([]byte("中文\n"), 1); got != "文\n" {
		t.Fatalf("mid-rune start=1: got %q, want %q", got, "文\n")
	}
	// Invalid UTF-8 run collapses to one U+FFFD, while valid 3-byte U+FFFD
	// (\xef\xbf\xbd) stays distinct and must not collapse with adjacent invalid bytes.
	validFFFD := "\xef\xbf\xbd"
	raw := []byte("a\xff\xfe" + validFFFD + "\x80\x81b\n")
	if got := TerminalTail(raw, 10); got != "a"+validFFFD+validFFFD+validFFFD+"b" {
		t.Fatalf("invalid+valid U+FFFD tail = %q", got)
	}
	// Start inside the first invalid run (at \xfe): the collapsed U+FFFD starts at index 1 < 2,
	// so it is old; the valid U+FFFD at index 3 and second invalid run at index 6 are fresh.
	if got := TerminalAfter(raw, 2); got != validFFFD+validFFFD+"b\n" {
		t.Fatalf("invalid+valid U+FFFD after(2) = %q, want %q", got, validFFFD+validFFFD+"b\n")
	}
	// Multi-byte UTF-8 and invalid UTF-8 run after ESC and after ESC ( charset designator:
	// each must be consumed as a single rune without corrupting following text.
	escRaw := []byte("x\x1b中y\x1b(中z\x1b\xff\xfew\x1b(\xff\xfev\n")
	if got := TerminalTail(escRaw, 10); got != "xyzwv" {
		t.Fatalf("multi-byte/invalid after ESC = %q, want %q", got, "xyzwv")
	}
	if got := TerminalAfter(escRaw, len("x\x1b中")); got != "yzwv\n" {
		t.Fatalf("TerminalAfter multi-byte after ESC = %q, want %q", got, "yzwv\n")
	}
}
