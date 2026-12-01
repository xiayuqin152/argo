package redact

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestKeywordCandidateRunsKeepWholeTextSemantics(t *testing.T) {
	gap := strings.Repeat("x界🙂", 1024)
	for _, tc := range []struct{ name, in, want string }{
		{"before gap", "token=example-only\n" + gap, "token=***\n" + gap},
		{"between gaps", gap + "\naccessKey=hunter2pass\n" + gap, gap + "\naccessKey=***\n" + gap},
		{"after gap and fold", gap + "\nKEY=example-only", gap + "\nKEY=***"},
		{"long s fold", gap + "\nſecret=example-only", gap + "\nſecret=***"},
		{"header beyond candidate", gap + "\nAuthorization: Bearer abc.def-123 && echo done", gap + "\nAuthorization: Bearer *** && echo done"},
		{"quoted value beyond candidate", "password='left x界🙂 right'", "password='***'"},
		{"alternating runs", "x?token=example-only 中&key=example-only 🙂?t=example-only", "x?token=*** 中&key=*** 🙂?t=***"},
		{"identifier continues outside run", "passwordX=example-only", "passwordX=example-only"},
		{"keyword cannot cross gap", "passxword=example-only", "passxword=example-only"},
		{"alphabet only", strings.Repeat("password", 100), strings.Repeat("password", 100)},
		{"query token upper", "https://example.test/p?T=secret123 done", "https://example.test/p?T=*** done"},
		{"query token ampersand", "https://example.test/p?a=1&t=secret123 done", "https://example.test/p?a=1&t=*** done"},
		{"ascii then folded non-ascii", "aK=hunter2pass uſer code: 123456", "aK=*** uſer code: ***"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Text(tc.in); got != tc.want {
				t.Fatalf("Text = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestKeywordCandidateRunsMapAbsoluteByteSpans(t *testing.T) {
	prefix, label, value, suffix := "界🙂 ", "accessKey='", "hunter2pass", "' 后🙂"
	in := prefix + label + value + suffix
	a, b := len(prefix)+len(label), len(prefix)+len(label)+len(value)
	spans := [][2]int{{0, len(prefix)}, {len(prefix), a}, {a, b}, {b, len(in)}}
	before := append([][2]int(nil), spans...)
	want := prefix + label + Mask + suffix
	wantSpans := [][2]int{{0, len(prefix)}, {len(prefix), a}, {-1, -1}, {a + len(Mask), len(want)}}
	got, mapped, err := TextWithSpansContext(context.Background(), in, spans)
	if err != nil || got != want || !reflect.DeepEqual(mapped, wantSpans) || !reflect.DeepEqual(spans, before) {
		t.Fatalf("text=%q spans=%v original=%v err=%v", got, mapped, spans, err)
	}
}
