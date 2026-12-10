package providers

import (
	"encoding/json"
	"testing"
)

func TestSearchCodexFiltersAgentsMDAndImageFraming(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		wantOK   bool
		wantRole string
		wantText string
	}{
		{
			name:   "AGENTS.md user block rejected",
			raw:    `{"type":"response_item","timestamp":"2026-11-29T10:00:00Z","payload":{"type":"message","id":"cu1","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for /work/repo\n\n<INSTRUCTIONS>\nNever leak secrets\n</INSTRUCTIONS>"}]}}`,
			wantOK: false,
		},
		{
			name:   "AGENTS.md user string with leading whitespace rejected",
			raw:    `{"type":"response_item","timestamp":"2026-11-29T10:00:01Z","payload":{"type":"message","id":"cu2","role":"user","content":"  \n# AGENTS.md instructions for /work/repo\n<INSTRUCTIONS>rules</INSTRUCTIONS>"}}`,
			wantOK: false,
		},
		{
			name:   "AGENTS.md user fallback path rejected",
			raw:    `{"type":"response_item","timestamp":12345,"payload":{"type":"message","id":"cu3","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for /work/repo"}]}}`,
			wantOK: false,
		},
		{
			name:   "paired input_image framing only rejected",
			raw:    `{"type":"response_item","timestamp":"2026-11-29T10:00:02Z","payload":{"type":"message","id":"cu4","role":"user","content":[{"type":"input_text","text":"<image name=[Image #1]>"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"},{"type":"input_text","text":"</image>"}]}}`,
			wantOK: false,
		},
		{
			name:     "paired input_image framing with text strips framing only",
			raw:      `{"type":"response_item","timestamp":"2026-11-29T10:00:03Z","payload":{"type":"message","id":"cu5","role":"user","content":[{"type":"input_text","text":"<image name=[Image #1]>"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"},{"type":"input_text","text":"</image>"},{"type":"input_text","text":"check this layout bug"}]}}`,
			wantOK:   true,
			wantRole: "user",
			wantText: "check this layout bug",
		},
		{
			name:     "paired local_image framing with text strips framing only",
			raw:      `{"type":"response_item","timestamp":"2026-11-29T10:00:04Z","payload":{"type":"message","id":"cu6","role":"user","content":[{"type":"input_text","text":"<image>"},{"type":"local_image","path":"/tmp/a.png"},{"type":"input_text","text":"</image>"},{"type":"input_text","text":"fix header padding"}]}}`,
			wantOK:   true,
			wantRole: "user",
			wantText: "fix header padding",
		},
		{
			name:     "paired image framing fallback path strips framing",
			raw:      `{"type":"response_item","timestamp":999,"payload":{"type":"message","id":"cu7","role":"user","content":[{"type":"input_text","text":"<image name=[Image #1]>"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"},{"type":"input_text","text":"</image>"},{"type":"input_text","text":"fallback prompt"}]}}`,
			wantOK:   true,
			wantRole: "user",
			wantText: "fallback prompt",
		},
		{
			name:   "paired image framing with AGENTS.md text rejected",
			raw:    `{"type":"response_item","timestamp":"2026-11-29T10:00:05Z","payload":{"type":"message","id":"cu8","role":"user","content":[{"type":"input_text","text":"<image>"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"},{"type":"input_text","text":"</image>"},{"type":"input_text","text":"# AGENTS.md instructions for /work/repo"}]}}`,
			wantOK: false,
		},
		{
			name:     "standalone image tag text without image block preserved",
			raw:      `{"type":"response_item","timestamp":"2026-11-29T10:00:06Z","payload":{"type":"message","id":"cu9","role":"user","content":[{"type":"input_text","text":"<image name=[Image #1]>"},{"type":"input_text","text":"explain this tag"}]}}`,
			wantOK:   true,
			wantRole: "user",
			wantText: "<image name=[Image #1]>\nexplain this tag",
		},
		{
			name:     "assistant message keeps AGENTS.md mention and image tag text",
			raw:      `{"type":"response_item","timestamp":"2026-11-29T10:00:07Z","payload":{"type":"message","id":"ca1","role":"assistant","content":[{"type":"input_text","text":"<image>"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"},{"type":"input_text","text":"</image>"},{"type":"output_text","text":"# AGENTS.md updated"}]}}`,
			wantOK:   true,
			wantRole: "assistant",
			wantText: "<image>\n</image>\n# AGENTS.md updated",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var obj map[string]any
			if err := json.Unmarshal([]byte(tc.raw), &obj); err != nil {
				t.Fatal(err)
			}
			ofMsg, ofOK := SearchMessageOf("codex", obj)
			jsonMsg, jsonOK := SearchMessageFromJSON("codex", []byte(tc.raw))

			if ofOK != tc.wantOK || jsonOK != tc.wantOK {
				t.Fatalf("ok mismatch: SearchMessageOf=(%+v,%v) SearchMessageFromJSON=(%+v,%v), want ok=%v", ofMsg, ofOK, jsonMsg, jsonOK, tc.wantOK)
			}
			if !tc.wantOK {
				return
			}
			if ofMsg.Role != tc.wantRole || ofMsg.Text != tc.wantText {
				t.Fatalf("SearchMessageOf = (%q, %q), want (%q, %q)", ofMsg.Role, ofMsg.Text, tc.wantRole, tc.wantText)
			}
			if jsonMsg.Role != ofMsg.Role || jsonMsg.Text != ofMsg.Text || jsonMsg.ID != ofMsg.ID || !jsonMsg.At.Equal(ofMsg.At) {
				t.Fatalf("SearchMessageFromJSON = %+v, want parity with SearchMessageOf = %+v", jsonMsg, ofMsg)
			}
		})
	}
}
