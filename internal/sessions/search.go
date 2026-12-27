package sessions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"loom/internal/agent/providers"
)

const (
	// SearchSnippetRunes bounds one snippet. The hit is centred in it.
	SearchSnippetRunes = 160
	// maxSearchMatches is the number of snippets one session may contribute.
	maxSearchMatches = 3
	// searchAnswerLookahead bounds the matching lines read for an Agent
	// answer once a session has its snippets (S5).
	searchAnswerLookahead = 20
	// maxSearchLine is the largest record the search decodes. A larger line is
	// counted in skipped instead of being copied into an API response.
	maxSearchLine = 1 << 20
	// searchLimitDefault and searchLimitMax bound the number of sessions.
	searchLimitDefault = 50
	searchLimitMax     = 200
)

// Search errors distinct from an internal failure: the API maps them to 400
// and 503 respectively.
var (
	// ErrBadPattern reports a regular expression the user asked for.
	ErrBadPattern = errors.New("正则表达式无效")
	// ErrSearchUnavailable reports that ripgrep could not be started. The
	// search never falls back to an in-process scan.
	ErrSearchUnavailable = errors.New("ripgrep 不可用")
)

// SearchOptions is one full-text search over the indexed transcripts.
type SearchOptions struct {
	// Cached searches the published index without starting or waiting for a scan.
	Cached bool
	// Candidates, when non-nil, searches only these sessions directly without
	// scanning or reading the full index (used by running=1 live search).
	Candidates []Session
	Offset     int // skip this many matching sessions before returning the page

	Query         string
	Limit         int    // sessions; 0 uses the default
	Engine        string // claude, codex or ""
	Regex         bool
	CaseSensitive bool
	RG            string // ripgrep executable
	// Include, when set, limits the search to these sessions (S3: one
	// workspace's transcripts), before ripgrep reads any file.
	Include func(Session) bool
	// Less overrides the result order before pagination. Nil keeps the
	// existing newest-updated order and engine/id tie-break.
	Less func(SearchSession, SearchSession) bool
	// IdentitiesOnly returns every matching identity without snippets or a
	// result-count cap, for a server-side cleanup snapshot.
	IdentitiesOnly bool
	// EarlyStop enables progressive newest-first ripgrep batching and stops
	// launching further batches once Limit newest sessions are fully decided
	// (used by GET /api/sessions/search; disabled for Vault exact-total pages).
	// SearchResult.Truncated remains strictly reserved for context.DeadlineExceeded.
	EarlyStop bool
}

// SearchMatch is one matching user or assistant message.
type SearchMatch struct {
	Role    string    `json:"role"`
	At      time.Time `json:"at,omitzero"`
	Snippet string    `json:"snippet"`
	// Ranges are rune offsets into Snippet, so a multi-byte CJK hit is
	// highlightable without re-encoding the string.
	Ranges [][2]int `json:"ranges"`
	// Offset is the byte offset of the matching record in the transcript:
	// the read-only session page opens there (S2).
	Offset int64 `json:"offset"`
	// By is "argo" for a user message Argo typed itself (FT50-01), set by the
	// server from the run's record; Reason and Error are that record's.
	By     string `json:"by,omitempty"`
	Reason string `json:"reason,omitempty"`
	Error  string `json:"error,omitempty"`
	// Prompt is the native id of the live run's user turn that holds this
	// message (FT10-02: the 「本轮回答」 layer opens that turn), set by the
	// server; empty when the run's turn list no longer reaches it.
	Prompt string `json:"prompt,omitempty"`
}

// SearchSession is one conversation with up to three matching messages.
type SearchSession struct {
	Source  string        `json:"source,omitempty"`
	Home    string        `json:"-"`
	Engine  string        `json:"engine"`
	ID      string        `json:"id"`
	Title   string        `json:"title"`
	CWD     string        `json:"cwd,omitempty"`
	Updated time.Time     `json:"updated"`
	Kind    string        `json:"kind"`
	Matches []SearchMatch `json:"matches"`
	// Run, Terminal and RunWS name the live Argo Agent terminal that runs
	// this session (FT10-02), set by the server; empty otherwise.
	Run      string `json:"run,omitempty"`
	Terminal string `json:"terminal,omitempty"`
	RunWS    string `json:"runWs,omitempty"`
}

// SearchResult is GET /api/sessions/search. Truncated means the total time
// limit was reached; the sessions are what had been found when it hit.
type SearchResult struct {
	Sessions   []SearchSession `json:"sessions"`
	Total      int             `json:"total"`
	NextOffset int             `json:"nextOffset"`
	Truncated  bool            `json:"truncated"`
	MS         int64           `json:"ms"`
	Skipped    int             `json:"skipped"`
	// Scan reports observed source failures while readable transcripts remain
	// searchable; nil preserves the ordinary successful response shape.
	Scan *ScanStatus `json:"scan,omitempty"`
	// FirstMS is the time until the first snippet, measured for the
	// performance report. It is not part of the API shape.
	FirstMS int64 `json:"-"`
}

// searchTarget collects one session's snippets. An Agent answer is usually
// the conclusion the user is looking for, so assistant hits are kept first
// and user hits only fill the remaining places (S5).
type searchTarget struct {
	session   Session
	assistant []SearchMatch
	user      []SearchMatch
	seen      map[messageKey]bool
	pairs     *codexPairs
	// found marks the query terms seen in this session's messages; it is
	// listed only once every term was found (S4: words are ANDed per session).
	found []bool
	// lookahead counts the matching lines read for an answer after the
	// session already had its snippets from user prompts.
	lookahead      int
	identitiesOnly bool
}

// rg opens paths independently of the index. A cached Vault search can
// overlap a refresh or a home move. In that case a captured Claude row
// must identify its session and directory, never a replacement file.
func (s Session) checkSearchHit(line []byte, browse bool) error {
	if s.record.stamp == (providers.TranscriptStamp{}) {
		return nil
	}
	info, err := os.Stat(s.Transcript)
	if err == nil {
		if providers.StampTranscript(info).Identity != s.record.stamp.Identity {
			return ErrSourceChanged
		}
		err = s.CheckRecord(nil, info)
	}
	if !browse || s.Engine != "claude" || !errors.Is(err, ErrSourceChanged) && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var row struct{ SessionID, CWD string }
	if json.Unmarshal(line, &row) == nil && row.SessionID != "" && row.SessionID == s.ID && row.CWD != "" && row.CWD == s.CWD {
		return nil
	}
	return ErrSourceChanged
}

func (t *searchTarget) replay(ctx context.Context, m providers.SearchMessage, offset, end int64) (bool, error) {
	key := searchKey(m)
	if key.id == "" && m.Answer.Source != "" && !t.identitiesOnly && len(t.assistant) < maxSearchMatches {
		// rg may have skipped context records. Resolve the native ID before
		// adding the snippet, even when the named half follows this hit.
		f, stamp, err := t.session.openRecord(ctx)
		if err != nil {
			return false, err
		}
		defer f.Close()
		if t.pairs == nil {
			t.pairs = &codexPairs{}
		}
		if end > stamp.Size {
			return false, ErrSourceChanged
		}
		limit := min(stamp.Size, end+providers.NativeTurnBytes)
		err = t.pairs.scan(ctx, f, false, max(0, offset-providers.NativeTurnBytes), end, limit, maxSearchLine, func(at int64, k messageKey) {
			if at == offset {
				key = k
			}
		})
		t.pairs.prev = t.pairs.prev.Compact()
		if err != nil {
			return false, err
		}
		if err := checkSnapshot(f, stamp); err != nil {
			return false, err
		}
	}
	if key.id == "" {
		return false, nil
	}
	seen := t.seen[key]
	t.seen[key] = true
	return seen, nil
}

// done reports that the session's snippets are final: three Agent answers,
// or three snippets and no answer within the next searchAnswerLookahead
// matching lines. The bound keeps a transcript whose keyword is mostly in
// tool output from costing as much as reading it all.
func (t *searchTarget) done() bool {
	if !t.complete() {
		return false
	}
	if t.identitiesOnly {
		return true
	}
	if len(t.assistant) >= maxSearchMatches {
		return true
	}
	return len(t.assistant)+len(t.user) >= maxSearchMatches && t.lookahead >= searchAnswerLookahead
}

// complete reports that every query term occurs in the session.
func (t *searchTarget) complete() bool {
	for _, ok := range t.found {
		if !ok {
			return false
		}
	}
	return true
}

func (t *searchTarget) matches() []SearchMatch {
	if !t.complete() {
		return nil
	}
	out := append([]SearchMatch{}, t.assistant...)
	for _, m := range t.user {
		if len(out) >= maxSearchMatches {
			break
		}
		out = append(out, m)
	}
	return out
}

type rgEvent struct {
	Type string `json:"type"`
	Data struct {
		Path struct {
			Text string `json:"text"`
		} `json:"path"`
		Lines struct {
			Text string `json:"text"`
		} `json:"lines"`
		AbsoluteOffset int64 `json:"absolute_offset"`
	} `json:"data"`
}

// Search locates candidate records with the packaged ripgrep, then decodes
// only those records and keeps the user/assistant text. Tool arguments, tool
// results, reasoning, system records and harness injections never match.
func (ix *Index) Search(ctx context.Context, opt SearchOptions) (SearchResult, error) {
	start := time.Now()
	result := SearchResult{Sessions: []SearchSession{}}
	finish := func(truncated bool) SearchResult {
		result.Truncated = truncated
		result.MS = time.Since(start).Milliseconds()
		return result
	}
	if strings.TrimSpace(opt.RG) == "" {
		return result, ErrSearchUnavailable
	}
	q, err := compileSearch(opt)
	if err != nil {
		return result, err
	}
	limit := opt.Limit
	if !opt.IdentitiesOnly {
		if limit <= 0 {
			limit = searchLimitDefault
		}
		if limit > searchLimitMax {
			limit = searchLimitMax
		}
	}

	var list []Session
	var status ScanStatus
	switch {
	case opt.Candidates != nil:
		list = opt.Candidates
	case opt.Cached:
		list, status = ix.Snapshot()
	default:
		list, status, err = ix.ListWithStatus(ctx, "")
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return finish(true), nil
		}
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, err
	}
	if len(status.SourceErrors) > 0 {
		result.Scan = &status
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return finish(true), nil
		}
		return result, err
	}
	targets := make(map[string]*searchTarget, len(list))
	paths := make([]string, 0, len(list))
	for _, s := range list {
		if slices.ContainsFunc(status.SourceErrors, func(failure SourceReadError) bool { return failure.affects(s) }) {
			continue // retained metadata is not a readable transcript this pass
		}
		if opt.Engine != "" && s.Engine != opt.Engine {
			continue
		}
		if s.Transcript == "" || opt.Include != nil && !opt.Include(s) {
			continue
		}
		if _, dup := targets[s.Transcript]; dup {
			continue
		}
		targets[s.Transcript] = &searchTarget{session: s, seen: map[messageKey]bool{}, found: make([]bool, len(q.terms)), identitiesOnly: opt.IdentitiesOnly}
		paths = append(paths, s.Transcript)
	}
	if len(paths) == 0 {
		return finish(false), nil
	}

	base := []string{
		"--json", "--no-config", "--no-ignore", "--hidden", "--text",
		"--no-messages", "--with-filename", "--line-number",
	}
	if !opt.CaseSensitive {
		base = append(base, "-i")
	}
	if !opt.Regex {
		base = append(base, "-F")
	}
	for _, p := range q.patterns {
		base = append(base, "-e", p)
	}
	base = append(base, "--")
	var headBuf [4096]byte
	var lineBuf []byte
	var replayErr error
	browse := opt.Cached && opt.Candidates == nil && !opt.IdentitiesOnly
	handle := func(ev rgEvent) {
		if replayErr != nil {
			return
		}
		target := targets[ev.Data.Path.Text]
		if target == nil || target.done() {
			return
		}
		if len(target.assistant)+len(target.user) >= maxSearchMatches {
			target.lookahead++
		}
		line := ev.Data.Lines.Text
		if len(line) > maxSearchLine {
			result.Skipped++
			return
		}
		// Snippets prefer Agent answers (S5), so a transcript is read past
		// its first user hits; a record that cannot add a snippet any more is
		// not decoded (tool output is most of the matching lines).
		head := line[:min(len(line), len(headBuf))]
		switch providers.SearchRecordRole(target.session.Engine, headBuf[:copy(headBuf[:], head)]) {
		case "":
			return
		case "user":
			if len(target.user) >= maxSearchMatches && target.complete() {
				return
			}
		}
		lineBuf = append(lineBuf[:0], line...)
		message, ok := providers.SearchMessageFromJSON(target.session.Engine, lineBuf)
		if !ok {
			return
		}
		replayed, err := target.replay(ctx, message, ev.Data.AbsoluteOffset, ev.Data.AbsoluteOffset+int64(len(line)))
		if err != nil {
			replayErr = err
			return
		}
		if replayed {
			return
		}
		newTerm := false
		for i, term := range q.terms {
			if !target.found[i] && term.MatchString(message.Text) {
				target.found[i] = true
				newTerm = true
			}
		}
		var snippet string
		var ranges [][2]int
		if !opt.IdentitiesOnly && len(target.assistant) < maxSearchMatches && (message.Role == "assistant" || len(target.user) < maxSearchMatches) {
			snippet, ranges = searchSnippet(message.Text, q.any, q.maxLiteralRunes)
		}
		if newTerm || len(ranges) > 0 {
			if err := target.session.checkSearchHit(lineBuf, browse); err != nil {
				replayErr = err
				return
			}
		}
		if snippet == "" || len(ranges) == 0 {
			return
		}
		if result.FirstMS == 0 {
			result.FirstMS = time.Since(start).Milliseconds()
		}
		m := SearchMatch{Role: message.Role, At: message.At, Snippet: snippet, Ranges: ranges, Offset: ev.Data.AbsoluteOffset}
		if message.Role == "assistant" {
			target.assistant = append(target.assistant, m)
		} else {
			target.user = append(target.user, m)
		}
	}
	totalMatches := 0
	acceptHead := func(path, head []byte) bool {
		target := targets[string(path)]
		if target == nil || target.done() {
			return false
		}
		role := providers.SearchRecordRole(target.session.Engine, head)
		if role == "" {
			if len(target.assistant)+len(target.user) >= maxSearchMatches {
				target.lookahead++
			}
			return false
		}
		if role == "user" && len(target.user) >= maxSearchMatches && target.complete() {
			if len(target.assistant)+len(target.user) >= maxSearchMatches {
				target.lookahead++
			}
			return false
		}
		return true
	}
	canEarlyStop := opt.EarlyStop && opt.Candidates == nil && opt.Less == nil && !opt.IdentitiesOnly
	var batches [][]string
	if canEarlyStop {
		batches = rgProgressiveBatches(paths, ix.publishedFileSize)
	} else {
		batches = rgBatches(paths)
	}
	processedFiles := 0
	for bi, batch := range batches {
		if ctx.Err() != nil {
			break
		}
		batchAllDone := func() bool {
			if replayErr != nil {
				return true
			}
			for _, p := range batch {
				if t := targets[p]; t != nil && !t.done() {
					return false
				}
			}
			return true
		}
		if batchAllDone() {
			processedFiles += len(batch)
			continue
		}
		args := append(append([]string{}, base...), batch...)
		tooLong, matches, waitErr, stderr, err := runRGBatchBytesFiltered(ctx, opt.RG, args, func(path []byte) bool {
			t := targets[string(path)]
			return t != nil && !t.done()
		}, acceptHead, batchAllDone, handle)
		result.Skipped += tooLong
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			return result, err
		}
		totalMatches += matches
		if ctx.Err() != nil {
			break
		}
		// A transcript can disappear between the index scan and this batch.
		// rg then exits 2; it is harmless while some batch produced a match,
		// and when a zero-match batch exits 2 we lazily stat only that batch
		// to drop vanished files without paying upfront os.Stat on every search.
		if rgFailed(waitErr, totalMatches) {
			var exit *exec.ExitError
			if errors.As(waitErr, &exit) && exit.ExitCode() == 2 {
				existing := make([]string, 0, len(batch))
				for _, p := range batch {
					if _, statErr := os.Stat(p); statErr == nil {
						existing = append(existing, p)
					}
				}
				if len(existing) < len(batch) {
					if len(existing) == 0 {
						processedFiles += len(batch)
						continue
					}
					result.Skipped -= tooLong
					retryArgs := append(append([]string{}, base...), existing...)
					retryTooLong, retryMatches, retryWaitErr, retryStderr, retryErr := runRGBatchBytes(ctx, opt.RG, retryArgs, func(path []byte) bool {
						t := targets[string(path)]
						return t != nil && !t.done()
					}, handle)
					result.Skipped += retryTooLong
					if retryErr != nil {
						if ctx.Err() != nil {
							break
						}
						return result, retryErr
					}
					totalMatches += retryMatches
					if ctx.Err() != nil {
						break
					}
					if !rgFailed(retryWaitErr, totalMatches) {
						processedFiles += len(batch)
						goto checkBatchStop
					}
					waitErr, stderr = retryWaitErr, retryStderr
				}
			}
			return result, &rgError{err: waitErr, stderr: strings.TrimSpace(stderr)}
		}
		processedFiles += len(batch)
	checkBatchStop:
		if canEarlyStop && bi+1 < len(batches) {
			want := max(0, opt.Offset) + limit
			foundCount := 0
			var boundaryUpdated time.Time
			for _, p := range paths[:processedFiles] {
				t := targets[p]
				if t != nil && len(t.matches()) > 0 {
					foundCount++
					if foundCount == want {
						boundaryUpdated = t.session.Updated
						break
					}
				}
			}
			if foundCount >= want {
				nextPath := batches[bi+1][0]
				if nt := targets[nextPath]; nt != nil && nt.session.Updated.Before(boundaryUpdated) {
					break
				}
			}
		}
	}
	if replayErr != nil && !errors.Is(replayErr, ctx.Err()) {
		return result, replayErr
	}
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return collectSearch(result, targets, limit, true, start, opt.Offset, opt.IdentitiesOnly, opt.Less), nil
		}
		return collectSearch(result, targets, limit, false, start, opt.Offset, opt.IdentitiesOnly, opt.Less), ctx.Err()
	}
	return collectSearch(result, targets, limit, false, start, opt.Offset, opt.IdentitiesOnly, opt.Less), nil
}

// Argv limits for one ripgrep call. Linux ARG_MAX is typically 2 MiB; 256 KiB
// of paths leaves ample room for the environment and the fixed arguments while
// keeping the number of processes small. A single path is at most 4096 bytes.
const (
	rgBatchMaxBytes       = 256 << 10
	rgBatchMaxFiles       = 512
	rgLargeTranscriptSize = 4 << 20
)

// rgProgressiveBatches ramps batch sizes (32 -> 64 -> 128 -> 256 -> 512) and
// isolates large (>= 4 MiB) transcripts into 1-file batches so batchAllDone()
// terminates rg as soon as that transcript's 3 snippets are collected.
func rgProgressiveBatches(paths []string, sizeOf func(string) int64) [][]string {
	steps := []int{32, 64, 128, 256, rgBatchMaxFiles}
	stepIdx := 0
	curCap := steps[0]
	var out [][]string
	var cur []string
	bytes := 0
	flush := func() {
		if len(cur) > 0 {
			out = append(out, cur)
			cur, bytes = nil, 0
			if stepIdx+1 < len(steps) {
				stepIdx++
				curCap = steps[stepIdx]
			}
		}
	}
	for _, p := range paths {
		if sizeOf != nil && sizeOf(p) >= rgLargeTranscriptSize {
			flush()
			out = append(out, []string{p})
			continue
		}
		n := len(p) + 1
		if len(cur) > 0 && (bytes+n > rgBatchMaxBytes || len(cur) >= curCap) {
			flush()
		}
		cur = append(cur, p)
		bytes += n
	}
	flush()
	return out
}

// rgBatches partitions paths so each rg invocation stays below the argv limits.
func rgBatches(paths []string) [][]string {
	var out [][]string
	var cur []string
	bytes := 0
	for _, p := range paths {
		n := len(p) + 1
		if len(cur) > 0 && (bytes+n > rgBatchMaxBytes || len(cur) >= rgBatchMaxFiles) {
			out = append(out, cur)
			cur, bytes = nil, 0
		}
		cur = append(cur, p)
		bytes += n
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// runRGBatch runs one rg invocation and feeds every match event to handle.
func runRGBatch(ctx context.Context, rg string, args []string, want func(string) bool, handle func(rgEvent)) (tooLongCount, matches int, waitErr error, stderrText string, err error) {
	return runRGBatchBytes(ctx, rg, args, func(path []byte) bool {
		return want(string(path))
	}, handle)
}

var rgLinesTextMarker = []byte(`"lines":{"text":"`)

// extractRGLinesTextHead decodes up to len(dst) unescaped UTF-8 bytes of the
// ripgrep event's `data.lines.text` JSON string without unmarshaling the full
// event. Any `\u` escape or unexpected syntax returns ok=false so the caller
// falls back to standard json.Unmarshal.
func extractRGLinesTextHead(raw, dst []byte) (n int, ok bool) {
	idx := bytes.Index(raw, rgLinesTextMarker)
	if idx < 0 {
		return 0, false
	}
	s := raw[idx+len(rgLinesTextMarker):]
	out := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '"' {
			return out, true
		}
		if c == '\\' {
			i++
			if i >= len(s) {
				return 0, false
			}
			var dec byte
			switch s[i] {
			case '"', '\\', '/':
				dec = s[i]
			case 'b':
				dec = '\b'
			case 'f':
				dec = '\f'
			case 'n':
				dec = '\n'
			case 'r':
				dec = '\r'
			case 't':
				dec = '\t'
			default:
				return 0, false // \uXXXX or unknown: fall back to json.Unmarshal
			}
			if out < len(dst) {
				dst[out] = dec
				out++
			}
			if out >= len(dst) {
				return out, true
			}
			continue
		}
		if c < 0x20 {
			return 0, false
		}
		if out < len(dst) {
			dst[out] = c
			out++
		}
		if out >= len(dst) {
			return out, true
		}
	}
	return 0, false
}

func runRGBatchBytes(ctx context.Context, rg string, args []string, want func([]byte) bool, handle func(rgEvent)) (tooLongCount, matches int, waitErr error, stderrText string, err error) {
	return runRGBatchBytesFiltered(ctx, rg, args, want, nil, nil, handle)
}

func runRGBatchBytesFiltered(ctx context.Context, rg string, args []string, want func([]byte) bool, acceptHead func(path, head []byte) bool, allDone func() bool, handle func(rgEvent)) (tooLongCount, matches int, waitErr error, stderrText string, err error) {
	batchCtx, cancelBatch := context.WithCancel(ctx)
	defer cancelBatch()
	cmd := exec.CommandContext(batchCtx, rg, args...)
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, 0, nil, "", fmt.Errorf("%w：%v", ErrSearchUnavailable, err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return 0, 0, nil, "", fmt.Errorf("%w：%v", ErrSearchUnavailable, err)
	}
	// rg --json writes one JSON event per line. Read it with a hard cap: one
	// transcript line can be arbitrarily large, and decoding the whole event
	// before checking maxSearchLine would let a single record allocate its
	// full size in loomd.
	r := consumeReaderPool.Get().(*bufio.Reader)
	r.Reset(stdout)
	defer func() {
		r.Reset(nil)
		consumeReaderPool.Put(r)
	}()
	var scratch []byte
	var headScratch [4096]byte
	stoppedEarly := false
	for {
		var raw []byte
		var tooLong bool
		var readErr error
		raw, scratch, tooLong, readErr = readRGLineInto(r, maxSearchLine+64<<10, scratch)
		if ctx.Err() != nil {
			break
		}
		if tooLong {
			tooLongCount++
		} else if len(raw) > 0 {
			// Read just type and path before considering the much larger line.
			if path, ok := rgMatchPathBytes(raw); ok {
				matches++
				if want(path) {
					skipUnmarshal := false
					if acceptHead != nil && len(raw) <= maxSearchLine {
						if hn, hok := extractRGLinesTextHead(raw, headScratch[:]); hok && !acceptHead(path, headScratch[:hn]) {
							skipUnmarshal = true
						}
					}
					if !skipUnmarshal {
						var ev rgEvent
						if json.Unmarshal(raw, &ev) == nil {
							handle(ev)
						}
					}
					if allDone != nil && allDone() {
						stoppedEarly = true
						_ = stdout.Close()
						cancelBatch()
						break
					}
				}
			}
		}
		if readErr != nil {
			break
		}
	}
	waitErr = cmd.Wait()
	if stoppedEarly && ctx.Err() == nil {
		waitErr = nil
	}
	return tooLongCount, matches, waitErr, stderr.String(), nil
}

// rgError is a ripgrep run that failed. Its stderr (a bad pattern, an
// unreadable file) is the error response's detail; the summary says only
// that the search tool failed and how (apierr).
type rgError struct {
	err    error
	stderr string
}

func (e *rgError) Error() string {
	if e.stderr != "" {
		return "ripgrep 搜索失败：" + e.stderr
	}
	return "ripgrep 搜索失败：" + e.err.Error()
}

func (e *rgError) Unwrap() error { return e.err }

// Summary names the exit status; the stderr stays in Error.
func (e *rgError) Summary() string {
	var exit *exec.ExitError
	if errors.As(e.err, &exit) && exit.ExitCode() >= 0 {
		return fmt.Sprintf("ripgrep 搜索失败（退出码 %d）", exit.ExitCode())
	}
	return "ripgrep 搜索失败"
}

// Code is the error response's machine code.
func (e *rgError) Code() string { return "rg_failed" }

var (
	rgMatchPathPrefix = []byte(`{"type":"match","data":{"path":{"text":"`)
	rgBeginPrefix     = []byte(`{"type":"begin",`)
	rgEndPrefix       = []byte(`{"type":"end",`)
	rgSummaryPrefix   = []byte(`{"type":"summary",`)
	rgContextPrefix   = []byte(`{"type":"context",`)
)

// rgMatchPathFast handles ripgrep's standard JSON field ordering without
// allocating or creating a json.Decoder. Any escaped path, control byte,
// invalid UTF-8, unexpected closing token, or reordered JSON falls back to
// rgMatchPathDecode.
func rgMatchPathFast(raw []byte) (path []byte, decided, ok bool) {
	if bytes.HasPrefix(raw, rgMatchPathPrefix) {
		rest := raw[len(rgMatchPathPrefix):]
		hasNonASCII := false
		for i := 0; i < len(rest); i++ {
			c := rest[i]
			if c == '"' {
				if i+1 < len(rest) && rest[i+1] == '}' {
					p := rest[:i]
					if hasNonASCII && !utf8.Valid(p) {
						return nil, false, false
					}
					return p, true, true
				}
				return nil, false, false
			}
			if c == '\\' || c < 0x20 {
				return nil, false, false
			}
			if c >= utf8.RuneSelf {
				hasNonASCII = true
			}
		}
		return nil, false, false
	}
	if bytes.HasPrefix(raw, rgBeginPrefix) ||
		bytes.HasPrefix(raw, rgEndPrefix) ||
		bytes.HasPrefix(raw, rgSummaryPrefix) ||
		bytes.HasPrefix(raw, rgContextPrefix) {
		return nil, true, false
	}
	return nil, false, false
}

func rgMatchPathBytes(raw []byte) ([]byte, bool) {
	if path, decided, ok := rgMatchPathFast(raw); decided {
		return path, ok
	}
	path, ok := rgMatchPathDecode(raw)
	if !ok {
		return nil, false
	}
	return []byte(path), true
}

// rgMatchPath reads the event envelope without decoding a match's lines.
// The decoder handles escaped paths and arbitrary JSON field ordering. If path
// appears after lines it skips those values normally; ripgrep normally emits
// type and path first, allowing us to stop before scanning the message.
func rgMatchPath(raw []byte) (string, bool) {
	if path, decided, ok := rgMatchPathFast(raw); decided {
		if !ok {
			return "", false
		}
		return string(path), true
	}
	return rgMatchPathDecode(raw)
}

func rgMatchPathDecode(raw []byte) (string, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return "", false
	}
	kind, path := "", ""
	found := false
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return "", false
		}
		key, ok := t.(string)
		if !ok {
			return "", false
		}
		switch key {
		case "type":
			if d.Decode(&kind) != nil || kind != "match" {
				return "", false
			}
			if found {
				return path, true
			}
		case "data":
			if t, err := d.Token(); err != nil || t != json.Delim('{') {
				return "", false
			}
			for d.More() {
				t, err := d.Token()
				if err != nil {
					return "", false
				}
				key, ok := t.(string)
				if !ok {
					return "", false
				}
				if key == "path" {
					var p struct {
						Text string `json:"text"`
					}
					if d.Decode(&p) != nil {
						return "", false
					}
					path, found = p.Text, true
					if kind == "match" {
						return path, true
					}
				} else {
					var ignored json.RawMessage
					if d.Decode(&ignored) != nil {
						return "", false
					}
				}
			}
			if _, err := d.Token(); err != nil {
				return "", false
			}
		default:
			var ignored json.RawMessage
			if d.Decode(&ignored) != nil {
				return "", false
			}
		}
	}
	return path, kind == "match" && found
}

// readRGLine reads one '\n'-terminated line from r, buffering at most limit
// bytes. A longer line is consumed and discarded; tooLong reports it so the
// caller can count it as skipped without ever holding the whole line.
func readRGLine(r *bufio.Reader, limit int) (line []byte, tooLong bool, err error) {
	line, _, tooLong, err = readRGLineInto(r, limit, nil)
	return line, tooLong, err
}

// readRGLineInto reads one '\n'-terminated line from r. When the line fits in
// a single bufio.Reader slice and within limit, it returns that slice directly
// without copying. Multi-chunk lines reuse scratch.
func readRGLineInto(r *bufio.Reader, limit int, scratch []byte) (line, nextScratch []byte, tooLong bool, err error) {
	chunk, readErr := r.ReadSlice('\n')
	if !errors.Is(readErr, bufio.ErrBufferFull) {
		if len(chunk) > limit {
			return nil, scratch, true, readErr
		}
		return chunk, scratch, false, readErr
	}
	buf := scratch[:0]
	if len(chunk) <= limit {
		buf = append(buf, chunk...)
	} else {
		tooLong = true
	}
	for {
		chunk, readErr = r.ReadSlice('\n')
		if !tooLong && len(buf)+len(chunk) <= limit {
			buf = append(buf, chunk...)
		} else {
			tooLong = true
			buf = buf[:0]
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if tooLong {
			return nil, buf[:0], true, readErr
		}
		return buf, buf, false, readErr
	}
}

// searchQuery is a compiled query: patterns go to ripgrep (-e each), any
// finds every hit for the snippet, terms[i] tells whether a message has
// term i.
type searchQuery struct {
	patterns        []string
	any             *regexp.Regexp
	terms           []*regexp.Regexp
	maxLiteralRunes int
}

// compileSearch validates the query before ripgrep runs, so an invalid
// regular expression is a 400 instead of an empty result. A literal query is
// split into terms (searchTerms); a regular expression is one term.
func compileSearch(opt SearchOptions) (searchQuery, error) {
	var q searchQuery
	flags := ""
	if !opt.CaseSensitive {
		flags = "(?i)"
	}
	var exprs []string
	if opt.Regex {
		if opt.Query == "" {
			return q, fmt.Errorf("%w：搜索词不能为空", ErrBadPattern)
		}
		q.patterns = []string{opt.Query}
		exprs = []string{opt.Query}
	} else {
		q.patterns = searchTerms(opt.Query)
		if len(q.patterns) == 0 {
			return q, fmt.Errorf("%w：搜索词不能为空", ErrBadPattern)
		}
		for _, t := range q.patterns {
			if n := utf8.RuneCountInString(t); n > q.maxLiteralRunes {
				q.maxLiteralRunes = n
			}
			exprs = append(exprs, regexp.QuoteMeta(t))
		}
	}
	for _, e := range exprs {
		re, err := regexp.Compile(flags + e)
		if err != nil {
			return q, fmt.Errorf("%w：%v", ErrBadPattern, err)
		}
		q.terms = append(q.terms, re)
	}
	// Longest first, so one term inside another highlights the longer one.
	sorted := append([]string{}, exprs...)
	sort.SliceStable(sorted, func(i, j int) bool { return len(sorted[i]) > len(sorted[j]) })
	any, err := regexp.Compile(flags + "(?:" + strings.Join(sorted, ")|(?:") + ")")
	if err != nil {
		return q, fmt.Errorf("%w：%v", ErrBadPattern, err)
	}
	q.any = any
	return q, nil
}

// searchTerms splits a literal query at white space (S4); a phrase in
// quotes ("…", “…”, 「…」) stays one term. Repeated terms count once.
func searchTerms(query string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(t string) {
		if t = strings.TrimSpace(t); t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	closers := map[rune]rune{'"': '"', '“': '”', '「': '」'}
	rs := []rune(query)
	for i := 0; i < len(rs); {
		r := rs[i]
		if unicode.IsSpace(r) {
			i++
			continue
		}
		if c, ok := closers[r]; ok {
			if end := indexRune(rs[i+1:], c); end >= 0 {
				add(string(rs[i+1 : i+1+end]))
				i += end + 2
				continue
			}
		}
		j := i
		for j < len(rs) && !unicode.IsSpace(rs[j]) {
			j++
		}
		add(string(rs[i:j]))
		i = j
	}
	if len(out) == 0 {
		add(query)
	}
	return out
}

func indexRune(rs []rune, r rune) int {
	for i, x := range rs {
		if x == r {
			return i
		}
	}
	return -1
}

// rgFailed tells a real ripgrep failure from exit 1 (no match). Files that
// disappear between the scan and the search make exit 2 harmless as long as
// the run produced match events.
func rgFailed(err error, matches int) bool {
	if err == nil {
		return false
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode() != 1 && (exit.ExitCode() != 2 || matches == 0)
	}
	return true
}

func collectSearch(result SearchResult, targets map[string]*searchTarget, limit int, truncated bool, start time.Time, offset int, identitiesOnly bool, less func(SearchSession, SearchSession) bool) SearchResult {
	out := make([]SearchSession, 0, len(targets))
	for _, t := range targets {
		if identitiesOnly {
			if !t.complete() {
				continue
			}
		} else if len(t.matches()) == 0 {
			continue
		}
		item := SearchSession{
			Source: SessionSource(t.session), Home: t.session.Home,
			Engine: t.session.Engine, ID: t.session.ID, Title: t.session.Title,
			CWD: t.session.CWD, Updated: t.session.Updated, Kind: t.session.Kind,
		}
		if !identitiesOnly {
			item.Matches = t.matches()
		}
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool {
		if less != nil {
			return less(out[i], out[j])
		}
		if !out[i].Updated.Equal(out[j].Updated) {
			return out[i].Updated.After(out[j].Updated)
		}
		if out[i].Engine != out[j].Engine {
			return out[i].Engine < out[j].Engine
		}
		if out[i].ID != out[j].ID {
			return out[i].ID < out[j].ID
		}
		return out[i].Source < out[j].Source
	})
	result.Total = len(out)
	if identitiesOnly {
		result.Sessions = out
		result.Truncated = truncated
		result.MS = time.Since(start).Milliseconds()
		return result
	}
	offset = max(0, offset)
	end := min(len(out), offset+limit)
	if end < len(out) {
		result.NextOffset = end
	}
	out = out[min(offset, len(out)):end]
	result.Sessions = out
	result.Truncated = truncated
	result.MS = time.Since(start).Milliseconds()
	return result
}

// cleanSearchSnippetText replaces C0/C1 control characters with spaces and
// normalizes invalid UTF-8 bytes to U+FFFD, matching []rune(text) + IsControl
// without allocating when text is already clean.
func cleanSearchSnippetText(text string) string {
	for i := 0; i < len(text); {
		b := text[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b != 0x7f {
				i++
				continue
			}
		} else {
			r, size := utf8.DecodeRuneInString(text[i:])
			if !(r == utf8.RuneError && size == 1) && !unicode.IsControl(r) {
				i += size
				continue
			}
		}
		var sb strings.Builder
		sb.Grow(len(text))
		sb.WriteString(text[:i])
		for i < len(text) {
			b := text[i]
			if b < utf8.RuneSelf {
				if b < 0x20 || b == 0x7f {
					sb.WriteByte(' ')
				} else {
					sb.WriteByte(b)
				}
				i++
				continue
			}
			r, size := utf8.DecodeRuneInString(text[i:])
			if r == utf8.RuneError && size == 1 {
				sb.WriteRune(utf8.RuneError)
			} else if unicode.IsControl(r) {
				sb.WriteByte(' ')
			} else {
				sb.WriteString(text[i : i+size])
			}
			i += size
		}
		return sb.String()
	}
	return text
}

// searchSnippet cleans control characters, centres the first hit in about
// 160 runes and returns the rune ranges of every hit still visible.
func searchSnippet(text string, re *regexp.Regexp, maxLiteralRunes int) (string, [][2]int) {
	clean := cleanSearchSnippetText(text)
	var first []int
	var byteMatches [][]int
	if maxLiteralRunes > 0 {
		first = re.FindStringIndex(clean)
		if first == nil {
			return "", nil
		}
	} else {
		byteMatches = re.FindAllStringIndex(clean, SearchSnippetRunes+2)
		if len(byteMatches) == 0 {
			return "", nil
		}
		first = byteMatches[0]
	}

	hitRunes := utf8.RuneCountInString(clean[first[0]:first[1]])
	size := SearchSnippetRunes
	if hitRunes > size {
		size = hitRunes
	}
	wantBefore := (size - hitRunes) / 2
	startByte, before := first[0], 0
	for before < wantBefore && startByte > 0 {
		_, w := utf8.DecodeLastRuneInString(clean[:startByte])
		startByte -= w
		before++
	}
	wantAfter := size - before - hitRunes
	endByte, after := first[1], 0
	for after < wantAfter && endByte < len(clean) {
		_, w := utf8.DecodeRuneInString(clean[endByte:])
		endByte += w
		after++
	}
	if extra := wantAfter - after; extra > 0 && startByte > 0 {
		for extra > 0 && startByte > 0 {
			_, w := utf8.DecodeLastRuneInString(clean[:startByte])
			startByte -= w
			before++
			extra--
		}
	}

	shift := 0
	prefix, suffix := "", ""
	if startByte > 0 {
		prefix, shift = "…", 1
	}
	if endByte < len(clean) {
		suffix = "…"
	}

	ranges := make([][2]int, 1, 4)
	ranges[0] = [2]int{before + shift, before + hitRunes + shift}

	if maxLiteralRunes > 0 {
		if first[1] < endByte {
			limitByte := endByte
			for rem := maxLiteralRunes; rem > 0 && limitByte < len(clean); rem-- {
				_, w := utf8.DecodeRuneInString(clean[limitByte:])
				limitByte += w
			}
			tail := clean[first[1]:limitByte]
			lastByte, lastRune := 0, before+hitRunes
			for _, m := range re.FindAllStringIndex(tail, -1) {
				if first[1]+m[1] > endByte {
					break
				}
				startRune := lastRune + utf8.RuneCountInString(tail[lastByte:m[0]])
				endRune := startRune + utf8.RuneCountInString(tail[m[0]:m[1]])
				ranges = append(ranges, [2]int{startRune + shift, endRune + shift})
				lastByte, lastRune = m[1], endRune
			}
		}
	} else {
		lastByte, lastRune := first[1], before+hitRunes
		for _, m := range byteMatches[1:] {
			if m[1] > endByte {
				break
			}
			startRune := lastRune + utf8.RuneCountInString(clean[lastByte:m[0]])
			endRune := startRune + utf8.RuneCountInString(clean[m[0]:m[1]])
			ranges = append(ranges, [2]int{startRune + shift, endRune + shift})
			lastByte, lastRune = m[1], endRune
		}
	}

	return prefix + clean[startByte:endByte] + suffix, ranges
}
