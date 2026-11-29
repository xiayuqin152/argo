package model

import (
	"testing"
	"time"
)

// A turn is Argo's when it has the written text and is stamped within the
// window after one write; each write and each turn pairs at most once.
func TestMarkAutoTurns(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	in := AutoInput{At: t0, Text: "继续", Reason: AutoErrorResume, Error: "API Error: 503"}
	turn := func(id, text string, d time.Duration) Entry {
		return Entry{NativeID: id, Text: text, Time: t0.Add(d)}
	}
	cases := []struct {
		name   string
		turns  []Entry
		inputs []AutoInput
		want   []bool
	}{
		{"within the window", []Entry{turn("u1", "继续", 2*time.Second)}, []AutoInput{in}, []bool{true}},
		{"window edge", []Entry{turn("u1", "继续", AutoInputWindow)}, []AutoInput{in}, []bool{true}},
		{"after the window is the user's", []Entry{turn("u1", "继续", AutoInputWindow+time.Millisecond)}, []AutoInput{in}, []bool{false}},
		{"stamped in whole seconds before the write", []Entry{turn("u1", "继续", -900*time.Millisecond)}, []AutoInput{in}, []bool{true}},
		{"well before the write is the user's", []Entry{turn("u1", "继续", -2*time.Second)}, []AutoInput{in}, []bool{false}},
		{"other text", []Entry{turn("u1", "继续写测试", time.Second)}, []AutoInput{in}, []bool{false}},
		{"trailing newline is the same text", []Entry{turn("u1", "继续\n", time.Second)}, []AutoInput{in}, []bool{true}},
		{"one write marks one of two turns", []Entry{turn("u1", "继续", time.Second), turn("u2", "继续", 2*time.Second)}, []AutoInput{in}, []bool{true, false}},
		{"two writes mark two turns", []Entry{turn("u1", "继续", time.Second), turn("u2", "继续", 3*time.Second)},
			[]AutoInput{in, {At: t0.Add(2 * time.Second), Text: "继续", Reason: AutoPlanContinue}}, []bool{true, true}},
		{"no time cannot be matched", []Entry{{NativeID: "u1", Text: "继续"}}, []AutoInput{in}, []bool{false}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := MarkAutoTurns(c.turns, c.inputs)
			for i, want := range c.want {
				if (got[i].Auto != nil) != want {
					t.Fatalf("turn %d marked = %v, want %v", i, got[i].Auto != nil, want)
				}
				if c.turns[i].Auto != nil {
					t.Fatal("MarkAutoTurns modified its input")
				}
			}
		})
	}
}
