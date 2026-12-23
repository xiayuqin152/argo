package providers

import (
	"context"
	"errors"
	"io"
	"os"
	"sort"
	"strings"
	"time"
)

// A cumulative balance identifies a charge within one rollout. A response
// ID also identifies the same charge in another copy of that rollout.
type codexReport struct {
	last, sum codexTokens
	callModel string // per-call fallback, never a selection for later calls
	ordinal   int64
	hash      uint64
	response  bool
}

func (t codexTokens) withTotal() codexTokens {
	if t.Gross == 0 {
		t.Gross = t.Input + t.Output
	}
	return t
}

func countReport(ordinal float64, last, sum codexTokens) codexReport {
	n := tokenCount(ordinal)
	if float64(n) != ordinal {
		n = 0
	}
	// Native counts can overstate a split. Wait for input before
	// bounding it. Responses are checked before claiming an ID.
	if last.hasInput {
		last = last.normalized()
	}
	if sum.hasInput {
		sum = sum.normalized()
	}
	return codexReport{ordinal: n, last: last, sum: sum.withTotal()}
}

func responseReport(key string, last, sum codexTokens) codexReport {
	r := codexReport{response: true, last: last, sum: sum.withTotal()}
	if strings.TrimSpace(key) != "" {
		r.hash = usageHash('r', key)
	}
	return r
}

type cacheSource uint8

// Stored per field in the usage cursor, including explicit zeroes.
const (
	cacheUnknown cacheSource = iota
	cacheExplicit
	cacheCumulative
	cacheAdjusted // identified amendment, survives a replay of the original call
)

func (s cacheSource) direct() bool { return s == cacheExplicit || s == cacheAdjusted }

func (c *CodexCall) complete() bool {
	return c.BaseTotal >= 0 && c.BaseTotal+c.measuredInput()+c.Output == c.Total
}

func (c *CodexCall) amount() int64 {
	return c.Input + c.CacheRead + c.CacheWrite + c.Output
}

func (c *CodexCall) parts() codexTokens {
	i := c.measuredInput()
	return codexTokens{Input: i, Output: c.Output, Read: c.CacheRead + c.PendingRead, Write: c.CacheWrite + c.PendingWrite,
		hasInput: i > 0 || c.Total > 0 && c.complete(), hasOutput: c.Output > 0 || c.Total > 0 && c.complete(),
		Cached: c.ReadSource != cacheUnknown, Written: c.WriteSource != cacheUnknown}
}

func (c *CodexCall) base() codexTokens {
	return codexTokens{Gross: c.BaseTotal, Input: c.BaseInput, Output: c.BaseTotal - c.BaseInput, Read: c.BaseRead, Write: c.BaseWrite}
}

func (c *CodexCall) setBase(b codexTokens) {
	c.BaseTotal, c.BaseInput, c.BaseRead, c.BaseWrite = b.Gross, b.Input, b.Read, b.Write
	c.Gap = false
}

func (c *CodexCall) balance() codexTokens {
	if !c.complete() {
		return codexTokens{Gross: -1}
	}
	i := c.BaseInput + c.measuredInput()
	return codexTokens{Gross: c.Total, Input: i, Output: c.Total - i, Read: c.BaseRead + c.CacheRead, Write: c.BaseWrite + c.CacheWrite}
}

// A late detail may change the prefix of another call. Re-derive just the
// fields that came from cumulative counters. A direct zero is authoritative.
func splitField(kind cacheSource, present bool, value int64, reported bool, total, base int64, source *cacheSource, saved *int64) (int64, bool) {
	if present && (*source != cacheAdjusted || kind == cacheAdjusted) {
		*source, *saved = kind, 0
		return value, true
	}
	// The total can precede a downward correction to the prefix.
	if !source.direct() && reported {
		*source, *saved = cacheCumulative, total
	}
	if *source == cacheCumulative {
		return max(0, *saved-base), true
	}
	return 0, false
}

func (c *CodexCall) baseFor(t codexTokens) codexTokens {
	b := c.base()
	// After a gap an undivided thread split sits in the prefix. Move
	// a newly identified share out before adding the call's own share.
	if c.Gap && t.Cached && c.ReadSource == cacheCumulative {
		b.Read = max(0, c.ThreadRead-t.Read)
	}
	if c.Gap && t.Written && c.WriteSource == cacheCumulative {
		b.Write = max(0, c.ThreadWrite-t.Write)
	}
	return b
}

func (c *CodexCall) split(t, sum codexTokens, kind cacheSource) codexTokens {
	b := c.baseFor(t)
	c.BaseRead, c.BaseWrite = b.Read, b.Write
	t.Read, t.Cached = splitField(kind, t.Cached, t.Read, sum.Cached, sum.Read, c.BaseRead, &c.ReadSource, &c.ThreadRead)
	t.Write, t.Written = splitField(kind, t.Written, t.Write, sum.Written, sum.Write, c.BaseWrite, &c.WriteSource, &c.ThreadWrite)
	if c.BaseTotal < 0 {
		if c.ReadSource == cacheCumulative {
			t.Read, t.Cached = 0, false
		}
		if c.WriteSource == cacheCumulative {
			t.Write, t.Written = 0, false
		}
	}
	if c.WriteSource.direct() && c.ReadSource == cacheCumulative {
		if input := max(t.Input, c.measuredInput()); input > 0 {
			t.Read = min(t.Read, max(0, input-t.withCache(c.parts()).Write))
		}
	}
	if t.hasInput {
		t = t.normalized()
	}
	return t
}

func (t codexTokens) matchesAmounts(base, last codexTokens) bool {
	return (!t.hasInput || !last.hasInput || t.Input-base.Input == last.Input) &&
		(!t.hasOutput || !last.hasOutput || t.Output-base.Output == last.Output)
}

// Only infer omitted amounts from a measured advance. A conflicting
// cache-only report can be the first visible call after a missing prefix.
func (c *CodexCall) merge(r codexReport, kind cacheSource) UsageCounters {
	t, sum := r.last, r.sum
	if r.hash != 0 {
		c.ResponseHash = r.hash
	}
	if c.Ordinal == 0 {
		c.Ordinal = r.ordinal
	}
	parts := t
	if !c.Inferred {
		parts = t.withAmounts(c.parts())
	}
	if c.BaseTotal < 0 && parts.Input+parts.Output == sum.Gross {
		c.setBase(codexTokens{})
	}
	b := c.base()
	whole := sum.hasInput && sum.hasOutput && sum.Input+sum.Output == sum.Gross
	split := !parts.hasInput && !parts.hasOutput && parts.Gross == 0
	match := b.Gross >= 0 && sum.matches(b, parts) && (!split ||
		(!sum.Cached || !parts.Cached || sum.Read-b.Read == parts.Read) &&
			(!sum.Written || !parts.Written || sum.Write-b.Write == parts.Write))
	inferred := false
	if match && whole && sum.Input >= b.Input && sum.Output >= b.Output {
		inferred = !t.hasInput && !t.hasOutput && (c.measuredInput() == 0 || c.Inferred)
		t = t.withAmounts(codexTokens{Input: sum.Input - b.Input, Output: sum.Output - b.Output, hasInput: true, hasOutput: true})
	} else if !match {
		// A measured end after a gap anchors the next advance without
		// charging the unseen prefix to this one.
		if whole && parts.hasInput && parts.hasOutput && sum.Input >= parts.Input && sum.Output >= parts.Output {
			parts = parts.withCache(c.parts())
			c.setBase(codexTokens{Gross: sum.Gross - parts.Input - parts.Output, Input: sum.Input - parts.Input,
				Read: max(0, sum.Read-parts.Read), Write: max(0, sum.Write-parts.Write)})
			c.Gap = c.BaseTotal > 0
		} else if split || parts.hasInput && parts.hasOutput {
			c.BaseTotal = -1
		}
		if c.BaseTotal >= 0 && !whole {
			sum = codexTokens{}
		}
	}
	incoming := c.split(t, sum, kind).counters()
	incoming.Inferred = inferred
	c.UsageCounters = c.MergeCodex(incoming)
	return incoming
}

// A measured advance can also resolve a preceding estimate. Price
// that prefix in its original model before charging the new call.
func (c *CodexCall) resolvePrefix(r codexReport) {
	sum, last := r.sum, r.last
	if c.BaseTotal < 0 || !sum.hasInput || !sum.hasOutput || !last.hasInput || !last.hasOutput ||
		sum.Input+sum.Output != sum.Gross || last.Input+last.Output != sum.Gross-c.Total {
		return
	}
	end := codexTokens{Gross: c.Total, Input: sum.Input - last.Input, Output: sum.Output - last.Output, hasInput: true, hasOutput: true}
	if end.Input < c.BaseInput || end.Output < c.BaseTotal-c.BaseInput ||
		!end.matchesAmounts(c.base(), c.parts()) {
		return
	}
	if sum.Cached && last.Cached && sum.Read >= last.Read {
		end.Read, end.Cached = sum.Read-last.Read, true
	}
	if sum.Written && last.Written && sum.Write >= last.Write {
		end.Write, end.Written = sum.Write-last.Write, true
	}
	c.merge(codexReport{last: codexTokens{Gross: c.Total - c.BaseTotal}, sum: end}, cacheExplicit)
}

type codexResult uint8

const (
	ignoredCall codexResult = iota
	timingOnly
	currentCall
)

// Observers get the original bucket and its previous counters. Only the
// current report can supply a new completion time or context window.
type codexEmit func(call *CodexCall, before CodexCall, incoming UsageCounters, current bool)

func (emit codexEmit) correction(call *CodexCall, before CodexCall) {
	emit(call, before, UsageCounters{}, false)
}

// Totals are ordered within one rollout, not globally. Keep the calls for
// this read together so a batch of corrections can amend them in place.
// Only the cursor, pending observation and compact response IDs survive EOF.
type codexLedger struct {
	*CodexCall
	Pending                  *CodexCall
	LastOrdinal              int64
	past                     []*CodexCall
	fixed                    []cacheRoom
	ids                      map[uint64]int
	ordinals                 map[int64][]*CodexCall
	unmeasured               []*CodexCall
	evicted, segment         int
	savedOrdinal             int64
	resumed, local, unpriced bool
	start                    int64
	initialModel, initialCWD string
	tail                     bool
	dirty                    int
	notify                   codexEmit
}

func (s *codexLedger) at(i int) *CodexCall {
	if i == len(s.past) {
		return s.CodexCall
	}
	return s.past[i]
}

func (s *codexLedger) compact() {
	s.settle(len(s.past))
	s.savedOrdinal, s.unmeasured = s.LastOrdinal, nil
	if n := len(s.past); n > 1 {
		p := s.past[n-1]
		s.past = []*CodexCall{p}
		s.evicted += n - 1
	}
	s.ordinals, s.fixed = nil, nil
}

func (s *codexLedger) prior(level int64) int {
	if level == s.Total {
		return len(s.past)
	}
	if level < s.Total {
		i := sort.Search(len(s.past), func(i int) bool { return s.past[i].Total > level }) - 1
		if i >= 0 && s.past[i].Total == level {
			return i
		}
	}
	return -1
}

// A disk cursor can ask its owner to replay just this file. An active
// reader instead recovers the earlier balances without replaying side
// effects. The bounded prefix ends just before the triggering record.
func (s *codexLedger) expand(f *jsonlFile) error {
	if s.resumed {
		return ErrNativeUsageReset
	}
	p := NewUsageScanner("codex", f.path, s.start, s.initialModel, s.initialCWD)
	p.snapshot.local, p.snapshot.unpriced = s.local, s.unpriced
	if !s.tail {
		p.snapshot.BaseTotal = 0
	}
	if s.local {
		p.provider = ""
	}
	p.file.ctx = f.ctx
	p.file.reader = func(_ context.Context, file *os.File) io.Reader {
		return io.LimitReader(file, f.recordStart-s.start)
	}
	err := p.file.readRecords(func(line []byte) bool { return usageRelevant("codex", line) }, func(line []byte) error {
		return p.codex(line, func(*CodexCall, CodexCall, UsageCounters, bool) {})
	})
	if err != nil && !p.file.eof {
		if f.ctx != nil && f.ctx.Err() != nil {
			return f.ctx.Err()
		}
		return errors.Join(ErrNativeUsageReset, err)
	}
	if p.file.offset != f.recordStart || !os.SameFile(f.identity, p.file.identity) {
		return ErrNativeUsageReset
	}
	p.snapshot.settle(len(p.snapshot.past))
	*s = p.snapshot
	return nil
}

// A response can complete a partial observation, but contradictory
// counters must not attach an ID to an unrelated call.
func (s *codexLedger) validResponse(sum, b, last codexTokens, i int) bool {
	gross := last.Input + last.Output
	if last.Gross != 0 && last.Gross != gross || gross > sum.Gross || last.Read+last.Write > last.Input ||
		sum.hasInput && sum.Input < last.Input || sum.hasOutput && sum.Output < last.Output ||
		sum.Cached && sum.Read < last.Read || sum.Written && sum.Write < last.Write ||
		sum.hasInput && sum.hasOutput && sum.Input+sum.Output != sum.Gross {
		return false
	}
	if b.Gross < 0 || sum.Gross-gross > b.Gross {
		return true
	}
	if !sum.matches(b, last) {
		return false
	}
	var read, write int64
	if sum.Cached && last.Cached {
		read = sum.Read - b.Read - last.Read
	}
	if sum.Written && last.Written {
		write = sum.Write - b.Write - last.Write
	}
	if read < 0 || write < 0 {
		return false
	}
	room := b.Input - b.Read - b.Write
	if read+write == 0 || i == 0 || s.at(i-1).Total != b.Gross {
		return read+write <= room
	}
	// Only omitted fields can explain additional hits. Cache the known
	// portion of each prefix so reverse-order corrections stay linear.
	if s.fixed == nil {
		s.fixed = make([]cacheRoom, 0, len(s.past)+1)
	}
	for j := len(s.fixed); j < i; j++ {
		p := s.at(j)
		var v cacheRoom
		if j > 0 && s.at(j-1).Total == p.BaseTotal {
			v = s.fixed[j-1]
		}
		if p.ReadSource != cacheUnknown {
			v.read += p.Input
		}
		if p.WriteSource != cacheUnknown {
			v.write += p.Input
		}
		if p.ReadSource != cacheUnknown && p.WriteSource != cacheUnknown {
			v.both += p.Input
		}
		s.fixed = append(s.fixed, v)
	}
	v := s.fixed[i-1]
	return read <= room-v.read && write <= room-v.write && read+write <= room-v.both
}

type cacheRoom struct{ read, write, both int64 }

// Apply a batch of earlier corrections in one forward pass. Only
// cumulative fields depend on the prefix. Moving the base alone does
// not produce a billable delta or a live rate event.
func (s *codexLedger) settle(through int) {
	if s.dirty == 0 || s.dirty > through {
		return
	}
	for i := s.dirty; i <= through; i++ {
		c, prev := s.at(i), s.at(i-1)
		if !prev.complete() || c.BaseTotal != prev.Total && !(c.BaseTotal < 0 && c.measuredInput()+c.Output+prev.Total == c.Total) {
			continue
		}
		old := *c
		c.setBase(prev.balance())
		if c.ReadSource == cacheCumulative || c.WriteSource == cacheCumulative {
			c.UsageCounters = c.MergeCodex(c.split(codexTokens{}, codexTokens{}, cacheUnknown).counters())
		}
		if c.UsageCounters != old.UsageCounters || c.complete() != old.complete() {
			s.notify.correction(c, old)
		}
	}
	s.dirty = through + 1
	if through == len(s.past) {
		s.dirty, s.notify = 0, nil
	}
}

// An ordinal can be reused. Link observations only when their amounts
// agree and at least one of them lacks a measured balance.
func (c *CodexCall) matchesOrdinal(r codexReport) bool {
	if c.Ordinal != r.ordinal || c.Total != 0 && r.sum.Gross != 0 {
		return false
	}
	gross := r.last.withTotal().Gross
	return (gross == 0 || c.Quality == UsageUnknown || gross == c.amount()) && c.parts().matchesAmounts(codexTokens{}, r.last)
}

func (s *codexLedger) numbered(r codexReport) (found *CodexCall, ambiguous bool) {
	if r.ordinal == 0 {
		return nil, false
	}
	if s.CodexCall.matchesOrdinal(r) {
		found = s.CodexCall
	}
	if r.sum.Gross == 0 && s.ordinals == nil {
		s.ordinals = make(map[int64][]*CodexCall)
		for _, c := range s.past {
			s.indexOrdinal(c)
		}
	}
	for _, c := range s.ordinals[r.ordinal] {
		if c.matchesOrdinal(r) {
			if found != nil && found != c {
				return nil, true
			}
			found = c
		}
	}
	return found, false
}

func (s *codexLedger) indexOrdinal(c *CodexCall) {
	if s.ordinals != nil && c != nil && c.Ordinal > 0 {
		s.ordinals[c.Ordinal] = append(s.ordinals[c.Ordinal], c)
	}
}

func (s *codexLedger) indexResponse(hash uint64, i int) {
	if hash == 0 {
		return
	}
	if s.ids == nil {
		s.ids = make(map[uint64]int)
	}
	s.ids[hash] = s.evicted + i
}

func (s *codexLedger) push(c *CodexCall) {
	if s.Total > 0 {
		if c.Total < s.Total {
			// A measured rollback starts a new sequence. Retain ID ownership
			// so an echo from the previous sequence cannot claim an advance.
			s.evicted += len(s.past) + 1
			s.segment, s.past = s.evicted, nil
			s.LastOrdinal, s.Pending = c.Ordinal, nil
			s.ordinals, s.fixed = nil, nil
		} else {
			s.past = append(s.past, s.CodexCall)
			s.indexOrdinal(s.CodexCall)
		}
	}
	s.CodexCall = c
}

// A measured balance can locate preceding last-only calls. Match in
// their original order and only charge a prefix that explains the entire
// gap. The measured call itself may already be one of the observations.
func (s *codexLedger) anchor(r codexReport, call *CodexCall, emit codexEmit) {
	if len(s.unmeasured) == 0 || r.response || r.sum.Gross <= s.Total {
		return
	}
	prefix := s.unmeasured
	s.unmeasured = nil
	if !s.complete() || !r.last.hasInput || !r.last.hasOutput {
		return
	}
	s.settle(len(s.past))
	end := s.balance()
	for i, c := range prefix {
		// If the advance includes this entire call as well as the
		// incoming one, the writer reused the ordinal for a new request.
		if c == call && end.Gross+r.last.Input+r.last.Output == r.sum.Gross {
			prefix, s.unmeasured = prefix[:i], prefix[i+1:]
			break
		}
		if c.Quality == UsageTotalOnly {
			// Only a single unresolved input/output split can be inferred.
			if len(prefix) != 1 || !r.sum.hasInput || !r.sum.hasOutput ||
				r.sum.Input < end.Input+r.last.Input || r.sum.Output < end.Output+r.last.Output {
				return
			}
			end.Input, end.Output = r.sum.Input-r.last.Input, r.sum.Output-r.last.Output
		} else {
			end.Input += c.measuredInput()
			end.Output += c.Output
		}
		end.Gross += c.amount()
	}
	if end.Input+end.Output != end.Gross || !r.sum.matches(end, r.last) {
		return
	}
	for _, c := range prefix {
		before := *c
		c.Total = s.Total + c.amount()
		c.setBase(s.balance())
		c.resolvePrefix(r)
		s.push(c)
		emit.correction(c, before)
	}
}

// A paired response fills omissions. Replaying it cannot undo a direct
// split, including a correction to zero. An ID-only update can amend it.
func (s *codexLedger) pair(r *codexReport, i int, base codexTokens, model string, preserve bool) codexResult {
	last := r.last
	previous := i
	if i >= 0 {
		c := s.at(i)
		parts := c.parts()
		last = last.withAmounts(parts)
		if preserve {
			if c.ReadSource.direct() {
				r.last.Read, r.last.Cached = parts.Read, true
			}
			if c.WriteSource.direct() {
				r.last.Write, r.last.Written = parts.Write, true
			}
		}
	} else {
		previous = len(s.past) + 1
	}
	if !last.hasInput || !last.hasOutput {
		return timingOnly
	}
	if !s.validResponse(r.sum, base, last, previous) {
		return ignoredCall
	}
	if i < 0 && (model == "" && !s.unpriced || base.Gross < 0 || r.sum.Gross-base.Gross != last.Input+last.Output) {
		// Preserve the response's thread measurements until its prefix
		// is known. For a pending call -1 denotes an omitted measurement.
		sum := r.sum
		p := &CodexCall{Total: sum.Gross, ResponseHash: r.hash, UsageCounters: last.counters(),
			BaseTotal: sum.Gross - last.Input - last.Output, BaseInput: -1}
		p.split(last, codexTokens{}, cacheExplicit)
		if sum.hasInput {
			p.BaseInput = sum.Input - last.Input
		} else if sum.hasOutput {
			p.BaseInput = sum.Gross - sum.Output - last.Input
		}
		p.ThreadRead, p.ThreadWrite = -1, -1
		if sum.Cached {
			p.ThreadRead = sum.Read
		}
		if sum.Written {
			p.ThreadWrite = sum.Write
		}
		s.Pending = p
		return timingOnly
	}
	return currentCall
}

func (s *codexLedger) confirm(r *codexReport, base codexTokens) {
	p := s.Pending
	s.Pending = nil
	parts := p.parts()
	if r.response || p.Total != r.sum.Gross || !parts.matchesAmounts(codexTokens{}, r.last) ||
		r.last.Gross != 0 && r.last.Gross != parts.Input+parts.Output ||
		p.BaseInput >= 0 && !r.sum.matchesAmounts(p.base(), parts) ||
		p.ThreadRead >= 0 && r.sum.Cached && p.ThreadRead != r.sum.Read ||
		p.ThreadWrite >= 0 && r.sum.Written && p.ThreadWrite != r.sum.Write {
		return
	}
	sum := codexTokens{Gross: p.Total, Input: p.BaseInput + parts.Input, hasInput: p.BaseInput >= 0,
		Read: p.ThreadRead, Cached: p.ThreadRead >= 0, Write: p.ThreadWrite, Written: p.ThreadWrite >= 0}
	if s.validResponse(sum.withCache(r.sum), base, parts, len(s.past)+1) {
		r.last, r.hash = r.last.withAmounts(parts).withCache(parts), p.ResponseHash
	}
}

func (s *codexLedger) needsPrefix(r codexReport) bool {
	if r.hash != 0 {
		if i, ok := s.ids[r.hash]; ok && i >= s.segment && i < s.evicted {
			return true
		}
	}
	if s.savedOrdinal > s.Ordinal && r.sum.Gross > s.Total+r.last.withTotal().Gross {
		return true
	}
	// A last-only echo can refer to a different use of the head's ordinal.
	if r.ordinal > 0 && r.ordinal <= s.savedOrdinal && (r.sum.Gross == 0 || r.ordinal != s.Ordinal && s.prior(r.sum.Gross) < 0) {
		return true
	}
	if r.sum.Gross == 0 || s.evicted == s.segment && !s.resumed {
		return false
	}
	if r.sum.Gross < s.Total && s.prior(r.sum.Gross) < 0 {
		return true
	}
	if !r.response {
		return false
	}
	b := s.balance()
	if i := s.prior(r.sum.Gross); i >= 0 {
		b = s.at(i).base()
	}
	return r.sum.Cached && r.last.Cached && r.sum.Read-r.last.Read > b.Read ||
		r.sum.Written && r.last.Written && r.sum.Write-r.last.Write > b.Write
}

func (s *codexLedger) record(f *jsonlFile, r codexReport, at time.Time, model, cwd string, emit codexEmit) (codexResult, error) {
	if r.response && r.last == (codexTokens{}) {
		return timingOnly, nil
	}
	if s.Total == 0 && s.LastOrdinal == 0 && s.Pending == nil && f != nil {
		s.start, s.initialModel, s.initialCWD = f.recordStart, model, cwd
		s.tail = s.BaseTotal < 0
	}
	if f != nil && f.path != "" && s.needsPrefix(r) {
		s.settle(len(s.past))
		if err := s.expand(f); err != nil {
			return ignoredCall, err
		}
	}
	model = firstString(model, r.callModel)
	s.LastOrdinal = max(s.LastOrdinal, r.ordinal)
	idOnly := r.sum.Gross == 0
	// An ID-only adjustment or a numbered split is more specific than
	// a full replay. Unidentified snapshots still use arrival order.
	kind := cacheExplicit
	if r.response && idOnly || (r.ordinal != 0 || r.hash != 0) && !r.last.hasInput && !r.last.hasOutput {
		kind = cacheAdjusted
	}
	loose, ambiguous := s.numbered(r)
	if ambiguous {
		// An echo of several matching calls neither establishes another
		// request nor identifies which call a split should amend.
		return ignoredCall, nil
	}
	if loose != nil && loose.Total != 0 {
		r.sum.Gross, r.hash = loose.Total, loose.ResponseHash
		loose = nil
	}
	index, known := s.ids[r.hash]
	if r.hash != 0 && r.hash == s.ResponseHash {
		index, known = s.evicted+len(s.past), true
	}
	if known {
		if index < s.segment {
			return ignoredCall, nil
		}
		index -= s.evicted
		total := s.at(index).Total
		if !idOnly && total != r.sum.Gross {
			return ignoredCall, nil
		}
		r.sum.Gross = total
	} else if r.response && idOnly {
		return timingOnly, nil
	}
	level := r.sum.Gross
	if level == 0 {
		if loose == nil {
			loose = &CodexCall{At: at, Model: model, CWD: cwd, Ordinal: r.ordinal}
			s.indexOrdinal(loose)
		}
		before := *loose
		in := loose.split(r.last, codexTokens{}, kind).counters()
		loose.UsageCounters = before.MergeCodex(in)
		if r.ordinal == 0 {
			s.unmeasured = nil
		} else if before.Quality == UsageUnknown && loose.Quality != UsageUnknown {
			s.unmeasured = append(s.unmeasured, loose)
		} else if before.Quality != UsageUnknown {
			emit.correction(loose, before)
			return ignoredCall, nil
		}
		emit(loose, before, in, true)
		return currentCall, nil
	}
	s.anchor(r, loose, emit)
	i := s.prior(level)
	if known {
		i = index
	}
	if i < 0 || i == len(s.past) {
		s.settle(len(s.past))
	} else if c := s.at(i); r.sum.Cached || r.sum.Written || !c.complete() || c.ReadSource == cacheCumulative || c.WriteSource == cacheCumulative {
		s.settle(i)
	}
	prefix := *s.CodexCall
	if level > s.Total && s.Total > 0 && !s.complete() {
		prefix.resolvePrefix(r)
	}
	base := prefix.balance()
	if i >= 0 {
		c := s.at(i)
		base = c.baseFor(r.last)
		if r.hash != 0 && c.ResponseHash != 0 && r.hash != c.ResponseHash {
			if level != s.Total || level != r.last.Input+r.last.Output {
				return ignoredCall, nil
			}
			i, base = -1, codexTokens{}
		} else if !c.Inferred && !c.parts().matchesAmounts(codexTokens{}, r.last) {
			return ignoredCall, nil
		}
	} else if base.Gross < 0 && level == r.last.Input+r.last.Output {
		base = codexTokens{}
	}
	if r.response {
		if i < 0 && level < s.Total || r.last.hasInput && r.last.Read+r.last.Write > r.last.Input ||
			r.sum.hasInput && r.sum.Read+r.sum.Write > r.sum.Input {
			return ignoredCall, nil
		}
		preserve := !known || !idOnly && (r.last.hasInput || r.last.hasOutput)
		if result := s.pair(&r, i, base, model, preserve); result != currentCall {
			return result, nil
		}
	}
	if s.Pending != nil && level >= s.Pending.Total {
		s.confirm(&r, base)
	}
	if i < 0 && level < s.Total && !r.sum.hasInput {
		return ignoredCall, nil
	}
	if prefix != *s.CodexCall {
		s.fixed = s.fixed[:min(len(s.fixed), len(s.past))]
		prefixBefore := *s.CodexCall
		*s.CodexCall = prefix
		emit.correction(s.CodexCall, prefixBefore)
	}
	var c *CodexCall
	if i < 0 {
		c = loose
		if c == nil || c.Total > 0 {
			c = &CodexCall{At: at, Model: model, CWD: cwd}
		}
	} else {
		c = s.at(i)
		s.fixed = s.fixed[:min(len(s.fixed), i)]
	}
	before := *c
	if i < 0 {
		c.Total = level
		c.setBase(base)
	}
	in := c.merge(r, kind)
	if i < 0 && in.Quality != UsageUnknown {
		s.push(c)
		i = len(s.past)
	}
	if i >= 0 {
		s.indexResponse(r.hash, i)
	}
	if i >= 0 && i < len(s.past) {
		if before != *c {
			emit.correction(c, before)
			if c.balance() != before.balance() && (s.dirty == 0 || i+1 < s.dirty) {
				s.dirty, s.notify = i+1, emit
			}
		}
		if f != nil && f.path == "" {
			s.settle(len(s.past))
		}
		return ignoredCall, nil
	}
	emit(c, before, in, true)
	return currentCall, nil
}
