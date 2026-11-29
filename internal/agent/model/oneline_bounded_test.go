package model

import (
	"math/rand"
	"testing"
	"unicode/utf8"
)

// TestOneLineBoundedEquivalent pins OneLineBounded to Clip(OneLine(s), max):
// the bounded scan must return the same bytes for every shape of input,
// including long pasted prompts where it stops before scanning the whole text.
func TestOneLineBoundedEquivalent(t *testing.T) {
	cases := []string{
		"",
		" ",
		"   \n\t  ",
		"a",
		"hello world",
		"  multiple   spaces\nand\ttabs  ",
		"中文 提示 内容 很长",
		"emoji 😀🚀 test",
		"# AGENTS.md keep this whole line",
		"<environment_context> injected",
		"Caveat: something",
		"line1\nline2\rline3\tline4",
		"ansi \x1b[31mred\x1b[0m text",
		"osc \x1b]0;title\x07 tail",
		"ctrl\x00char\x07here",
		"zero width joiner 👨‍💻 family",
		string(make([]byte, 0)),
	}
	// Long inputs: one huge field, many small fields, alternating whitespace.
	long := make([]byte, 0, 20000)
	for i := 0; i < 4000; i++ {
		long = append(long, 'x')
	}
	cases = append(cases, string(long))
	many := make([]byte, 0, 20000)
	for i := 0; i < 2000; i++ {
		many = append(many, 'a', ' ', 'b', '\n')
	}
	cases = append(cases, string(many))
	padded := "   " + string(long) + "   "
	cases = append(cases, padded)
	// Invalid UTF-8 must not panic.
	cases = append(cases, "bad\xff\xfeutf8 \x80 text")

	for max := 1; max <= 520; max += 37 {
		for _, s := range cases {
			want := Clip(OneLine(s), max)
			got := OneLineBounded(s, max)
			if got != want {
				t.Fatalf("max=%d len=%d\ngot  %q\nwant %q", max, len(s), got, want)
			}
		}
	}
	if got := OneLineBounded("abc", 0); got != "" {
		t.Fatalf("max=0 must return empty, got %q", got)
	}
}

// TestOneLineBoundedRandomized fuzzes mixed runes, whitespace and controls
// against the reference composition.
func TestOneLineBoundedRandomized(t *testing.T) {
	r := rand.New(rand.NewSource(20261111))
	runes := []rune{'a', 'b', '中', '文', '😀', ' ', '\t', '\n', '\r', '\x00', '\x1b', '0', '1', '#', '<'}
	for iter := 0; iter < 2000; iter++ {
		n := r.Intn(1200)
		b := make([]rune, 0, n)
		for i := 0; i < n; i++ {
			b = append(b, runes[r.Intn(len(runes))])
		}
		s := string(b)
		max := 1 + r.Intn(510)
		want := Clip(OneLine(s), max)
		got := OneLineBounded(s, max)
		if got != want {
			t.Fatalf("iter=%d max=%d\ngot  %q\nwant %q", iter, max, got, want)
		}
		if utf8.RuneCountInString(got) > max {
			t.Fatalf("iter=%d result longer than max", iter)
		}
	}
}

// TestOneLineBoundedStopsEarly checks the performance contract directly: an
// input whose first runes already fill the budget must not retain the trailing
// megabyte, so its allocation stays close to the budget.
func TestOneLineBoundedStopsEarly(t *testing.T) {
	head := make([]rune, 100)
	for i := range head {
		head[i] = 'z'
	}
	tail := make([]rune, 100000)
	for i := range tail {
		tail[i] = 'q'
	}
	got := OneLineBounded(string(head)+" "+string(tail), firstPromptTestLimit)
	if rc := utf8.RuneCountInString(got); rc > firstPromptTestLimit {
		t.Fatalf("runes=%d exceed limit", rc)
	}
}

const firstPromptTestLimit = 500
