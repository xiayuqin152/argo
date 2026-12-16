package sessions

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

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
