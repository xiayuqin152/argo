package model

import (
	"math/rand"
	"strings"
	"testing"
)

func TestClipPrefixMatchesRuneSlice(t *testing.T) {
	// The former full rune slice is an independent oracle for the byte-prefix
	// implementation, including one RuneError per invalid byte when cut.
	check := func(s string, cap int) {
		t.Helper()
		runes := []rune(s)
		want := s
		if len(runes) > cap {
			want = ""
			if cap > 0 {
				want = string(runes[:cap-1]) + "…"
			}
		}
		if got := Clip(s, cap); got != want {
			t.Fatalf("Clip(%q, %d) = %q, want %q", s, cap, got, want)
		}
	}
	for _, s := range []string{"", "…", "界🙂e\u0301…", "ab\xff\xffcd", "\xe6\xad", "\x80a\xc0\xaf🙂\xff", strings.Repeat("界🙂x", 5000)} {
		for _, cap := range []int{-3, -1, 0, 1, 2, 3, 4, 7, 12000, 15000, 15001, int(^uint(0) >> 1)} {
			check(s, cap)
		}
	}
	rng := rand.New(rand.NewSource(222455))
	parts := []string{"x", "界", "🙂", "e\u0301", "…", "\xff", "\x80", "\xe6\xad", "\xc0\xaf", "\n", "\x00"}
	for range 500 {
		var s strings.Builder
		for n := rng.Intn(25); n > 0; n-- {
			s.WriteString(parts[rng.Intn(len(parts))])
		}
		for cap := -1; cap <= 30; cap++ {
			check(s.String(), cap)
		}
	}
}
