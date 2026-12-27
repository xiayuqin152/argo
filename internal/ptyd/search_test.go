package ptyd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func stripChunks(raw string, cuts ...int) ([]byte, []int64) {
	var v visibleText
	prev := 0
	for _, cut := range append(cuts, len(raw)) {
		if cut < prev || cut > len(raw) {
			panic("bad cut")
		}
		v.feed([]byte(raw[prev:cut]), int64(prev))
		prev = cut
	}
	return v.text, v.expandOffsets()
}

func TestSearchStripsANSIAndKeepsOffsets(t *testing.T) {
	t.Parallel()
	raw := "\x1b[31mERROR\x1b[0m 中文 ok\r\nplain ERROR\n"
	text, offs := stripChunks(raw)
	if got := string(text); got != "ERROR 中文 ok\nplain ERROR\n" {
		t.Fatalf("visible text = %q", got)
	}
	matches, total, err := searchReplay([]byte(raw), 0, nil, SearchOptions{Query: "ERROR", CaseSensitive: true}, 10)
	if err != nil || total != 2 {
		t.Fatalf("search: %v total=%d", err, total)
	}
	if len(matches) != 2 {
		t.Fatalf("matches = %d, want 2", len(matches))
	}
	want1 := strings.Index(raw, "ERROR")
	if matches[0].Offset != int64(want1) || int64(offs[0]) != int64(want1) {
		t.Fatalf("first offset = %d (mapping %d), want %d", matches[0].Offset, offs[0], want1)
	}
	if matches[0].Line != 0 || matches[1].Line != 1 {
		t.Fatalf("lines = %d,%d, want 0,1", matches[0].Line, matches[1].Line)
	}
	if matches[0].Text != "ERROR 中文 ok" || matches[0].Column != 0 || matches[0].Ranges[0] != [2]int{0, 5} {
		t.Fatalf("first context = %+v", matches[0])
	}
	want2 := strings.LastIndex(raw, "ERROR")
	if matches[1].Offset != int64(want2) {
		t.Fatalf("second offset = %d, want %d", matches[1].Offset, want2)
	}
	if matches[1].Text != "plain ERROR" || matches[1].Column != 6 {
		t.Fatalf("second context = %+v", matches[1])
	}
}

func TestSearchStripsOSCAndDCS(t *testing.T) {
	t.Parallel()
	raw := "\x1b]0;window title\x07before \x1bP1;2|hidden\x1b\\NEEDLE after\x1b[?25l"
	matches, _, err := searchReplay([]byte(raw), 100, nil, SearchOptions{Query: "needle"}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("matches = %d, want 1", len(matches))
	}
	want := int64(100 + strings.Index(raw, "NEEDLE"))
	if matches[0].Offset != want {
		t.Fatalf("offset = %d, want %d", matches[0].Offset, want)
	}
	if matches[0].Text != "before NEEDLE after" {
		t.Fatalf("text = %q", matches[0].Text)
	}
}

func TestSearchChunkBoundariesChineseAndEscape(t *testing.T) {
	t.Parallel()
	raw := "标题\x1b[1m中文搜索\x1b[0m结束"
	// Cut inside the ESC sequence, inside the Chinese characters and inside
	// the second escape sequence.
	text, offs := stripChunks(raw, 7, 9, 12, 20, 26)
	if got := string(text); got != "标题中文搜索结束" {
		t.Fatalf("visible text = %q", got)
	}
	matches, _, err := searchReplay([]byte(raw), 0, nil, SearchOptions{Query: "中文搜索"}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("matches = %d, want 1", len(matches))
	}
	want := int64(strings.Index(raw, "中文搜索"))
	if matches[0].Offset != want {
		t.Fatalf("offset = %d, want %d", matches[0].Offset, want)
	}
	if len(offs) != len(text) {
		t.Fatalf("offsets %d != text bytes %d", len(offs), len(text))
	}
	if matches[0].Column != 2 || matches[0].Ranges[0] != [2]int{2, 6} {
		t.Fatalf("rune range = %+v", matches[0])
	}
}

func TestSearchLimitsAndInvalidRegex(t *testing.T) {
	t.Parallel()
	raw := strings.Repeat("hit\n", 60)
	matches, total, err := searchReplay([]byte(raw), 0, nil, SearchOptions{Query: "hit"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 10 || total != 60 {
		t.Fatalf("matches=%d total=%d, want 10/60", len(matches), total)
	}
	if _, _, err := searchReplay([]byte("x"), 0, nil, SearchOptions{Query: "([", Regex: true}, 5); err == nil || !strings.Contains(err.Error(), "正则表达式无效") {
		t.Fatalf("invalid regex error = %v", err)
	}
	if _, err := normalizeSearch(SearchOptions{Query: strings.Repeat("x", SearchMaxQuery+1)}); err == nil {
		t.Fatal("overlong query accepted")
	}
	if _, err := normalizeSearch(SearchOptions{}); err == nil {
		t.Fatal("empty query accepted")
	}
	if o, err := normalizeSearch(SearchOptions{Query: "x", Limit: 9999}); err != nil || o.Limit != SearchMaxLimit {
		t.Fatalf("limit clamp = %d, %v", o.Limit, err)
	}
}

func TestSearchIngoresControlBytesAndLongLineWindow(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 50) + "NEEDLE" + strings.Repeat("b", 500)
	raw := "one\x00\x07two\n" + long + "\n"
	matches, _, err := searchReplay([]byte(raw), 0, nil, SearchOptions{Query: "NEEDLE"}, 5)
	if err != nil || len(matches) != 1 {
		t.Fatalf("matches=%v err=%v", matches, err)
	}
	m := matches[0]
	if m.Line != 1 {
		t.Fatalf("line = %d, want 1", m.Line)
	}
	if len([]rune(m.Text)) != SearchContextRunes {
		t.Fatalf("context runes = %d, want %d", len([]rune(m.Text)), SearchContextRunes)
	}
	if m.Column != 50 || m.Ranges[0] != [2]int{50, 56} {
		t.Fatalf("column/range = %d %v", m.Column, m.Ranges)
	}
}

// A full-screen TUI toggles cursor visibility on almost every frame. Those
// modes are tracked for replay but must not create search history points; only
// entering/leaving the alternate screen matters to search.
func TestModePointsOnlyTrackAlternateScreen(t *testing.T) {
	t.Parallel()
	v := newVT()
	baseline := len(v.modeSnapshot())
	for i := 0; i < 1000; i++ {
		v.Feed([]byte("\x1b[?25lframe\x1b[?25h"))
	}
	if got := len(v.modeSnapshot()); got != baseline {
		t.Fatalf("cursor-visibility toggles grew mode points from %d to %d", baseline, got)
	}
	v.Feed([]byte("\x1b[?1049h"))
	if got := len(v.modeSnapshot()); got != baseline+1 {
		t.Fatalf("alternate screen entry recorded %d points, want %d", got, baseline+1)
	}
	v.Feed([]byte("\x1b[?25l\x1b[?25h"))
	if got := len(v.modeSnapshot()); got != baseline+1 {
		t.Fatalf("cursor visibility inside the alternate screen added points (%d)", got)
	}
	v.Feed([]byte("\x1b[?1049l"))
	if got := len(v.modeSnapshot()); got != baseline+2 {
		t.Fatalf("alternate screen exit recorded %d points, want %d", got, baseline+2)
	}
}

func TestAltScreenModesAtOffset(t *testing.T) {
	t.Parallel()
	v := newVT()
	v.Feed([]byte("normal\n"))
	v.Feed([]byte("\x1b[?1049hfull screen\n"))
	v.Feed([]byte("\x1b[?1049lnormal again\n"))
	points := v.modeSnapshot()
	if len(points) < 3 {
		t.Fatalf("mode points = %v", points)
	}
	normal := int64(len("normal\n"))
	alt := normal + int64(len("\x1b[?1049h"))
	back := alt + int64(len("full screen\n")) + int64(len("\x1b[?1049l"))
	if altAt(points, 0) {
		t.Fatal("normal screen reported as alternate")
	}
	if !altAt(points, alt) {
		t.Fatal("alternate screen not detected")
	}
	if altAt(points, back) {
		t.Fatal("normal screen after leaving alternate not detected")
	}
}

func TestSearchPreservesExplicitWorkspace(t *testing.T) {
	s := &Server{terms: map[string]*terminal{}}
	for _, meta := range []Info{{ID: "unbound", External: true}, {ID: "bound", External: true, WS: "A"}, {ID: "local"}} {
		term := newTestTerminal(nil, meta, 1024)
		term.replay.Write([]byte("match\r\n"))
		s.terms[meta.ID] = term
	}
	// The directory snapshot predates an explicit binding on reconnect.
	r := s.search(t.Context(), Request{WS: "B", IncludeIDs: []string{"unbound", "bound", "local"}, Query: "match"})
	if !r.OK || len(r.Search) != 1 || r.Search[0].ID != "unbound" || r.Search[0].WS != "B" {
		t.Fatalf("stale search scope: %+v", r)
	}
}

func TestServerSearchFilteringExitedAndAlt(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	dir := shortTemp(t)
	mk := func(ws, title, script string) Info {
		t.Helper()
		info, err := c.Create(CreateSpec{
			WS: ws, CWD: dir, Title: title, Cols: 80, Rows: 24,
			Command: []string{"/bin/sh", "-c", script},
		})
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	alive := mk("ws1", "alpha", "printf 'alpha panic\\n'; exec sleep 60")
	exited := mk("ws1", "old", "printf 'beta panic\\n'")
	tui := mk("ws1", "tui", "printf '\\033[?1049hTUI panic'; exec sleep 60")
	mk("ws2", "other", "printf 'other panic\\n'")
	t.Cleanup(func() {
		for _, id := range []string{alive.ID, exited.ID, tui.ID} {
			c.Kill(id)
		}
	})
	var res SearchResult
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var err error
		res, err = c.Search(context.Background(), SearchOptions{WS: "ws1", Query: "panic", Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Terminals) == 3 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(res.Terminals) != 3 {
		t.Fatalf("terminals = %d, want 3: %+v", len(res.Terminals), res.Terminals)
	}
	byID := map[string]SearchTerminal{}
	for _, term := range res.Terminals {
		byID[term.ID] = term
	}
	if _, ok := byID[alive.ID]; !ok {
		t.Fatal("alive terminal missing")
	}
	old, ok := byID[exited.ID]
	if !ok || old.Alive || old.Title != "old" || len(old.Matches) != 1 {
		t.Fatalf("exited terminal = %+v", old)
	}
	if got := byID[tui.ID].Matches; len(got) != 1 || !got[0].Alt {
		t.Fatalf("alternate-screen matches = %+v", got)
	}
	for _, term := range res.Terminals {
		if term.ID == "" || term.WS != "ws1" {
			t.Fatalf("unexpected terminal %+v", term)
		}
	}
	if _, err := c.Search(context.Background(), SearchOptions{WS: "ws1", Query: "([", Regex: true}); err == nil || !strings.Contains(err.Error(), "正则表达式无效") {
		t.Fatalf("invalid regex error = %v", err)
	}
}

// A client that gives up on a search (a newer search, a closed search box, an
// aborted HTTP request) only closes its connection; the daemon must stop
// scanning instead of finishing every buffer. A client that pipelines its
// next request on the same connection still gets both answers.
func TestSearchStopsWhenClientHangsUp(t *testing.T) {
	t.Parallel()
	socket := filepath.Join(shortTemp(t), "state", SocketName)
	s := NewServer()
	entered, stopped, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var scannedA atomic.Int32
	s.searchGate = func(ctx context.Context, ws string) {
		if ws == "b" {
			<-release
			return
		}
		if scannedA.Add(1) > 1 {
			return
		}
		close(entered)
		select {
		case <-ctx.Done():
			close(stopped)
		case <-time.After(10 * time.Second):
		}
	}
	if err := s.Listen(socket); err != nil {
		t.Fatal(err)
	}
	go s.Serve()
	t.Cleanup(s.Close)
	c := &Client{Socket: socket}
	dir := shortTemp(t)
	var ids []string
	for _, ws := range []string{"a", "a", "b"} {
		info, err := c.Create(CreateSpec{WS: ws, CWD: dir, Cols: 80, Rows: 24, Command: []string{"/bin/sh", "-c", "exec sleep 60"}})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, info.ID)
	}
	t.Cleanup(func() {
		for _, id := range ids {
			c.Kill(id)
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, err := c.Search(ctx, SearchOptions{WS: "a", Query: "x"}); errc <- err }()
	<-entered
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled search returned %v", err)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("ptyd kept scanning after the client hung up")
	}

	// Pipelined: the next request arrives while the search is still scanning,
	// so the watcher reads its first byte and must hand it back.
	conn, _, err := c.dialDaemon()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := WriteJSON(conn, Request{Op: "search", WS: "b", Query: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(conn, Request{Op: "get", ID: ids[2]}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // let the watcher take the byte
	close(release)
	var first, second Response
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := readJSON(conn, &first); err != nil || !first.OK {
		t.Fatalf("search answer = %+v, %v", first, err)
	}
	if err := readJSON(conn, &second); err != nil || !second.OK || second.Terminal == nil || second.Terminal.ID != ids[2] {
		t.Fatalf("pipelined get answer = %+v, %v", second, err)
	}
	if n := scannedA.Load(); n != 1 {
		t.Fatalf("the cancelled search scanned %d terminals, want 1", n)
	}
}

// FT168-01: a common word must not let the first terminals use up the limit.
// Every terminal with a hit is listed (at most SearchQuota each first), the
// rest is filled round-robin, and each terminal reports its full hit count.
// A request for one terminal (id) gets that terminal's matches up to limit.
func TestSearchCoversEveryTerminalFirst(t *testing.T) {
	t.Parallel()
	c, _ := startDaemon(t)
	dir := shortTemp(t)
	mk := func(n int) Info {
		t.Helper()
		info, err := c.Create(CreateSpec{
			WS: "ws1", CWD: dir, Cols: 80, Rows: 24,
			Command: []string{"/bin/sh", "-c", fmt.Sprintf("i=0; while [ $i -lt %d ]; do echo \"--- FAIL $i\"; i=$((i+1)); done; exec sleep 60", n)},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Kill(info.ID) })
		return info
	}
	a, b, last := mk(60), mk(70), mk(1)
	var res SearchResult
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var err error
		if res, err = c.Search(context.Background(), SearchOptions{WS: "ws1", Query: "--- FAIL", Limit: 100}); err != nil {
			t.Fatal(err)
		}
		if len(res.Terminals) == 3 && res.Terminals[0].Total == 60 && res.Terminals[1].Total == 70 && res.Terminals[2].Total == 1 {
			break
		}
	}
	got := map[string][2]int{}
	shown := 0
	for _, term := range res.Terminals {
		got[term.ID] = [2]int{len(term.Matches), term.Total}
		shown += len(term.Matches)
	}
	want := map[string][2]int{a.ID: {50, 60}, b.ID: {49, 70}, last.ID: {1, 1}}
	if fmt.Sprint(got) != fmt.Sprint(want) || shown != 100 || res.TerminalsMatched != 3 || !res.Truncated {
		t.Fatalf("shown/total per terminal = %v (want %v), shown %d, matched %d, truncated %v", got, want, shown, res.TerminalsMatched, res.Truncated)
	}

	one, err := c.Search(context.Background(), SearchOptions{WS: "ws1", ID: b.ID, Query: "--- FAIL", Limit: SearchMaxLimit})
	if err != nil {
		t.Fatal(err)
	}
	if len(one.Terminals) != 1 || one.Terminals[0].ID != b.ID || len(one.Terminals[0].Matches) != 70 || one.Truncated {
		t.Fatalf("one-terminal search: %d terminals, truncated %v", len(one.Terminals), one.Truncated)
	}
}

func TestFairShare(t *testing.T) {
	term := func(n, total int) SearchTerminal {
		return SearchTerminal{Matches: make([]SearchMatch, n), Total: total}
	}
	for _, tc := range []struct {
		name  string
		in    []SearchTerminal
		limit int
		want  []int
		trunc bool
	}{
		{"fits", []SearchTerminal{term(2, 2), term(1, 1)}, 10, []int{2, 1}, false},
		{"quota then round-robin", []SearchTerminal{term(50, 60), term(50, 70), term(1, 1)}, 100, []int{50, 49, 1}, true},
		{"quota shrinks to fit", []SearchTerminal{term(5, 5), term(5, 5), term(5, 5), term(5, 5)}, 8, []int{2, 2, 2, 2}, true},
		{"never none", []SearchTerminal{term(5, 5), term(5, 5), term(5, 5)}, 2, []int{1, 1, 1}, true},
		// An older ptyd sends no total: what it sent is all that is known.
		{"no total", []SearchTerminal{term(4, 0)}, 3, []int{3}, true},
	} {
		got, trunc := FairShare(tc.in, tc.limit)
		var n []int
		for _, g := range got {
			n = append(n, len(g.Matches))
		}
		if fmt.Sprint(n) != fmt.Sprint(tc.want) || trunc != tc.trunc {
			t.Errorf("%s: shown %v truncated %v, want %v %v", tc.name, n, trunc, tc.want, tc.trunc)
		}
	}
}

func TestIncompleteUTF8SuffixO1(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   []byte
		want int
	}{
		{"empty", nil, 0},
		{"ascii", []byte("hello world"), 0},
		{"valid_2byte", []byte("a\xc3\xa9"), 0},
		{"valid_3byte", []byte("中文"), 0},
		{"valid_4byte", []byte("hi😀"), 0},
		{"incomplete_2byte_1", []byte{'a', 0xc3}, 1},
		{"incomplete_3byte_1", []byte{'a', 0xe4}, 1},
		{"incomplete_3byte_2", []byte{'a', 0xe4, 0xb8}, 2},
		{"incomplete_4byte_1", []byte{'a', 0xf0}, 1},
		{"incomplete_4byte_2", []byte{'a', 0xf0, 0x9f}, 2},
		{"incomplete_4byte_3", []byte{'a', 0xf0, 0x9f, 0x98}, 3},
		{"invalid_earlier_with_incomplete_tail", []byte{0xff, 'x', 0xe4, 0xb8}, 2},
		{"lone_continuation", []byte{0x80}, 0},
		{"ascii_plus_continuation", []byte{'a', 0x80}, 0},
		{"trailing_ff", []byte{'a', 0xff}, 0},
		{"overlong_c0", []byte{'a', 0xc0}, 0},
		{"overlong_c1", []byte{'a', 0xc1}, 0},
		{"overlong_e0_80", []byte{'a', 0xe0, 0x80}, 0},
		{"surrogate_ed_a0", []byte{'a', 0xed, 0xa0}, 0},
		{"overlong_f0_80", []byte{'a', 0xf0, 0x80, 0x80}, 0},
		{"above_max_f4_90", []byte{'a', 0xf4, 0x90}, 0},
		{"valid_rune_plus_stray_cont", []byte{0xc3, 0xa9, 0x80}, 0},
		{"four_continuations", []byte{0xf0, 0x9f, 0x98, 0x80, 0x80}, 0},
	}
	for _, tc := range cases {
		if got := incompleteUTF8Suffix(tc.in); got != tc.want {
			t.Errorf("%s (%x): got %d, want %d", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestSearchSparseRunsAndASCIICaseFoldParity(t *testing.T) {
	t.Parallel()
	// Escape-heavy buffer mixing CSI, OSC, DCS, \r\n, lone \r, C0 controls, and UTF-8.
	raw := "\x1b[1;32mStart\x1b[0m\x00\x07\r\n" +
		"\x1b]0;window title\x07  Indented ErrorLine\twith\x1b[31mTabs\x1b[0m\r" +
		"\x1bPignored-dcs\x1b\\next \x7f line kelvin K and longs ſ and ERROR\r\n" +
		"中文 mixed Case ERROR_2 end\n"

	// Differential check sparse offsetAt against naive byte-by-byte offset recording.
	var v visibleText
	v.feed([]byte(raw), 500)
	expanded := v.expandOffsets()
	if len(expanded) != len(v.text) {
		t.Fatalf("expanded len=%d text len=%d", len(expanded), len(v.text))
	}
	for i := range v.text {
		if got := v.offsetAt(i); got != expanded[i] {
			t.Fatalf("offsetAt(%d) = %d, want %d", i, got, expanded[i])
		}
	}
	// Verify sparse runs are strictly smaller than per-byte table.
	if len(v.runs) >= len(v.text) {
		t.Fatalf("runs not sparse: runs=%d text=%d", len(v.runs), len(v.text))
	}

	// Differential check case-insensitive literal search against RE2 (?i),
	// including queries with 'k'/'s' (Kelvin U+212A and long s U+017F).
	queries := []string{"error", "ERROR", "tabs", "kelvin", "k", "s", "中文", "indented"}
	for _, q := range queries {
		got, total, err := searchReplay([]byte(raw), 500, nil, SearchOptions{Query: q, CaseSensitive: false}, 20)
		if err != nil {
			t.Fatalf("query %q err: %v", q, err)
		}
		re := regexp.MustCompile("(?i)" + regexp.QuoteMeta(q))
		wantLocs := re.FindAllIndex(v.text, -1)
		if total != len(wantLocs) || len(got) != len(wantLocs) {
			t.Fatalf("query %q: got total=%d len=%d, RE2 want=%d", q, total, len(got), len(wantLocs))
		}
		for i, loc := range wantLocs {
			wantOff := v.offsetAt(loc[0])
			wantLine := bytes.Count(v.text[:loc[0]], []byte{'\n'})
			if got[i].Offset != wantOff || got[i].Line != wantLine {
				t.Fatalf("query %q match %d: got (off=%d line=%d), want (off=%d line=%d)",
					q, i, got[i].Offset, got[i].Line, wantOff, wantLine)
			}
		}
	}
}

func BenchmarkSearchTen1MiBTerminals(b *testing.B) {
	line := []byte("\x1b[32m[INFO]\x1b[0m compiling module foo/bar/baz.go status=ok duration=12ms\r\n")
	hitLine := []byte("\x1b[31m[ERROR]\x1b[0m NEEDLE_FAILURE in worker 42\r\n")
	payload := make([]byte, 0, ReplaySize)
	for i := 0; len(payload)+len(line)+len(hitLine) <= ReplaySize; i++ {
		if i%200 == 100 {
			payload = append(payload, hitLine...)
		} else {
			payload = append(payload, line...)
		}
	}
	s := NewServer()
	for i := range 10 {
		id := fmt.Sprintf("bench-t-%d", i)
		term := &terminal{
			server:  s,
			meta:    Info{ID: id, WS: "ws-bench", Title: id, CWD: "/tmp", Alive: true, Created: time.Now()},
			replay:  newRing(ReplaySize),
			vt:      newVT(),
			clients: map[*client]struct{}{},
		}
		term.replay.Write(payload)
		term.vt.Feed(payload)
		s.terms[id] = term
	}
	req := Request{Op: "search", WS: "ws-bench", Query: "needle_failure", Limit: 100}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp := s.search(context.Background(), req)
		if !resp.OK || resp.TerminalsMatched != 10 {
			b.Fatalf("search resp: ok=%v matched=%d err=%s", resp.OK, resp.TerminalsMatched, resp.Error)
		}
	}
}

func TestSearchUTF8CaseFoldFastPathAndLongSingleLineWindow(t *testing.T) {
	t.Parallel()
	s := NewServer()
	term := &terminal{
		server:  s,
		meta:    Info{ID: "t-utf8", WS: "ws1", Title: "utf8", CWD: "/tmp", Alive: true, Created: time.Now()},
		replay:  newRing(ReplaySize),
		vt:      newVT(),
		clients: map[*client]struct{}{},
	}
	longPrefix := strings.Repeat("中", 2000)
	longSuffix := strings.Repeat("文", 2000)
	payload := []byte("● 正在运行 Service Usage 统计\r\nKelvin K and long ſ\r\n" + longPrefix + "StatusCheckOK" + longSuffix + "\r\n")
	term.replay.Write(payload)
	term.vt.Feed(payload)
	s.terms["t-utf8"] = term

	// Query with 's' and 'u' on UTF-8 text without ſ/K hits the fast path cleanly.
	r1 := s.search(context.Background(), Request{Op: "search", WS: "ws1", Query: "statuscheckok", Limit: 20})
	if !r1.OK || len(r1.Search) != 1 || r1.Search[0].Total != 1 {
		t.Fatalf("statuscheckok search: %+v", r1)
	}
	m := r1.Search[0].Matches[0]
	if !strings.Contains(m.Text, "StatusCheckOK") || len([]rune(m.Text)) > SearchContextRunes {
		t.Fatalf("unexpected match window len=%d text=%q", len([]rune(m.Text)), m.Text)
	}
	if len(m.Ranges) != 1 {
		t.Fatalf("expected 1 highlight range, got %+v", m.Ranges)
	}
	rRunes := []rune(m.Text)
	if got := string(rRunes[m.Ranges[0][0]:m.Ranges[0][1]]); got != "StatusCheckOK" {
		t.Fatalf("highlight slice = %q, want StatusCheckOK", got)
	}

	// Queries matching U+212A 'K' and U+017F 'ſ' still match under Unicode case-folding.
	rk := s.search(context.Background(), Request{Op: "search", WS: "ws1", Query: "K", Limit: 20})
	if !rk.OK || len(rk.Search) != 1 || rk.Search[0].Total < 1 {
		t.Fatalf("Kelvin sign search failed: %+v", rk)
	}
	rs := s.search(context.Background(), Request{Op: "search", WS: "ws1", Query: "long s", Limit: 20})
	if !rs.OK || len(rs.Search) != 1 || rs.Search[0].Total != 1 {
		t.Fatalf("long-s fold search failed: %+v", rs)
	}
}

func referenceSearchMatches(raw []byte, start int64, opts SearchOptions, want int) ([]SearchMatch, int, error) {
	re, err := searchPattern(opts)
	if err != nil {
		return nil, 0, err
	}
	var v visibleText
	v.feed(raw, start)
	text := v.text
	locs := re.FindAllIndex(text, -1)
	total := len(locs)
	if total == 0 {
		return nil, 0, nil
	}
	n := min(total, want)
	out := make([]SearchMatch, 0, n)
	lineNo := 0
	prevIdx := 0
	for i := range n {
		startIdx, endIdx := locs[i][0], locs[i][1]
		if startIdx < 0 || endIdx > len(text) || startIdx >= len(text) {
			continue
		}
		if startIdx > prevIdx {
			lineNo += bytes.Count(text[prevIdx:startIdx], newlineByte)
			prevIdx = startIdx
		}
		lineStart := bytes.LastIndexByte(text[:startIdx], '\n') + 1
		lineEnd := len(text)
		if nl := bytes.IndexByte(text[startIdx:], '\n'); nl >= 0 {
			lineEnd = startIdx + nl
		}
		m, ok := matchAtLine(text, &v, lineNo, lineStart, lineEnd, startIdx, endIdx, nil)
		if ok {
			m.Occurrence = i
			out = append(out, m)
		}
	}
	return out, total, nil
}

func TestSearchRegexStreamingParityWithFindAllIndex(t *testing.T) {
	t.Parallel()

	patterns := []struct {
		pat  string
		mode regexStreamMode
	}{
		// Zero-width and unanchored / forward-anchored patterns -> regexStreamFull
		{"error|", regexStreamFull},
		{"a||b", regexStreamFull},
		{".*", regexStreamFull},
		{"(?s).*", regexStreamFull},
		{"a*", regexStreamFull},
		{"(foo)?", regexStreamFull},
		{"(?m)$", regexStreamFull},
		{"$", regexStreamFull},
		{`\z`, regexStreamFull},
		{"error|$", regexStreamFull},
		{"x|(?m)$", regexStreamFull},
		{`(?m)$|\n`, regexStreamFull},
		{"中*", regexStreamFull},
		{"😀|", regexStreamFull},
		{"(?:)", regexStreamFull},
		{"a+", regexStreamFull},
		// Backward-anchored single-line patterns without \A/\z -> regexStreamLine
		{"(?m)^", regexStreamLine},
		{"(?m)^foo", regexStreamLine},
		{"(?m)^.*$", regexStreamLine},
		{"(?m)^|", regexStreamLine},
		{`\b`, regexStreamLine},
		{`\B`, regexStreamLine},
		{`\bword\b`, regexStreamLine},
		{`a|\b`, regexStreamLine},
		{`a|\B`, regexStreamLine},
		{`\b\S+\b`, regexStreamLine},
		// Text-anchored or newline-capable backward-anchored patterns -> regexStreamNone
		{"^", regexStreamNone},
		{"^foo", regexStreamNone},
		{`\A`, regexStreamNone},
		{`\Afoo`, regexStreamNone},
		{`\bfoo\nbar\b`, regexStreamNone},
		{`(?m)^foo\s+bar`, regexStreamNone},
		{`\b[^a]+`, regexStreamNone},
		{`(?s)\b.*`, regexStreamNone},
	}

	inputs := []string{
		"",
		"\n",
		"\n\n",
		"a",
		"a\n",
		"\na",
		"a\nb",
		"a\n\nb",
		"error",
		"errorx",
		"xerror",
		"ERROR\nerror\n",
		"ab\ncd",
		"word word_2\nfoo\nbar",
		"foo\nbar\nbaz\n",
		"中文😀hello\n世界\n",
		"   \n\t\n",
		"\x1b[31merror\x1b[0m\r\nword_1\x1b[1m word\x1b[0m\n",
		"a\xffb\n\xfe",
	}

	wants := []int{1, 3, 100}

	for _, p := range patterns {
		for _, cs := range []bool{true, false} {
			opts := SearchOptions{Query: p.pat, Regex: true, CaseSensitive: cs}
			if gotMode := classifyRegexStream(opts); gotMode != p.mode {
				t.Fatalf("classifyRegexStream(%q, cs=%v) = %d, want %d", p.pat, cs, gotMode, p.mode)
			}
			m, err := newSearchMatcher(opts)
			if err != nil {
				t.Fatalf("newSearchMatcher(%q): %v", p.pat, err)
			}
			for _, in := range inputs {
				for _, want := range wants {
					gotMatches, gotTotal := searchReplayCompiledWithScratch(context.Background(), []byte(in), 100, nil, m, want, nil)
					wantMatches, wantTotal, err := referenceSearchMatches([]byte(in), 100, opts, want)
					if err != nil {
						t.Fatalf("referenceSearchMatches(%q): %v", p.pat, err)
					}
					if gotTotal != wantTotal || len(gotMatches) != len(wantMatches) {
						t.Fatalf("pat=%q cs=%v in=%q want=%d: got total=%d len=%d, ref total=%d len=%d",
							p.pat, cs, in, want, gotTotal, len(gotMatches), wantTotal, len(wantMatches))
					}
					for i := range wantMatches {
						g, w := gotMatches[i], wantMatches[i]
						if g.Offset != w.Offset || g.Line != w.Line || g.Column != w.Column || g.Text != w.Text || g.Occurrence != w.Occurrence || fmt.Sprint(g.Ranges) != fmt.Sprint(w.Ranges) {
							t.Fatalf("pat=%q cs=%v in=%q match[%d]:\n got=%+v\nwant=%+v", p.pat, cs, in, i, g, w)
						}
					}
				}
			}
		}
	}
}

func TestSearchRegexStreamingCancellation(t *testing.T) {
	t.Parallel()

	raw := bytes.Repeat([]byte("alpha word beta error gamma\n"), 20000) // ~560 KiB
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	for _, pat := range []string{"error|", ".*", "(?m)^alpha", `\bword\b`, `\B`, `\balpha\nalpha\b`} {
		m, err := newSearchMatcher(SearchOptions{Query: pat, Regex: true})
		if err != nil {
			t.Fatalf("compile %q: %v", pat, err)
		}
		matches, total := searchReplayCompiledWithScratch(canceledCtx, raw, 0, nil, m, 50, nil)
		if matches != nil || total != 0 {
			t.Fatalf("canceled search %q returned matches=%d total=%d, want 0", pat, len(matches), total)
		}
	}

	// Mid-scan cancellation on a zero-width regex over a 2 MiB buffer must stop promptly.
	big := bytes.Repeat([]byte("0123456789abcdef\n"), 128<<10) // >2 MiB
	m, err := newSearchMatcher(SearchOptions{Query: "error|", Regex: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	go func() {
		time.Sleep(5 * time.Millisecond)
		stop()
	}()
	start := time.Now()
	_, _ = searchReplayCompiledWithScratch(ctx, big, 0, nil, m, 50, nil)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("mid-scan cancellation took too long: %v", elapsed)
	}
}
