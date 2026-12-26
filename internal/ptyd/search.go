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
	"regexp/syntax"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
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
		// The directory snapshot can predate a binding on reconnect.
		inferred := t.meta.External && t.meta.WS == "" && includeSet[t.meta.ID]
		if opts.WS != "" && t.meta.WS != opts.WS && !inferred {
			continue
		}
		list = append(list, t)
	}
	s.mu.Unlock()

	sortTerminals(list)
	infos := make([]Info, 0, len(list))
	for _, t := range list {
		// Search only needs static/in-memory terminal metadata (ID, WS, Title,
		// CWD, Alive, ExitCode); avoid t.info()'s foregroundGroup RPC / lsof probes.
		t.mu.Lock()
		infos = append(infos, t.infoLocked())
		t.mu.Unlock()
	}
	byID := make(map[string]*terminal, len(list))
	for _, t := range list {
		byID[t.meta.ID] = t
	}

	// Compile the matcher once across all terminals in this search.
	matcher, err := newSearchMatcher(opts)
	if err != nil {
		return errResponse(err)
	}

	// Every terminal is scanned (FT168-01): the limit decides how many
	// matches are shown, never which terminals are looked at.
	per := min(opts.Limit, SearchPerTerminal)
	if opts.ID != "" {
		per = opts.Limit
	}
	scanOne := func(info Info) (SearchTerminal, bool) {
		sc := getSearchScratch()
		defer putSearchScratch(sc)
		raw, start, modes := byID[info.ID].searchSnapshotInto(sc)
		matches, total := searchReplayCompiledWithScratch(ctx, raw, start, modes, matcher, per, sc)
		if total == 0 {
			return SearchTerminal{}, false
		}
		ws := info.WS
		if ws == "" && info.External && opts.WS != "" {
			ws = opts.WS
		}
		return SearchTerminal{
			ID: info.ID, WS: ws, Title: info.Title, CWD: info.CWD,
			Alive: info.Alive, ExitCode: info.ExitCode, Matches: matches, Total: total,
		}, true
	}

	found := make([]SearchTerminal, 0, len(infos))
	if s.searchGate != nil || len(infos) <= 1 {
		for _, info := range infos {
			if s.searchGate != nil {
				s.searchGate(ctx, info.WS)
			}
			if err := ctx.Err(); err != nil {
				return errResponse(err)
			}
			if st, ok := scanOne(info); ok {
				found = append(found, st)
			}
		}
	} else {
		results := make([]SearchTerminal, len(infos))
		matched := make([]bool, len(infos))
		workers := min(len(infos), min(max(1, runtime.GOMAXPROCS(0)), 4))
		var nextIdx atomic.Int64
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for {
					if ctx.Err() != nil {
						return
					}
					i := int(nextIdx.Add(1) - 1)
					if i >= len(infos) {
						return
					}
					if st, ok := scanOne(infos[i]); ok {
						results[i] = st
						matched[i] = true
					}
				}
			}()
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return errResponse(err)
		}
		for i := range infos {
			if matched[i] {
				found = append(found, results[i])
			}
		}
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

type searchScratch struct {
	raw  []byte
	text []byte
	runs []offsetRun
}

var searchScratchPool = sync.Pool{
	New: func() any { return &searchScratch{} },
}

func getSearchScratch() *searchScratch {
	return searchScratchPool.Get().(*searchScratch)
}

func putSearchScratch(sc *searchScratch) {
	if sc == nil {
		return
	}
	if cap(sc.raw) > ReplaySize {
		sc.raw = nil
	} else {
		sc.raw = sc.raw[:0]
	}
	if cap(sc.text) > ReplaySize {
		sc.text = nil
	} else {
		sc.text = sc.text[:0]
	}
	if cap(sc.runs) > 128<<10 {
		sc.runs = nil
	} else {
		sc.runs = sc.runs[:0]
	}
	searchScratchPool.Put(sc)
}

func (t *terminal) searchSnapshotInto(sc *searchScratch) ([]byte, int64, []modePoint) {
	t.mu.Lock()
	modes := t.vt.modeSnapshot()
	t.replay.RLock()
	t.mu.Unlock()
	start := t.replay.startLocked()
	n := t.replay.bufferedLenLocked()
	var raw []byte
	if n > 0 {
		if sc != nil && cap(sc.raw) >= n {
			raw = sc.raw[:n]
		} else {
			raw = make([]byte, n)
			if sc != nil {
				sc.raw = raw
			}
		}
		n = t.replay.readIntoLocked(raw, start)
		raw = raw[:n]
	}
	t.replay.RUnlock()
	skip := leadingUTF8Continuations(raw)
	raw = raw[skip:]
	raw = raw[:len(raw)-incompleteUTF8Suffix(raw)]
	return raw, start + int64(skip), modes
}

// searchSnapshot copies one terminal's replay and the mode history while
// holding terminal.mu only for the metadata snapshot + ring RLock handoff.
// Both the replay copy and UTF-8 boundary trimming happen outside terminal.mu.
func (t *terminal) searchSnapshot() ([]byte, int64, []modePoint) {
	return t.searchSnapshotInto(nil)
}

var (
	newlineByte     = []byte{'\n'}
	searchLowerPool = sync.Pool{}
)

type regexStreamMode uint8

const (
	regexStreamNone regexStreamMode = iota
	regexStreamFull                 // no backward anchors: stream with FindIndex(text[pos:])
	regexStreamLine                 // backward anchors without \A/\z and cannot match '\n': stream line-by-line
)

type searchMatcher struct {
	opts             SearchOptions
	re               *regexp.Regexp
	streamMode       regexStreamMode
	needle           []byte
	lowerNeedle      []byte
	asciiFoldQuery   bool // query is pure ASCII
	hasUnicodeFolder bool // query contains k/K or s/S which RE2 (?i) folds to U+212A / U+017F
}

func astHasBackwardAnchor(re *syntax.Regexp) bool {
	if re == nil {
		return false
	}
	switch re.Op {
	case syntax.OpBeginText, syntax.OpBeginLine, syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return true
	}
	for _, sub := range re.Sub {
		if astHasBackwardAnchor(sub) {
			return true
		}
	}
	return false
}

func astHasTextAnchor(re *syntax.Regexp) bool {
	if re == nil {
		return false
	}
	switch re.Op {
	case syntax.OpBeginText, syntax.OpEndText:
		return true
	}
	for _, sub := range re.Sub {
		if astHasTextAnchor(sub) {
			return true
		}
	}
	return false
}

func astCanMatchNewline(re *syntax.Regexp) bool {
	if re == nil {
		return false
	}
	switch re.Op {
	case syntax.OpLiteral:
		for _, r := range re.Rune {
			if r == '\n' {
				return true
			}
		}
		return false
	case syntax.OpCharClass:
		for i := 0; i+1 < len(re.Rune); i += 2 {
			if re.Rune[i] <= '\n' && '\n' <= re.Rune[i+1] {
				return true
			}
		}
		return false
	case syntax.OpAnyChar:
		return true
	case syntax.OpAnyCharNotNL, syntax.OpNoMatch, syntax.OpEmptyMatch,
		syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return false
	case syntax.OpCapture, syntax.OpStar, syntax.OpPlus, syntax.OpQuest,
		syntax.OpRepeat, syntax.OpConcat, syntax.OpAlternate:
		for _, sub := range re.Sub {
			if astCanMatchNewline(sub) {
				return true
			}
		}
		return false
	default:
		return true
	}
}

func classifyRegexStream(opts SearchOptions) regexStreamMode {
	pat := opts.Query
	if !opts.CaseSensitive {
		pat = "(?i)" + pat
	}
	ast, err := syntax.Parse(pat, syntax.Perl)
	if err != nil {
		return regexStreamNone
	}
	if !astHasBackwardAnchor(ast) {
		return regexStreamFull
	}
	if !astHasTextAnchor(ast) && !astCanMatchNewline(ast) {
		return regexStreamLine
	}
	return regexStreamNone
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func hasSpecialUnicodeFoldASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case 'k', 'K', 's', 'S':
			return true
		}
	}
	return false
}

func toLowerASCII(dst, src []byte) {
	for i, b := range src {
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		dst[i] = b
	}
}

func newSearchMatcher(opts SearchOptions) (searchMatcher, error) {
	m := searchMatcher{opts: opts}
	if !opts.Regex && opts.CaseSensitive {
		m.needle = []byte(opts.Query)
		return m, nil
	}
	if !opts.Regex && !opts.CaseSensitive && isASCIIString(opts.Query) {
		m.asciiFoldQuery = true
		m.hasUnicodeFolder = hasSpecialUnicodeFoldASCII(opts.Query)
		m.lowerNeedle = make([]byte, len(opts.Query))
		for i := 0; i < len(opts.Query); i++ {
			b := opts.Query[i]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			m.lowerNeedle[i] = b
		}
		if !m.hasUnicodeFolder {
			return m, nil
		}
	}
	re, err := searchPattern(opts)
	if err != nil {
		return searchMatcher{}, err
	}
	m.re = re
	if opts.Regex {
		m.streamMode = classifyRegexStream(opts)
	}
	return m, nil
}

func getSearchLowerBuf(n int) (*[]byte, []byte) {
	if bp, ok := searchLowerPool.Get().(*[]byte); ok && cap(*bp) >= n {
		return bp, (*bp)[:n]
	}
	b := make([]byte, n)
	return &b, b
}

func putSearchLowerBuf(bp *[]byte) {
	if bp == nil || cap(*bp) > ReplaySize*2 {
		return
	}
	searchLowerPool.Put(bp)
}

func matchBytesLiteral(haystack, needle []byte, want int) ([][2]int, int) {
	if len(needle) == 0 {
		return nil, 0
	}
	var spans [][2]int
	total := 0
	for pos := 0; pos <= len(haystack)-len(needle); {
		idx := bytes.Index(haystack[pos:], needle)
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
			total += bytes.Count(haystack[pos:], needle)
			break
		}
	}
	return spans, total
}

// searchReplay returns at most want matches from one replay buffer and how
// many matches it holds in all.
func searchReplay(raw []byte, start int64, modes []modePoint, opts SearchOptions, want int) ([]SearchMatch, int, error) {
	if want <= 0 {
		return nil, 0, nil
	}
	matcher, err := newSearchMatcher(opts)
	if err != nil {
		return nil, 0, err
	}
	matches, total := searchReplayCompiled(raw, start, modes, matcher, want)
	return matches, total, nil
}

func searchReplayCompiled(raw []byte, start int64, modes []modePoint, m searchMatcher, want int) ([]SearchMatch, int) {
	return searchReplayCompiledWithScratch(nil, raw, start, modes, m, want, nil)
}

func matchRegexStreamFull(ctx context.Context, re *regexp.Regexp, text []byte, want int) ([][2]int, int, bool) {
	var spans [][2]int
	total := 0
	prevMatchEnd := -1
	iters := 0
	for pos := 0; pos <= len(text); {
		if ctx != nil && iters&1023 == 1023 && ctx.Err() != nil {
			return nil, 0, true
		}
		iters++
		loc := re.FindIndex(text[pos:])
		if loc == nil {
			break
		}
		s, e := pos+loc[0], pos+loc[1]
		accept := true
		if e == pos {
			if s == prevMatchEnd {
				accept = false
			}
			_, w := utf8.DecodeRune(text[pos:])
			if w > 0 {
				pos += w
			} else {
				pos = len(text) + 1
			}
		} else {
			pos = e
		}
		prevMatchEnd = e
		if accept {
			total++
			if len(spans) < want {
				spans = append(spans, [2]int{s, e})
			}
		}
	}
	return spans, total, false
}

func matchRegexStreamLine(ctx context.Context, re *regexp.Regexp, text []byte, want int) ([][2]int, int, bool) {
	var spans [][2]int
	total := 0
	for lineIdx, lineStart := 0, 0; ; lineIdx++ {
		nl := bytes.IndexByte(text[lineStart:], '\n')
		lineEnd := len(text)
		if nl >= 0 {
			lineEnd = lineStart + nl
		}
		if ctx != nil && (lineIdx&255 == 255 || lineEnd-lineStart >= 4096) && ctx.Err() != nil {
			return nil, 0, true
		}
		locs := re.FindAllIndex(text[lineStart:lineEnd], -1)
		total += len(locs)
		if len(spans) < want && len(locs) > 0 {
			need := min(len(locs), want-len(spans))
			for i := range need {
				spans = append(spans, [2]int{lineStart + locs[i][0], lineStart + locs[i][1]})
			}
		}
		if nl < 0 {
			break
		}
		lineStart = lineEnd + 1
	}
	return spans, total, false
}

func searchReplayCompiledWithScratch(ctx context.Context, raw []byte, start int64, modes []modePoint, m searchMatcher, want int, sc *searchScratch) ([]SearchMatch, int) {
	if want <= 0 {
		return nil, 0
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, 0
	}
	var v visibleText
	if sc != nil {
		v.text = sc.text[:0]
		v.runs = sc.runs[:0]
	}
	v.feed(raw, start)
	if sc != nil {
		sc.text = v.text
		sc.runs = v.runs
	}
	text := v.text
	var spans [][2]int
	total := 0
	var canceled bool
	switch {
	case !m.opts.Regex && m.opts.CaseSensitive:
		// Literal case-sensitive search: scan directly with SIMD bytes.Index
		// and count remaining hits with bytes.Count.
		spans, total = matchBytesLiteral(text, m.needle, want)
	case !m.opts.Regex && m.asciiFoldQuery && (!v.hasNonASCII || !m.hasUnicodeFolder || (!bytes.Contains(text, []byte("ſ")) && !bytes.Contains(text, []byte("K")))):
		// Case-insensitive literal search where RE2 (?i) is mathematically
		// identical to ASCII lowercasing (either text is pure ASCII, query has
		// none of k/K/s/S, or text contains neither U+017F 'ſ' nor U+212A 'K').
		bp, lower := getSearchLowerBuf(len(text))
		toLowerASCII(lower, text)
		spans, total = matchBytesLiteral(lower, m.lowerNeedle, want)
		putSearchLowerBuf(bp)
	case !m.opts.Regex || m.streamMode == regexStreamFull:
		// Unicode case-insensitive literal fallback or regex without backward
		// anchors (including zero-width-capable patterns like `error|` and `.*`):
		// stream matches with exact stdlib regexp.allMatches stepping.
		spans, total, canceled = matchRegexStreamFull(ctx, m.re, text, want)
	case m.streamMode == regexStreamLine:
		// Backward-anchored single-line regex without \A/\z (`(?m)^`, `\b`, `\B`):
		// stream line-by-line across '\n' boundaries with cancellation checks.
		spans, total, canceled = matchRegexStreamLine(ctx, m.re, text, want)
	default:
		// Rare fallback (text-anchored or multiline-spanning backward-anchored
		// regex): keep FindAllIndex for exact whole-buffer semantics.
		if ctx != nil && ctx.Err() != nil {
			return nil, 0
		}
		locs := m.re.FindAllIndex(text, -1)
		total = len(locs)
		n := min(total, want)
		if n > 0 {
			spans = make([][2]int, n)
			for i := range n {
				spans[i] = [2]int{locs[i][0], locs[i][1]}
			}
		}
	}
	if canceled || total == 0 {
		return nil, 0
	}
	out := make([]SearchMatch, 0, len(spans))
	lineNo := 0
	prevIdx := 0
	for i, loc := range spans {
		startIdx, endIdx := loc[0], loc[1]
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
		m, ok := matchAtLine(text, &v, lineNo, lineStart, lineEnd, startIdx, endIdx, modes)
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

func matchAtLine(text []byte, v *visibleText, li, lineStart, lineEnd, start, end int, modes []modePoint) (SearchMatch, bool) {
	if start < 0 || end > len(text) || start >= len(text) {
		return SearchMatch{}, false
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
	// Bound rune conversion to a byte window around the match so a 1 MiB
	// single-line JSON/bundle log does not allocate 50 full-line []rune slices.
	const maxContextWindowBytes = SearchContextRunes * utf8.UTFMax * 2
	winStart := 0
	if relStart > maxContextWindowBytes {
		winStart = relStart - maxContextWindowBytes
		for winStart < relStart && !utf8.RuneStart(ctx[winStart]) {
			winStart++
		}
	}
	winEnd := len(ctx)
	if maxEnd := relEnd + maxContextWindowBytes; maxEnd < winEnd {
		winEnd = maxEnd
		for winEnd < len(ctx) && !utf8.RuneStart(ctx[winEnd]) {
			winEnd++
		}
	}
	ctx = ctx[winStart:winEnd]
	relStart -= winStart
	relEnd -= winStart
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
	off := v.offsetAt(start)
	return SearchMatch{
		Offset: off,
		Line:   li,
		Column: rs,
		Text:   string(shown),
		Ranges: [][2]int{{rs, re}},
		Match:  string(shown[rs:re]),
		Alt:    altAt(modes, off),
	}, true
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\v' || b == '\f'
}

// offsetRun maps a contiguous range of visible bytes starting at textIdx to
// stream offsets starting at streamOff. Only created when bytes are stripped
// or skipped, avoiding an 8-byte-per-byte offset table over 1 MiB replays.
type offsetRun struct {
	textIdx   int
	streamOff int64
}

// visibleText is the ANSI-stripped stream and sparse stream-offset checkpoints
// for resolving any visible byte's original stream offset in O(log runs).
// feed is incremental: chunk boundaries inside an escape sequence or a UTF-8
// character keep their state and bytes.
type visibleText struct {
	text        []byte
	runs        []offsetRun
	state       int
	hasNonASCII bool
}

func (v *visibleText) recordRun(textIdx int, streamOff int64) {
	if n := len(v.runs); n > 0 {
		last := v.runs[n-1]
		if last.streamOff+int64(textIdx-last.textIdx) == streamOff {
			return
		}
	}
	v.runs = append(v.runs, offsetRun{textIdx: textIdx, streamOff: streamOff})
}

func (v *visibleText) append(b byte, off int64) {
	if b >= 0x80 {
		v.hasNonASCII = true
	}
	v.recordRun(len(v.text), off)
	v.text = append(v.text, b)
}

func (v *visibleText) offsetAt(i int) int64 {
	if len(v.runs) == 0 {
		return 0
	}
	idx := sort.Search(len(v.runs), func(k int) bool { return v.runs[k].textIdx > i }) - 1
	if idx < 0 {
		idx = 0
	}
	r := v.runs[idx]
	return r.streamOff + int64(i-r.textIdx)
}

func (v *visibleText) expandOffsets() []int64 {
	if len(v.text) == 0 {
		return nil
	}
	offs := make([]int64, len(v.text))
	for ri, r := range v.runs {
		end := len(v.text)
		if ri+1 < len(v.runs) {
			end = v.runs[ri+1].textIdx
		}
		for i := r.textIdx; i < end; i++ {
			offs[i] = r.streamOff + int64(i-r.textIdx)
		}
	}
	return offs
}

func (v *visibleText) feed(raw []byte, start int64) {
	if v.state == 0 && v.text == nil {
		v.state = vtGround
	}
	if v.text == nil && len(raw) > 0 {
		v.text = make([]byte, 0, len(raw))
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch v.state {
		case vtGround:
			if (c >= 0x20 && c != 0x7f) || c == '\n' || c == '\t' {
				runStart := i
				var nonASCII byte
				for i < len(raw) {
					b := raw[i]
					if (b >= 0x20 && b != 0x7f) || b == '\n' || b == '\t' {
						nonASCII |= b
						i++
						continue
					}
					break
				}
				if nonASCII&0x80 != 0 {
					v.hasNonASCII = true
				}
				v.recordRun(len(v.text), start+int64(runStart))
				v.text = append(v.text, raw[runStart:i]...)
				i--
				continue
			}
			switch {
			case c == 0x1b:
				v.state = vtEsc
			case c == '\r':
				if i+1 >= len(raw) || raw[i+1] != '\n' {
					v.append('\n', start+int64(i))
				}
			default:
				// Other C0 controls and DEL are not text.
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
