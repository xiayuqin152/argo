package sessions

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"loom/internal/agent/providers"
)

func nativeReferenceRecord(engine, role, id, text string, blocks bool) map[string]any {
	if engine == "claude" {
		var content any = text
		if blocks {
			content = []any{map[string]any{"type": "text", "text": text}}
		}
		return map[string]any{"type": role, "uuid": id, "message": map[string]any{"content": content}}
	}
	return map[string]any{"type": "response_item", "payload": map[string]any{
		"id": id, "type": "message", "role": role,
		"content": []any{map[string]any{"type": "input_text", "text": text}},
	}}
}

func TestBoundedChatFileReferenceSourceIdentity(t *testing.T) {
	cases := []struct {
		name, text string
		want       []string
	}{
		{"native-nul-web", "文件引用：@\"/work/a\x00b.txt\"", nil},
		{"native-nul-file-url", "[file](file:///work/a\x00b.txt)", nil},
		{"adjacent-web", "文件引用：@\"/work/a\x00b.txt\"\n文件引用：@\"/work/合法 邻居.txt\"", []string{"/work/合法 邻居.txt"}},
		{"adjacent-markdown", "[bad](file:///work/a\x00b.txt)[good](</work/合法 邻居.txt>)", []string{"/work/合法 邻居.txt"}},
		{"same-target-valid-neighbor", "[bad](file:///work/a\x00b.txt)[good](/work/ab.txt)", []string{"/work/ab.txt"}},
		{"nul-outside-reference", "before\x00[good](/work/good.txt)\x00after", []string{"/work/good.txt"}},
		{"csi-outside-reference", "before\x1b[31m [good](/work/good.txt)\x1b[0m", []string{"/work/good.txt"}},
		{"osc-hidden-reference", "\x1b]0;[hidden](/work/hidden.txt)\x07[good](/work/good.txt)", []string{"/work/good.txt"}},
		{"repaired-prefix", "文\x00件引用：@/work/ab.txt\n[good](/work/good.txt)", []string{"/work/good.txt"}},
		{"repaired-markdown-escape", "\x1b\\[bad](/work/ab.txt) [good](/work/good.txt)", []string{"/work/good.txt"}},
		{"format-character", "文件引用：@/work/a\u200bb.txt\n[good](/work/good.txt)", []string{"/work/good.txt"}},
		{"format-character-in-label", "[la\u200bbel](/work/ab.txt) [good](/work/good.txt)", []string{"/work/ab.txt", "/work/good.txt"}},
		{"nul-and-quotes", "文件引用：@\"/work/a\x00b.txt\"\n文件引用：@\"/work/中 \\\"quote\\\" \\\\file.txt\"", []string{"/work/中 \"quote\" \\file.txt"}},
		{"encoded-control", "[bad](file:///work/a%00b.txt) [good](/work/a%252Fb.txt)", []string{"/work/a%2Fb.txt"}},
		{"unsafe-before-count-limit", strings.Repeat("[bad](/work/a\x00b.txt) ", 25) + "[good](/work/good.txt)", []string{"/work/good.txt"}},
	}
	for _, control := range []string{"\x01", "\x08", "\r", "\x7f", "\u0085", "\u200e", "\u202e", "\x1b[31m", "\x1b]title\x07", "\x1bPpayload\x1b\\"} {
		cases = append(cases, struct {
			name, text string
			want       []string
		}{fmt.Sprintf("control-%x", []byte(control)), "[bad](/work/a" + control + "b.txt) [good](/work/good.txt)", []string{"/work/good.txt"}})
	}
	for _, engine := range []string{"claude", "codex"} {
		for _, role := range []string{"user", "assistant"} {
			for _, blocks := range []bool{false, true} {
				if engine == "codex" && blocks {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s/blocks=%v", engine, role, blocks), func(t *testing.T) {
					var native strings.Builder
					var legacy []providers.ChatItem
					for _, tc := range cases {
						record := nativeReferenceRecord(engine, role, tc.name, tc.text, blocks)
						native.WriteString(claudeJSONL(t, record))
						legacy = append(legacy, providers.ChatRecord(engine, record)...)
					}
					transcript := filepath.Join(t.TempDir(), "source.jsonl")
					writeFile(t, transcript, native.String())
					page := boundedPage(t, engine, transcript, "0:0", "after")
					if len(page.Items) != len(cases) {
						t.Fatalf("native items=%d want=%d", len(page.Items), len(cases))
					}
					for i, tc := range cases {
						item := page.Items[i]
						if !slices.Equal(referencePaths(item.FileRefs), tc.want) {
							t.Errorf("%s: text=%q paths=%q want=%q", tc.name, item.Text, referencePaths(item.FileRefs), tc.want)
						}
						legacy[i].Offset = item.Offset
						if !reflect.DeepEqual(item.ChatItem, legacy[i]) || item.referenceSources != nil {
							t.Errorf("%s: legacy projection or retained source changed", tc.name)
						}
					}
					back := boundedPage(t, engine, transcript, "", "before")
					around := boundedPage(t, engine, transcript, page.Items[3].Cursor, "around")
					if !reflect.DeepEqual(back.Items, page.Items) || !reflect.DeepEqual(around.Items[0], page.Items[3]) {
						t.Fatal("source validation changed block/cursor projection")
					}
				})
			}
		}
	}
}

func TestBoundedChatFileReferenceSourceClipping(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		for _, role := range []string{"user", "assistant"} {
			t.Run(engine+"/"+role, func(t *testing.T) {
				cases := []struct {
					name, text string
					want       []string
				}{
					{"hidden-valid-same-target", "[bad](/work/a\x00b.txt) [good](/work/good.txt)\n" + strings.Repeat("x", 70<<10) + "\n[hidden](/work/ab.txt)", []string{"/work/good.txt"}},
					{"masked-prefix", "token = secret-value\n[bad](/work/a\x00b.txt) [good](/work/good.txt)\n" + strings.Repeat("x", 300<<10), []string{"/work/good.txt"}},
					{"provider-half-path", strings.Repeat("x", (64<<10)-40) + "\n文件引用：@/work/" + strings.Repeat("p", 200), nil},
					{"oversized-native", "[bad](/work/a\x00b.txt) [good](/work/good.txt)\n" + strings.Repeat("x", (8<<20)+1) + "\n[hidden](/work/ab.txt)", []string{"/work/good.txt"}},
				}
				for _, tc := range cases {
					if tc.name == "oversized-native" && role == "assistant" {
						continue // both engines cover >8 MiB; other cases cover both role limits
					}
					t.Run(tc.name, func(t *testing.T) {
						record := nativeReferenceRecord(engine, role, tc.name, tc.text, true)
						transcript := filepath.Join(t.TempDir(), "clip.jsonl")
						writeFile(t, transcript, claudeJSONL(t, record))
						page := boundedPage(t, engine, transcript, "0:0", "after")
						if len(page.Items) != 1 || !slices.Equal(referencePaths(page.Items[0].FileRefs), tc.want) {
							t.Fatalf("source/clipping identity: %+v want=%q", page.Items, tc.want)
						}
						item := page.Items[0]
						if tc.name == "masked-prefix" && strings.Contains(item.Text, "secret-value") {
							t.Fatal("clipping stopped masking the credential")
						}
						wire, _ := json.Marshal(page)
						pair, _ := json.Marshal(struct {
							Text string              `json:"text"`
							Refs []ChatFileReference `json:"fileRefs,omitempty"`
						}{item.Text, item.FileRefs})
						if len(wire)+1 > BoundedChatBytes || len(pair)-len(`{"text":}`) > boundedChatStringBytes {
							t.Fatal("source validation exceeded the real wire budget")
						}
						if tc.name != "oversized-native" {
							if _, err := ReadBoundedChatPage(context.Background(), engine, transcript, item.Cursor, "around", boundedIdentity()); err != nil {
								t.Fatal(err)
							}
						}
					})
				}
			})
		}
	}
}
