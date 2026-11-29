package sessions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// S5: the conclusion is usually in an Agent answer after several questions
// that repeat the keyword; the answer must win a snippet place.
func TestSearchPrefersAssistantHitsOverEarlierUserHits(t *testing.T) {
	ix, home, _ := newIndex(t)
	var records []any
	for i := 0; i < 4; i++ {
		records = append(records, claudeRecord("user", fmt.Sprintf("第 %d 次问 NEEDLE5", i), fmt.Sprintf("2026-10-31T10:00:0%dZ", i)))
	}
	records = append(records, claudeRecord("assistant", "结论：NEEDLE5 是限流", "2026-10-31T10:00:09Z"))
	writeClaudeSession(t, home, "5f0c6a7e-0000-4000-8000-000000000501", claudeJSONL(t, records...))
	res := search(t, ix, "NEEDLE5", "", false, false)
	if len(res.Sessions) != 1 {
		t.Fatalf("sessions: %+v", res.Sessions)
	}
	m := res.Sessions[0].Matches
	if got := strings.Join(roles(m), ","); got != "assistant,user,user" {
		t.Fatalf("roles = %s (%+v)", got, m)
	}
	if !strings.Contains(m[0].Snippet, "结论") || !strings.Contains(m[1].Snippet, "第 0 次") {
		t.Fatalf("snippets: %+v", m)
	}
}

// S2: a match carries its record's byte offset, a page cursor that opens
// the read-only page at that record.
func TestSearchMatchOffsetIsTheRecordStart(t *testing.T) {
	ix, home, _ := newIndex(t)
	body := claudeJSONL(t,
		claudeRecord("user", "开场白", "2026-10-31T10:00:00Z"),
		claudeRecord("assistant", "前面的回答", "2026-10-31T10:00:01Z"),
		claudeRecord("assistant", "命中 NEEDLE2 的回答", "2026-10-31T10:00:02Z"),
	)
	path := writeClaudeSession(t, home, "5f0c6a7e-0000-4000-8000-000000000502", body)
	res := search(t, ix, "NEEDLE2", "", false, false)
	if len(res.Sessions) != 1 || len(res.Sessions[0].Matches) != 1 {
		t.Fatalf("result: %+v", res.Sessions)
	}
	off := res.Sessions[0].Matches[0].Offset
	if want := int64(strings.LastIndex(strings.TrimSuffix(body, "\n"), "\n") + 1); off != want {
		t.Fatalf("offset = %d, want the third record (%d)", off, want)
	}
	p, err := ReadPageAround(context.Background(), "claude", path, off)
	if err != nil {
		t.Fatal(err)
	}
	if got := pageTexts(p); len(got) != 3 || got[2] != "命中 NEEDLE2 的回答" {
		t.Fatalf("page around the hit: %q", got)
	}
}

// S3: Include limits the sessions before ripgrep reads anything, so the
// limit counts the included sessions only.
func TestSearchIncludeLimitsTheCandidates(t *testing.T) {
	ix, home, _ := newIndex(t)
	for i, cwd := range []string{"/ws/a", "/ws/b", "/ws/a/sub"} {
		r := claudeRecord("user", "NEEDLE3 in "+cwd, fmt.Sprintf("2026-10-31T10:00:0%dZ", i))
		r["cwd"] = cwd
		writeClaudeSession(t, home, fmt.Sprintf("5f0c6a7e-0000-4000-8000-00000000030%d", i), claudeJSONL(t, r))
	}
	res, err := ix.Search(context.Background(), SearchOptions{
		Query: "NEEDLE3", RG: searchRG(t), Limit: 5,
		Include: func(s Session) bool { return s.CWD == "/ws/a" || strings.HasPrefix(s.CWD, "/ws/a/") },
	})
	if err != nil {
		t.Fatal(err)
	}
	var cwds []string
	for _, s := range res.Sessions {
		cwds = append(cwds, s.CWD)
	}
	sort.Strings(cwds)
	if strings.Join(cwds, ",") != "/ws/a,/ws/a/sub" {
		t.Fatalf("included sessions: %v", cwds)
	}
}

// S11: a scan neither reads nor hashes a file whose size and mtime did not
// change (transcripts and Codex's session_index.jsonl); a new mtime does.
func TestUnchangedFilesAreNotReadAgain(t *testing.T) {
	ix, home, _ := newIndex(t)
	ctx := context.Background()
	cid := "5f0c6a7e-0000-4000-8000-000000000b01"
	transcript := filepath.Join(home, ".claude", "projects", "-p", cid+".jsonl")
	xid := "0199aaaa-0000-7000-8000-000000000b02"
	index := filepath.Join(home, ".codex", "session_index.jsonl")
	writeFile(t, filepath.Join(home, ".codex", "sessions", "2026", "11", "06", "rollout-"+xid+".jsonl"),
		`{"type":"session_meta","timestamp":"2026-11-06T10:00:00Z","payload":{"id":"`+xid+`","cwd":"/p"}}`+"\n")
	write := func(prompt, thread string) {
		writeFile(t, transcript, `{"type":"user","sessionId":"`+cid+`","cwd":"/p","message":{"content":"`+prompt+`"}}`+"\n")
		writeFile(t, index, `{"id":"`+xid+`","thread_name":"`+thread+`"}`+"\n")
	}
	seen := func() (string, string) {
		list, err := ix.List(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, s := range list {
			got[s.ID] = map[string]string{"claude": s.FirstPrompt, "codex": s.NativeTitle}[s.Engine]
		}
		return got[cid], got[xid]
	}
	write("旧提示", "旧线程名")
	if p, n := seen(); p != "旧提示" || n != "旧线程名" {
		t.Fatalf("first scan: %q %q", p, n)
	}
	stamps := map[string]os.FileInfo{}
	for _, f := range []string{transcript, index} {
		stamps[f], _ = os.Stat(f)
	}
	write("新提示", "新线程名") // same byte length
	for f, info := range stamps {
		if err := os.Chtimes(f, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	if p, n := seen(); p != "旧提示" || n != "旧线程名" {
		t.Fatalf("unchanged size and mtime must not be read again: %q %q", p, n)
	}
	later := time.Now().Add(time.Minute)
	for f := range stamps {
		if err := os.Chtimes(f, later, later); err != nil {
			t.Fatal(err)
		}
	}
	if p, n := seen(); p != "新提示" || n != "新线程名" {
		t.Fatalf("a new mtime is read: %q %q", p, n)
	}
}

func TestSearchTerms(t *testing.T) {
	for q, want := range map[string]string{
		"redis  超时":     "redis|超时",
		`"redis 超时" 根因`: "redis 超时|根因",
		"「上游 限流」 429":   "上游 限流|429",
		"“a b”":         "a b",
		"a a b":         "a|b",
		`"a b`:          `"a|b`,
		"*.go [x] a?":   "*.go|[x]|a?",
		"单词":            "单词",
	} {
		if got := strings.Join(searchTerms(q), "|"); got != want {
			t.Errorf("searchTerms(%q) = %q, want %q", q, got, want)
		}
	}
}

// S4: the words of a query may sit in different messages of one session;
// a session missing any of them is not a hit, and a quoted phrase stays a
// phrase. Every word is highlighted.
func TestSearchWordsAreANDedPerSession(t *testing.T) {
	ix, home, _ := newIndex(t)
	sessions := map[string][]any{
		"5f0c6a7e-0000-4000-8000-000000000c01": {claudeRecord("user", "redis 连接很慢", "2026-11-01T10:00:00Z"), claudeRecord("assistant", "原因是超时设置", "2026-11-01T10:00:01Z")},
		"5f0c6a7e-0000-4000-8000-000000000c02": {claudeRecord("user", "只有 redis", "2026-11-01T10:00:00Z")},
		"5f0c6a7e-0000-4000-8000-000000000c03": {claudeRecord("user", "看看", "2026-11-01T10:00:00Z"), claudeRecord("assistant", "redis 超时 连在一起", "2026-11-01T10:00:01Z")},
	}
	for id, records := range sessions {
		writeClaudeSession(t, home, id, claudeJSONL(t, records...))
	}
	// The CLI writes "type" before "message" in user records, so a prompt
	// is classified before decoding; after three user snippets the session
	// still needs the prompt with the other word.
	c04 := "5f0c6a7e-0000-4000-8000-000000000c04"
	var cli strings.Builder
	for i, text := range []string{"redis 一", "redis 二", "redis 三", "终于超时了"} {
		fmt.Fprintf(&cli, `{"parentUuid":null,"isSidechain":false,"type":"user","message":{"role":"user","content":%q},"uuid":"u%d","timestamp":"2026-11-01T10:00:0%dZ","cwd":"/work/proj","sessionId":"%s"}`+"\n", text, i, i, c04)
	}
	writeClaudeSession(t, home, c04, cli.String())
	ids := func(res SearchResult) string {
		var out []string
		for _, s := range res.Sessions {
			out = append(out, s.ID[len(s.ID)-3:])
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}
	res := search(t, ix, "redis 超时", "", false, false)
	if got := ids(res); got != "c01,c03,c04" {
		t.Fatalf("redis AND 超时: %s", got)
	}
	for _, s := range res.Sessions {
		if s.ID[len(s.ID)-3:] != "c01" {
			continue
		}
		var hits []string
		for _, m := range s.Matches {
			chars := []rune(m.Snippet)
			for _, r := range m.Ranges {
				hits = append(hits, string(chars[r[0]:r[1]]))
			}
		}
		sort.Strings(hits)
		if strings.Join(hits, ",") != "redis,超时" {
			t.Fatalf("both words highlighted across the session's snippets: %v (%+v)", hits, s.Matches)
		}
	}
	if got := ids(search(t, ix, `"redis 超时"`, "", false, false)); got != "c03" {
		t.Fatalf("a quoted phrase matches as written: %s", got)
	}
	if got := ids(search(t, ix, "redis", "", false, false)); got != "c01,c02,c03,c04" {
		t.Fatalf("one word: %s", got)
	}
}

// S6: the dispatch boilerplate in front of a first prompt is not its theme.
func TestPromptTheme(t *testing.T) {
	for prompt, want := range map[string]string{
		"你是 Argo 的 worker（Claude Sonnet）：**规模与长时间运行**":         "规模与长时间运行",
		"先读 `/tmp/x/common.md`，里面的规则全部适用。## 任务：在 Argo 全局找 bug": "在 Argo 全局找 bug",
		"你是只读调研员。任务：为客服机器人调研":                                  "为客服机器人调研",
		"完整阅读/tmp/x/R4.md，你只负责 R5 attempt-03":                  "你只负责 R5 attempt-03",
		"<task>修复登录 429</task>":                                "修复登录 429",
		"You are a reviewer. Check the diff":                   "Check the diff",
		"# palette_ia：命令面板":                                    "palette_ia：命令面板",
		"读一下这个报错，看看原因":                                         "读一下这个报错，看看原因",
		"你是谁":                                                  "你是谁",
		"修复 *.go 里的 [x] 问题":                                    "修复 *.go 里的 [x] 问题",
	} {
		if got := PromptTheme(prompt); got != want {
			t.Errorf("PromptTheme(%q) = %q, want %q", prompt, got, want)
		}
	}
}

// errAfter is a context that is cancelled after n Err calls: a scan
// interrupted in the middle of a transcript.
type errAfter struct {
	context.Context
	n int
}

func (c *errAfter) Err() error {
	if c.n--; c.n < 0 {
		return context.Canceled
	}
	return nil
}

// S11: a scan cancelled in the middle of a file must not record the file as
// seen: the next scan reads the rest instead of skipping it as unchanged.
func TestInterruptedScanReadsTheFileAgain(t *testing.T) {
	ix, home, _ := newIndex(t)
	id := "5f0c6a7e-0000-4000-8000-000000000b03"
	var records []any
	for i := 0; i < 2000; i++ {
		records = append(records, claudeRecord("user", fmt.Sprintf("第 %d 问", i), fmt.Sprintf("2026-11-01T10:%02d:%02dZ", i/60%60, i%60)))
	}
	writeClaudeSession(t, home, id, claudeJSONL(t, records...))
	_, _ = ix.List(&errAfter{Context: context.Background(), n: 4}, "") // stops inside the file
	list, err := ix.List(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Messages != 2000 {
		t.Fatalf("after the interruption: %+v", list)
	}
}

// S6 end to end in the index: a first prompt's role line is not the title.
func TestSessionTitleDropsBoilerplate(t *testing.T) {
	ix, home, _ := newIndex(t)
	writeClaudeSession(t, home, "5f0c6a7e-0000-4000-8000-000000000d01", claudeJSONL(t, claudeRecord("user", "你是 worker，修复登录 429", "2026-11-01T10:00:00Z")))
	list, err := ix.List(context.Background(), "")
	if err != nil || len(list) != 1 || list[0].Title != "修复登录 429" || list[0].FirstPrompt != "你是 worker，修复登录 429" {
		t.Fatalf("title %+v %v", list, err)
	}
}
