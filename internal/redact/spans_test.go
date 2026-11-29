package redact

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

// FT124-03: the page masks terminal text at Spans; the spans come from the
// same rules as Text, so masking each one gives Text's result (a private key
// block, which Text rewrites to one fixed line, is checked on its own).
func TestSpansMaskWhatTextMasks(t *testing.T) {
	for _, in := range append([]string{
		"curl -H 'Authorization: Bearer abc.def-123'",
		"用 Bearer eyAbc123xyz 重试",
		"Cookie: sessionid=1a2b; ttwid=9\n下一行",
		"打开 https://x.feishu.cn/docx/AbC?t=k9Zq&from=wiki 看",
		"GET /api?id=1&access_token=xyz#frag",
		"env-test-cli --jwt-token eyJxx run",
		"export ARK_API_KEY=abcd1234 && go",
		`{"app_secret": "s3cr3t", "name": "ok"}`,
		"key AKIAIOSFODNN7EXAMPLE used",
		"模型 key 是 sk-ant-api03-AbCdEfGhIjKlMnOp。",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIx.SflKxwRJSM 过期",
		"https://open.feishu.cn/open-apis/bot/v2/hook/0f1e-2d3c",
		"GitHub one-time code: WDJB-MJHT 请输入",
		"Token：12,345 · tokens=3 · design: ok",
	}, sharedCases(t)...) {
		got, at := "", 0
		for _, sp := range Spans(in) {
			got += in[at:sp[0]] + Mask
			at = sp[1]
		}
		got += in[at:]
		if want := Text(in); got != want {
			t.Errorf("Spans(%q) masked\n got %q\nwant %q", in, got, want)
		}
	}
	pem := "a\n-----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY-----\nb"
	// Text rewrites the block to one fixed line; the span runs from where
	// that line differs ("-----BEGIN " stays) to the end of the block.
	if sp := Spans(pem); len(sp) != 1 || pem[sp[0][0]:sp[0][1]] != pem[len("a\n-----BEGIN "):len(pem)-2] {
		t.Errorf("private key block: %v", sp)
	}
	if sp := Spans("tool --password=hunter2 password=hunter2"); len(sp) != 2 {
		t.Errorf("two values, two spans (overlaps merged): %v", sp)
	}
}

// Every case of the table Text is held to (redact.json, shared with the Mac
// shell and the page), so a new rule cannot miss Spans. A private key block
// is checked above: Text rewrites it to one fixed line.
func sharedCases(t *testing.T) []string {
	raw, err := os.ReadFile("../../mac/Tests/LoomKitTests/Fixtures/redact.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct{ Cases []struct{ In string } }
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range doc.Cases {
		if !strings.Contains(c.In, "PRIVATE KEY") {
			out = append(out, c.In)
		}
	}
	return out
}

// BG355-01: for every case of the shared table, the ranges its expected
// output masks (found from the fixture's own in/out, not from this
// package) lie inside Spans, so nothing Text hides stays visible on the
// presenting screen. Every span edge is a character edge: the server turns
// them into JavaScript string indices.
func TestSpansCoverEverythingTextHides(t *testing.T) {
	raw, err := os.ReadFile("../../mac/Tests/LoomKitTests/Fixtures/redact.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []struct{ Name, In, Out string }
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	cases := append(doc.Cases, []struct{ Name, In, Out string }{
		// No prefix and no keyword: only the high-entropy pass sees it.
		{"bare 40-char token", "run with 9fQ2xZ7mK4pL8sT1vB6n" + "R3cW5yH0jD2gA4uE7iOq ok", "run with *** ok"},
		// A value right against multi-byte text on both sides.
		{"value between CJK", "密码：hunter2pass，然后重试", "密码：***，然后重试"},
	}...)
	checked := 0
	for _, c := range cases {
		if got := Text(c.In); got != c.Out {
			t.Fatalf("%s: Text = %q, want %q (fixture and engine disagree)", c.Name, got, c.Out)
		}
		hidden, ok := hiddenRanges(c.In, c.Out)
		if !ok {
			t.Logf("%s: not checked (Text writes a fixed line for a private key)", c.Name)
			continue
		}
		spans := Spans(c.In)
		for _, sp := range spans {
			for _, b := range sp {
				if b < len(c.In) && !utf8.RuneStart(c.In[b]) {
					t.Errorf("%s: span %v cuts a character", c.Name, sp)
				}
			}
		}
		for _, h := range hidden {
			covered := false
			for _, sp := range spans {
				covered = covered || sp[0] <= h[0] && h[1] <= sp[1]
			}
			if !covered {
				t.Errorf("%s: %q stays visible; spans %v", c.Name, c.In[h[0]:h[1]], spans)
			}
		}
		checked++
	}
	if checked < 100 {
		t.Fatalf("only %d cases checked", checked)
	}
}

// hiddenRanges are the ranges of in that out shows as Mask: out's text
// between masks must appear in in, in order. false when out is not in
// with values masked (a rewritten private key).
func hiddenRanges(in, out string) ([][2]int, bool) {
	parts := strings.Split(out, Mask)
	if !strings.HasPrefix(in, parts[0]) || !strings.HasSuffix(in, parts[len(parts)-1]) {
		return nil, false
	}
	var hidden [][2]int
	pos := len(parts[0])
	for i, p := range parts[1:] {
		at := len(in) - len(p) // the last part is in's suffix
		if i < len(parts)-2 {
			if p == "" {
				return nil, false // two masks in a row: where one ends is not known
			}
			at = strings.Index(in[pos+1:], p) // a masked value has at least one byte
			if at < 0 {
				return nil, false
			}
			at += pos + 1
		}
		if at <= pos {
			return nil, false
		}
		hidden = append(hidden, [2]int{pos, at})
		pos = at + len(p)
	}
	return hidden, pos == len(in)
}

// Two different characters can share their leading bytes ("：" and "＝"):
// the unchanged prefix of an edit stops at a character edge.
func TestReplacedKeepsCharacterEdges(t *testing.T) {
	s := "a：b"
	e, ok := replaced(s, 0, len(s), "a＝***")
	if !ok || e.a != 1 || e.b != len(s) || e.repl != "＝***" {
		t.Fatalf("replaced = %+v %v", e, ok)
	}
}

// BG415-01: an edit that ends right after a multi-byte character maps back
// through every byte of it, not only its first: the span is forward and on
// character edges (it came back as [16 0] and covered nothing).
func TestSpansEndingAfterMultiByte(t *testing.T) {
	for _, in := range []string{
		"curl -u admin:hunter2。",
		"curl -u admin:密码是这个",
		"mysql -uroot -p密码1234 db",
	} {
		spans := Spans(in)
		if len(spans) == 0 {
			t.Errorf("%q: no span", in)
		}
		for _, sp := range spans {
			if sp[0] >= sp[1] || sp[1] > len(in) || !utf8.RuneStart(in[sp[0]]) || sp[1] < len(in) && !utf8.RuneStart(in[sp[1]]) {
				t.Errorf("%q: span %v is not a forward range on character edges", in, sp)
			}
		}
		got, at := "", 0
		for _, sp := range spans {
			got += in[at:sp[0]] + Mask
			at = sp[1]
		}
		if got += in[at:]; got != Text(in) {
			t.Errorf("%q: Spans masked %q, Text %q", in, got, Text(in))
		}
	}
}
