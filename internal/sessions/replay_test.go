package sessions

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestHistoryIndexSnapshot(t *testing.T) {
	ix, home, _ := newIndex(t)
	const row = `{"type":"user","message":{"content":"hello"}}` + "\n"
	path := writeClaudeSession(t, home, sidBusy, row+row[:12])
	saved := recordReader
	t.Cleanup(func() { recordReader = saved })
	// Complete the second row after the index has captured its size.
	recordReader = func(f *os.File) io.Reader {
		appendFile(t, path, row[12:])
		return saved(f)
	}
	st, _, err := ix.update(t.Context(), "claude", home, path, nil)
	if err != nil || st == nil || st.Messages != 1 || st.Offset != int64(len(row)) {
		t.Errorf("index read past captured size: %+v err=%v", st, err)
	}
	recordReader = saved
	st, _, err = ix.update(t.Context(), "claude", home, path, st)
	if err != nil || st == nil || st.Messages != 2 || st.Offset != st.Size {
		t.Fatalf("next scan missed completed row: %+v err=%v", st, err)
	}
	appendFile(t, path, row)
	recordReader = func(f *os.File) io.Reader {
		writeFile(t, path+".new", row)
		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
		return saved(f)
	}
	if next, changed, err := ix.update(t.Context(), "claude", home, path, st); !errors.Is(err, ErrSourceChanged) || changed || next != st {
		t.Errorf("index published replaced file: changed=%v err=%v", changed, err)
	}
}

func TestHistoryIndexRegrowth(t *testing.T) {
	ix, home, cache := newIndex(t)
	// A truncate and rewrite can keep the first 4 KiB and the newline
	// at the old cursor while changing the last indexed question.
	const row = `{"type":"user","message":{"content":"old"}}` + "\n"
	body := strings.Repeat("{}\n", headBytes/3+1) + row
	path := writeClaudeSession(t, home, sidBusy, body)
	s, ok, err := ix.Lookup(t.Context(), "claude", sidBusy)
	if err != nil || !ok || s.FirstPrompt != "old" {
		t.Fatalf("lookup: ok=%v err=%v", ok, err)
	}
	appendFile(t, path, "{}\n")
	prev, saved := ix.states[path], recordReader
	t.Cleanup(func() { recordReader = saved })
	recordReader = func(f *os.File) io.Reader {
		writeFile(t, path, strings.Replace(body, "old", "new", 1)+"{}\n{}\n")
		return saved(f)
	}
	if next, changed, err := ix.update(t.Context(), s.Engine, s.Home, path, prev); !errors.Is(err, ErrSourceChanged) || changed || next != prev {
		t.Errorf("published mixed history: changed=%v err=%v", changed, err)
	}
	recordReader = saved
	if _, err := s.ReadPageAround(t.Context(), 0); !errors.Is(err, ErrSourceChanged) {
		t.Errorf("stale cursor accepted rewritten question: %v", err)
	}
	fresh, ok, err := New(Options{CacheDir: cache}).Lookup(t.Context(), "claude", sidBusy)
	if err != nil || !ok || fresh.FirstPrompt != "new" || fresh.Messages != 1 {
		t.Errorf("stale index after regrowth: first=%q messages=%d err=%v", fresh.FirstPrompt, fresh.Messages, err)
	}
}

func TestHistorySearchSource(t *testing.T) {
	ix, home, _ := newIndex(t)
	const row = `{"type":"user","sessionId":"` + sidBusy + `","cwd":"/work","message":{"content":"old"}}` + "\n"
	path := writeClaudeSession(t, home, sidBusy, row)
	s, ok, err := ix.Lookup(t.Context(), "claude", sidBusy)
	if err != nil || !ok {
		t.Fatalf("lookup: ok=%v err=%v", ok, err)
	}
	check := func(opt SearchOptions) {
		t.Helper()
		opt.RG = searchRG(t)
		if res, err := ix.Search(t.Context(), opt); !errors.Is(err, ErrSourceChanged) || len(res.Sessions) != 0 {
			t.Errorf("search attributed replacement to old session: hits=%d err=%v", len(res.Sessions), err)
		}
	}
	next := strings.Replace(row, "old", "new", 1)
	// The last term can determine a match even when all snippets are full.
	writeFile(t, path, strings.Repeat(strings.Replace(row, "old", "old text", 1), 3)+strings.Replace(next, "/work", "/other", 1))
	check(SearchOptions{Cached: true, Query: "old new"})
	writeFile(t, path+".new", next)
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	check(SearchOptions{Candidates: []Session{s}, Query: "new"})
	check(SearchOptions{Cached: true, Query: "new"})
	check(SearchOptions{Cached: true, IdentitiesOnly: true, Query: "new"})
	if _, err := s.ReadPageAround(t.Context(), 0); !errors.Is(err, ErrSourceChanged) {
		t.Errorf("jump into replacement: %v", err)
	}
	if _, _, err := s.ReadAll(t.Context()); !errors.Is(err, ErrSourceChanged) {
		t.Errorf("exported replacement: %v", err)
	}
}

func TestHistoryShortReplayRead(t *testing.T) {
	const row = `{"type":"user","uuid":"q","message":{"content":"one"}}` + "\n"
	size := int64(len(row))
	if records, _, err := readAllFrom(t.Context(), "claude", strings.NewReader(row), size+1); !errors.Is(err, ErrSourceChanged) || len(records) != 0 {
		t.Errorf("export accepted a short read: records=%d err=%v", len(records), err)
	}
	path := filepath.Join(t.TempDir(), "replay.jsonl")
	writeFile(t, path, row)
	f, _, err := openTranscript(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// Without the LF the first window is valid JSON, but not physical EOF.
	for end, want := range map[int64]error{size - 1: nil, size + 1: ErrSourceChanged} {
		err := walkReplay(t.Context(), f, 0, end, maxRecord, func([]byte) bool { return true }, func(_, _ int64, line []byte) (bool, error) {
			if end < size || string(line) != row {
				t.Errorf("visited a partial record at %d", end)
			}
			return true, nil
		})
		if !errors.Is(err, want) {
			t.Errorf("window end=%d: got %v, want %v", end, err, want)
		}
	}
}

func TestHistorySearchTail(t *testing.T) {
	const message = `{"type":"response_item","payload":{"type":"message","role":"assistant","content":"needle"}}`
	const event = `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"reply","content":[{"type":"Text","text":"needle"}]}}}`
	for _, body := range []string{message, "{}\n" + message, message + "\n" + event, message + "\n" + event[:len(event)-1], event + "\n" + message + strings.Repeat(" ", 300<<10)} {
		path := filepath.Join(t.TempDir(), "tail.jsonl")
		writeFile(t, path, body)
		s := Session{Engine: "codex", Transcript: path}
		res, err := New(Options{}).Search(t.Context(), SearchOptions{Candidates: []Session{s}, Query: "needle", RG: searchRG(t)})
		if err != nil || len(res.Sessions) != 1 || len(res.Sessions[0].Matches) != 1 {
			t.Errorf("search should find one answer: %+v err=%v", res.Sessions, err)
			continue
		}
		offset := res.Sessions[0].Matches[0].Offset
		p, err := s.ReadPageAround(t.Context(), offset)
		if err != nil || !slices.Equal(pageTexts(p), []string{"needle"}) || p.Records[0].Offset != offset {
			t.Errorf("unreadable search hit: %q err=%v", pageTexts(p), err)
		}
		records, _, err := ReadAll(t.Context(), s.Engine, path)
		if err != nil || len(records) != 1 || len(records[0].Entries) != 1 || records[0].Entries[0].Text != "needle" {
			t.Errorf("export should contain one answer: %d records err=%v", len(records), err)
		}
		// A live poll can only advance to a newline, even for valid JSON.
		end := int64(strings.LastIndexByte(body, '\n') + 1)
		if p, err := s.ReadPageAfter(t.Context(), end, 1); err != nil || p.End != end || len(p.Records) != 0 {
			t.Errorf("poll advanced into unfinished line: end=%d err=%v", p.End, err)
		}
	}
}

func TestChatReplaySharedAcrossWindows(t *testing.T) {
	const answer = `{"type":"assistant","uuid":"a","message":{"content":"answer"}}` + "\n"
	padding := strings.Repeat(`{"type":"progress","data":"`+strings.Repeat("x", 128)+"\"}\n", 2048)
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	writeFile(t, path, padding+answer+answer)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	at := int64(len(padding) + len(answer))
	cursor := fmt.Sprintf("%d:0", at)
	first, err := ReadChatPageAfter(t.Context(), "claude", path, at)
	if err != nil || len(first.Records) != 0 || first.End != info.Size() {
		t.Fatalf("first read: %+v %v", first, err)
	}
	// The second window has enough time for its page, not the 2048 prior records.
	short := &boundedCancelSequenceContext{Context: t.Context(), remaining: 128}
	second, err := ReadBoundedChatPage(short, "claude", path, cursor, "after", boundedIdentity())
	if err != nil || len(second.Items) != 0 || second.Size != first.Size {
		t.Fatalf("repeat scan: %+v %v", second, err)
	}
	if around := boundedPage(t, "claude", path, cursor, "around"); len(around.Items) != 1 {
		t.Fatal("around lost its selected replay")
	}

	// Change only the earlier ID, keeping the path, inode, mtime and page
	// keys identical. Then truncate and grow past the old EOF in one write.
	other := strings.Replace(answer, `"a"`, `"b"`, 1)
	for i, prefix := range []string{other, answer} {
		writeFile(t, path, padding+prefix+answer+strings.Repeat("\n", i))
		if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
		p, err := ReadChatPageAfter(t.Context(), "claude", path, at)
		if err != nil || len(p.Records) != 1-i || p.End != info.Size()+int64(i) {
			t.Fatalf("rewrite %d: %+v %v", i, p, err)
		}
	}
}

type replayContext struct {
	context.Context
	scan, wait chan struct{}
}

func (c *replayContext) Err() error {
	if c.scan != nil {
		close(c.scan)
		c.scan = nil
		<-c.Context.Done()
	}
	return c.Context.Err()
}

func (c *replayContext) Done() <-chan struct{} {
	if c.wait != nil {
		close(c.wait)
		c.wait = nil
	}
	return c.Context.Done()
}

func TestChatReplayConcurrentCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	const answer = `{"type":"assistant","uuid":"a","message":{"content":"answer"}}` + "\n"
	other := strings.Replace(answer, `"a"`, `"b"`, 1)
	writeFile(t, path, strings.Repeat(" ", pageChunk)+"\n"+answer+answer+other)
	f, stamp, size, err := openTranscriptContext(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := stamp.WaitStable(t.Context()); err != nil {
		t.Fatal(err)
	}
	next := size - int64(len(other))
	at := next - int64(len(answer))
	read := func(ctx context.Context) <-chan error {
		result := make(chan error, 1)
		go func() {
			keys := pageKeys{at: {kind: "assistant", id: "a"}, next: {kind: "assistant", id: "b"}}
			err := keys.resolvePage(ctx, f, replayWindow{stamp, "claude", true, size, -1})
			if err == nil && (len(keys) != 1 || keys[at].id != "a") {
				err = errors.New("incorrect replay after cancelled scan")
			}
			result <- err
		}()
		return result
	}
	leader, cancel := context.WithCancel(t.Context())
	defer cancel()
	scanning, waiting := make(chan struct{}), make(chan struct{})
	first := read(&replayContext{Context: leader, scan: scanning})
	select {
	case <-scanning:
	case err := <-first:
		t.Fatalf("reader skipped scan: %v", err)
	}
	follower := read(&replayContext{Context: t.Context(), wait: waiting})
	select {
	case <-waiting:
	case err := <-follower:
		t.Fatalf("reader did not join in-flight scan: %v", err)
	}
	cancelled, stop := context.WithCancel(t.Context())
	stop()
	if err := <-read(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter: %v", err)
	}
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled scan: %v", err)
	}
	if err := <-follower; err != nil {
		t.Fatal(err)
	}
}

func TestCodexReplayAcrossPageBoundary(t *testing.T) {
	const answer = `{"type":"response_item","payload":{"type":"message","role":"assistant","content":"same"}}` + "\n"
	const event = `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a","content":"same"}}}` + "\n"
	const prompt = `{"type":"response_item","payload":{"type":"message","role":"user","content":"next"}}` + "\n"
	named := strings.Replace(answer, `"role"`, `"id":"a","role"`, 1)
	padding := strings.Repeat(" ", pageHead) + "\n"
	for _, tc := range []struct {
		name, earlier, page string
		want                int
	}{
		{"pair after cursor", named + prompt, answer + event, 0},
		{"pair across cursor", named + prompt + event, answer, 0},
		{"escaped key", strings.Replace(named, `"id"`, "\"i\\u0064\"", 1) + prompt, answer + event, 0},
		{"escaped ID", strings.Replace(named, `"a"`, "\"\\u0061\"", 1) + prompt, answer + event, 0},
		{"distant pair", named + prompt + event + padding, answer, 0},
		{"consumed pair", prompt + answer + event, answer, 1},
		{"page-local replay", prompt, answer + event + answer + event, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "chat.jsonl")
			prefix := padding + tc.earlier
			writeFile(t, path, prefix+tc.page)
			at := int64(len(prefix))
			for _, chat := range []bool{true, false} {
				p, err := readPageAfterBudget(t.Context(), "codex", path, at, PageMessages, chat, pageScanBytes)
				if err != nil || len(p.Records) != tc.want || p.End != at+int64(len(tc.page)) {
					t.Fatalf("chat=%v records=%d end=%d err=%v", chat, len(p.Records), p.End, err)
				}
			}
		})
	}
}

func TestClaudeToolRecordReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tools.jsonl")
	data := base64.StdEncoding.EncodeToString(makeSessionsTestPNG(t, 2, 3, false))
	call := func(uuid string) string {
		return fmt.Sprintf(`{"type":"assistant","uuid":%q,"message":{"content":[{"type":"tool_use","id":"same","name":"Read"}]}}`+"\n", uuid)
	}
	receipt := func(parent string, failed bool) string {
		return fmt.Sprintf(`{"type":"user","uuid":"r","parentUuid":%q,"toolUseResult":{"success":%t},"message":{"content":[{"type":"tool_result","tool_use_id":"same","content":[{"type":"image","source":{"type":"base64","data":%q}}]}]}}`+"\n", parent, !failed, data)
	}
	first := call("a") + receipt("a", true)
	writeFile(t, path, first+call("b")+first+receipt("b", false))
	start := int64(len(first))
	p, err := ReadPageAfter(t.Context(), "claude", path, start, PageMessages)
	if _, steps := p.Entries(); err != nil || len(steps) != 1 {
		t.Errorf("history repeated old call: steps=%d err=%v", len(steps), err)
	}
	p, err = ReadChatPageAfter(t.Context(), "claude", path, start)
	if err != nil || len(p.Records) != 2 || p.Records[1].Chat[0].Failed || len(p.Records[1].Chat[0].Images) != 1 {
		t.Errorf("chat repeated old call or image: records=%d err=%v", len(p.Records), err)
	}
	for _, forward := range []bool{false, true} {
		items, _ := walkBounded(t, "claude", path, forward)
		if len(items) != 4 || !items[1].Failed || items[3].Failed || len(items[1].Images) != 1 || len(items[3].Images) != 1 {
			t.Errorf("bounded repeated old call or image: forward=%v items=%d", forward, len(items))
		}
	}
	// A single delegation emits both a display entry and a step.
	task := strings.Replace(call("delegate"), `"name":"Read"`, `"name":"Task","input":{"description":"inspect"}`, 1)
	writeFile(t, path, task+task)
	p, err = ReadPage(t.Context(), "claude", path, 0, PageMessages)
	if entries, steps := p.Entries(); err != nil || len(steps) != 1 || len(entries) != 1 {
		t.Errorf("repeated delegation: steps=%d entries=%d err=%v", len(steps), len(entries), err)
	}
	if records, _, err := ReadAll(t.Context(), "claude", path); err != nil || len(records) != 1 || len(records[0].Steps) != 1 {
		t.Errorf("exported delegation: records=%d err=%v", len(records), err)
	}
}

func TestTranscriptReplayChatPages(t *testing.T) {
	const answer = `{"type":"response_item","payload":{"type":"message","role":"assistant","id":":a:n:1","content":"same"}}` + "\n"
	const blocks = `[{"type":"text","text":"same"},{"type":"text","text":"same"}]`
	for _, tc := range []struct {
		engine, first, padding, replay string
		blocks                         int
	}{
		{"codex", answer, `{"type":"response_item","payload":{"type":"message","role":"assistant","id":":a:n:%d","content":"same"}}`,
			answer, 1},
		{"claude", `{"type":"attachment","uuid":"wrap","attachment":{"type":"queued_command","commandMode":"prompt","origin":{"kind":"human"},"source_uuid":"q","prompt":` + blocks + "}}\n",
			`{"type":"assistant","uuid":"a%d","message":{"content":"same"}}`,
			`{"type":"user","uuid":"q","message":{"content":` + blocks + "}}\n", 2},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "pages.jsonl")
			var body strings.Builder
			body.WriteString(tc.first)
			for i := 0; i < pageSteps-tc.blocks; i++ {
				fmt.Fprintf(&body, tc.padding+"\n", i+2)
			}
			at := int64(body.Len())
			body.WriteString(tc.replay)
			writeFile(t, path, body.String())
			for _, forward := range []bool{true, false} {
				items, pages := walkBounded(t, tc.engine, path, forward)
				if pages != 2 || len(items) != pageSteps || items[0].Offset != 0 || items[len(items)-1].Offset == at {
					t.Fatalf("bounded forward=%v pages=%d items=%d", forward, pages, len(items))
				}
				var cursor int64
				count := 0
				for {
					var p Page
					var err error
					if forward {
						p, err = ReadChatPageAfter(t.Context(), tc.engine, path, cursor)
					} else {
						p, err = ReadChatPage(t.Context(), tc.engine, path, cursor)
					}
					if err != nil || p.Start >= p.End {
						t.Fatalf("cursor=%d window=[%d,%d) err=%v", cursor, p.Start, p.End, err)
					}
					for _, r := range p.Records {
						if r.Offset == at {
							t.Fatal("replay shown instead of first occurrence")
						}
						count += len(r.Chat)
					}
					if forward && p.End == p.Size || !forward && p.Start == 0 {
						break
					}
					cursor = p.Start
					if forward {
						cursor = p.End
					}
				}
				if count != pageSteps {
					t.Fatalf("ordinary forward=%v items=%d", forward, count)
				}
			}
			around, err := ReadChatPageAround(t.Context(), tc.engine, path, at)
			if err != nil || len(around.Records) == 0 || around.Records[len(around.Records)-1].Offset != at {
				t.Fatalf("around lost %d: %v", at, err)
			}
			b := boundedPage(t, tc.engine, path, fmt.Sprintf("%d:0", at), "around")
			if len(b.Items) != tc.blocks || b.Items[0].Offset != at {
				t.Fatalf("bounded around lost blocks at %d", at)
			}
		})
	}
}

func TestCodexReplayHistoryAndSearch(t *testing.T) {
	const anon = `{"type":"response_item","payload":{"type":"message","role":"assistant","turn_id":"one","content":"needle"}}` + "\n"
	const event = `{"type":"event_msg","payload":{"type":"item_completed","turn_id":"one","item":{"type":"AgentMessage","id":"a","phase":"final","content":[{"type":"Text","text":"needle"}]}}}` + "\n"
	const tool = `{"type":"response_item","payload":{"type":"function_call","name":"exec_command"}}` + "\n"
	long := "needle" + strings.Repeat("x", 13000)
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"pair and replay", anon + event + anon + event, 1},
		{"reverse pair", event + anon, 1},
		{"third message", anon + event + anon, 2},
		{"same source", anon + anon, 2},
		{"different IDs", strings.Replace(anon, `"role"`, `"id":"b","role"`, 1) + event, 2},
		{"different turns", anon + strings.Replace(event, "one", "two", 1), 2},
		{"different phases", strings.Replace(anon, `"role"`, `"phase":"commentary","role"`, 1) + event, 2},
		{"tool omitted by rg", anon + tool + event, 2},
		{"distinct after clipping", strings.Replace(anon, "needle", long+"a", 1) + strings.Replace(event, "needle", long+"b", 1), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "pairs.jsonl")
			writeFile(t, path, tc.body)
			page, err := ReadPage(t.Context(), "codex", path, 0, PageMessages)
			if err != nil || len(pageTexts(page)) != tc.want {
				t.Fatalf("history messages=%d err=%v", len(pageTexts(page)), err)
			}
			var texts []string
			for at := int64(0); at < page.Size; {
				next, err := ReadPageAfter(t.Context(), "codex", path, at, 1)
				if err != nil || next.Start != at || next.End <= at {
					t.Fatalf("after %d: end=%d err=%v", at, next.End, err)
				}
				texts = append(texts, pageTexts(next)...)
				at = next.End
			}
			if !slices.Equal(texts, pageTexts(page)) {
				t.Fatalf("one record per page: messages=%d want %d", len(texts), tc.want)
			}
			records, _, err := ReadAll(t.Context(), "codex", path)
			var exported []string
			for _, rec := range records {
				for _, entry := range rec.Entries {
					exported = append(exported, entry.Text)
				}
			}
			if err != nil || len(exported) != len(texts) {
				t.Errorf("export messages=%d want %d, err=%v", len(exported), tc.want, err)
			}
			res, err := New(Options{}).Search(t.Context(), SearchOptions{Candidates: []Session{{Engine: "codex", Transcript: path}}, Query: "needle", RG: searchRG(t)})
			if err != nil || len(res.Sessions) != 1 || len(res.Sessions[0].Matches) != tc.want {
				t.Fatalf("search=%v err=%v", res.Sessions, err)
			}
		})
	}
}

func TestCodexReplayMessageKinds(t *testing.T) {
	ix, home, cache := newIndex(t)
	path := filepath.Join(home, ".codex", "sessions", "2026", "12", "11", "rollout-replay.jsonl")
	const meta = `{"type":"session_meta","payload":{"id":"replay","cwd":"/work"}}` + "\n"
	const user = `{"type":"response_item","payload":{"type":"message","role":"user","id":":q:1","content":"Question"}}` + "\n"
	const notice = `{"type":"response_item","payload":{"type":"function_call","name":"send_message_to_user_async","call_id":"a","arguments":"{\"message\":\"Status update\"}"}}` + "\n"
	const note = `{"type":"response_item","payload":{"type":"message","role":"assistant","id":"a","phase":"commentary","content":"Status confirmed"}}` + "\n"
	final := strings.Replace(note, "commentary", "final_answer", 1)
	empty := strings.Replace(final, "Status confirmed", `\u001b[31m`, 1)
	writeFile(t, path, meta+user+notice+notice+note+note+empty+final+final)
	if res := search(t, ix, "Status confirmed", "codex", false, false); len(res.Sessions) != 1 || len(res.Sessions[0].Matches) != 3 {
		t.Fatalf("notice, progress and answer: %v", res.Sessions)
	}
	p, err := ReadPage(t.Context(), "codex", path, 0, PageMessages)
	entries, _ := p.Entries()
	if err != nil || len(entries) != 3 || !entries[1].Commentary || !entries[2].NativeFinalAnswer {
		t.Fatalf("history entries=%v err=%v", entries, err)
	}
	items, _ := walkBounded(t, "codex", path, false)
	if len(items) != 4 || items[1].Call != "a" || items[2].ID != "a" || items[3].ID != "a" || items[3].Text != "Status confirmed" {
		t.Fatalf("chat items=%v", items)
	}

	// The first question reappears after more IDs than the index retains.
	var batch strings.Builder
	for i := range pageSteps {
		batch.WriteString(strings.Replace(user, ":q:1", fmt.Sprintf(":q:1:%d", i), 1))
	}
	batch.WriteString(strings.NewReplacer(":q:1", ":q:2", "Question", "Next").Replace(user))
	appendFile(t, path, batch.String())
	for _, index := range []*Index{ix, New(Options{CacheDir: cache})} {
		appendFile(t, path, user)
		rows, err := index.List(t.Context(), "")
		if err != nil || len(rows) != 1 || rows[0].Messages != pageSteps+2 || rows[0].RecentPrompt != "Next" {
			t.Fatalf("appended prompt replay: %v err=%v", rows, err)
		}
	}
}

func BenchmarkCodexChatReplay(b *testing.B) {
	path := filepath.Join(b.TempDir(), "codex-double-8k.jsonl")
	var sb strings.Builder
	sb.WriteString(`{"type":"session_meta","payload":{"id":"bench","cwd":"/work"}}` + "\n")
	for i := range 4000 {
		fmt.Fprintf(&sb, `{"type":"event_msg","payload":{"type":"task_started","turn_id":"t%d"}}`+"\n", i)
		fmt.Fprintf(&sb, `{"type":"response_item","payload":{"type":"message","role":"user","id":"u%d","content":"question %d %s"}}`+"\n", i, i, strings.Repeat("q", 64))
		fmt.Fprintf(&sb, `{"type":"response_item","payload":{"type":"message","role":"assistant","content":"answer %d %s"}}`+"\n", i, strings.Repeat("a", 96))
		fmt.Fprintf(&sb, `{"type":"event_msg","payload":{"type":"item_completed","turn_id":"t%d","item":{"type":"AgentMessage","id":"m%d","phase":"final","content":[{"type":"Text","text":"answer %d %s"}]}}}`+"\n", i, i, i, strings.Repeat("a", 96))
		fmt.Fprintf(&sb, `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"t%d"}}`+"\n", i)
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0600); err != nil {
		b.Fatal(err)
	}
	ctx := b.Context()
	b.Run("TailPage", func(b *testing.B) {
		for b.Loop() {
			p, err := ReadChatPage(ctx, "codex", path, 0)
			if err != nil || len(p.Records) == 0 {
				b.Fatalf("ReadChatPage: records=%d err=%v", len(p.Records), err)
			}
		}
	})
	b.Run("Seq8Pages", func(b *testing.B) {
		for b.Loop() {
			var cursor int64
			for range 8 {
				p, err := ReadChatPage(ctx, "codex", path, cursor)
				if err != nil || len(p.Records) == 0 {
					b.Fatalf("ReadChatPage(%d): records=%d err=%v", cursor, len(p.Records), err)
				}
				cursor = p.Start
			}
		}
	})
	b.Run("BoundedTail", func(b *testing.B) {
		id := boundedIdentity()
		for b.Loop() {
			p, err := ReadBoundedChatPage(ctx, "codex", path, "", "before", id)
			if err != nil || len(p.Items) == 0 {
				b.Fatalf("ReadBoundedChatPage: items=%d err=%v", len(p.Items), err)
			}
		}
	})
}
