package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
)

// testdata/codex-async-ask.jsonl is a real Codex 0.163.0-alpha.5 TUI rollout
// (FT104-03 ②, trimmed to the records the collector reads): the agent asks
// with request_user_input_async, gets {"accepted":true}, keeps running a
// command, and the user answers through the TUI's ⇧← panel mid-turn, which
// records a <send_user_message_question_reply> user message.
func TestCodexAsyncQuestionFromTheRealRollout(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/codex-async-ask.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(data), "\n")
	reply := -1
	for i, l := range lines {
		if strings.Contains(l, "<send_user_message_question_reply>") {
			reply = i
			break
		}
	}
	if reply < 0 {
		t.Fatal("the fixture lost its question reply")
	}
	const id = "01a1af7e-9e18-7a53-bd89-f6ffd00fd453"
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines[:reply], "")), 0600); err != nil {
		t.Fatal(err)
	}
	c := newCodexCollector(model.Agent{ID: id, Status: model.Unknown})
	if err := c.parse(path, id); err != nil {
		t.Fatal(err)
	}
	a := c.agents[id]
	if a.Ask == nil || !a.Ask.Async || a.Ask.ID != "call_Pl2vX34GaspJDgvgXnPvOGfu" || a.Ask.Text != "Pick a color" || strings.Join(a.Ask.Options, "/") != "red/blue" {
		t.Fatalf("async question: %#v", a.Ask)
	}
	// The tool's own AgentMessage item (id = call id, delivery async) is the
	// question echoed, not something the agent said after asking.
	for _, e := range a.Entries {
		if e.Role == "assistant" && strings.HasPrefix(e.Text, "Pick a color") {
			t.Fatalf("the question's echo became an assistant message: %#v", a.Entries)
		}
	}
	appendRaw(t, path, strings.Join(lines[reply:], ""))
	if c.parse(path, id); a.Ask != nil {
		t.Fatalf("the ⇧← panel answer did not clear the question: %#v", a.Ask)
	}
}

// FT104-03 ③: what retires an async question. Measured on 105 real async
// asks (2026-10/11 rollouts): 20 of the 73 ⇧← answers arrived after the
// agent had said more in the same turn, so a later message does not retire
// it; a newer question does (the TUI then answers that one).
func TestCodexAsyncQuestionIsRetiredOnlyByAnAnswerOrANewerQuestion(t *testing.T) {
	t.Parallel()
	ask := func(id, name, title string, second int) object {
		return call(id, name, object{"questions": []any{object{"title": title}}}, second)
	}
	said := native("response_item", object{"type": "message", "id": "m1", "role": "assistant", "phase": "commentary", "content": []any{object{"type": "output_text", "text": "我先继续查平台接口"}}}, 3)
	for _, c := range []struct {
		name  string
		lines []any
		id    string
		async bool
	}{
		{"async ask", []any{ask("q1", "request_user_input_async", "模板 ID？", 2)}, "q1", true},
		{"sync ask", []any{ask("q1", "request_user_input", "模板 ID？", 2)}, "q1", false},
		{"a later message keeps it", []any{ask("q1", "request_user_input_async", "模板 ID？", 2), said}, "q1", true},
		{"a newer sync ask replaces it", []any{ask("q1", "request_user_input_async", "模板 ID？", 2), said, ask("q2", "request_user_input", "可以发布吗？", 4)}, "q2", false},
		{"a newer async ask replaces it", []any{ask("q1", "request_user_input_async", "模板 ID？", 2), ask("q2", "request_user_input_async", "还要别的吗？", 4)}, "q2", true},
		{"its accepted output keeps it", []any{ask("q1", "request_user_input_async", "模板 ID？", 2), native("response_item", object{"type": "function_call_output", "call_id": "q1", "output": `{"accepted":true}`}, 3)}, "q1", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "root.jsonl")
			writeLines(t, path, append([]any{codexMeta("root", "", ""), native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1)}, c.lines...)...)
			col := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
			if err := col.parse(path, "root"); err != nil {
				t.Fatal(err)
			}
			a := col.agents["root"].Ask
			if a == nil || a.ID != c.id || a.Async != c.async {
				t.Fatalf("pending question: %#v", a)
			}
		})
	}
}

func TestCodexAsyncReplyScopingAndParallelSyncOutputs(t *testing.T) {
	t.Parallel()
	parsers := []struct {
		name  string
		parse func(*codexCollector, string, string) error
	}{
		{"wire", (*codexCollector).parse},
		{"generic", codexParseReference},
	}
	ask := func(id, name, title string, sec int) object {
		return call(id, name, object{"questions": []any{object{"title": title}}}, sec)
	}
	replyMsg := func(msgID, body string, sec int) object {
		return native("response_item", object{
			"type": "message",
			"id":   msgID,
			"role": "user",
			"content": []any{object{
				"type": "input_text",
				"text": body,
			}},
		}, sec)
	}
	wrapReply := func(inner string) string {
		return "<send_user_message_question_reply>\n" + inner + "\n</send_user_message_question_reply>"
	}

	cases := []struct {
		name      string
		lines     []any
		wantID    string
		wantAsync bool
	}{
		{
			name: "late q1 reply double-encoded string tuple keeps newer async q2",
			lines: []any{
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r1", wrapReply(`[{"answer":"red","question":"First?","questionItemId":"[\"request_user_input_async\",\"q1\",0]"}]`), 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "late q1 reply direct array tuple keeps newer async q2",
			lines: []any{
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r1", wrapReply(`[{"answer":"red","questionItemId":["request_user_input_async","q1",0]}]`), 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "late q1 reply 2-element array tuple keeps newer async q2",
			lines: []any{
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r1", wrapReply(`[{"answer":"red","questionItemId":["q1",0]}]`), 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "late q1 reply plain string keeps newer async q2",
			lines: []any{
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r1", wrapReply(`[{"answer":"red","questionItemId":"q1"}]`), 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "late q1 reply object keeps newer async q2",
			lines: []any{
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r1", wrapReply(`[{"answer":"red","question_item_id":{"call_id":"q1"}}]`), 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "late q1 reply single JSON object body keeps newer async q2",
			lines: []any{
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r1", wrapReply(`{"answer":"red","callId":"q1"}`), 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "late q1 scoped reply keeps newer sync q2",
			lines: []any{
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input", "Confirm?", 4),
				replyMsg("r1", wrapReply(`[{"answer":"red","questionItemId":"[\"request_user_input_async\",\"q1\",0]"}]`), 6),
			},
			wantID:    "q2",
			wantAsync: false,
		},
		{
			name: "unscoped JSON reply keeps newer sync q2",
			lines: []any{
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input", "Confirm?", 4),
				replyMsg("r1", wrapReply(`[{"answer":"red"}]`), 6),
			},
			wantID:    "q2",
			wantAsync: false,
		},
		{
			name: "plain text unscoped reply keeps newer sync q2",
			lines: []any{
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input", "Confirm?", 4),
				replyMsg("r1", "<send_user_message_question_reply>ok</send_user_message_question_reply>", 6),
			},
			wantID:    "q2",
			wantAsync: false,
		},
		{
			name: "out of range index does not close a single question",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r2", wrapReply(`[{"answer":"blue","questionItemId":["request_user_input_async","q2",1]}]`), 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "matching q2 double-encoded reply clears q2",
			lines: []any{
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r2", wrapReply(`[{"answer":"blue","questionItemId":"[\"request_user_input_async\",\"q2\",0]"}]`), 6),
			},
		},
		{
			name: "matching q2 direct array reply clears q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r2", wrapReply(`[{"answer":"blue","questionItemId":["request_user_input_async","q2",0]}]`), 6),
			},
		},
		{
			name: "matching q2 2-element array reply clears q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r2", wrapReply(`[{"answer":"blue","questionItemId":["q2",0]}]`), 6),
			},
		},
		{
			name: "matching q2 plain string reply clears q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r2", wrapReply(`[{"answer":"blue","call_id":"q2"}]`), 6),
			},
		},
		{
			name: "matching q2 object reply clears q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r2", wrapReply(`[{"answer":"blue","questionItemId":{"id":"q2"}}]`), 6),
			},
		},
		{
			name: "nested conflicting call IDs keep q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-conflicting-ids", wrapReply(`[{"answer":"blue","questionItemId":{"call_id":"q2","callId":"q1"}}]`), 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "nested conflicting legacy ID keeps q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-conflicting-id", wrapReply(`[{"answer":"blue","questionItemId":{"call_id":"q2","id":"q1"}}]`), 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "nested matching call IDs clear q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-matching-ids", wrapReply(`[{"answer":"blue","questionItemId":{"call_id":"q2","callId":"q2","id":"q2"}}]`), 6),
			},
		},
		{
			name: "multi-item reply [q1, q2] clears q2",
			lines: []any{
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r12", wrapReply(`[{"answer":"red","questionItemId":"[\"request_user_input_async\",\"q1\",0]"},{"answer":"blue","questionItemId":"[\"request_user_input_async\",\"q2\",0]"}]`), 6),
			},
		},
		{
			name: "malformed JSON reply keeps q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-bad", wrapReply(`[{"answer":"blue"`), 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "empty body reply keeps q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-empty", "<send_user_message_question_reply>   </send_user_message_question_reply>", 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "empty object array reply keeps q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-empty-obj", wrapReply(`[{}]`), 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "bad questionItemId string keeps q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-bad-id", wrapReply(`[{"answer":"blue","questionItemId":"[bad"}]`), 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "null questionItemId keeps q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-null-id", wrapReply(`[{"answer":"blue","questionItemId":null}]`), 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "sync tool name in questionItemId tuple keeps async q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-sync-id", wrapReply(`[{"answer":"blue","questionItemId":["request_user_input","q2",0]}]`), 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "tool name only in 2-element tuple keeps async q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-tool-only", wrapReply(`[{"answer":"blue","questionItemId":["request_user_input_async",0]}]`), 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "legacy unscoped JSON reply clears async ask when timestamp is not before ask",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-unscoped", wrapReply(`[{"answer":"blue"}]`), 6),
			},
		},
		{
			name: "legacy plain text reply clears async ask when timestamp is not before ask",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-plain", "<send_user_message_question_reply>blue</send_user_message_question_reply>", 6),
			},
		},
		{
			name: "same-timestamp parallel sync q1+q2 output for q1 keeps q2",
			lines: []any{
				ask("q1", "request_user_input", "First?", 2),
				ask("q2", "request_user_input", "Second?", 2),
				native("response_item", object{"type": "function_call_output", "call_id": "q1", "output": `{"answer":"first"}`}, 3),
			},
			wantID:    "q2",
			wantAsync: false,
		},
		{
			name: "same-timestamp parallel sync q1+q2 output for q2 clears q2",
			lines: []any{
				ask("q1", "request_user_input", "First?", 2),
				ask("q2", "request_user_input", "Second?", 2),
				native("response_item", object{"type": "function_call_output", "call_id": "q1", "output": `{"answer":"first"}`}, 3),
				native("response_item", object{"type": "function_call_output", "call_id": "q2", "output": `{"answer":"second"}`}, 4),
			},
		},
		// PS-04: trailing text or extra content blocks after </send_user_message_question_reply>.
		{
			name: "scoped JSON reply with inline trailing user text clears q2",
			lines: []any{
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-inline-trail", `<send_user_message_question_reply>[{"answer":"blue","questionItemId":"[\"request_user_input_async\",\"q2\",0]"}]</send_user_message_question_reply> please also run unit tests`, 6),
			},
		},
		{
			name: "late q1 scoped JSON reply with inline trailing user text keeps q2",
			lines: []any{
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-q1-trail", `<send_user_message_question_reply>[{"answer":"red","questionItemId":"[\"request_user_input_async\",\"q1\",0]"}]</send_user_message_question_reply> extra note`, 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "multi-block response_item with reply block followed by system-reminder clears q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				native("response_item", object{
					"type": "message",
					"id":   "r-multi-block",
					"role": "user",
					"content": []any{
						object{"type": "input_text", "text": wrapReply(`[{"answer":"blue","questionItemId":"[\"request_user_input_async\",\"q2\",0]"}]`)},
						object{"type": "input_text", "text": "<system-reminder>hook context</system-reminder>"},
					},
				}, 6),
			},
		},
		{
			name: "two concatenated reply envelopes where second matches q2 clears q2",
			lines: []any{
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-concat", wrapReply(`[{"answer":"red","questionItemId":"[\"request_user_input_async\",\"q1\",0]"}]`)+"\n"+wrapReply(`[{"answer":"blue","questionItemId":"[\"request_user_input_async\",\"q2\",0]"}]`), 6),
			},
		},
		{
			name: "empty reply followed by trailing text keeps q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-empty-trail", "<send_user_message_question_reply>   </send_user_message_question_reply> trailing text", 6),
			},
			wantID:    "q2",
			wantAsync: true,
		},
		{
			name: "JSON reply quoting closing tag inside answer string followed by trailing text clears q2",
			lines: []any{
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("r-quoted-close", `<send_user_message_question_reply>[{"answer":"literal </send_user_message_question_reply> tag","questionItemId":"[\"request_user_input_async\",\"q2\",0]"}]</send_user_message_question_reply> trailing`, 6),
			},
		},
	}

	for _, parser := range parsers {
		for _, tc := range cases {
			t.Run(parser.name+"/"+tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "root.jsonl")
				records := append([]any{
					codexMeta("root", "", ""),
					native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
				}, tc.lines...)
				writeLines(t, path, records...)
				col := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
				if err := parser.parse(col, path, "root"); err != nil {
					t.Fatal(err)
				}
				ag := col.agents["root"]
				if len(ag.UserTurns) != 0 {
					t.Fatalf("question reply fell through to UserTurns: %+v", ag.UserTurns)
				}
				if tc.wantID == "" {
					if ag.Ask != nil {
						t.Fatalf("Ask = %#v, want nil", ag.Ask)
					}
					return
				}
				if ag.Ask == nil || ag.Ask.ID != tc.wantID || ag.Ask.Async != tc.wantAsync {
					t.Fatalf("Ask = %#v, want ID=%q Async=%v", ag.Ask, tc.wantID, tc.wantAsync)
				}
			})
		}

		// Non-matching late reply must preserve c.answered[id] so turn completion
		// still settles the steering-answered q2.
		t.Run(parser.name+"/late reply preserves answered marker", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "root.jsonl")
			writeLines(t, path,
				codexMeta("root", "", ""),
				native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input_async", "Second?", 4),
				replyMsg("u-steer", "steering reply for q2", 5),
				replyMsg("r-late", wrapReply(`[{"answer":"red","questionItemId":"[\"request_user_input_async\",\"q1\",0]"}]`), 6),
			)
			col := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
			if err := parser.parse(col, path, "root"); err != nil {
				t.Fatal(err)
			}
			ag := col.agents["root"]
			if ag.Ask == nil || ag.Ask.ID != "q2" || !col.answered["root"] {
				t.Fatalf("before task_complete: Ask=%#v answered=%v", ag.Ask, col.answered["root"])
			}
			appendRaw(t, path, encoded(t, native("event_msg", object{"type": "task_complete", "turn_id": "t1"}, 7)))
			if err := parser.parse(col, path, "root"); err != nil {
				t.Fatal(err)
			}
			if ag.Ask != nil {
				t.Fatalf("after task_complete: Ask=%#v, want nil", ag.Ask)
			}
		})
	}
}

func TestCodexAsyncAskRejectedClearsPendingAsk(t *testing.T) {
	t.Parallel()
	parsers := []struct {
		name  string
		parse func(*codexCollector, string, string) error
	}{
		{"wire", (*codexCollector).parse},
		{"generic", codexParseReference},
	}
	ask := func(id, name, title string, sec int) object {
		return call(id, name, object{"questions": []any{object{"title": title}}}, sec)
	}
	out := func(callID string, payload any, sec int) object {
		return native("response_item", object{"type": "function_call_output", "call_id": callID, "output": payload}, sec)
	}
	done := func(sec int) object {
		return native("event_msg", object{"type": "task_complete", "turn_id": "t1"}, sec)
	}

	cases := []struct {
		name       string
		lines      []any
		wantAskID  string
		wantState  state.State
		wantFailed bool
		wantErr    string
	}{
		{
			name:       "rejected string output with error settles to Done",
			lines:      []any{ask("q1", "request_user_input_async", "Pick one?", 2), out("q1", `{"accepted":false,"error":"closed"}`, 3), done(4)},
			wantState:  state.Done,
			wantFailed: true,
			wantErr:    "closed",
		},
		{
			name:       "rejected native object output with error settles to Done",
			lines:      []any{ask("q1", "request_user_input_async", "Pick one?", 2), out("q1", object{"accepted": false, "error": "closed"}, 3), done(4)},
			wantState:  state.Done,
			wantFailed: true,
			wantErr:    "closed",
		},
		{
			name:       "rejected output with structured error object settles to Done",
			lines:      []any{ask("q1", "request_user_input_async", "Pick one?", 2), out("q1", object{"accepted": false, "error": object{"message": "channel closed"}}, 3), done(4)},
			wantState:  state.Done,
			wantFailed: true,
			wantErr:    "channel closed",
		},
		{
			name:       "accepted false without error settles to Done",
			lines:      []any{ask("q1", "request_user_input_async", "Pick one?", 2), out("q1", `{"accepted":false}`, 3), done(4)},
			wantState:  state.Done,
			wantFailed: true,
			wantErr:    "rejected",
		},
		{
			name:       "accepted false with reason populates error",
			lines:      []any{ask("q1", "request_user_input_async", "Pick one?", 2), out("q1", `{"accepted":false,"reason":"panel unavailable"}`, 3), done(4)},
			wantState:  state.Done,
			wantFailed: true,
			wantErr:    "panel unavailable",
		},
		{
			name:       "error only output settles to Done",
			lines:      []any{ask("q1", "request_user_input_async", "Pick one?", 2), out("q1", `{"error":"closed"}`, 3), done(4)},
			wantState:  state.Done,
			wantFailed: true,
			wantErr:    "closed",
		},
		{
			name:       "status cancelled settles to Done",
			lines:      []any{ask("q1", "request_user_input_async", "Pick one?", 2), out("q1", `{"status":"CANCELLED"}`, 3), done(4)},
			wantState:  state.Done,
			wantFailed: true,
			wantErr:    "CANCELLED",
		},
		{
			name:       "accepted true keeps Ask",
			lines:      []any{ask("q1", "request_user_input_async", "Pick one?", 2), out("q1", `{"accepted":true}`, 3)},
			wantAskID:  "q1",
			wantState:  state.Waiting,
			wantFailed: false,
		},
		{
			name:       "accepted true with null error keeps Ask",
			lines:      []any{ask("q1", "request_user_input_async", "Pick one?", 2), out("q1", `{"accepted":true,"error":null}`, 3)},
			wantAskID:  "q1",
			wantState:  state.Waiting,
			wantFailed: false,
		},
		{
			name: "late rejected q1 output does not clear newer q2",
			lines: []any{
				ask("q1", "request_user_input_async", "First?", 2),
				ask("q2", "request_user_input_async", "Second?", 3),
				out("q1", `{"accepted":false,"error":"closed"}`, 4),
			},
			wantAskID:  "q2",
			wantState:  state.Waiting,
			wantFailed: true,
			wantErr:    "closed",
		},
	}

	now := time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC)
	for _, parser := range parsers {
		for _, tc := range cases {
			t.Run(parser.name+"/"+tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "root.jsonl")
				records := append([]any{
					codexMeta("root", "", ""),
					native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
				}, tc.lines...)
				writeLines(t, path, records...)
				col := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
				if err := parser.parse(col, path, "root"); err != nil {
					t.Fatal(err)
				}
				ag := col.agents["root"]
				if tc.wantAskID == "" {
					if ag.Ask != nil {
						t.Fatalf("Ask = %#v, want nil", ag.Ask)
					}
				} else if ag.Ask == nil || ag.Ask.ID != tc.wantAskID || !ag.Ask.Async {
					t.Fatalf("Ask = %#v, want async ID=%q", ag.Ask, tc.wantAskID)
				}
				gotState := state.Of(model.Snapshot{Agents: []model.Agent{*ag}}, time.Time{}, now).State
				if gotState != tc.wantState {
					t.Fatalf("state = %v, want %v (agent status=%v ask=%#v)", gotState, tc.wantState, ag.Status, ag.Ask)
				}
				if len(ag.Results) != 1 {
					t.Fatalf("Results = %+v, want 1", ag.Results)
				}
				r := ag.Results[0]
				if r.Failed != tc.wantFailed || r.Error != tc.wantErr {
					t.Fatalf("ToolResult = %+v, want failed=%v error=%q", r, tc.wantFailed, tc.wantErr)
				}
			})
		}
	}
}

func TestCodexAsyncIndividualRepliesAdvanceByOriginalIndex(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	writeLines(t, path, codexMeta("root", "", ""), native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
		call("batch", "request_user_input_async", object{"questions": []any{
			object{"title": "一", "options": []string{"A", "B"}}, object{"title": "二"}, object{"title": "三"},
		}}, 2))
	c := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	initial := c.agents["root"].Ask
	for i, step := range []struct {
		reply, want      string
		index, remaining int
	}{
		{`["request_user_input_async","batch",null]`, "一", 0, 3},
		{`["request_user_input_async","batch",4]`, "一", 0, 3},
		{`["batch",4]`, "一", 0, 3},
		{`["request_user_input_async","batch",0]`, "二", 1, 2},
		{`["request_user_input_async","batch",0]`, "二", 1, 2},
		{`["batch",0]`, "二", 1, 2},
		{`["request_user_input_async","other",1]`, "二", 1, 2},
		{`["batch",2]`, "二", 1, 1},
		{`["request_user_input_async","batch",2]`, "二", 1, 1},
		{`["request_user_input_async","batch",1]`, "", 0, 0},
	} {
		encoded, _ := json.Marshal([]map[string]string{{"questionItemId": step.reply, "answer": "x"}})
		b, _ := json.Marshal(native("response_item", object{"type": "message", "role": "user", "content": []any{object{"type": "input_text", "text": codexQuestionReplyOpen + string(encoded) + codexQuestionReplyClose}}}, i+3))
		appendRaw(t, path, string(b)+"\n")
		if err := c.parse(path, "root"); err != nil {
			t.Fatal(err)
		}
		got := c.agents["root"].Ask
		if step.remaining == 0 {
			if got != nil {
				t.Fatalf("completed batch still waiting: %+v", got)
			}
			continue
		}
		if got == nil {
			t.Fatalf("reply %d cleared all items", i)
		}
		item, index, remaining := got.AsyncItem()
		if item.Text != step.want || index != step.index || remaining != step.remaining {
			t.Fatalf("reply %d: got %q at %d (%d left)", i, item.Text, index, remaining)
		}
	}
	if first, _, n := initial.AsyncItem(); n != 3 || first.Text != "一" {
		t.Fatal("answer mutated a prior snapshot")
	}
}

func TestCodexAsyncMixedReplyTargets(t *testing.T) {
	t.Parallel()
	ask := &model.Ask{ID: "batch", Async: true, Items: []model.AskItem{{Text: "A"}, {Text: "B"}, {Text: "C"}}}
	for _, tc := range []struct {
		body string
		left int
	}{
		{`[{"question_item_id":["batch",0]},{"questionItemId":["batch",2]},{"questionItemId":["batch",9]}]`, 1},
		{`{"questionItemId":"[\"batch\",1]","call_id":"batch"}`, 2},
		{`{"questionItemId":["batch",1],"call_id":"other"}`, 3},
		{`{"questionItemId":["batch",null],"call_id":"batch"}`, 3},
		{`{"questionItemId":["request_user_input_async","batch",-1]}`, 3},
		{`{"questionItemId":["other_tool","batch",1]}`, 3},
		{`{"questionItemId":["functions.request_user_input_async","batch",1]}`, 2},
		{`{"questionItemId":["request_user_input_async","batch"]}`, 0},
	} {
		r, _, ok := decodeCodexQuestionReply(tc.body + codexQuestionReplyClose)
		if !ok {
			t.Fatal("invalid fixture")
		}
		got := r.remaining(ask, time.Time{})
		left := 0
		if got != nil {
			_, _, left = got.AsyncItem()
		}
		if left != tc.left || (tc.left == 3 && got != ask) {
			t.Errorf("%s: %d left, want %d, unchanged=%t", tc.body, left, tc.left, got == ask)
		}
	}
}

func TestCodexAsyncQuestionPreservesVisibleLabels(t *testing.T) {
	t.Parallel()
	// Codex 0.177.3 numbers the options before wrapping them. Spacing
	// inside the row (including after "1. ") matters for an exact match.
	long := strings.Repeat("a", maxOptionLabel+1)
	path := filepath.Join(t.TempDir(), "root.jsonl")
	writeLines(t, path, codexMeta("root", "", ""), native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
		call("q", "request_user_input_async", object{"questions": []any{
			object{"title": "选哪个？", "options": []string{"  保留  草稿", long, "下\n一项"}},
		}}, 2))
	c := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	ask := c.agents["root"].Ask
	if ask == nil || !ask.Async {
		t.Fatal("missing async question")
	}
	item, _, n := ask.AsyncItem()
	rows := []string{"• Queued follow-up inputs", "选哪个？", "› 1.   保留  草稿",
		"2. " + long[:71], long[71:142], long[142:], "3. 下", "一项", "4. Other",
		"enter submit   ^] skip   shift+→ main prompt"}
	if !CodexAsyncPanel(rows, item, n, "") {
		t.Fatalf("visible options did not match: %q", item.Options)
	}
	rows[2] = "› 1.   保留 草稿"
	if CodexAsyncPanel(rows, item, n, "") {
		t.Fatal("accepted an option with different internal spacing")
	}
}
