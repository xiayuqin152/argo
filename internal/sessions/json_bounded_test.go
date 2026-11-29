package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"loom/internal/redact"
)

// The previous implementation is an independent oracle: real JSON encoding
// and a binary search, rather than the optimized byte counter/prefix walk.
func previousBoundedJSONString(s string, cap int, spans [][2]int) (string, bool, [][2]int) {
	encoded, _ := json.Marshal(s)
	if len(encoded) <= cap {
		return s, false, spans
	}
	s, spans = redact.TextWithSpans(s, spans)
	if encoded, _ = json.Marshal(s); len(encoded) <= cap {
		return s, true, spans
	}
	end := min(len(s), cap)
	for end < len(s) && !utf8.RuneStart(s[end]) {
		end--
	}
	runes := []rune(s[:end])
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		encoded, _ = json.Marshal(string(runes[:mid]) + "…")
		if len(encoded) <= cap {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return string(runes[:lo]) + "…", true, spans
}

func TestBoundedJSONTextMatchesPreviousEncoding(t *testing.T) {
	cases := []string{
		"", "short <literal> 中文", "token=synthetic-secret", "\x00\b\f\n\r\t\x1f\"\\/<&>\u2028\u2029",
		strings.Repeat("中🙂e\u0301<&>\"\\\u2028\u2029\x00", 80),
		strings.Repeat("<", 100) + "\npassword=example-only\n[reference](/work/file.txt)",
		strings.Repeat("z", 1020) + " sk-abcdefghijkLMNOPQRST0123456789 " + strings.Repeat(" ", 100),
		"-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("a", 64) + "\n-----END PRIVATE KEY-----",
		strings.Repeat("a\xff\xe2\x80\x80中\xef\xbf\xbd", 100),
		"a" + strings.Repeat("\x80", 300),
	}
	// Revisit both smaller and larger caps on the same preparation. Fitting
	// originals must still return unchanged after an earlier masked preview.
	caps := []int{8, 9, 10, 11, 16, 32, 64, 1024, 4096, 128, 8}
	for i, s := range cases {
		p := NewBoundedJSONText(s)
		spans := [][2]int{{0, min(3, len(s))}, {max(0, len(s)-10), len(s)}}
		for _, cap := range caps {
			want, cut, mapped := previousBoundedJSONString(s, cap, spans)
			got, gotCut, gotSpans := boundedChatStringWithSpans(s, cap, spans)
			if got != want || gotCut != cut || !reflect.DeepEqual(gotSpans, mapped) {
				t.Fatalf("case=%d cap=%d changed text/marker/source spans", i, cap)
			}
			got, gotCut, err := p.Bound(context.Background(), cap)
			if err != nil || got != want || gotCut != cut {
				t.Fatalf("case=%d cap=%d reusable preview mismatch: %v", i, cap, err)
			}
			got, gotCut = BoundedJSONString(s, cap)
			if got != want || gotCut != cut {
				t.Fatalf("case=%d cap=%d exported contract changed", i, cap)
			}
			encoded, _ := json.Marshal(got)
			if len(encoded) > cap {
				t.Fatalf("case=%d cap=%d encoded bytes=%d", i, cap, len(encoded))
			}
		}
	}
}

func TestBoundedJSONByteCountsMatchEncoder(t *testing.T) {
	check := func(s string) {
		t.Helper()
		encoded, _ := json.Marshal(s)
		n, err := jsonStringBytes(context.Background(), s)
		if err != nil || n != len(encoded) {
			t.Fatalf("JSON byte count=%d encoded=%d err=%v", n, len(encoded), err)
		}
	}
	// Include every Unicode scalar, the HTML/JavaScript escapes and all
	// control bytes. Check chunks to keep this standard-library oracle small.
	var b strings.Builder
	for r := rune(0); r <= utf8.MaxRune; r++ {
		if r >= 0xd800 && r <= 0xdfff {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 16<<10 {
			check(b.String())
			b.Reset()
		}
	}
	check(b.String())
	check("\xff\xfe\xc0\xaf\xed\xa0\x80\xe2\x80" + "�<&>\u2028\u2029")
}

type jsonCancelChecks struct {
	context.Context
	remaining int
}

func (c *jsonCancelChecks) Err() error {
	c.remaining--
	if c.remaining <= 0 {
		return context.Canceled
	}
	return nil
}

func TestBoundedJSONTextCancellation(t *testing.T) {
	s := strings.Repeat("中<&>", 16<<10)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := NewBoundedJSONText(s)
	if text, _, err := p.Bound(ctx, 32<<10); !errors.Is(err, context.Canceled) || text != "" || p.originalBytes != 0 {
		t.Fatal("pre-canceled preview performed preparation or returned text")
	}
	ctx = &jsonCancelChecks{Context: context.Background(), remaining: 3}
	if text, _, err := p.Bound(ctx, 32<<10); !errors.Is(err, context.Canceled) || text != "" || p.originalBytes != 0 {
		t.Fatal("full JSON counting ignored cancellation")
	}
	if _, _, err := p.Bound(context.Background(), 32<<10); err != nil {
		t.Fatal(err)
	}
	ctx = &jsonCancelChecks{Context: context.Background(), remaining: 3}
	if text, _, err := p.Bound(ctx, 16<<10); !errors.Is(err, context.Canceled) || text != "" {
		t.Fatal("cached preparation's prefix walk ignored cancellation")
	}
}
