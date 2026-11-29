package providers

import (
	"os"
	"path/filepath"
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
