package sessions

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"loom/internal/agent/providers"
)

func referencePaths(refs []ChatFileReference) []string {
	var paths []string
	for _, ref := range refs {
		paths = append(paths, ref.Path)
	}
	return paths
}

func TestChatFileReferencesExplicitSyntax(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		cut        bool
		want       []string
	}{
		{"json escapes", `文件引用："/work/中文 \"quote\" \\path.txt"`, false, []string{`/work/中文 "quote" \path.txt`}},
		{"JSON unicode", `请用图片查看工具查看图片："/work/\u4e2d\u6587 \ud83d\ude03.png"`, false, []string{"/work/中文 😃.png"}},
		{"claude mention", "请用 Read查看图片：@/work/picture.png\n文件引用：@\"/work/has space.txt\"", false, []string{"/work/picture.png", "/work/has space.txt"}},
		{"literal backslash", `文件引用：@/work/a\b.txt`, false, []string{`/work/a\b.txt`}},
		{"markdown local", `[English](/work/English.txt) [中文](</work/中文 文件.txt>)`, false, []string{"/work/English.txt", "/work/中文 文件.txt"}},
		{"markdown punctuation", `[a](/work/a\(b\)\ c.txt) [b](/work/(balanced).txt)`, false, []string{"/work/a(b) c.txt", "/work/(balanced).txt"}},
		{"nested destination", `[outer](/work/[inner](/nested))`, false, []string{"/work/[inner](/nested)"}},
		{"file URLs", `[a](file:///work/hello%20world.txt) [b](file://localhost/work/%E4%B8%AD.txt) [c](file:/work/c.txt)`, false, []string{"/work/hello world.txt", "/work/中.txt", "/work/c.txt"}},
		{"decode once", `[a](/work/a%252Fb%23c%3Fd.txt)`, false, []string{"/work/a%2Fb#c?d.txt"}},
		{"source order dedup", "[a](/work/a.txt)\n文件引用：\"/work/b.txt\"\n[a](file:///work/a.txt)", false, []string{"/work/a.txt", "/work/b.txt"}},
		{"plain paths", "English /tmp/a.png 中文 /work/file.txt\n@/tmp/a\nfile:///tmp/a\nFile reference: \"/tmp/a\"", false, nil},
		{"non-web formats", "文件引用：/tmp/a\n文件引用：' /tmp/a'\n文件引用：@/tmp/has space.txt\n文件引用：\"/tmp/a\" trailing prose", false, nil},
		{"relative", "文件引用：@relative.txt\n[x](relative.txt) [x](~/a) [x](https://example.com/tmp/a)", false, nil},
		{"escaped markdown", `\[a](/work/a.txt) [b](/work/b`, false, nil},
		{"unfinished markdown", `[a](</work/a.txt) [b](/work/a(b)`, false, nil},
		{"unfinished quotes", "文件引用：\"/work/a\n文件引用：@\"/work/b", false, nil},
		{"cut mention", "文件引用：@/work/part…", true, nil},
		{"cut quoted", "文件引用：\"/work/part…", true, nil},
		{"cut markdown", "[a](/work/part…", true, nil},
		{"complete quoted before cut", "文件引用：\"/work/whole.txt\"…", true, []string{"/work/whole.txt"}},
		{"complete line before cut", "文件引用：@/work/whole.txt\ntrailing…", true, []string{"/work/whole.txt"}},
		{"complete link before cut", "[a](/work/whole.txt)…", true, []string{"/work/whole.txt"}},
		{"literal ellipsis", "文件引用：@/work/actual….txt", false, []string{"/work/actual….txt"}},
		{"controls", "文件引用：\"/work/a\\n.txt\"\n文件引用：\"/work/a\\u0000.txt\"\n文件引用：@/work/a\u0085.txt\n[x](/work/a%7F.txt)", false, nil},
		{"bad UTF8", "文件引用：@/work/bad\xff.txt\n文件引用：\"/work/bad\xff.txt\"\n[x](/work/%FF.txt)\n文件引用：\"/work/\\ud800.txt\"\n文件引用：@/work/�.txt", false, nil},
		{"remote URLs", `[a](file://remote/work/a) [b](file://user@localhost/work/a) [c](file://localhost:80/work/a) [d](//remote/work/a) [e](file:work/a) [f](file:////remote/a) [g](/%2Fremote/a)`, false, nil},
		{"URL extras", `[a](file:///work/a?token=x) [b](file:///work/a#fragment) [c](/work/a?) [d](/work/a#) [e](file:///work/%zz)`, false, nil},
		{"attached images block", "<attached_images>\npath:/work/one.png\npath:@/work/two.png\npath: /work/spaced name.png\npath:\"/work/quoted \\\"q\\\".png\"\npath:@\"/work/\\u4e2d\\u6587.png\"\n/work/bare.webp\n@/work/at.jpg\n'/work/single.png'\n</attached_images>", false, []string{"/work/one.png", "/work/two.png", "/work/spaced name.png", `/work/quoted "q".png`, "/work/中文.png", "/work/bare.webp", "/work/at.jpg", "/work/single.png"}},
		{"attached images inline and mixed", "请用 Read查看图片：@/work/first.png\n<ATTACHED_IMAGES>PATH:/work/inline.png</ATTACHED_IMAGES> [doc](/work/doc.md)\n<attached_images>\npath:/work/first.png\npath:@/work/last.png\n</attached_images>", false, []string{"/work/first.png", "/work/inline.png", "/work/doc.md", "/work/last.png"}},
		{"attached images unclosed rejected", "<attached_images>\npath:/work/unclosed.png", false, nil},
		{"attached images prose before closed block", "mention <attached_images>\n[doc](/work/doc.md)\n<attached_images>\npath:/work/real.png\n</attached_images>", false, []string{"/work/doc.md", "/work/real.png"}},
		{"attached images cut mid-line", "<attached_images>\npath:/work/part…", true, nil},
		{"attached images cut quoted", "<attached_images>\npath:\"/work/part…", true, nil},
		{"attached images complete before cut", "<attached_images>\npath:/work/whole.png\npath:/work/part…", true, []string{"/work/whole.png"}},
		{"attached images complete quoted before cut", "<attached_images>\npath:\"/work/whole.png\"…", true, []string{"/work/whole.png"}},
		{"attached images invalid paths rejected", "<attached_images>\npath:relative.png\npath:~/tilde.png\npath:https://example.com/a.png\npath://remote/a.png\npath:/work/a\x00b.png\npath:\"/work/a\\nb.png\"\npath:\"/work/\\ud800.png\"\npath:/work/bad\xff.png\npath:\"/work/a.png\" trailing\npath:\npath:@\n</attached_images>", false, nil},
		{"explicit prefix containing attached tag", "文件引用：@\"/work/<attached_images>/a.png\"", false, []string{"/work/<attached_images>/a.png"}},
		{"attached images prose mention before inline block on same line", "mention <attached_images> then <attached_images>path:/work/inline.png</attached_images>", false, []string{"/work/inline.png"}},
		{"attached images prose mention before multiline block on same line", "Note about <attached_images> tag: <attached_images>\npath:/work/real.png\n</attached_images>", false, []string{"/work/real.png"}},
		{"attached images inside markdown label alone and before inline block", "[<attached_images>](/work/doc.md) <attached_images>path:/work/img.png</attached_images>", false, []string{"/work/doc.md", "/work/img.png"}},
		{"attached images multiple inline blocks interleaved with links", "[a](/work/a.md) <attached_images>path:/work/1.png</attached_images> [b](/work/b.md) <attached_images>path:/work/2.png</attached_images> [c](/work/c.md)", false, []string{"/work/a.md", "/work/1.png", "/work/b.md", "/work/2.png", "/work/c.md"}},
		{"attached images spaces crlf and blank lines", "  <attached_images>  \r\n\r\n  path:  /work/my folder/shot 1.png  \r\n  /work/bare space.png  \r\n  </attached_images>  ", false, []string{"/work/my folder/shot 1.png", "/work/bare space.png"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs := chatFileReferences(tc.text, tc.cut)
			if got := referencePaths(refs); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("paths: got %q want %q", got, tc.want)
			}
			for _, ref := range refs {
				if ref.Origin != "text-reference" || !utf8.ValidString(ref.Path) || len(ref.Path) > 4096 {
					t.Fatalf("invalid reference: %+v", ref)
				}
			}
		})
	}
}

func TestChatFileReferencesWebInputs(t *testing.T) {
	data, err := os.ReadFile("testdata/web_file_refs.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name, Engine, Text, Path, Filename string
	}
	if err := json.Unmarshal(data, &cases); err != nil || len(cases) != 20 {
		t.Fatalf("production Web inputs: cases=%d err=%v", len(cases), err)
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			var record map[string]any
			if tc.Engine == "claude" {
				record = claudeRecord("user", tc.Text, tc.Name)
			} else {
				record = map[string]any{"type": "response_item", "payload": map[string]any{"id": tc.Name, "type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": tc.Text}}}}
			}
			transcript := filepath.Join(t.TempDir(), "native.jsonl")
			writeFile(t, transcript, claudeJSONL(t, record))
			p := boundedPage(t, tc.Engine, transcript, "0:0", "after")
			want := ChatFileReference{Path: tc.Path, Name: tc.Filename, Origin: "text-reference"}
			if len(p.Items) != 1 || p.Items[0].Text != tc.Text || !slices.Equal(p.Items[0].FileRefs, []ChatFileReference{want}) || p.Items[0].Truncated {
				t.Fatalf("Web/provider contract: %+v want %+v", p.Items, want)
			}
		})
	}
}

func TestChatFileReferenceLimits(t *testing.T) {
	name := strings.Repeat("界", 1363) + "ab"
	value := "/tmp/" + name // exactly 4096 UTF-8 bytes
	if len(value) != 4096 {
		t.Fatal("bad boundary fixture")
	}
	refs := chatFileReferences("文件引用：@"+value+"\n文件引用：@"+value+"x", false)
	if len(refs) != 1 || refs[0].Path != value || refs[0].Name != name {
		t.Fatalf("UTF-8 path boundary: %d refs", len(refs))
	}
	var many strings.Builder
	for i := range 10000 {
		fmt.Fprintf(&many, "文件引用：@/work/%d.txt\n文件引用：@/work/%d.txt\n", i, i)
	}
	refs = chatFileReferences(many.String(), false)
	if len(refs) != 20 {
		t.Fatalf("count bound: %d", len(refs))
	}
	for i, ref := range refs {
		if ref.Path != fmt.Sprintf("/work/%d.txt", i) || ref.Name != fmt.Sprintf("%d.txt", i) {
			t.Fatalf("order/dedup: index=%d ref=%+v", i, ref)
		}
	}
}

func TestChatFileReferencesMalformedLinks(t *testing.T) {
	// One unfinished destination must be scanned once, rather than rescanned
	// from each nested opener. A later independent line remains reachable.
	text := strings.Repeat("[a](", 8192) + "\n[whole](/work/whole.txt)"
	if refs := chatFileReferences(text, false); !slices.Equal(referencePaths(refs), []string{"/work/whole.txt"}) {
		t.Fatalf("malformed Markdown swallowed an independent reference: %+v", refs)
	}
}

func TestBoundedChatFileReferencesAfterClipping(t *testing.T) {
	for _, text := range []string{
		"文件引用：@/work/" + strings.Repeat("x", 1000),
		"文件引用：\"/work/" + strings.Repeat("x", 1000) + "\"",
		"[file](/work/" + strings.Repeat("x", 1000) + ")",
	} {
		item := boundedChatItem(BoundedChatItem{ChatItem: providers.ChatItem{Type: "message", Text: text}, referenceSources: chatFileReferenceSources(text)}, chatCursor{}, 128)
		if !item.Truncated || !slices.Contains(item.TruncatedFields, "text") || len(item.FileRefs) != 0 {
			t.Fatalf("half path projected: %+v", item)
		}
	}
	text := "文件引用：@\"/work/whole.txt\"\n" + strings.Repeat("x", 1000) + "\n文件引用：@/work/hidden.txt"
	item := boundedChatItem(BoundedChatItem{ChatItem: providers.ChatItem{Type: "message", Text: text}, referenceSources: chatFileReferenceSources(text)}, chatCursor{}, 512)
	if !item.Truncated || len(item.FileRefs) != 1 || item.FileRefs[0].Path != "/work/whole.txt" || strings.Contains(item.Text, "hidden") {
		t.Fatalf("visible vs hidden refs: %+v", item)
	}
	for _, kind := range []string{"thinking", "tool", "result"} {
		item := boundedChatItem(BoundedChatItem{ChatItem: providers.ChatItem{Type: kind, Text: "文件引用：@/work/no.txt"}}, chatCursor{}, 512)
		if len(item.FileRefs) != 0 {
			t.Fatalf("%s promoted to message attachment", kind)
		}
	}
}

func TestBoundedChatFileReferenceBudgetsAndCursors(t *testing.T) {
	var text strings.Builder
	for i := range 20 {
		fmt.Fprintf(&text, "文件引用：\"/work/%s-%02d.txt\"\n", strings.Repeat("<&>", 450), i)
	}
	var native strings.Builder
	for i := range 45 {
		native.WriteString(claudeJSONL(t, claudeRecord("user", text.String(), fmt.Sprintf("ref-%02d", i))))
	}
	transcript := filepath.Join(t.TempDir(), "references.jsonl")
	writeFile(t, transcript, native.String())
	var walked [][]BoundedChatItem
	for _, forward := range []bool{false, true} {
		items, pages := walkBounded(t, "claude", transcript, forward)
		if len(items) != 45 || pages < 2 {
			t.Fatalf("reference pages: items=%d pages=%d", len(items), pages)
		}
		for i, item := range items {
			if item.ID != fmt.Sprintf("uuid-user-ref-%02d", i) || !item.Truncated || !slices.Contains(item.TruncatedFields, "text") || len(item.FileRefs) == 0 || len(item.FileRefs) > 20 {
				t.Fatalf("item/cursor semantics: id=%s refs=%d", item.ID, len(item.FileRefs))
			}
			// Count the actual optional JSON field, both copies of a path and
			// HTML escaping, using the wire object rather than parser logic.
			wire, err := json.Marshal(struct {
				Text string              `json:"text"`
				Refs []ChatFileReference `json:"fileRefs,omitempty"`
			}{item.Text, item.FileRefs})
			if err != nil || len(wire)-len(`{"text":}`) > boundedChatStringBytes {
				t.Fatalf("text+refs budget: bytes=%d err=%v", len(wire), err)
			}
			for _, ref := range item.FileRefs {
				if !strings.Contains(item.Text, `"`+ref.Path+`"`) {
					t.Fatal("reference came from hidden or partial text")
				}
			}
		}
		walked = append(walked, items)
	}
	if !reflect.DeepEqual(walked[0], walked[1]) {
		t.Fatal("backward/forward projection differs")
	}
	around := boundedPage(t, "claude", transcript, walked[0][23].Cursor, "around")
	if !reflect.DeepEqual(around.Items[0], walked[0][23]) {
		t.Fatal("around cursor changed a native block")
	}
	identity := boundedIdentity()
	identity.Session = strings.Repeat("s", 1000000)
	p, err := ReadBoundedChatPage(context.Background(), "claude", transcript, "0:0", "after", identity)
	if err != nil || len(p.Items) != 1 || !p.Items[0].Truncated {
		t.Fatalf("large envelope with refs: items=%d err=%v", len(p.Items), err)
	}
	wire, _ := json.Marshal(p)
	if len(wire)+1 > BoundedChatBytes {
		t.Fatalf("full page wire bytes=%d", len(wire)+1)
	}
}

func TestBoundedChatFileReferenceInvalidNativeUTF8(t *testing.T) {
	// JSON's standard decoder repairs invalid native bytes to U+FFFD. Never
	// project that repaired spelling as another real path; keep valid peers.
	transcript := filepath.Join(t.TempDir(), "invalid.jsonl")
	writeFile(t, transcript, "{\"type\":\"user\",\"uuid\":\"invalid\",\"message\":{\"content\":\"文件引用：@/work/bad\xff.txt\\n文件引用：@/work/good.txt\"}}\n")
	p := boundedPage(t, "claude", transcript, "0:0", "after")
	if len(p.Items) != 1 || !utf8.ValidString(p.Items[0].Text) || !slices.Equal(referencePaths(p.Items[0].FileRefs), []string{"/work/good.txt"}) {
		t.Fatalf("native bad UTF-8 reference: %+v", p.Items)
	}
}

func TestBoundedChatFileReferencesAttachedImages(t *testing.T) {
	// 1. Source identity: NUL-repaired tags or paths are rejected while valid siblings survive.
	cases := []struct {
		name, text string
		want       []string
	}{
		{"valid block", "<attached_images>\npath:/work/a.png\npath:@/work/b.png\npath:\"/work/has space.png\"\n</attached_images>\n看图", []string{"/work/a.png", "/work/b.png", "/work/has space.png"}},
		{"crlf spaces and blank lines", "  <attached_images>  \r\n\r\n  path:  /work/my folder/shot 1.png  \r\n  /work/bare space.png  \r\n  </attached_images>  ", []string{"/work/my folder/shot 1.png", "/work/bare space.png"}},
		{"same-line prose mention and link", "[<attached_images>](/work/doc.md) <attached_images>path:/work/inline space.png</attached_images>", []string{"/work/doc.md", "/work/inline space.png"}},
		{"repaired open tag", "<att\x00ached_images>\npath:/work/bad.png\n</attached_images>", nil},
		{"repaired close tag", "<attached_images>\npath:/work/bad.png\n</att\x00ached_images>", nil},
		{"nul in sibling", "<attached_images>\npath:/work/a\x00b.png\npath:/work/good.png\n</attached_images>", []string{"/work/good.png"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transcript := filepath.Join(t.TempDir(), "attached.jsonl")
			writeFile(t, transcript, claudeJSONL(t, claudeRecord("user", tc.text, tc.name)))
			p := boundedPage(t, "claude", transcript, "0:0", "after")
			if len(p.Items) != 1 || !slices.Equal(referencePaths(p.Items[0].FileRefs), tc.want) {
				t.Fatalf("%s: got %q want %q (item=%+v)", tc.name, referencePaths(p.Items[0].FileRefs), tc.want, p.Items)
			}
			for _, ref := range p.Items[0].FileRefs {
				if ref.Origin != "text-reference" || ref.Name == "" {
					t.Fatalf("invalid ref metadata: %+v", ref)
				}
			}
		})
	}

	// 2. Clipping drops partial/hidden <attached_images> paths while keeping visible complete lines.
	clipped := "<attached_images>\npath:/work/whole.png\npath:/work/" + strings.Repeat("x", 1000) + ".png\n</attached_images>"
	item := boundedChatItem(BoundedChatItem{ChatItem: providers.ChatItem{Type: "message", Text: clipped}, referenceSources: chatFileReferenceSources(clipped)}, chatCursor{}, 256)
	if !item.Truncated || !slices.Equal(referencePaths(item.FileRefs), []string{"/work/whole.png"}) {
		t.Fatalf("clipped attached_images: %+v", item)
	}
	unclosed := "<attached_images>\npath:/work/fake.png\n" + strings.Repeat("x", 1000)
	unclosedItem := boundedChatItem(BoundedChatItem{ChatItem: providers.ChatItem{Type: "message", Text: unclosed}, referenceSources: chatFileReferenceSources(unclosed)}, chatCursor{}, 256)
	if len(unclosedItem.FileRefs) != 0 {
		t.Fatalf("unclosed clipped attached_images must not project refs: %+v", unclosedItem)
	}

	// 3. AllChatFileReferencePaths returns all unique <attached_images> paths without the 20-item display cap.
	var many strings.Builder
	many.WriteString("<attached_images>\n")
	for i := range 25 {
		fmt.Fprintf(&many, "path:/work/img-%02d.png\n", i)
	}
	many.WriteString("</attached_images>")
	if all := AllChatFileReferencePaths(many.String()); len(all) != 25 {
		t.Fatalf("AllChatFileReferencePaths count = %d, want 25", len(all))
	}
	if capped := ChatFileReferences(many.String()); len(capped) != 20 {
		t.Fatalf("ChatFileReferences bounded count = %d, want 20", len(capped))
	}
}
