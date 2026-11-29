package ptyd

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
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
	return v.text, v.offs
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
