package redact

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

type cancelMaskChecks struct {
	context.Context
	remaining int
}

func (c *cancelMaskChecks) Err() error {
	c.remaining--
	if c.remaining <= 0 {
		return context.Canceled
	}
	return nil
}

func TestTextWithSpansContextCancellation(t *testing.T) {
	s := "token=example-only\n" + strings.Repeat("中<&>", 1000)
	spans := [][2]int{{6, 18}, {19, 22}}
	before := append([][2]int(nil), spans...)
	want, mapped := TextWithSpans(s, spans)
	got, gotSpans, err := TextWithSpansContext(context.Background(), s, spans)
	if err != nil || got != want || !reflect.DeepEqual(gotSpans, mapped) || !reflect.DeepEqual(spans, before) {
		t.Fatal("context masking changed text or source span semantics")
	}
	for _, checks := range []int{1, 3, len(passes) + 2} {
		ctx := &cancelMaskChecks{Context: context.Background(), remaining: checks}
		if got, gotSpans, err := TextWithSpansContext(ctx, s, spans); !errors.Is(err, context.Canceled) || got != "" || gotSpans != nil {
			t.Fatalf("checks=%d returned partially masked text or ignored cancellation", checks)
		}
	}
}

func TestKeywordAlphabetKeepsUnicodeCaseFolds(t *testing.T) {
	for _, kw := range []string{"密码", "凭证", "验证码", "password", "PASSWORD", "token", "t", "key", "KEY", "ſecret", "ſid", "verification code"} {
		prefix := ""
		if kw == "t" {
			prefix = "?"
		}
		in := prefix + kw + "=example-only"
		if got := Text(in); got != prefix+kw+"="+Mask {
			t.Errorf("keyword alphabet lost original regexp match: %q -> %q", in, got)
		}
	}
	// These contain none of the regexp's accepted runes, so the full regexp
	// agrees that skipping its NFA search cannot suppress a keyword match.
	for _, s := range []string{strings.Repeat("中", 1000), "第003条：" + strings.Repeat("<&>", 1000)} {
		if strings.ContainsAny(s, keywordAlphabet) || keywordRe.MatchString(s) || len(keywordSpans(s)) != 0 || Text(s) != s {
			t.Fatal("keyword alphabet disagrees with the original regexp")
		}
	}
}
