package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FT75-01: a message pasted while Claude Code works is queued by the CLI and
// handed to the model mid-turn as a queued_command attachment (the fixture
// is the real 2.1.289 transcript of composer-evidence/round6); a message
// that became its own turn is a user message. Either means the model saw it.
func TestClaudeSawPrompt(t *testing.T) {
	real, err := os.ReadFile("testdata/claude-steer-queued.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	const text = "STEER-7f3a do not touch proto, only the handler"
	user := `{"type":"user","message":{"role":"user","content":"` + text + `"},"timestamp":"2026-11-05T19:50:00Z"}` + "\n"
	userBlocks := `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"` + text + `\n"}]}}` + "\n"
	notification := `{"type":"attachment","attachment":{"type":"queued_command","prompt":"` + text + `","commandMode":"task-notification","origin":{"kind":"task-notification"}}}` + "\n"
	enqueueOnly := `{"type":"queue-operation","operation":"enqueue","content":"` + text + `"}` + "\n"
	for _, tc := range []struct {
		name, body, text string
		seen             bool
	}{
		{"real mid-turn delivery", string(real), text, true},
		{"its own turn", user, text, true},
		{"its own turn, text blocks", userBlocks, text, true},
		{"only queued so far", enqueueOnly, text, false},
		{"a background notification with the same words", notification, text, false},
		{"another message", string(real), "something else", false},
		{"the line is still being written", string(real[:len(real)-40]), text, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "s.jsonl")
			if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			seen, next, err := ClaudeSawPrompt(path, 0, tc.text)
			if err != nil || seen != tc.seen {
				t.Fatalf("seen %v err %v", seen, err)
			}
			if b := []byte(tc.body); next > int64(len(b)) || (next > 0 && b[next-1] != '\n') {
				t.Fatalf("next offset %d is not after a whole line", next)
			}
		})
	}
	// Reading on from the returned offset finds a line appended later, and an
	// offset past an earlier match does not see it again.
	path := filepath.Join(t.TempDir(), "s.jsonl")
	os.WriteFile(path, []byte(enqueueOnly), 0600)
	_, next, _ := ClaudeSawPrompt(path, 0, text)
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	f.Write(real)
	f.Close()
	if seen, _, _ := ClaudeSawPrompt(path, next, text); !seen {
		t.Fatal("appended delivery not seen")
	}
	if seen, _, _ := ClaudeSawPrompt(path, int64(len(enqueueOnly)+len(real)), text); seen {
		t.Fatal("seen past the end")
	}
	if seen, _, err := ClaudeSawPrompt(filepath.Join(t.TempDir(), "none.jsonl"), 0, text); seen || err != nil {
		t.Fatalf("missing transcript: %v %v", seen, err)
	}
}

func TestClaudeSawPromptRejectsNonHumanRecords(t *testing.T) {
	const text = "same words"
	for _, tc := range []struct {
		name, record string
	}{
		{"meta user", `{"type":"user","isMeta":true,"message":{"role":"user","content":"same words"}}`},
		{"compact summary", `{"type":"user","isCompactSummary":true,"message":{"role":"user","content":"same words"}}`},
		{"sidechain user", `{"type":"user","isSidechain":true,"message":{"role":"user","content":"same words"}}`},
		{"transcript only user", `{"type":"user","isVisibleInTranscriptOnly":true,"message":{"role":"user","content":"same words"}}`},
		{"queue transcript only user", `{"type":"user","queueTranscriptOnly":true,"message":{"role":"user","content":"same words"}}`},
		{"system prompt source", `{"type":"user","promptSource":"system","message":{"role":"user","content":"same words"}}`},
		{"scheduled turn origin", `{"type":"user","turnOrigin":"scheduled","message":{"role":"user","content":"same words"}}`},
		{"peer turn origin", `{"type":"user","turnOrigin":"peer","message":{"role":"user","content":"same words"}}`},
		{"task notification turn origin", `{"type":"user","turnOrigin":"task_notification","message":{"role":"user","content":"same words"}}`},
		{"peer user", `{"type":"user","origin":{"kind":"peer"},"message":{"role":"user","content":"same words"}}`},
		{"harness text with image", `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"<system-reminder>same words</system-reminder>"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}}`},
		{"meta queued command", `{"type":"attachment","isMeta":true,"attachment":{"type":"queued_command","prompt":"same words","commandMode":"prompt","origin":{"kind":"human"}}}`},
		{"attachment meta queued command", `{"type":"attachment","attachment":{"type":"queued_command","isMeta":true,"prompt":"same words","commandMode":"prompt","origin":{"kind":"human"}}}`},
		{"sidechain queued command", `{"type":"attachment","isSidechain":true,"attachment":{"type":"queued_command","prompt":"same words","commandMode":"prompt","origin":{"kind":"human"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "s.jsonl")
			if err := os.WriteFile(path, []byte(tc.record+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if seen, edited, _, err := SawPromptOrAny("claude", path, 0, text); err != nil || seen || edited {
				t.Fatalf("SawPromptOrAny accepted non-human record: seen=%v edited=%v err=%v", seen, edited, err)
			}
			if seen, _, err := ClaudeSawPrompt(path, 0, text); err != nil || seen {
				t.Fatalf("ClaudeSawPrompt accepted non-human record: seen=%v err=%v", seen, err)
			}
		})
	}
}

// FT94-01: Codex 0.163 takes a paste and Enter mid-turn into the running
// turn; its rollout then holds the text as a user message right after the
// tool's output (real lines, composer-evidence/round8). A message `codex
// queue` handed over after the turn is a user message too.
func TestCodexSawPrompt(t *testing.T) {
	real, err := os.ReadFile("testdata/codex-steer-rollout.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	const text = "STEER-9c1d tests go into the existing function"
	developer := `{"type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"` + text + `"}]}}` + "\n"
	assistant := `{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + text + `"}]}}` + "\n"
	for _, tc := range []struct {
		name, body string
		seen       bool
	}{
		{"real mid-turn delivery", string(real), true},
		{"a developer message with the words", developer, false},
		{"the assistant quoting it", assistant, false},
		{"the line is still being written", string(real[:40]), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			if seen, _, err := SawPrompt("codex", path, 0, text); err != nil || seen != tc.seen {
				t.Fatalf("seen %v err %v", seen, err)
			}
		})
	}
	// The engines read their own records: a Claude attachment is not Codex's.
	claude, _ := os.ReadFile("testdata/claude-steer-queued.jsonl")
	path := filepath.Join(t.TempDir(), "s.jsonl")
	os.WriteFile(path, claude, 0600)
	if seen, _, _ := SawPrompt("codex", path, 0, "STEER-7f3a do not touch proto, only the handler"); seen {
		t.Fatal("a Claude transcript line read as Codex's")
	}
	if seen, _, _ := SawPrompt("claude", path, 0, "STEER-7f3a do not touch proto, only the handler"); !seen {
		t.Fatal("SawPrompt does not dispatch to Claude")
	}
}

func TestCodexQueuePrefilterWithLateTypes(t *testing.T) {
	// A nested field before type prevents leading-type classification. Keep
	// the prefix until the complete line can rule out a user message.
	for _, tc := range []struct{ prefix, other, user string }{
		{
			`{"type":"response_item","payload":{"content":[`,
			`{"type":"output_text","text":"result"}],"type":"message","role":"assistant"}}`,
			`{"type":"input_text","text":"ok"}],"type":"message","role":"user"}}`,
		},
		{
			`{"type":"event_msg","payload":{"type":"item_completed","item":{"content":[`,
			`],"type":"CommandExecution"}}}`,
			`{"type":"text","text":"ok"}],"type":"UserMessage"}}}`,
		},
	} {
		if !codexQueueRelevant([]byte(tc.prefix)) || !codexQueueRelevant([]byte(tc.prefix+tc.user+"\n")) {
			t.Errorf("lost potential user message after %s", tc.prefix)
		}
		if codexQueueRelevant([]byte(tc.prefix + tc.other + "\n")) {
			t.Errorf("unrelated record reached the JSON decoder after %s", tc.prefix)
		}
	}
}

func TestCodexQueueImageOnlyResponse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	const line = `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AA=="}]}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0600); err != nil {
		t.Fatal(err)
	}
	var events []CodexQueueEvent
	next, err := ScanCodexQueueEvents(path, 0, func(e CodexQueueEvent) bool {
		events = append(events, e)
		return false
	})
	if err != nil || next != int64(len(line)) || len(events) != 1 || events[0].Kind != "response" || !events[0].Image || events[0].Text != "" {
		t.Fatalf("image-only response: events=%+v next=%d err=%v", events, next, err)
	}
}

func TestCodexMixedUserBlocksDelivery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	const controls = `{"type":"response_item","metadata":{"compaction_output":true},"payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"part one"},{"type":"input_text","text":"part two"}]}}` + "\n" +
		`{"type":"event_msg","metadata":{"compaction_output":true},"payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"part one"}]}}}` + "\n"
	const want = "part one\npart two"
	if err := os.WriteFile(path, []byte(controls), 0600); err != nil {
		t.Fatal(err)
	}
	if seen, edited, next, err := SawPromptOrAny("codex", path, 0, want); err != nil || seen || edited || next != int64(len(controls)) {
		t.Errorf("compaction confirmed delivery: seen=%v edited=%v next=%d err=%v", seen, edited, next, err)
	}
	if seen, _, err := SawAnyPrompt("codex", path, 0); err != nil || seen {
		t.Errorf("compaction confirmed a manual edit: seen=%v err=%v", seen, err)
	}
	const empty = `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<environment_context>x</environment_context>"},{"type":"text","text":"<pasted_content> </pasted_content>"},{"type":"image"}]}}}` + "\n"
	appendRaw(t, path, empty)
	if seen, _, err := SawAnyPrompt("codex", path, int64(len(controls))); err != nil || seen {
		t.Errorf("empty pasted block made a control image count as an edit: seen=%v err=%v", seen, err)
	}
	const typed = `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<environment_context>x</environment_context>"},{"type":"text","text":"edited"}]}}}` + "\n"
	const exact = `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"part one"},{"type":"input_text","text":"<subagent_notification>done</subagent_notification>"},{"type":"input_text","text":"part two"}]}}` + "\n"
	appendRaw(t, path, typed)
	if seen, edited, next, err := SawPromptOrAny("codex", path, int64(len(controls)), want); err != nil || !seen || !edited || next != int64(len(controls+empty+typed)) {
		t.Errorf("manual edit after controls: seen=%v edited=%v next=%d err=%v", seen, edited, next, err)
	}
	appendRaw(t, path, exact)
	if seen, edited, next, err := SawPromptOrAny("codex", path, int64(len(controls)), want); err != nil || !seen || edited || next != int64(len(controls+empty+typed+exact)) {
		t.Errorf("exact prompt after edit: seen=%v edited=%v next=%d err=%v", seen, edited, next, err)
	}
	if seen, _, err := SawPrompt("codex", path, int64(len(controls)), "part one"); err != nil || seen {
		t.Errorf("partial prompt confirmed delivery: seen=%v err=%v", seen, err)
	}
}

func TestScanPromptBoundedMultiBlockAndSawPromptOrAny(t *testing.T) {
	t.Parallel()
	// Multi-block text content joins with "\n" rather than concatenating blocks.
	multiBlocks := `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"line one"},{"type":"text","text":"line two"}]}}` + "\n"
	path := filepath.Join(t.TempDir(), "multi.jsonl")
	if err := os.WriteFile(path, []byte(multiBlocks), 0600); err != nil {
		t.Fatal(err)
	}
	if seen, _, err := ClaudeSawPrompt(path, 0, "line one\nline two"); err != nil || !seen {
		t.Fatalf("multi-block newline join missed: seen=%v err=%v", seen, err)
	}
	if seen, _, err := ClaudeSawPrompt(path, 0, "line oneline two"); err != nil || seen {
		t.Fatalf("multi-block without newline unexpectedly matched: seen=%v err=%v", seen, err)
	}

	// >8 MiB lines (both irrelevant assistant and >8 MiB user image) are skipped
	// cleanly without unbounded buffering, and a following prompt is still seen.
	hugeAssistant := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"` + strings.Repeat("A", maxRecord+1024) + `"}]}}` + "\n"
	hugeUser := `{"type":"user","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","data":"` + strings.Repeat("B", maxRecord+1024) + `"}}]}}` + "\n"
	tailExact := `{"type":"user","message":{"role":"user","content":"after huge lines"}}` + "\n"
	bigPath := filepath.Join(t.TempDir(), "big.jsonl")
	if err := os.WriteFile(bigPath, []byte(hugeAssistant+hugeUser+tailExact), 0600); err != nil {
		t.Fatal(err)
	}
	seen, edited, next, err := SawPromptOrAny("claude", bigPath, 0, "after huge lines")
	if err != nil || !seen || edited || next != int64(len(hugeAssistant)+len(hugeUser)+len(tailExact)) {
		t.Fatalf("SawPromptOrAny after >8 MiB lines: seen=%v edited=%v next=%d err=%v", seen, edited, next, err)
	}

	// Truncation (offset past EOF) resets to 0 and sees the newly written prompt.
	if err := os.WriteFile(bigPath, []byte(tailExact), 0600); err != nil {
		t.Fatal(err)
	}
	seen, edited, next, err = SawPromptOrAny("claude", bigPath, 1<<20, "after huge lines")
	if err != nil || !seen || edited || next != int64(len(tailExact)) {
		t.Fatalf("SawPromptOrAny after truncation: seen=%v edited=%v next=%d err=%v", seen, edited, next, err)
	}

	// Single-pass SawPromptOrAny distinguishes edited user prompts from non-user envelopes.
	editedPath := filepath.Join(t.TempDir(), "edited.jsonl")
	taskNotif := `{"type":"user","message":{"role":"user","content":"<task-notification>done</task-notification>"},"origin":{"kind":"task-notification"}}` + "\n"
	editedLine := `{"type":"user","message":{"role":"user","content":"edited version"}}` + "\n"
	if err := os.WriteFile(editedPath, []byte(taskNotif), 0600); err != nil {
		t.Fatal(err)
	}
	seen, edited, next, err = SawPromptOrAny("claude", editedPath, 0, "original")
	if err != nil || seen || edited || next != int64(len(taskNotif)) {
		t.Fatalf("task-notification only: seen=%v edited=%v next=%d err=%v", seen, edited, next, err)
	}
	f, err := os.OpenFile(editedPath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(editedLine)
	_ = f.Close()
	seen, edited, next, err = SawPromptOrAny("claude", editedPath, next, "original")
	if err != nil || !seen || !edited || next != int64(len(taskNotif)+len(editedLine)) {
		t.Fatalf("edited prompt: seen=%v edited=%v next=%d err=%v", seen, edited, next, err)
	}

	// Codex single-pass SawPromptOrAny: edited UserMessage event vs exact response_item.
	codexPath := filepath.Join(t.TempDir(), "codex.jsonl")
	codexEdited := `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"user changed it"}]}}}` + "\n"
	if err := os.WriteFile(codexPath, []byte(codexEdited), 0600); err != nil {
		t.Fatal(err)
	}
	seen, edited, _, err = SawPromptOrAny("codex", codexPath, 0, "original codex")
	if err != nil || !seen || !edited {
		t.Fatalf("codex edited: seen=%v edited=%v err=%v", seen, edited, err)
	}
}

func TestCodexAsyncReplyAndHarnessWrappersDoNotCountAsManualEdits(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/codex-async-ask.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(data), "\n")
	if len(lines) < 11 {
		t.Fatalf("fixture has %d lines, want >= 11", len(lines))
	}
	// Lines 10-11 (1-indexed) are the real response_item + item_completed UserMessage
	// carrying <send_user_message_question_reply>.
	replyBlock := lines[9] + lines[10]
	if !strings.Contains(lines[9], `"response_item"`) || !strings.Contains(lines[9], "<send_user_message_question_reply>") ||
		!strings.Contains(lines[10], `"UserMessage"`) || !strings.Contains(lines[10], "<send_user_message_question_reply>") {
		t.Fatalf("fixture lines 10-11 changed unexpectedly:\n%s", replyBlock)
	}

	path := filepath.Join(t.TempDir(), "async-reply.jsonl")
	if err := os.WriteFile(path, []byte(replyBlock), 0600); err != nil {
		t.Fatal(err)
	}
	seen, edited, next, err := SawPromptOrAny("codex", path, 0, "queued draft text")
	if err != nil || seen || edited || next != int64(len(replyBlock)) {
		t.Fatalf("real lines 10-11: seen=%v edited=%v next=%d wantNext=%d err=%v", seen, edited, next, len(replyBlock), err)
	}
	if anySeen, _, err := SawAnyPrompt("codex", path, 0); err != nil || anySeen {
		t.Fatalf("SawAnyPrompt on real lines 10-11: seen=%v err=%v", anySeen, err)
	}

	// Appending a real manual edit after lines 10-11 must still be seen as edited.
	manual := `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"manual edited follow-up"}]}}}` + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(manual); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	seen, edited, next2, err := SawPromptOrAny("codex", path, next, "queued draft text")
	if err != nil || !seen || !edited || next2 != int64(len(replyBlock)+len(manual)) {
		t.Fatalf("manual edit after async reply: seen=%v edited=%v next=%d err=%v", seen, edited, next2, err)
	}

	for _, tc := range []struct {
		name, engine, record, want string
		wantSeen, wantEdited       bool
	}{
		{
			name:   "codex environment_context UserMessage rejected",
			engine: "codex",
			record: `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<environment_context>cwd=/work</environment_context>"}]}}}`,
			want:   "queued draft",
		},
		{
			name:   "codex subagent_notification UserMessage rejected",
			engine: "codex",
			record: `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<subagent_notification>worker done</subagent_notification>"}]}}}`,
			want:   "queued draft",
		},
		{
			name:   "codex turn_aborted UserMessage rejected",
			engine: "codex",
			record: `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<turn_aborted>cancelled</turn_aborted>"}]}}}`,
			want:   "queued draft",
		},
		{
			name:   "codex AGENTS.md UserMessage rejected",
			engine: "codex",
			record: `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"# AGENTS.md instructions for /work\n<INSTRUCTIONS>rules</INSTRUCTIONS>"}]}}}`,
			want:   "queued draft",
		},
		{
			name:   "codex AGENTS.md response_item rejected even on exact match",
			engine: "codex",
			record: `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for /work"}]}}`,
			want:   "# AGENTS.md instructions for /work",
		},
		{
			name:   "codex harness UserMessage with image block rejected",
			engine: "codex",
			record: `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"input_text","text":"<send_user_message_question_reply>[{\"answer\":\"blue\"}]</send_user_message_question_reply>"},{"type":"input_image","image_url":"data:image/png;base64,AA=="}]}}}`,
			want:   "queued draft",
		},
		{
			name:   "codex empty pasted_content UserMessage rejected",
			engine: "codex",
			record: `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<pasted_content id=\"1\">   \n  </pasted_content id=\"1\">"}]}}}`,
			want:   "queued draft",
		},
		{
			name:       "codex pasted_content wrapping system-reminder counts as manual edit",
			engine:     "codex",
			record:     `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<pasted_content id=\"1\"><system-reminder>user pasted log</system-reminder></pasted_content id=\"1\">"}]}}}`,
			want:       "queued draft",
			wantSeen:   true,
			wantEdited: true,
		},
		{
			name:       "codex image-only UserMessage with framing blocks counts as manual edit",
			engine:     "codex",
			record:     `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"input_text","text":"<image name=[Image #1] path=\"/tmp/a.png\">"},{"type":"input_image","image_url":"data:image/png;base64,AA=="},{"type":"input_text","text":"</image>"}]}}}`,
			want:       "queued draft",
			wantSeen:   true,
			wantEdited: true,
		},
		{
			name:       "claude human typed edit counts as manual edit",
			engine:     "claude",
			record:     `{"type":"user","promptSource":"typed","turnOrigin":"human","message":{"role":"user","content":"manual claude edit"}}`,
			want:       "queued draft",
			wantSeen:   true,
			wantEdited: true,
		},
		{
			name:       "claude exact human match reports seen without edited",
			engine:     "claude",
			record:     `{"type":"user","promptSource":"typed","turnOrigin":"human","message":{"role":"user","content":"queued draft"}}`,
			want:       "queued draft",
			wantSeen:   true,
			wantEdited: false,
		},
		// PS-01: unwrapped user prompts starting with '<' (HTML/XML/JSX/comparison)
		// must be accepted for both Codex and Claude, while known harness wrappers
		// and "[Request interrupted by user]" remain rejected.
		{
			name:       "codex unwrapped HTML prompt starting with '<' counts as manual edit",
			engine:     "codex",
			record:     `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<div>fix navbar</div>"}]}}}`,
			want:       "queued draft",
			wantSeen:   true,
			wantEdited: true,
		},
		{
			name:       "codex unwrapped JSX Button prompt starting with '<' counts as manual edit",
			engine:     "codex",
			record:     `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<button>click</button>"}]}}}`,
			want:       "queued draft",
			wantSeen:   true,
			wantEdited: true,
		},
		{
			name:       "codex unwrapped user_query tag counts as manual edit",
			engine:     "codex",
			record:     `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<user_query>find the bug</user_query>"}]}}}`,
			want:       "queued draft",
			wantSeen:   true,
			wantEdited: true,
		},
		{
			name:       "codex unwrapped comparison starting with '<=' counts as manual edit",
			engine:     "codex",
			record:     `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<= 10ms latency target"}]}}}`,
			want:       "queued draft",
			wantSeen:   true,
			wantEdited: true,
		},
		{
			name:       "codex request interrupted UserMessage stays rejected",
			engine:     "codex",
			record:     `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"[Request interrupted by user]"}]}}}`,
			want:       "queued draft",
			wantSeen:   false,
			wantEdited: false,
		},
		{
			name:       "claude unwrapped HTML prompt starting with '<' counts as manual edit",
			engine:     "claude",
			record:     `{"type":"user","message":{"role":"user","content":"<div>hello</div>"}}`,
			want:       "queued draft",
			wantSeen:   true,
			wantEdited: true,
		},
		{
			name:       "claude unwrapped user_query tag counts as manual edit",
			engine:     "claude",
			record:     `{"type":"user","message":{"role":"user","content":"<user_query>find the bug</user_query>"}}`,
			want:       "queued draft",
			wantSeen:   true,
			wantEdited: true,
		},
		{
			name:       "claude unwrapped comparison starting with '<=' counts as manual edit",
			engine:     "claude",
			record:     `{"type":"user","message":{"role":"user","content":"<= 10ms"}}`,
			want:       "queued draft",
			wantSeen:   true,
			wantEdited: true,
		},
		{
			name:       "claude unwrapped HTML prompt exact match reports seen without edited",
			engine:     "claude",
			record:     `{"type":"user","message":{"role":"user","content":"<button>click</button>"}}`,
			want:       "<button>click</button>",
			wantSeen:   true,
			wantEdited: false,
		},
		{
			name:       "claude request interrupted user message stays rejected",
			engine:     "claude",
			record:     `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}`,
			want:       "queued draft",
			wantSeen:   false,
			wantEdited: false,
		},
		// PS-02: multi-block user messages mixing harness text block(s) with real user text.
		{
			name:       "claude prepended system-reminder + real text exact match",
			engine:     "claude",
			record:     `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"<system-reminder>hook</system-reminder>"},{"type":"text","text":"fix the bug"}]}}`,
			want:       "fix the bug",
			wantSeen:   true,
			wantEdited: false,
		},
		{
			name:       "claude prepended system-reminder + real text edited",
			engine:     "claude",
			record:     `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"<system-reminder>hook</system-reminder>"},{"type":"text","text":"manual edit"}]}}`,
			want:       "fix the bug",
			wantSeen:   true,
			wantEdited: true,
		},
		{
			name:       "claude prepended system-reminder + real text + image exact match",
			engine:     "claude",
			record:     `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"<system-reminder>hook</system-reminder>"},{"type":"text","text":"[Image #1] fix the bug"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}}`,
			want:       "fix the bug",
			wantSeen:   true,
			wantEdited: false,
		},
		{
			name:       "claude prepended system-reminder + real text + image edited",
			engine:     "claude",
			record:     `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"<system-reminder>hook</system-reminder>"},{"type":"text","text":"different words"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}}`,
			want:       "fix the bug",
			wantSeen:   true,
			wantEdited: true,
		},
		{
			name:       "claude trailing system-reminder + real text exact match is not edited",
			engine:     "claude",
			record:     `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"fix the bug"},{"type":"text","text":"<system-reminder>hook</system-reminder>"}]}}`,
			want:       "fix the bug",
			wantSeen:   true,
			wantEdited: false,
		},
		{
			name:       "claude queued_command mixing system-reminder + real text exact match",
			engine:     "claude",
			record:     `{"type":"attachment","attachment":{"type":"queued_command","commandMode":"prompt","origin":{"kind":"human"},"prompt":[{"type":"text","text":"<system-reminder>hook</system-reminder>"},{"type":"text","text":"fix the bug"}]}}`,
			want:       "fix the bug",
			wantSeen:   true,
			wantEdited: false,
		},
		{
			name:       "codex response_item prepended harness + real text exact match",
			engine:     "codex",
			record:     `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>cwd=/work</environment_context>"},{"type":"input_text","text":"fix the bug"}]}}`,
			want:       "fix the bug",
			wantSeen:   true,
			wantEdited: false,
		},
		{
			name:       "codex response_item trailing harness + real text exact match is not edited",
			engine:     "codex",
			record:     `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"fix the bug"},{"type":"input_text","text":"<system-reminder>hook</system-reminder>"}]}}`,
			want:       "fix the bug",
			wantSeen:   true,
			wantEdited: false,
		},
		{
			name:       "codex UserMessage prepended harness + real text counts as manual edit",
			engine:     "codex",
			record:     `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"<system-reminder>hook</system-reminder>"},{"type":"text","text":"edited prompt"}]}}}`,
			want:       "queued draft",
			wantSeen:   true,
			wantEdited: true,
		},
		{
			name:       "codex UserMessage prepended harness + real text + image counts as manual edit",
			engine:     "codex",
			record:     `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"input_text","text":"<environment_context>cwd=/work</environment_context>"},{"type":"input_text","text":"check screenshot"},{"type":"input_image","image_url":"data:image/png;base64,AA=="}]}}}`,
			want:       "queued draft",
			wantSeen:   true,
			wantEdited: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "case.jsonl")
			if err := os.WriteFile(p, []byte(tc.record+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			seen, edited, _, err := SawPromptOrAny(tc.engine, p, 0, tc.want)
			if err != nil || seen != tc.wantSeen || edited != tc.wantEdited {
				t.Fatalf("SawPromptOrAny(%s) = seen:%v edited:%v err:%v, want seen:%v edited:%v", tc.engine, seen, edited, err, tc.wantSeen, tc.wantEdited)
			}
		})
	}
}
