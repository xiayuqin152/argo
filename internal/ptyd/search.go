package ptyd

// Search over the replay buffers (docs/api.md 「终端」): the daemon matches the
// visible text of every terminal of a workspace, including exited terminals
// whose replay is still held, and returns the original stream offset of each
// match. Terminal output is not text: ANSI escape sequences, OSC/DCS strings
// and other control bytes are removed before matching, and every visible byte
// keeps the stream offset it came from so a view can locate the result in its
// own xterm buffer.
//
// Regular expressions use Go's regexp (RE2): matching is linear in the input
// and cannot backtrack, so a hostile pattern cannot hang the daemon.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"sort"
	"time"
	"unicode/utf8"
)

const (
	// SearchMaxQuery bounds a query in bytes.
	SearchMaxQuery = 512
	// SearchDefaultLimit and SearchMaxLimit bound the total number of matches.
	SearchDefaultLimit = 100
	SearchMaxLimit     = 500
	// SearchPerTerminal bounds one terminal's matches in a response, except
	// in a one-terminal (ID) search, which gets up to the limit.
	SearchPerTerminal = 50
	// SearchQuota is how many matches every terminal with a hit is shown
	// before any terminal is shown more (FairShare).
	SearchQuota = 3
	// SearchContextRunes bounds the line context returned for one match.
	SearchContextRunes = 300
	// searchContextBefore is how much of a long line precedes the match.
	searchContextBefore = 80
)

// SearchOptions is one search request.
type SearchOptions struct {
	WS            string   `json:"ws,omitempty"`
	ID            string   `json:"id,omitempty"` // only this terminal
	IncludeIDs    []string `json:"includeIDs,omitempty"`
	Query         string   `json:"query"`
	Regex         bool     `json:"regex,omitempty"`
	CaseSensitive bool     `json:"caseSensitive,omitempty"`
	Limit         int      `json:"limit,omitempty"`
}

// SearchMatch is one visible match. Offset is the original stream position of
// the first matched byte; Line and Column are the 0-based visible line and the
// rune index inside Text.
type SearchMatch struct {
	Offset int64    `json:"offset"`
	Line   int      `json:"line"`
	Column int      `json:"column"`
	Text   string   `json:"text"`
	Ranges [][2]int `json:"ranges"`
	Match  string   `json:"match"`
	// Occurrence is the 0-based index of this match among the terminal's
	// matches in search order, used to pick the same occurrence in a view's
	// xterm buffer when the text is not unique.
	Occurrence int `json:"occurrence"`
	// Alt marks output produced on the alternate screen (a full-screen TUI);
	// its content is not in xterm's scrollback, so it can only be previewed.
	Alt bool `json:"alt,omitempty"`
}

// SearchTerminal groups one terminal's matches.
type SearchTerminal struct {
	ID       string        `json:"id"`
	WS       string        `json:"ws,omitempty"`
	Title    string        `json:"title"`
	CWD      string        `json:"cwd,omitempty"`
	Alive    bool          `json:"alive"`
	ExitCode *int          `json:"exitCode,omitempty"`
	Matches  []SearchMatch `json:"matches"`
	// Total counts every match in the replay; Matches may show fewer. An
	// older ptyd leaves it 0.
	Total     int  `json:"total,omitempty"`
	Truncated bool `json:"truncated,omitempty"`
}

// SearchResult is the answer to one search request.
type SearchResult struct {
	Terminals []SearchTerminal `json:"terminals"`
	Truncated bool             `json:"truncated"`
	// TerminalsMatched counts the terminals with a hit, all of them listed.
	// 0 from an older ptyd, which stopped scanning at the limit.
	TerminalsMatched int   `json:"terminalsMatched,omitempty"`
	Ms               int64 `json:"ms"`
}

// Search matches opts against one workspace's replay buffers. When ctx ends
// the connection is closed: the call returns ctx's error at once and the
// daemon, which watches the connection while it scans, stops (searchWatched).
func (c *Client) Search(ctx context.Context, opts SearchOptions) (SearchResult, error) {
	resp, err := c.callContext(ctx, Request{
		Op: "search", WS: opts.WS, ID: opts.ID, IncludeIDs: opts.IncludeIDs, Query: opts.Query, Regex: opts.Regex,
		CaseSensitive: opts.CaseSensitive, Limit: opts.Limit,
	})
	if err != nil {
		return SearchResult{}, err
	}
	return SearchResult{Terminals: resp.Search, Truncated: resp.Truncated, TerminalsMatched: resp.TerminalsMatched, Ms: resp.Ms}, nil
}

// searchWatched runs one search while watching its connection, so a client
// that hangs up (a newer search, a closed search box, an aborted HTTP
// request) stops the scan. The wire protocol is unchanged: the client just
// closes its connection. The watcher reads at most one byte; a client that
// already sent its next request gets that byte handed back as next.
func (s *Server) searchWatched(conn net.Conn, req Request) (resp Response, next []byte, gone bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type peek struct {
		b   []byte
		err error
	}
	watched := make(chan peek, 1)
	go func() {
		var b [1]byte
		n, err := conn.Read(b[:])
		if n == 0 && err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			cancel()
		}
		watched <- peek{b[:n], err}
	}()
	resp = s.search(ctx, req)
	conn.SetReadDeadline(time.Now())
	p := <-watched
	conn.SetReadDeadline(time.Time{})
	if len(p.b) > 0 {
		return resp, p.b, false
	}
	return resp, nil, p.err != nil && !errors.Is(p.err, os.ErrDeadlineExceeded)
}

func (s *Server) search(ctx context.Context, req Request) Response {
	opts, err := normalizeSearch(optsFromRequest(req))
	if err != nil {
		return errResponse(err)
	}
	started := time.Now()
	s.mu.Lock()
	backend := s.backend
	closed := s.closed
	s.mu.Unlock()
	if !closed && backend != nil {
		backend.SyncExternal(s, opts.ID)
	}
	var includeSet map[string]bool
	if len(opts.IncludeIDs) > 0 {
		includeSet = make(map[string]bool, len(opts.IncludeIDs))
		for _, id := range opts.IncludeIDs {
			if id != "" {
				includeSet[id] = true
			}
		}
	}
	s.mu.Lock()
	list := make([]*terminal, 0, len(s.terms))
	for _, t := range s.terms {
		if t.removing {
			continue
		}
		if opts.ID != "" && t.meta.ID != opts.ID {
			continue
		}
		if opts.WS != "" && t.meta.WS != opts.WS && !includeSet[t.meta.ID] {
			continue
		}
		list = append(list, t)
	}
	s.mu.Unlock()

	infos := make([]Info, 0, len(list))
	for _, t := range list {
		infos = append(infos, t.info())
	}
	sortInfos(infos)
	byID := make(map[string]*terminal, len(list))
	for _, t := range list {
		byID[t.meta.ID] = t
	}

	// Compile the matcher once across all terminals in this search.
	var re *regexp.Regexp
	if opts.Regex || !opts.CaseSensitive {
		var err error
		re, err = searchPattern(opts)
		if err != nil {
			return errResponse(err)
		}
	}

	// Every terminal is scanned (FT168-01): the limit decides how many
	// matches are shown, never which terminals are looked at.
	per := min(opts.Limit, SearchPerTerminal)
	if opts.ID != "" {
		per = opts.Limit
	}
	found := make([]SearchTerminal, 0, len(infos))
	for _, info := range infos {
		if s.searchGate != nil {
			s.searchGate(ctx, info.WS)
		}
		if err := ctx.Err(); err != nil {
			return errResponse(err)
		}
		raw, start, modes := byID[info.ID].searchSnapshot()
		matches, total := searchReplayCompiled(raw, start, modes, opts, re, per)
		if total == 0 {
			continue
		}
		ws := info.WS
		if ws == "" && info.External && opts.WS != "" {
			ws = opts.WS
		}
		found = append(found, SearchTerminal{
			ID: info.ID, WS: ws, Title: info.Title, CWD: info.CWD,
			Alive: info.Alive, ExitCode: info.ExitCode, Matches: matches, Total: total,
		})
	}
	out, truncated := FairShare(found, opts.Limit)
	return Response{OK: true, Search: out, Truncated: truncated, TerminalsMatched: len(found), Ms: time.Since(started).Milliseconds()}
}

// FairShare trims the terminals' matches to limit in total, coverage first:
// every terminal keeps up to SearchQuota (fewer when that alone would pass
// limit, but never none), then the rest is dealt out one match per terminal
// per round, in order. It reports whether any terminal now shows fewer
// matches than it has. loomd applies it again across workspaces.
func FairShare(terms []SearchTerminal, limit int) ([]SearchTerminal, bool) {
	if len(terms) == 0 {
		return terms, false
	}
	quota := min(SearchQuota, max(1, limit/len(terms)))
	take := make([]int, len(terms))
	used := 0
	for i, t := range terms {
		take[i] = min(quota, len(t.Matches))
		used += take[i]
	}
	for more := true; more && used < limit; {
		more = false
		for i, t := range terms {
			if used >= limit {
				break
			}
			if take[i] < len(t.Matches) {
				take[i]++
				used++
				more = true
			}
		}
	}
	out := make([]SearchTerminal, len(terms))
	truncated := false
	for i, t := range terms {
		t.Truncated = t.Truncated || take[i] < len(t.Matches) || take[i] < t.Total
		t.Matches = t.Matches[:take[i]]
		truncated = truncated || t.Truncated
		out[i] = t
	}
	return out, truncated
}

func optsFromRequest(req Request) SearchOptions {
	return SearchOptions{WS: req.WS, ID: req.ID, IncludeIDs: req.IncludeIDs, Query: req.Query, Regex: req.Regex, CaseSensitive: req.CaseSensitive, Limit: req.Limit}
}

func normalizeSearch(opts SearchOptions) (SearchOptions, error) {
	if opts.Query == "" {
		return opts, errors.New("搜索词不能为空")
	}
	if len(opts.Query) > SearchMaxQuery {
		return opts, fmt.Errorf("搜索词过长（最多 %d 字节）", SearchMaxQuery)
	}
	if !utf8.ValidString(opts.Query) {
		return opts, errors.New("搜索词不是有效的 UTF-8")
	}
	if opts.Regex {
		if _, err := searchPattern(opts); err != nil {
			return opts, err
		}
	}
	if opts.Limit <= 0 {
		opts.Limit = SearchDefaultLimit
	}
	if opts.Limit > SearchMaxLimit {
		opts.Limit = SearchMaxLimit
	}
	return opts, nil
}

func searchPattern(opts SearchOptions) (*regexp.Regexp, error) {
	pat := opts.Query
	if !opts.Regex {
		pat = regexp.QuoteMeta(pat)
	}
	if !opts.CaseSensitive {
		pat = "(?i)" + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return nil, fmt.Errorf("正则表达式无效：%v", err)
	}
	return re, nil
}

// searchSnapshot copies one terminal's replay and the mode history under its
// lock. Searching happens outside the lock: a large buffer must not stall the
// PTY reader.
func (t *terminal) searchSnapshot() ([]byte, int64, []modePoint) {
	t.mu.Lock()
	defer t.mu.Unlock()
	raw := t.replay.Bytes()
	skip := leadingUTF8Continuations(raw)
	raw = raw[skip:]
	raw = raw[:len(raw)-incompleteUTF8Suffix(raw)]
	return raw, t.replay.Start() + int64(skip), t.vt.modeSnapshot()
}

// searchReplay returns at most want matches from one replay buffer and how
// many matches it holds in all.
func searchReplay(raw []byte, start int64, modes []modePoint, opts SearchOptions, want int) ([]SearchMatch, int, error) {
	if want <= 0 {
		return nil, 0, nil
	}
	var re *regexp.Regexp
	if opts.Regex || !opts.CaseSensitive {
		var err error
		re, err = searchPattern(opts)
		if err != nil {
			return nil, 0, err
		}
	}
	matches, total := searchReplayCompiled(raw, start, modes, opts, re, want)
	return matches, total, nil
}

func searchReplayCompiled(raw []byte, start int64, modes []modePoint, opts SearchOptions, re *regexp.Regexp, want int) ([]SearchMatch, int) {
	if want <= 0 {
		return nil, 0
	}
	text, offs := stripANSI(raw, start)
	var spans [][2]int
	total := 0
	switch {
	case !opts.Regex && opts.CaseSensitive:
		// Literal case-sensitive search: scan directly with bytes.Index and count
		// remaining hits with bytes.Count without allocating per-match slices.
		needle := []byte(opts.Query)
		if len(needle) == 0 {
			return nil, 0
		}
		for pos := 0; pos <= len(text)-len(needle); {
			idx := bytes.Index(text[pos:], needle)
			if idx < 0 {
				break
			}
			s := pos + idx
			e := s + len(needle)
			total++
			if len(spans) < want {
				spans = append(spans, [2]int{s, e})
			}
			pos = e
			if len(spans) == want {
				total += bytes.Count(text[pos:], needle)
				break
			}
		}
	case !opts.Regex:
		// Case-insensitive literal search: re is (?i)+QuoteMeta(nonEmptyQuery),
		// so it has no anchors or zero-width matches; advance slice-by-slice to
		// retain only the first want spans without allocating all match slices.
		for pos := 0; pos < len(text); {
			loc := re.FindIndex(text[pos:])
			if loc == nil {
				break
			}
			s, e := pos+loc[0], pos+loc[1]
			total++
			if len(spans) < want {
				spans = append(spans, [2]int{s, e})
			}
			if e <= pos {
				pos++
			} else {
				pos = e
			}
		}
	default:
		// Full regex: keep FindAllIndex so ^, $, \A, \b, and zero-width matches
		// keep exact whole-buffer anchor semantics.
		locs := re.FindAllIndex(text, -1)
		total = len(locs)
		n := min(total, want)
		if n > 0 {
			spans = make([][2]int, n)
			for i := range n {
				spans[i] = [2]int{locs[i][0], locs[i][1]}
			}
		}
	}
	if total == 0 {
		return nil, 0
	}
	starts := lineStarts(text)
	out := make([]SearchMatch, 0, len(spans))
	for i, loc := range spans {
		m, ok := matchAt(text, offs, starts, loc[0], loc[1], modes)
		if ok {
			m.Occurrence = i
			out = append(out, m)
		}
	}
	return out, total
}

type modePoint struct {
	off   int64
	modes modeSet
}

func (v *vt) modeSnapshot() []modePoint {
	return append([]modePoint(nil), v.modePoints...)
}

// altAt reports whether the alternate screen was active at stream offset off.
func altAt(points []modePoint, off int64) bool {
	if len(points) == 0 {
		return false
	}
	i := sort.Search(len(points), func(i int) bool { return points[i].off > off }) - 1
	if i < 0 {
		i = 0
	}
	return points[i].modes&altModes != 0
}

// lineStarts lists the visible byte index at which each line starts.
func lineStarts(text []byte) []int {
	out := make([]int, 1, bytes.Count(text, []byte{'\n'})+1)
	for i, b := range text {
		if b == '\n' {
			out = append(out, i+1)
		}
	}
	return out
}

func matchAt(text []byte, offs []int64, starts []int, start, end int, modes []modePoint) (SearchMatch, bool) {
	if start < 0 || end > len(text) || start >= len(offs) || end > len(offs) {
		return SearchMatch{}, false
	}
	li := sort.Search(len(starts), func(i int) bool { return starts[i] > start }) - 1
	if li < 0 {
		li = 0
	}
	lineStart := starts[li]
	lineEnd := len(text)
	if li+1 < len(starts) {
		lineEnd = starts[li+1] - 1 // drop the '\n'
	}
	if lineEnd > len(text) {
		lineEnd = len(text)
	}
	line := text[lineStart:lineEnd]
	// Trim indentation and trailing whitespace, but never cut the match away.
	left, right := 0, len(line)
	for left < right && isSpaceByte(line[left]) && lineStart+left < start {
		left++
	}
	for right > left && isSpaceByte(line[right-1]) && lineStart+right > end {
		right--
	}
	ctx := line[left:right]
	relStart := start - lineStart - left
	relEnd := end - lineStart - left
	if relStart < 0 {
		relStart = 0
	}
	if relEnd > len(ctx) {
		relEnd = len(ctx)
	}
	before := utf8.RuneCount(ctx[:relStart])
	after := before + utf8.RuneCount(ctx[relStart:relEnd])
	runes := []rune(string(ctx))
	ws, we := 0, len(runes)
	if len(runes) > SearchContextRunes {
		ws = before - searchContextBefore
		if ws < 0 {
			ws = 0
		}
		we = ws + SearchContextRunes
		if we > len(runes) {
			we = len(runes)
			ws = we - SearchContextRunes
			if ws < 0 {
				ws = 0
			}
		}
	}
	shown := runes[ws:we]
	rs, re := before-ws, after-ws
	if rs < 0 {
		rs = 0
	}
	if re > len(shown) {
		re = len(shown)
	}
	if re < rs {
		re = rs
	}
	return SearchMatch{
		Offset: offs[start],
		Line:   li,
		Column: rs,
		Text:   string(shown),
		Ranges: [][2]int{{rs, re}},
		Match:  string(shown[rs:re]),
		Alt:    altAt(modes, offs[start]),
	}, true
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\v' || b == '\f'
}

// visibleText is the ANSI-stripped stream and the original offset of every
// visible byte. feed is incremental: chunk boundaries inside an escape
// sequence or a UTF-8 character keep their state and bytes.
type visibleText struct {
	text  []byte
	offs  []int64
	state int
}

func (v *visibleText) append(b byte, off int64) {
	v.text = append(v.text, b)
	v.offs = append(v.offs, off)
}

func (v *visibleText) feed(raw []byte, start int64) {
	if v.state == 0 && v.text == nil {
		v.state = vtGround
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch v.state {
		case vtGround:
			switch {
			case c == 0x1b:
				v.state = vtEsc
			case c == '\n':
				v.append(c, start+int64(i))
			case c == '\r':
				if i+1 >= len(raw) || raw[i+1] != '\n' {
					v.append('\n', start+int64(i))
				}
			case c == '\t':
				v.append(c, start+int64(i))
			case c < 0x20 || c == 0x7f:
				// Other C0 controls and DEL are not text.
			default:
				v.append(c, start+int64(i))
			}
		case vtEsc:
			switch {
			case c == '[':
				v.state = vtCSI
			case c == ']':
				v.state = vtOSC
			case c == 'P' || c == 'X' || c == '^' || c == '_':
				v.state = vtString
			case c == 'c': // RIS
				v.state = vtGround
			case c >= 0x20 && c <= 0x2f:
				v.state = vtEscInter
			case c == 0x1b:
			default:
				v.state = vtGround
			}
		case vtEscInter:
			switch {
			case c >= 0x20 && c <= 0x2f:
			case c == 0x1b:
				v.state = vtEsc
			default:
				v.state = vtGround
			}
		case vtCSI:
			switch {
			case c >= 0x40 && c <= 0x7e:
				v.state = vtGround
			case c == 0x1b:
				v.state = vtEsc
			case c == 0x18 || c == 0x1a:
				v.state = vtGround
			}
		case vtOSC:
			switch c {
			case 0x07:
				v.state = vtGround
			case 0x1b:
				v.state = vtOSCEsc
			case 0x18, 0x1a:
				v.state = vtGround
			}
		case vtOSCEsc:
			if c == '\\' {
				v.state = vtGround
			} else {
				v.state = vtEsc
				i--
			}
		case vtString:
			switch c {
			case 0x1b:
				v.state = vtStringEsc
			case 0x18, 0x1a:
				v.state = vtGround
			}
		case vtStringEsc:
			if c == '\\' {
				v.state = vtGround
			} else {
				v.state = vtEsc
				i--
			}
		}
	}
}

// stripANSI removes escape sequences and control bytes and keeps, for every
// visible byte, the stream offset it came from.
func stripANSI(raw []byte, start int64) ([]byte, []int64) {
	var v visibleText
	v.feed(raw, start)
	return v.text, v.offs
}
