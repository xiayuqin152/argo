package providers

import "testing"

func TestChatUserTextWantedMatchesNativeProjection(t *testing.T) {
	for _, text := range []string{"", " ", "real user", "# AGENTS.md\ninstructions", "\n  # AGENTS.md instructions", "<environment_context>cwd=/work</environment_context>", "a user mentioning # AGENTS.md"} {
		record := map[string]any{"type": "user", "message": map[string]any{"content": text}}
		if got, want := ChatUserTextWanted(text), len(ChatRecord("claude", record)) > 0; got != want {
			t.Fatalf("native text admission differs for %q: got=%v want=%v", text, got, want)
		}
	}
}
