package index

import (
	"context"
	"math"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

// Match is a symbol located in a root; it is the element of /api/symbols
// and /api/definition. Path is absolute.
type Match struct {
	Name      string `json:"name"`
	Kind      Kind   `json:"kind"`
	Path      string `json:"path"`
	Line      int    `json:"line"`
	Column    int    `json:"column"`
	Container string `json:"container"`
	Root      string `json:"root"`
	Lang      Lang   `json:"lang"`
	Score     int    `json:"score,omitempty"`
}

// charMask has one bit per letter (case-folded), digit and '_' present in
// s, plus one bit for any non-ASCII byte. A name can match a query only if
// its mask covers the query's mask.
func charMask(s string) uint64 {
	var m uint64
	for i := 0; i < len(s); i++ {
		c := lowerByte(s[i])
		switch {
		case c >= 'a' && c <= 'z':
			m |= 1 << (c - 'a')
		case c >= '0' && c <= '9':
			m |= 1 << (26 + c - '0')
		case c == '_':
			m |= 1 << 36
		case c >= 0x80:
			m |= 1 << 37
		}
	}
	return m
}

func isUpper(c byte) bool { return c >= 'A' && c <= 'Z' }
func isLower(c byte) bool { return c >= 'a' && c <= 'z' }
func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// isBoundary reports whether name[i] starts a word: the first character,
// after a separator, a lower→upper camel hump, the last capital of an
// acronym before a lower-case letter ("HTTPServer" at 'S'), or a
// letter/digit transition.
func isBoundary(name string, i int) bool {
	if i == 0 {
		return true
	}
	p, c := name[i-1], name[i]
	switch {
	case p == '_' || p == '-' || p == '.' || p == ':' || p == '/' || p == ' ' || p == '$' || p == '~':
		return true
	case isLower(p) && isUpper(c):
		return true
	case isUpper(p) && isUpper(c) && i+1 < len(name) && isLower(name[i+1]):
		return true
	case isDigit(p) != isDigit(c) && (isDigit(p) || isDigit(c)):
		return true
	}
	return false
}

func lowerByte(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

func lowerASCII(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			b := make([]byte, len(s))
			copy(b, s[:i])
			for j := i; j < len(s); j++ {
				b[j] = lowerByte(s[j])
			}
			return string(b)
		}
	}
	return s
}

// The fold helpers compare a name with an already lower-cased query,
// folding ASCII letters only.

func hasPrefixFold(s, ql string) bool {
	if len(s) < len(ql) {
		return false
	}
	for i := 0; i < len(ql); i++ {
		if lowerByte(s[i]) != ql[i] {
			return false
		}
	}
	return true
}

func indexFold(s, ql string) int {
	m := len(ql)
	if m == 0 {
		return 0
	}
	limit := len(s) - m
	if limit < 0 {
		return -1
	}
	c0 := ql[0]
	rest := ql[1:]
	for i := 0; i <= limit; i++ {
		if lowerByte(s[i]) == c0 && hasPrefixFold(s[i+1:], rest) {
			return i
		}
	}
	return -1
}

func indexBoundaryFold(s, ql string) int {
	m := len(ql)
	if m == 0 {
		return 0
	}
	limit := len(s) - m
	if limit < 0 {
		return -1
	}
	c0 := ql[0]
	rest := ql[1:]
	for i := 0; i <= limit; i++ {
		if lowerByte(s[i]) == c0 && isBoundary(s, i) && hasPrefixFold(s[i+1:], rest) {
			return i
		}
	}
	return -1
}

func indexByteFold(s string, from int, c byte) int {
	for i := from; i < len(s); i++ {
		if lowerByte(s[i]) == c {
			return i
		}
	}
	return -1
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func containsFold(s, ql string) bool {
	if isASCII(s) {
		return indexFold(s, ql) >= 0
	}
	return strings.Contains(strings.ToLower(s), ql)
}

// fuzzyScore scores name against the query q (ql is q lower-cased).
// Exact > prefix > word-start substring > subsequence (ASCII case-insensitive); within
// a class, word-boundary hits, consecutive runs, matching case and short
// names score higher.
func fuzzyScore(name, q, ql string) (int, bool) {
	return fuzzyScoreMin(name, q, ql, math.MinInt, nil)
}

// fuzzyScoreMin scores name against q/ql, pruning tiers whose maximum possible
// score is strictly below minScore. Equal-score candidates are never pruned so
// callers can apply exact tie-breaking. lastPos is an optional reusable buffer
// of length >= len(ql) for subsequence scoring.
func fuzzyScoreMin(name, q, ql string, minScore int, lastPos []int) (int, bool) {
	n, m := len(name), len(ql)
	if m == 0 || m > n {
		return 0, false
	}
	short := 64 - min(n, 64) // shorter names score higher
	if n == m {
		if minScore > 11000+short || !hasPrefixFold(name, ql) {
			return 0, false
		}
		s := 10000 + short
		if name == q {
			s += 1000
		}
		return s, true
	}
	maxPrefix := 8000 + short + 800
	maxSubseq := 1000 + short + 92*m
	if minScore > maxPrefix && minScore > maxSubseq {
		return 0, false
	}
	if hasPrefixFold(name, ql) {
		if minScore > maxPrefix {
			return 0, false
		}
		s := 8000 + short
		if strings.HasPrefix(name, q) {
			s += 500
		}
		if isBoundary(name, m) {
			s += 300 // "GetAd" in "GetAdInfo" beats "GetAddress"
		}
		return s, true
	}
	// A substring starting at a word boundary ("Ad" in "GetAdInfo"); a
	// mid-word substring scores like any other subsequence, so "get_ad_list"
	// beats "TargetAdGetter" for "GetAd". Scan past non-boundary matches so
	// "ThreadRead" still hits the boundary "Read" after "Th[read]".
	maxBoundary := 5000 + short + 200
	if minScore > maxBoundary && minScore > maxSubseq {
		return 0, false
	}
	if i := indexBoundaryFold(name, ql); i >= 0 {
		if minScore > maxBoundary {
			return 0, false
		}
		s := 5000 + short - min(i, 32)
		if name[i:i+m] == q {
			s += 200
		}
		return s, true
	}
	if minScore > maxSubseq {
		return 0, false
	}
	return subsequenceScore(name, q, ql, short, lastPos)
}

func subsequenceScore(name, q, ql string, short int, lastPos []int) (int, bool) {
	n, m := len(name), len(ql)
	var stackBuf [32]int
	if cap(lastPos) >= m {
		lastPos = lastPos[:m]
	} else if m <= len(stackBuf) {
		lastPos = stackBuf[:m]
	} else {
		lastPos = make([]int, m)
	}
	// Match whole runes in both passes. Keep byte offsets so the common
	// ASCII case needs no conversion or additional buffer.
	for k := m; k > 0; {
		if ql[k-1] < utf8.RuneSelf {
			k--
			n--
			for n >= 0 && lowerByte(name[n]) != ql[k] {
				n--
			}
		} else {
			_, width := utf8.DecodeLastRuneInString(ql[:k])
			n = strings.LastIndex(name[:n], ql[k-width:k])
			k -= width
		}
		if n < 0 {
			return 0, false
		}
		lastPos[k] = n
	}
	s := 1000 + short
	pos := 0
	for k := 0; k < m; {
		c := ql[k]
		j, width := 0, 1
		if c < utf8.RuneSelf {
			j = indexByteFold(name, pos, c)
		} else {
			_, width = utf8.DecodeRuneInString(ql[k:])
			j = pos + strings.Index(name[pos:], ql[k:k+width])
		}
		if !isBoundary(name, j) && j != pos {
			// Prefer a later word start that still leaves the rest matchable.
			limit := lastPos[k]
			for b := j + 1; b <= limit; b++ {
				if lowerByte(name[b]) == c && isBoundary(name, b) &&
					(width == 1 || name[b:b+width] == ql[k:k+width]) {
					j = b
					break
				}
			}
		}
		if isBoundary(name, j) {
			s += 60
		}
		if j == pos {
			s += 30
		} else if pos > 0 {
			s -= min(j-pos, 15)
		}
		if len(q) == m && name[j:j+width] == q[k:k+width] {
			s += 2
		}
		k += width
		pos = j + width
	}
	return s, true
}

// Each scan visits a file's symbols together. Resolve only files that
// can enter the result, once per file, including negative lookups.
type matchFile struct {
	resolve ResolvePath
	root    string
	file    *fileData
	real    string
}

func (last *matchFile) path(root string, f *fileData) string {
	if root == "" {
		return f.path // current buffer, possibly unsaved
	}
	if last.file != f || last.root != root {
		last.root, last.file = root, f
		last.real = last.resolve(root, filepath.Join(root, filepath.FromSlash(f.path)))
	}
	return last.real
}

type location struct {
	file *fileData
	sym  *entry
	real string
}

func (l location) same(other location) bool {
	return l.real == other.real && l.file.lang == other.file.lang && *l.sym == *other.sym
}

type hit struct {
	location
	score int
	snap  int // index into the searched snapshot list
	order int // source order for ties within a file
}

// better orders hits by higher score, shorter name, name, path, snapshot,
// line and finally source order.
func better(a, b hit) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	if len(a.sym.name) != len(b.sym.name) {
		return len(a.sym.name) < len(b.sym.name)
	}
	if a.sym.name != b.sym.name {
		return a.sym.name < b.sym.name
	}
	if a.file.path != b.file.path {
		return a.file.path < b.file.path
	}
	if a.snap != b.snap {
		return a.snap < b.snap
	}
	if a.sym.line != b.sym.line {
		return a.sym.line < b.sym.line
	}
	return a.order < b.order
}

// topK is a min-heap on "better" holding the best k hits.
type topK struct {
	k    int
	hits []hit
}

func (t *topK) minScore() int {
	if len(t.hits) < t.k || len(t.hits) == 0 {
		return math.MinInt
	}
	return t.hits[0].score
}

func (t *topK) siftUp(j int) {
	h := t.hits
	for j > 0 {
		p := (j - 1) / 2
		if !better(h[p], h[j]) {
			break
		}
		h[p], h[j] = h[j], h[p]
		j = p
	}
}

func (t *topK) siftDown(i int) {
	h := t.hits
	n := len(h)
	for {
		j1 := 2*i + 1
		if j1 >= n || j1 < 0 {
			break
		}
		j := j1
		if j2 := j1 + 1; j2 < n && better(h[j1], h[j2]) {
			j = j2
		}
		if !better(h[i], h[j]) {
			break
		}
		h[i], h[j] = h[j], h[i]
		i = j
	}
}

func (t *topK) offer(h hit) {
	if h.real != "" {
		for i, old := range t.hits {
			if h.same(old.location) {
				if better(h, old) {
					t.hits[i] = h
					t.siftDown(i)
				}
				return
			}
		}
	}
	if len(t.hits) < t.k {
		t.hits = append(t.hits, h)
		t.siftUp(len(t.hits) - 1)
		return
	}
	if len(t.hits) > 0 && better(h, t.hits[0]) {
		t.hits[0] = h
		t.siftDown(0)
	}
}

type rootSnap struct {
	root string
	snap *snapshot
}

// MaxQueryBytes bounds interactive symbol queries and batch lookup names.
const MaxQueryBytes = 256

func splitQualified(query string) (qual, name string) {
	if i := strings.LastIndex(query, "::"); i > 0 && i+2 < len(query) {
		return query[:i], query[i+2:]
	}
	if i := strings.LastIndexByte(query, '.'); i > 0 && i+1 < len(query) {
		return query[:i], query[i+1:]
	}
	return "", query
}

// searchSymbols runs the fuzzy query over the snapshots in parallel.
// A query "Qual.name" or "Qual::name" also requires the container to
// contain "qual" (case-insensitive).
func searchSymbols(ctx context.Context, snaps []rootSnap, query string, limit int, resolve ResolvePath) ([]Match, error) {
	query = strings.TrimSpace(query)
	if query == "" || limit <= 0 {
		return nil, nil
	}
	// Rank across all roots before checking files. A broad query can
	// replace each worker's provisional hits many times before the merge.
	hits, err := rankSymbols(ctx, snaps, query, limit, nil)
	if err == nil && resolve != nil && len(hits) > 0 {
		hits, err = resolveSymbolHits(ctx, snaps, query, limit, hits, resolve)
	}
	if err != nil {
		return nil, err
	}
	sort.Slice(hits, func(i, j int) bool { return better(hits[i], hits[j]) })
	out := make([]Match, len(hits))
	for i, h := range hits {
		out[i] = toMatch(snaps[h.snap].root, h.file, h.sym)
		out[i].Score = h.score
	}
	return out, nil
}

func symbolWorkers(work int) int { return min(runtime.GOMAXPROCS(0), 16, max(1, work)) }

func resolveSymbolHits(ctx context.Context, snaps []rootSnap, query string, limit int, hits []hit, resolve ResolvePath) ([]hit, error) {
	// A path can be valid under a nested root but stale under its parent.
	type fileKey struct{ root, path string }
	byFile := make(map[fileKey][]*hit, len(hits))
	files := make([]fileKey, 0, len(hits))
	for i := range hits {
		h := &hits[i]
		root := snaps[h.snap].root
		key := fileKey{root, filepath.Join(root, filepath.FromSlash(h.file.path))}
		if byFile[key] == nil {
			files = append(files, key)
		}
		byFile[key] = append(byFile[key], h)
	}
	workers := symbolWorkers(len(files))
	var wg sync.WaitGroup
	wg.Add(workers)
	for start := range workers {
		go func() {
			defer wg.Done()
			for i := start; i < len(files) && ctx.Err() == nil; i += workers {
				f := files[i]
				real := resolve(f.root, f.path)
				for _, h := range byFile[f] {
					h.real = real
				}
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	valid := topK{k: limit, hits: make([]hit, 0, len(hits))}
	for _, h := range hits {
		if h.real != "" {
			valid.offer(h)
		}
	}
	// Only a full shortlist can hide replacements for stale or duplicate
	// hits. Reuse both successful and failed checks in the filtered scan.
	if len(hits) == limit && len(valid.hits) < limit {
		return rankSymbols(ctx, snaps, query, limit, func(root, path string) string {
			if group := byFile[fileKey{root, path}]; group != nil {
				return group[0].real
			}
			return resolve(root, path)
		})
	}
	return valid.hits, nil
}

func rankSymbols(ctx context.Context, snaps []rootSnap, query string, limit int, resolve ResolvePath) ([]hit, error) {
	qual, query := splitQualified(query)
	ql := lowerASCII(query)
	qualLower := strings.ToLower(qual)
	qmask := charMask(ql)

	// Size batches from the snapshot's symbol count without a separate
	// pass over all files. Cap their length so uneven roots share the work.
	const chunkSyms = 16 << 10
	type scan struct {
		next  atomic.Int64
		batch int
	}
	scans := make([]scan, len(snaps))
	work := 0
	for i, rs := range snaps {
		files := len(rs.snap.files)
		chunks := max(1, (rs.snap.symbols+chunkSyms-1)/chunkSyms)
		work += min(files, chunks)
		scans[i].batch = min(64, max(1, files/chunks))
	}
	workers := symbolWorkers(work)
	done := ctx.Done() // Avoid contending on ctx.Err for every file.
	var globalMin atomic.Int64
	globalMin.Store(math.MinInt)
	results := make([]*topK, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		t := &topK{k: limit}
		results[w] = t
		wg.Add(1)
		go func() {
			defer wg.Done()
			last := matchFile{resolve: resolve}
			// Members of a container are usually adjacent in source order.
			var lastContainer string
			var qualOK bool
			lastPos := make([]int, len(ql))
			for si := 0; si < len(snaps); {
				files := snaps[si].snap.files
				batch := scans[si].batch
				from := int(scans[si].next.Add(int64(batch))) - batch
				if from >= len(files) {
					si++
					continue
				}
				for _, f := range files[from:min(from+batch, len(files))] {
					select {
					case <-done:
						return
					default:
					}
					floor := max(t.minScore(), int(globalMin.Load()))
					for k := range f.syms {
						e := &f.syms[k]
						if e.mask&qmask != qmask || len(e.name) < len(ql) {
							continue
						}
						if qual != "" && e.container == "" {
							continue
						}
						s, ok := fuzzyScoreMin(e.name, query, ql, floor, lastPos)
						if !ok {
							continue
						}
						if qual != "" {
							if e.container != lastContainer {
								lastContainer = e.container
								qualOK = containsFold(e.container, qualLower)
							}
							if !qualOK {
								continue
							}
						}
						h := hit{score: s, snap: si, order: k, location: location{file: f, sym: e}}
						if resolve != nil {
							if len(t.hits) == limit && !better(h, t.hits[0]) {
								continue
							}
							h.real = last.path(snaps[si].root, f)
							if h.real == "" {
								break
							}
						}
						t.offer(h)
						if nextFloor := int64(t.minScore()); nextFloor > globalMin.Load() {
							for {
								cur := globalMin.Load()
								if nextFloor <= cur || globalMin.CompareAndSwap(cur, nextFloor) {
									break
								}
							}
							floor = int(nextFloor)
						}
					}
				}
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A duplicate can occur in one worker or across several workers.
	best := results[0]
	for _, t := range results[1:] {
		for _, h := range t.hits {
			best.offer(h)
		}
	}
	return best.hits, nil
}

func toMatch(root string, f *fileData, e *entry) Match {
	return Match{
		Name:      e.name,
		Kind:      e.kind,
		Path:      filepath.Join(root, filepath.FromSlash(f.path)),
		Line:      int(e.line),
		Column:    int(e.col),
		Container: e.container,
		Root:      root,
		Lang:      f.lang,
	}
}
