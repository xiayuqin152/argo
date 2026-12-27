package redact

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
)

// referenceTextPipeline is the pre-optimization ordered pass pipeline: every
// pass runs through the standalone prefilters instead of the shared feature
// scan. Differential tests keep the fast feature path bit-for-bit identical.
func referenceTextPipeline(s string, spans [][2]int) (string, [][2]int) {
	spans = slices.Clone(spans)
	for _, p := range passes {
		edits := p(s)
		index, shift := 0, 0
		for i, sp := range spans {
			if sp[0] < 0 {
				continue
			}
			for index < len(edits) && edits[index].b <= sp[0] {
				e := edits[index]
				shift += len(e.repl) - (e.b - e.a)
				index++
			}
			if index < len(edits) && edits[index].a < sp[1] {
				spans[i] = [2]int{-1, -1}
			} else {
				spans[i] = [2]int{sp[0] + shift, sp[1] + shift}
			}
		}
		s = apply(s, edits)
	}
	return s, spans
}

func referenceSpans(s string) [][2]int {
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
	if len(out) == 0 {
		return nil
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

func differentialCases(t *testing.T) []struct{ name, in string } {
	t.Helper()
	raw, err := os.ReadFile("../../mac/Tests/LoomKitTests/Fixtures/redact.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []struct{ Name, In, Out string }
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("fixture: %d cases, %v", len(doc.Cases), err)
	}
	cases := make([]struct{ name, in string }, 0, len(doc.Cases)+30)
	for _, c := range doc.Cases {
		cases = append(cases, struct{ name, in string }{"fixture " + c.Name, c.In})
	}
	cleanLine := "2026-12-02 INFO request to service completed on path /Users/dev/LoginPageV2Container/550E8400-E29B-41D4-A716-446655440000/high/right/through; mkdir -p /tmp/out && git add -a && ssh -p 2222 box\n"
	mixed := strings.Repeat(cleanLine, 80) +
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA0123456789abcdef\n-----END RSA PRIVATE KEY-----\n" +
		"git clone https://alice:hunter2@example.test/repo.git https://bot.example.test/open-apis/bot/v2/hook/0f1e-2d3c-4a5b\n" +
		"sk-ant-api03-AbCdEfGhIjKlMnOpQrStUv xoxb-1234567890-abcdefghij ghp_1234567890abcdefghij1234567890 glpat-abcdefghijklmnopqrstuv\n" +
		"AKLTabcdefghijklmnop0123456789 AKIAIOSFODNN7EXAMPLE eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c\n" +
		"curl -u admin:hunter2 https://example.test && MYSQL -uroot -pHunter2 db && SSHPass -p 'my pass' ssh box\n" +
		"Redis-CLI -a topsecret ping && Docker Login -u alice -p s3cr3t registry.test\n" +
		"密码：hunter2pass，验证码是：839201，令牌改成 abcd1234 Authorization: Bearer abc.def-123\n" +
		"run with 9fQ2xZ7mK4pL8sT1vB6nR3cW5yH0jD2gA4uE7iOq and QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo=\n" +
		"GitHub one-time code: WDJB-MJHT verification code is: 12-34-56\n" +
		strings.Repeat(cleanLine, 80)
	cases = append(cases,
		struct{ name, in string }{"pem end", "before\n-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA0123456789abcdef\n-----END RSA PRIVATE KEY-----\nafter token=abc123456"},
		struct{ name, in string }{"pem open", "prefix 界\n-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA\nAAAA"},
		struct{ name, in string }{"url password", "git clone https://alice:hunter2@example.test/repo.git"},
		struct{ name, in string }{"url port", "open http://localhost:5173/@vite and redis://:s3cr3t@cache:6379/0"},
		struct{ name, in string }{"webhook", "https://bot.example.test/open-apis/bot/v2/hook/0f1e-2d3c-4a5b"},
		struct{ name, in string }{"sk", "export OPENAI_API_KEY=sk-ant-api03-AbCdEfGhIjKlMnOpQrStUv"},
		struct{ name, in string }{"xox", "slack xoxb-1234567890-abcdefghij notification"},
		struct{ name, in string }{"github", "ghp_1234567890abcdefghij1234567890 github_pat_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 glpat-abcdefghijklmnopqrstuv"},
		struct{ name, in string }{"aklt", "key AKLTabcdefghijklmnop0123456789 used"},
		struct{ name, in string }{"aws", "aws AKIAIOSFODNN7EXAMPLE and ASIAABCDEFGHIJKLMNOP"},
		struct{ name, in string }{"jwt", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"},
		struct{ name, in string }{"curl user", "curl -u admin:hunter2 https://example.test && curl --user 'bob:s3cr3t' https://example.test"},
		struct{ name, in string }{"mysql", "MYSQL -uroot -pHunter2 db && mariadb --host db -pSecret99"},
		struct{ name, in string }{"sshpass", "SSHPass -p 'my pass' ssh box && myſql -uroot -pſecret db"},
		struct{ name, in string }{"redis", "Redis-CLI -a topsecret ping"},
		struct{ name, in string }{"docker", "Docker Login -u alice -p s3cr3t registry.test"},
		struct{ name, in string }{"keyword chinese", "密码：hunter2pass，验证码是：839201，令牌改成 abcd1234"},
		struct{ name, in string }{"keyword english", "the password of db01-prod is hunter2pass; Authorization: Bearer abc.def-123 && cookie: sessionid=1a2b"},
		struct{ name, in string }{"query token", "https://docs.example.test/docx/AbC?t=k9Zq&from=wiki and ?T=secret123"},
		struct{ name, in string }{"entropy", "run with 9fQ2xZ7mK4pL8sT1vB6nR3cW5yH0jD2gA4uE7iOq ok and QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVo="},
		struct{ name, in string }{"otp", "GitHub one-time code: WDJB-MJHT 请输入 verification code is: 12-34-56"},
		struct{ name, in string }{"fold unicode", "ſecret=example-only KEY=hunter2pass aK=hunter2pass uſer code: 123456"},
		struct{ name, in string }{"clean code", strings.Repeat("func hash(v string) string {\n\treturn v + \"/Users/dev/LoginPageV2Container/550E8400-E29B-41D4-A716-446655440000\"\n}\n", 64)},
		struct{ name, in string }{"clean chinese", strings.Repeat("第003条：这是一段普通的说明文字，学生名单和课程表都没有特殊内容。<&>", 256)},
		struct{ name, in string }{"near misses", "mkdir -p /high/right/through && git add -a && ssh -p 2222 box && claude -p prompt && mysql status"},
		struct{ name, in string }{"mixed long", mixed},
	)
	return cases
}

func TestRedactFastPathMatchesReference(t *testing.T) {
	for _, c := range differentialCases(t) {
		got := Text(c.in)
		want, _ := referenceTextPipeline(c.in, nil)
		if got != want {
			t.Fatalf("%s: Text = %q, want %q", c.name, got, want)
		}
		if Contains(c.in) != (got != c.in) {
			t.Errorf("%s: Contains disagrees with Text", c.name)
		}

		spans := [][2]int{}
		if n := len(c.in); n >= 8 {
			spans = [][2]int{{0, 3}, {n / 2, n/2 + 4}, {n - 4, n}}
		}
		before := slices.Clone(spans)
		gotText, gotSpans := TextWithSpans(c.in, spans)
		wantText, wantSpans := referenceTextPipeline(c.in, before)
		if gotText != wantText || !reflect.DeepEqual(gotSpans, wantSpans) {
			t.Fatalf("%s: TextWithSpans = (%q, %v), want (%q, %v)", c.name, gotText, gotSpans, wantText, wantSpans)
		}
		if !reflect.DeepEqual(spans, before) {
			t.Fatalf("%s: TextWithSpans mutated the caller's spans", c.name)
		}

		gotSpanRanges := Spans(c.in)
		wantSpanRanges := referenceSpans(c.in)
		if !reflect.DeepEqual(gotSpanRanges, wantSpanRanges) {
			t.Fatalf("%s: Spans = %v, want %v", c.name, gotSpanRanges, wantSpanRanges)
		}
	}
}

// The fast feature scan must only skip rules that cannot match: each trigger
// must set the matching flag through ASCII case folding and Unicode folds.
func TestRedactFeatureScanCoversFoldTriggers(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want func(redactFeatures) bool
	}{
		{"pem", "x-----BEGIN PRIVATE KEY-----", func(f redactFeatures) bool { return f.pemBegin }},
		{"url", "https://x", func(f redactFeatures) bool { return f.urlScheme }},
		{"webhook", "/open-apis/bot/v2/hook/x", func(f redactFeatures) bool { return f.botHook }},
		{"sk", "sk-abc", func(f redactFeatures) bool { return f.skPrefix }},
		{"xox", "xoxb-abc", func(f redactFeatures) bool { return f.xox }},
		{"ghp", "ghp_abc", func(f redactFeatures) bool { return f.ghToken }},
		{"ghr", "ghr_abc", func(f redactFeatures) bool { return f.ghToken }},
		{"github pat", "github_pat_abc", func(f redactFeatures) bool { return f.ghToken }},
		{"gitlab pat", "glpat-abc", func(f redactFeatures) bool { return f.ghToken }},
		{"aklt", "AKLTabc", func(f redactFeatures) bool { return f.aklt }},
		{"akia", "AKIAabc", func(f redactFeatures) bool { return f.awsKey }},
		{"asia", "ASIAabc", func(f redactFeatures) bool { return f.awsKey }},
		{"eyj", "eyJabc", func(f redactFeatures) bool { return f.eyJ }},
		{"dash u", "x -u abc", func(f redactFeatures) bool { return f.dashU }},
		{"dash user", "x --user abc", func(f redactFeatures) bool { return f.dashU }},
		{"dash p", "x -p abc", func(f redactFeatures) bool { return f.dashP }},
		{"dash a", "x -a abc", func(f redactFeatures) bool { return f.dashA }},
		{"mysql upper", "MYSQL x", func(f redactFeatures) bool { return f.foldMySQL }},
		{"mysql fold s", "myſql x", func(f redactFeatures) bool { return f.foldMySQL }},
		{"mariadb", "MariaDB x", func(f redactFeatures) bool { return f.foldMariaDB }},
		{"sshpass upper", "SSHPASS x", func(f redactFeatures) bool { return f.foldSSHPass }},
		{"sshpass long s", "ſshpass x", func(f redactFeatures) bool { return f.foldSSHPass }},
		{"redis cli", "Redis-CLI x", func(f redactFeatures) bool { return f.foldRedisCLI }},
		{"docker", "DOCKER x", func(f redactFeatures) bool { return f.foldDocker }},
		{"docker kelvin", "docKer x", func(f redactFeatures) bool { return f.foldDocker }},
		{"otp chinese", "验证码 123456", func(f redactFeatures) bool { return f.otp }},
		{"otp code", "CODE is 1234", func(f redactFeatures) bool { return f.otp }},
		{"keyword chinese", "密码=x", func(f redactFeatures) bool { return f.keyword }},
		{"keyword ascii", "token=x", func(f redactFeatures) bool { return f.keyword }},
		{"keyword fold", "KEY=x", func(f redactFeatures) bool { return f.keyword }},
		{"keyword query", "?t=x", func(f redactFeatures) bool { return f.keyword }},
		{"entropy run", "aaaaaaaaaaaaaaaaaaaa", func(f redactFeatures) bool { return f.entropyRun }},
	}
	for _, c := range cases {
		if f := scanRedactFeatures(c.in); !c.want(f) {
			t.Errorf("%s: feature not set for %q: %+v", c.name, c.in, f)
		}
	}
	if f := scanRedactFeatures(strings.Repeat("天地玄黄宇宙洪荒日月盈昃辰宿列张", 64)); f != (redactFeatures{}) {
		t.Errorf("plain Chinese text set unexpected features: %+v", f)
	}
	if f := scanRedactFeatures("www.qqq.wrxy"); f != (redactFeatures{}) {
		t.Errorf("plain ASCII text set unexpected features: %+v", f)
	}
}

func BenchmarkRedactTextCleanChinese(b *testing.B) {
	text := strings.Repeat("第003条：这是一段普通的说明文字，学生名单和课程表都没有特殊内容。<&>\n", (1<<20)/90)
	b.SetBytes(int64(len(text)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Text(text)
	}
}

func BenchmarkRedactTextCleanCode(b *testing.B) {
	text := strings.Repeat("func hash(v string) string {\n\treturn v + \"/Users/dev/LoginPageV2Container/550E8400-E29B-41D4-A716-446655440000\"\n}\n", 4096)
	b.SetBytes(int64(len(text)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Text(text)
	}
}

func BenchmarkRedactTextMixedCredentials(b *testing.B) {
	cleanLine := "2026-12-02 INFO request to service completed on path /Users/dev/LoginPageV2Container/550E8400-E29B-41D4-A716-446655440000/high/right/through; mkdir -p /tmp/out && git add -a && ssh -p 2222 box\n"
	text := strings.Repeat(cleanLine, 100) +
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA0123456789abcdef\n-----END RSA PRIVATE KEY-----\n" +
		"git clone https://alice:hunter2@example.test/repo.git sk-ant-api03-AbCdEfGhIjKlMnOpQrStUv\n" +
		"curl -u admin:hunter2 https://example.test && MYSQL -uroot -pHunter2 db\n" +
		"密码：hunter2pass，验证码是：839201 GitHub one-time code: WDJB-MJHT\n" +
		"run with 9fQ2xZ7mK4pL8sT1vB6nR3cW5yH0jD2gA4uE7iOq ok\n" +
		strings.Repeat(cleanLine, 100)
	b.SetBytes(int64(len(text)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Text(text)
	}
}
