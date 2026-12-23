package model

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestCleanReturnsTextAsIsOnlyWhenNothingWouldBeStripped(t *testing.T) {
	parts := []string{"a", "正常", " ", "\n", "\t", "\r", "\x00", "\x7f", "\x1b", "\x1b[31m", "\x1b]52;c;x\a", "\x1bPp\x1b\\", "\u0085", "\u00ad", "\u200d", "\u202e", "\ufeff", "\ufffd", "\xff", "\xe6\xad"}
	random := rand.New(rand.NewSource(1))
	for i := 0; i < 20000; i++ {
		var b strings.Builder
		for n := random.Intn(6); n >= 0; n-- {
			b.WriteString(parts[random.Intn(len(parts))])
		}
		if s := b.String(); Clean(s) != strip(s) {
			t.Fatalf("Clean(%q) = %q, want %q", s, Clean(s), strip(s))
		}
	}
	for _, s := range []string{"", "plain text", "第一行\n\t第二行 ✓"} {
		if Clean(s) != s {
			t.Fatalf("clean text changed: %q", s)
		}
	}
}

func TestClipCountsRunes(t *testing.T) {
	for _, c := range []struct {
		s    string
		max  int
		want string
	}{{"正常文本", 4, "正常文本"}, {"正常文本", 3, "正常…"}, {"ab\xffc", 4, "ab\xffc"}, {"ab\xffcd", 4, "ab\ufffd…"}, {"abc", 0, ""}} {
		if got := Clip(c.s, c.max); got != c.want {
			t.Fatalf("Clip(%q, %d) = %q, want %q", c.s, c.max, got, c.want)
		}
	}
}

func TestCleanNativeHistoryCannotControlTerminal(t *testing.T) {
	s := "正常\n\x1b[2J\x1b]52;c;secret\a\x1b[31mred\x1b[0m\x1bPpayload\x1b\\\u202eevil\x00"
	got := Clean(s)
	if got != "正常\nredevil" || strings.ContainsRune(got, '\x1b') {
		t.Fatalf("terminal controls reached display: %q", got)
	}
}

func TestAddUserTurnDeduplicatesByNativeID(t *testing.T) {
	long := strings.Repeat("x", maxEntryText+50)
	turns := AddUserTurn(nil, Entry{NativeID: "n1", Text: long})
	turns = AddUserTurn(turns, Entry{NativeID: "n1", Text: long})
	if len(turns) != 1 {
		t.Fatalf("same native id produced %d turns", len(turns))
	}
	if got := len([]rune(turns[0].Text)); got != maxEntryText {
		t.Fatalf("long prompt was not clipped: %d runes, want %d", got, maxEntryText)
	}
	turns = AddUserTurn(turns, Entry{NativeID: "n2", Text: long})
	if len(turns) != 2 || turns[1].NativeID != "n2" {
		t.Fatal("identical text with a new native id was not a new turn")
	}
	if len(AddUserTurn(turns, Entry{Text: long})) != 2 {
		t.Fatal("a turn without a stable native id was indexed")
	}
}

// BG450-01: a record-layer cut that lands inside a token must not leave a
// prefix too short for redact.Text to recognise later.
func TestRecordClipMasksBeforeCutting(t *testing.T) {
	const token = "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	at := time.Unix(100, 0)
	fields := []struct {
		name string
		max  int
		got  func(s string) string
	}{
		{"Act", 160, func(s string) string { var a Agent; a.Act(s, at); return a.Activity + "|" + a.Steps[0].Text }},
		{"OpenTool", 160, func(s string) string {
			var a Agent
			a.OpenTool(ToolCall{ID: "t", Activity: s})
			return a.Open[0].Activity
		}},
		{"Result.Text", 160, func(s string) string { var a Agent; a.Result(ToolResult{Text: s}); return a.Results[0].Text }},
		{"Result.Error", 200, func(s string) string {
			var a Agent
			a.Result(ToolResult{Text: "x", Error: s})
			return a.Results[0].Error
		}},
		{"AddEntry", maxEntryText, func(s string) string { return AddEntry(nil, Entry{Role: "assistant", Text: s})[0].Text }},
		{"AddUserTurn", maxEntryText, func(s string) string { return AddUserTurn(nil, Entry{NativeID: "u", Text: s})[0].Text }},
		{"NoteSearch", 160, func(s string) string {
			var a Agent
			call := &ToolCall{ID: "w"}
			a.ActTool(call, s, at)
			a.NoteSearch(call, at, false)
			if !strings.HasSuffix(a.Activity, Unsearched) {
				t.Fatalf("NoteSearch lost the step: %q", a.Activity)
			}
			return a.Activity
		}},
	}
	for _, f := range fields {
		cut := strings.Repeat("ab ", f.max/3-3)           // the cut falls 9 runes into the token
		multi := token + " " + strings.Repeat("中", f.max) // the cut falls on a 3-byte rune
		for _, s := range []string{cut + token + " origin main", multi} {
			for _, got := range strings.Split(f.got(s), "|") {
				if strings.Contains(got, "ghp_") || !utf8.ValidString(got) || utf8.RuneCountInString(strings.TrimSuffix(got, Unsearched)) > f.max {
					t.Fatalf("%s(%.20q…) = %q, want the token masked and a clean cut", f.name, s, got)
				}
			}
		}
		// Text that needs no cut is kept as recorded: masking is the
		// outgoing paths' job, and the local page shows what was run.
		if short := "git push " + token; !strings.Contains(f.got(short), token) {
			t.Fatalf("%s changed uncut text: %q", f.name, f.got(short))
		}
	}
}

func TestOneLineParityAndAllocs(t *testing.T) {
	parts := []string{
		"a", "word", "正常", "测试", " ", "  ", "\t", "\n", "\r", "\v", "\f",
		"\u0085", "\u00a0", "\u2003", "\u3000", "\x00", "\x7f",
		"\x1b[31m", "\x1b]52;c;x\a", "\x1bPp\x1b\\", "\u200d", "\u202e", "\ufeff",
		"\ufffd", "\xff", "\xe6\xad",
	}
	random := rand.New(rand.NewSource(42))
	for i := 0; i < 10000; i++ {
		var b strings.Builder
		for n := random.Intn(8); n >= 0; n-- {
			b.WriteString(parts[random.Intn(len(parts))])
		}
		s := b.String()
		got := OneLine(s)
		want := strings.Join(strings.Fields(Clean(s)), " ")
		if got != want {
			t.Fatalf("OneLine(%q) = %q, want %q", s, got, want)
		}
	}
	// Clean-before-whitespace ordering: \r / \v / \f / \u0085 / ANSI / Cf are
	// removed by Clean without inserting spaces.
	for _, tc := range [][2]string{
		{"a\rb", "ab"},
		{"a\vb", "ab"},
		{"a\fb", "ab"},
		{"a\u0085b", "ab"},
		{"a\x1b[31mb", "ab"},
		{"a\u200db", "ab"},
		{"a\u00a0b", "a b"},
		{"  hello world  ", "hello world"},
		{strings.Repeat(" ", 400) + "hi" + strings.Repeat(" ", 400), "hi"},
	} {
		if got := OneLine(tc[0]); got != tc[1] {
			t.Fatalf("OneLine(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}

	for _, clean := range []string{"", "go test ./...", "跑测试 internal/agent/model"} {
		if allocs := testing.AllocsPerRun(100, func() {
			if OneLine(clean) != clean {
				t.Fatal("changed clean string")
			}
		}); allocs != 0 {
			t.Fatalf("OneLine(%q) allocs = %v, want 0", clean, allocs)
		}
	}
	dirty := "  go   test\n\t./internal/agent/model  "
	if allocs := testing.AllocsPerRun(100, func() {
		if OneLine(dirty) != "go test ./internal/agent/model" {
			t.Fatal("unexpected collapse")
		}
	}); allocs > 1 {
		t.Fatalf("OneLine(dirty) allocs = %v, want <= 1", allocs)
	}
}

func TestCleanWithSpansParityAndAllocs(t *testing.T) {
	// Invalid UTF-8 runs collapse like strings.ToValidUTF8(s, "\ufffd") while
	// keeping literal U+FFFD distinct, and span offsets stay byte-aligned.
	inputs := []string{
		"prefix \x1b[31m/tmp/a\x1b[0m middle /tmp/b\r\n/tmp/c",
		"\xff\xfe\x1b[31m/tmp/ok\x1b[0m \xff\ufffd/tmp/end",
		"before \x1b]0;title\a/tmp/after",
		"x\x1bP\xff\xfe\x1b\\/tmp/dcs",
		"a\u202e/tmp/hidden\x00 /tmp/clean",
	}
	for _, s := range inputs {
		norm := strings.ToValidUTF8(s, "\ufffd")
		var spans [][2]int
		for _, needle := range []string{"/tmp/a", "/tmp/b", "/tmp/c", "/tmp/ok", "/tmp/end", "/tmp/after", "/tmp/dcs", "/tmp/hidden", "/tmp/clean"} {
			if idx := strings.Index(norm, needle); idx >= 0 {
				spans = append(spans, [2]int{idx, idx + len(needle)})
			}
		}
		slices.SortFunc(spans, func(a, b [2]int) int { return a[0] - b[0] })
		gotText, gotSpans := CleanWithSpans(s, spans)
		if gotText != Clean(s) {
			t.Fatalf("CleanWithSpans text mismatch: %q vs %q", gotText, Clean(s))
		}
		for i, sp := range gotSpans {
			if sp[0] < 0 {
				continue
			}
			orig := norm[spans[i][0]:spans[i][1]]
			mapped := gotText[sp[0]:sp[1]]
			if orig != mapped {
				t.Fatalf("span %d mismatch for %q: orig=%q mapped=%q (%v -> %v)", i, s, orig, mapped, spans[i], sp)
			}
		}
	}
	ansi := "hello \x1b[31mworld\x1b[0m!"
	if allocs := testing.AllocsPerRun(100, func() {
		if Clean(ansi) != "hello world!" {
			t.Fatal("unexpected Clean")
		}
	}); allocs > 1 {
		t.Fatalf("Clean(ansi) allocs = %v, want <= 1", allocs)
	}
}

func TestAddChangeMoveChangeAndBoundedBuffers(t *testing.T) {
	base := time.Unix(1000, 0)
	var changes []Change
	for i := 0; i < maxChanges+20; i++ {
		changes = AddChange(changes, Change{Path: fmt.Sprintf("f%03d.go", i), Kind: "update", Added: 1, At: base.Add(time.Duration(i) * time.Second)})
	}
	if len(changes) != maxChanges || changes[0].Path != fmt.Sprintf("f%03d.go", maxChanges+19) {
		t.Fatalf("changes len=%d head=%+v", len(changes), changes[0])
	}
	// Pre-oversized slice is truncated and cleared cleanly.
	oversized := make([]Change, maxChanges+5)
	for i := range oversized {
		oversized[i] = Change{Path: fmt.Sprintf("pre%03d.go", i), Kind: "update"}
	}
	oversized = AddChange(oversized, Change{Path: "brandnew.go", Kind: "add"})
	if len(oversized) != maxChanges || oversized[0].Path != "brandnew.go" {
		t.Fatalf("oversized len=%d head=%+v", len(oversized), oversized[0])
	}
	full := oversized[:maxChanges+5]
	for i := maxChanges; i < len(full); i++ {
		if full[i] != (Change{}) {
			t.Fatalf("evicted slot %d not cleared: %+v", i, full[i])
		}
	}

	// Steady-state AddChange allocates 0 for both existing update and new prepend.
	existingPath := changes[maxChanges/2].Path
	if allocs := testing.AllocsPerRun(50, func() {
		changes = AddChange(changes, Change{Path: existingPath, Kind: "update", Added: 1, At: base})
	}); allocs != 0 {
		t.Fatalf("AddChange(existing) allocs = %v, want 0", allocs)
	}
	newChange := Change{Path: "evictor.go", Kind: "update", Added: 1, At: base}
	if allocs := testing.AllocsPerRun(50, func() {
		changes = AddChange(changes, newChange)
		// Rotate path back out so next iteration also prepends a fresh path.
		changes[0].Path = "rotated.go"
	}); allocs != 0 {
		t.Fatalf("AddChange(new at cap) allocs = %v, want 0", allocs)
	}

	// MoveChange preserves add kind and accumulated edits.
	var mv []Change
	mv = AddChange(mv, Change{Path: "a.go", Kind: "add", Added: 5, At: base})
	mv = AddChange(mv, Change{Path: "a.go", Kind: "update", Added: 3, Removed: 1, At: base.Add(time.Second)})
	mv = MoveChange(mv, "a.go", Change{Path: "b.go", Added: 2, At: base.Add(2 * time.Second)})
	if len(mv) != 1 || mv[0].Path != "b.go" || mv[0].Kind != "add" || mv[0].Added != 10 || mv[0].Removed != 1 || mv[0].Edits != 3 {
		t.Fatalf("MoveChange = %+v", mv)
	}

	// Bounded append steady-state 0 allocs (Commands.Start, Act, AddEffect, Result, OpenTool).
	var cmds Commands
	for i := 0; i < maxCommands; i++ {
		cmds.Start(Command{ID: "init", Command: "echo", Started: base})
	}
	cmd := Command{ID: "steady", Command: "echo", Started: base}
	if allocs := testing.AllocsPerRun(50, func() {
		cmds.Start(cmd)
	}); allocs != 0 {
		t.Fatalf("Commands.Start steady allocs = %v, want 0", allocs)
	}

	// SettleTools nil parity when Open is nil.
	var empty Agent
	empty.SettleTools(base)
	if empty.Open != nil {
		t.Fatalf("SettleTools on nil Open changed nil to %#v", empty.Open)
	}
}

func TestAgentCloneIsolationAndEmptyBackground(t *testing.T) {
	a := Agent{
		Background: map[string]BackgroundTask{},
		Entries:    []Entry{{Role: "user", Text: "hi", Images: []Image{{Type: "image/png", Data: "abc"}}}},
		UserTurns:  []Entry{{NativeID: "u1", Role: "user", Text: "hi", Images: []Image{{Type: "image/png", Data: "xyz"}}}},
		Plan:       &Plan{Total: 1, Items: []PlanItem{{Text: "step 1", Status: PlanPending}}},
		LastCheck:  &CheckRun{Label: "go test", OK: true},
		Usage:      Usage{Cache: &PromptCache{Warm: true}, Limits: []Limit{{Kind: "five_hour", Percent: 10}}},
		Permission: &Ask{ID: "p1", Kind: "permission"},
	}
	c := a.Clone()
	if c.Background != nil {
		t.Fatalf("empty Background was not nilled on Clone: %#v", c.Background)
	}
	a.Entries[0].Images[0].Data = "mutated"
	a.UserTurns[0].Images[0].Data = "mutated"
	if c.Entries[0].Images[0].Data != "abc" || c.UserTurns[0].Images[0].Data != "xyz" {
		t.Fatal("Clone shared mutable Images slices")
	}
	if c.Plan != a.Plan || c.LastCheck != a.LastCheck || c.Usage.Cache != a.Usage.Cache || c.Permission != a.Permission {
		t.Fatal("Clone unexpectedly deep-copied immutable pointers")
	}
}
