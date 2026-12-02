package redact

import (
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"sort"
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

func TestMatchKeywordAtMatchesAnchoredKeywordRe(t *testing.T) {
	refRe := regexp.MustCompile("^(?:" + keywordRe.String() + ")")
	cases := []string{
		"", "x", "to", "co", "se", "be", "de", "on", "pa", "si", "ti", "ke", "au", "ap",
		"密码", "口令", "密钥", "秘钥", "私钥", "令牌", "凭证", "凭据", "验证码", "密码123",
		"password", "PASSWORD", "passwd", "passphrase", "pass", "pwd",
		"token", "Token", "ticket", "secret", "ſecret", "paſſword",
		"credential", "credentials", "CREDENTIALS", "apikey", "apiKey",
		"authorization", "auth", "ak", "aK", "sk", "ſk", "signature", "sign", "sid",
		"cookie", "bearer", "sessionid", "session_id", "key", "Key", "KEY", "jwt",
		"verification code", "verification \t code", "one-time code", "ONE-TIME\tCODE",
		"device code", "user code", "uſer code", "usercode", "user\ncode",
		"tokens", "password-stdin", "accessKey", "mask", "task", "高",
	}
	for _, s := range cases {
		m := refRe.FindStringSubmatchIndex(s)
		gotEnd, gotGroup := matchKeywordAt(s, 0)
		wantEnd, wantGroup := 0, 0
		if m != nil {
			wantEnd = m[1]
			switch {
			case m[2] >= 0:
				wantGroup = 1
			case m[4] >= 0:
				wantGroup = 2
			case m[6] >= 0:
				wantGroup = 3
			}
		}
		if gotEnd != wantEnd || gotGroup != wantGroup {
			t.Errorf("matchKeywordAt(%q) = (%d, %d), want (%d, %d)", s, gotEnd, gotGroup, wantEnd, wantGroup)
		}
	}
}

func TestNameLikeMatchesReferenceRegexes(t *testing.T) {
	refSeg := regexp.MustCompile(`^(?:[a-z0-9._-]+|[A-Z]?[a-z][a-z0-9]*(?:[A-Z][a-z0-9]+)*[A-Z]{0,4}(?:\.[a-z0-9]+)?|[A-Z0-9_]{1,12}(?:\.[A-Za-z0-9]+)?|)$`)
	refUUID := regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	refHump := regexp.MustCompile(`[A-Z]?[a-z0-9]+|[A-Z]+`)
	refNameLike := func(seg string) bool {
		if refUUID.MatchString(seg) {
			return true
		}
		if !refSeg.MatchString(seg) {
			return false
		}
		humps := refHump.FindAllString(strings.SplitN(seg, ".", 2)[0], -1)
		short := 0
		for _, h := range humps {
			if len(h) <= 2 {
				short++
			}
		}
		return len(humps) < 3 || short*3 <= len(humps)
	}
	cases := []string{
		"", "a", "v2", "Ad", "foo.go", "foo.tar.gz", "a_b_c", "a-b-c", "ab_cd_ef",
		"550E8400-E29B-41D4-A716-446655440000",
		"550e8400-e29b-41d4-a716-446655440000",
		"550e8400-e29b-41d4-a716-44665544000g",
		"LoginPageV2Container", "LoginPageV2Container.tsx", "HTTPServer", "HttpServer",
		"AbCdEfGhIjKl", "AbCdEf", "fooABc", "fooABCD", "fooABCDE", "fooABCD.txt", "fooABCD.TXT",
		"ALLCAPS_12", "ALLCAPS_1234", "ALLCAPS_12345", "README.md", "README.MD", "README.m-d",
		"A1B2C3D4E5F6", "a1B2c3D4e5F6", "camelCaseHTTP", "camelCaseHTTPS", "camelCaseHTTP.go",
		"foo+bar", "foo=bar", "9fQ2xZ7mK4pL8sT1vB6n", "a.b.c", ".hidden", "123456", "A.", "a.",
	}
	for _, seg := range cases {
		got := nameLike(seg)
		want := refNameLike(seg)
		if got != want {
			t.Errorf("nameLike(%q) = %v, want %v", seg, got, want)
		}
	}
}

func TestSpansMatchesByteMapReferenceAndZeroAllocClean(t *testing.T) {
	refSpans := func(s string) [][2]int {
		s0 := s
		lo, hi := make([]int, len(s)), make([]int, len(s))
		for i := 0; i < len(s); i++ {
			lo[i], hi[i] = i, i+1
		}
		var out [][2]int
		for _, p := range passes {
			edits := p(s)
			if len(edits) == 0 {
				continue
			}
			var nlo, nhi []int
			cursor := 0
			for _, e := range edits {
				nlo, nhi = append(nlo, lo[cursor:e.a]...), append(nhi, hi[cursor:e.a]...)
				oa := len(s0)
				if e.a < len(lo) {
					oa = lo[e.a]
				}
				ob := oa
				if e.b > e.a {
					ob = hi[e.b-1]
					out = append(out, [2]int{oa, ob})
				}
				for range len(e.repl) {
					nlo, nhi = append(nlo, oa), append(nhi, ob)
				}
				cursor = e.b
			}
			lo, hi = append(nlo, lo[cursor:]...), append(nhi, hi[cursor:]...)
			s = apply(s, edits)
		}
		sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
		merged := out[:0]
		for _, sp := range out {
			if n := len(merged); n > 0 && sp[0] < merged[n-1][1] {
				merged[n-1][1] = max(merged[n-1][1], sp[1])
				continue
			}
			merged = append(merged, sp)
		}
		return merged
	}
	cases := []string{
		"",
		"ordinary clean log line with mkdir -p /high/right/through and git add -a",
		"curl -H 'Authorization: Bearer sk-ant-api03-AbCdEfGhIjKlMnOpQrStUv' https://u:pass@host/path",
		"MYSQL -uroot -pSecret123 && Docker Login -u dev -p 'my pass' && Redis-CLI -a redisPass && SSHPass -p sshSecret ssh host",
		"密码：hunter2pass，验证码是：839201，以及 ghp_1234567890abcdefghij1234567890",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA0123456789abcdef\n-----END RSA PRIVATE KEY-----\ntoken=abc123456789",
	}
	for _, in := range cases {
		got := Spans(in)
		want := refSpans(in)
		if len(got) == 0 && len(want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Spans(%q) = %v, want %v", in, got, want)
		}
	}
	// Clean input with no matches must allocate zero bytes in Spans.
	clean := strings.Repeat("mkdir -p /usr/local/high/right/through && git add -a && ssh -p 2222 host\n", 512)
	if sp := Spans(clean); len(sp) != 0 {
		t.Fatalf("unexpected spans on clean input: %v", sp)
	}
	if allocs := testing.AllocsPerRun(5, func() { _ = Spans(clean) }); allocs != 0 {
		t.Fatalf("Spans on clean input allocated %.0f times, want 0", allocs)
	}
	if got := OpenBlock([]byte(clean)); got != -1 {
		t.Fatalf("OpenBlock(clean) = %d, want -1", got)
	}
}

func TestStructuralPrefiltersKeepMixedCaseTools(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"MYSQL -uroot -pHunter2 db", "MYSQL -uroot -p*** db"},
		{"MariaDB -pSecret99", "MariaDB -p***"},
		{"Docker Login -u alice -p s3cr3t", "Docker Login -u alice -p ***"},
		{"SSHPass -p 'my pass' ssh box", "SSHPass -p '***' ssh box"},
		{"Redis-CLI -a topsecret ping", "Redis-CLI -a *** ping"},
		{"myſql -uroot -pHunter2", "myſql -uroot -p***"},
		{"ghp_1234567890abcdefghij1234567890", "***"},
		{"mkdir -p /high/right/through && git add -a && ssh -p 2222 host", "mkdir -p /high/right/through && git add -a && ssh -p 2222 host"},
	} {
		if got := Text(tc.in); got != tc.want {
			t.Errorf("Text(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func BenchmarkRedactHotPaths(b *testing.B) {
	cleanLine := "2026-12-02 INFO request to service completed on path /Users/dev/LoginPageV2Container/550E8400-E29B-41D4-A716-446655440000/high/right/through; mkdir -p /tmp/out && git add -a && ssh -p 2222 box\n"
	clean1M := strings.Repeat(cleanLine, (1<<20)/len(cleanLine))
	clean1MBytes := []byte(clean1M)
	mixed := strings.Repeat(cleanLine, 200) + "token=AbCd1234EfGh5678\n" + strings.Repeat(cleanLine, 200)

	b.Run("SpansClean1MiB", func(b *testing.B) {
		b.SetBytes(int64(len(clean1M)))
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = Spans(clean1M)
		}
	})
	b.Run("TextClean1MiB", func(b *testing.B) {
		b.SetBytes(int64(len(clean1M)))
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = Text(clean1M)
		}
	})
	b.Run("SpansMixed", func(b *testing.B) {
		b.SetBytes(int64(len(mixed)))
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = Spans(mixed)
		}
	})
	b.Run("OpenBlockClean1MiB", func(b *testing.B) {
		b.SetBytes(int64(len(clean1MBytes)))
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = OpenBlock(clean1MBytes)
		}
	})
}
