// Package redact masks credentials in text that leaves this machine: the
// summary and digest of off-machine notifications (FT14-01), the 「在问你」
// text, the diagnostic bundle and any later display of command lines or
// session text. A false positive hides harmless text, a miss leaks a
// credential, so every rule errs towards masking.
//
// D79: two general rules instead of one pattern per spelling, which was
// bypassed three times (BG78-02, BG108-01, BG114-01):
//
//  1. A keyword window. After a credential word (密码, token, password, key,
//     …) the first value in the same clause is masked, whatever joins them
//     (：, =, 是, 为, 改成, is, a backtick, a parenthesis or a space).
//  2. High-entropy strings: 20+ characters mixing upper case, lower case and
//     digits (or long hex, base32 or padded base64) are masked wherever they
//     stand. Commit hashes, UUIDs and path segments are allowed.
//
// A few structural forms carry a secret with no word before it and keep a
// rule each: a URL's userinfo password, -u name:password, the -p/-a of the
// tools where that flag is the password, PEM private keys and bot webhook paths.
//
// Callers mask before they shorten. A token cut in half by a length cap no
// longer has its full shape and would slip past the rules.
package redact

import (
	"bytes"
	"context"
	"regexp"
	"regexp/syntax"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Mask replaces every credential value.
const Mask = "***"

var (
	pemBegin = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)
	pemEnd   = regexp.MustCompile(`-----END [A-Z ]*PRIVATE KEY-----`)
)

// pemMask replaces a PEM private key block (pemEdits).
const pemMask = "-----BEGIN PRIVATE KEY----- " + Mask

// pemLine is the shortest base64 line taken for key body when the block has
// no END: a key's lines are 64 or 70 characters, "PASS" and "ok" are not.
const pemLine = 16

// OpenBlock is where b's last credential spanning lines (a PEM private key
// block) starts when its end is not in b yet, else -1. A reader of output
// that is still being written stops before it, so the block is masked whole
// once its end arrives rather than in two parts. A BEGIN line followed by
// anything but key lines (BG263-01: a grep hit, a doc) is no open block. b's
// last line may be unfinished; an END there does not end the block yet.
func OpenBlock(b []byte) int {
	if !bytes.Contains(b, []byte("-----BEGIN ")) {
		return -1
	}
	loc := pemBegin.FindAllIndex(b, -1)
	if len(loc) == 0 {
		return -1
	}
	last := loc[len(loc)-1]
	if done := bytes.LastIndexByte(b, '\n') + 1; last[1] <= done && pemEnd.Match(b[last[1]:done]) {
		return -1
	}
	if _, open := pemBody(string(b[last[1]:])); !open {
		return -1
	}
	return last[0]
}

// Text returns s with every recognised credential replaced by Mask. The rest
// of the text, line structure included, is unchanged.
func Text(s string) string {
	text, _, _ := TextWithSpansContext(context.Background(), s, nil)
	return text
}

// TextWithSpans applies the same masking passes while mapping ordered,
// non-overlapping source spans. A changed span becomes {-1, -1}.
func TextWithSpans(s string, spans [][2]int) (string, [][2]int) {
	text, mapped, _ := TextWithSpansContext(context.Background(), s, spans)
	return text, mapped
}

// TextWithSpansContext runs the same complete masking passes, stopping between
// passes when a display request is canceled. Never return partially masked text.
func TextWithSpansContext(ctx context.Context, s string, spans [][2]int) (string, [][2]int, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if s == "" && len(spans) == 0 {
		return s, spans, nil
	}
	spans = slices.Clone(spans)
	features := scanRedactFeatures(s)
	for _, p := range fastPasses {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		edits := p(s, features)
		index, shift := 0, 0
		for i, sp := range spans {
			if sp[0] < 0 {
				continue
			}
			for index < len(edits) && edits[index].b <= sp[0] {
				e := edits[index]
				shift += len(e.repl) - (e.b - e.a)
				index++
			}
			if index < len(edits) && edits[index].a < sp[1] {
				spans[i] = [2]int{-1, -1}
			} else {
				spans[i] = [2]int{sp[0] + shift, sp[1] + shift}
			}
		}
		if len(edits) > 0 {
			s = apply(s, edits)
			features = scanRedactFeatures(s)
		}
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	return s, spans, nil
}

// passes run in order, each on the text the one before it left: private
// key blocks, the structural forms, then the keyword window, high-entropy strings and, last
// (FT104-01, BG216-01), one-time codes. The window already masks most
// labelled codes; that pass keeps the ones it leaves, such as a code after
// several joiners (「验证码是：」, "code is:").
//
// fastPasses is the same ordered pipeline with a shared single-pass byte
// feature scan; scan is rebuilt whenever a pass changes the text. passes
// keeps the standalone form used by differential tests.
var passes = func() []func(string) []edit {
	out := []func(string) []edit{pemEdits} // private key blocks first (BG263-01)
	for _, r := range structural {
		r := r
		out = append(out, func(s string) []edit { return r.edits(s) })
	}
	return append(out, keywordEdits, entropyEdits, otpEdits)
}()

var fastPasses = func() []func(string, redactFeatures) []edit {
	out := []func(string, redactFeatures) []edit{pemEditsWith}
	for _, r := range structural {
		r := r
		out = append(out, func(s string, f redactFeatures) []edit { return r.editsWith(s, f) })
	}
	return append(out, keywordEditsWith, entropyEditsWith, otpEditsWith)
}()

func keywordEdits(s string) []edit { return spanEdits(keywordSpans(s)) }
func entropyEdits(s string) []edit { return spanEdits(entropySpans(s)) }

func keywordEditsWith(s string, f redactFeatures) []edit {
	if !f.keyword {
		return nil
	}
	return spanEdits(keywordSpans(s))
}

func entropyEditsWith(s string, f redactFeatures) []edit {
	if !f.entropyRun {
		return nil
	}
	return spanEdits(entropySpans(s))
}

// redactFeatures records the byte-level triggers that any masking pass can
// need. A false field guarantees its rule cannot match; true may
// over-approximate, so the pass still runs and finds no match.
type redactFeatures struct {
	pemBegin, urlScheme, botHook, skPrefix, xox, ghToken bool
	aklt, awsKey, eyJ, dashU, dashP, dashA               bool
	foldMySQL, foldMariaDB, foldSSHPass                  bool
	foldRedisCLI, foldDocker, keyword, entropyRun, otp   bool
}

const (
	pemBeginNeed = "-----BEGIN "
	botHookNeed  = "/open-apis/bot/v2/hook/"
)

// scanRedactFeatures classifies s in one allocation-free byte pass, so clean
// text skips every rule pass that cannot match and structural prefilters do
// not rescan the whole string once per literal.
func scanRedactFeatures(s string) (f redactFeatures) {
	n := len(s)
	var entRun int
	var fold4 uint32
	const code4 = uint32('c')<<24 | uint32('o')<<16 | uint32('d')<<8 | uint32('e')
	for i := 0; i < n; i++ {
		c := s[i]
		if entropyChar[c] {
			entRun++
			if entRun >= 20 {
				f.entropyRun = true
			}
		} else {
			entRun = 0
		}
		lc := c | 0x20
		fold4 = fold4<<8 | uint32(lc)
		if lc == 'e' && fold4 == code4 {
			f.otp = true
		}
		if c < utf8.RuneSelf {
			if keywordASCIIStart[c] || c == '?' || c == '&' {
				f.keyword = true
			}
		} else if !f.keyword && i+1 < n {
			next := s[i+1]
			if keywordNonASCIILead[c][next>>6]&(1<<(next&63)) != 0 {
				f.keyword = true
			}
		}
		switch c {
		case '-':
			if !f.pemBegin && i+len(pemBeginNeed) <= n && s[i:i+len(pemBeginNeed)] == pemBeginNeed {
				f.pemBegin = true
			}
			if !f.dashP && i+1 < n && s[i+1] == 'p' {
				f.dashP = true
			}
			if !f.dashA && i+1 < n && s[i+1] == 'a' {
				f.dashA = true
			}
			if !f.dashU {
				if i+1 < n && s[i+1] == 'u' {
					f.dashU = true
				} else if i+len("--user") <= n && s[i:i+len("--user")] == "--user" {
					f.dashU = true
				}
			}
		case ':':
			if !f.urlScheme && i+2 < n && s[i+1] == '/' && s[i+2] == '/' {
				f.urlScheme = true
			}
		case '/':
			if !f.botHook && i+len(botHookNeed) <= n && s[i:i+len(botHookNeed)] == botHookNeed {
				f.botHook = true
			}
		case 's':
			if !f.skPrefix && i+2 < n && s[i:i+3] == "sk-" {
				f.skPrefix = true
			}
			if !f.foldSSHPass && i+len("sshpass") <= n {
				if _, ok := matchFoldPrefix(s, i, "sshpass"); ok {
					f.foldSSHPass = true
				}
			}
		case 'S':
			if !f.foldSSHPass && i+len("sshpass") <= n {
				if _, ok := matchFoldPrefix(s, i, "sshpass"); ok {
					f.foldSSHPass = true
				}
			}
		case 'x':
			if !f.xox && i+2 < n && s[i:i+3] == "xox" {
				f.xox = true
			}
		case 'g':
			if !f.ghToken && i+3 < n && s[i+1] == 'h' && s[i+3] == '_' {
				switch s[i+2] {
				case 'p', 'o', 'u', 's', 'r':
					f.ghToken = true
				}
			}
			if !f.ghToken && i+len("github_pat_") <= n && s[i:i+len("github_pat_")] == "github_pat_" {
				f.ghToken = true
			}
			if !f.ghToken && i+len("glpat-") <= n && s[i:i+len("glpat-")] == "glpat-" {
				f.ghToken = true
			}
		case 'A':
			if !f.aklt && i+3 < n && s[i:i+4] == "AKLT" {
				f.aklt = true
			}
			if !f.awsKey && i+3 < n && (s[i:i+4] == "AKIA" || s[i:i+4] == "ASIA") {
				f.awsKey = true
			}
		case 'e':
			if !f.eyJ && i+2 < n && s[i:i+3] == "eyJ" {
				f.eyJ = true
			}
		case 'm', 'M':
			if !f.foldMySQL && i+len("mysql") <= n {
				if _, ok := matchFoldPrefix(s, i, "mysql"); ok {
					f.foldMySQL = true
				}
			}
			if !f.foldMariaDB && i+len("mariadb") <= n {
				if _, ok := matchFoldPrefix(s, i, "mariadb"); ok {
					f.foldMariaDB = true
				}
			}
		case 'r', 'R':
			if !f.foldRedisCLI && i+len("redis-cli") <= n {
				if _, ok := matchFoldPrefix(s, i, "redis-cli"); ok {
					f.foldRedisCLI = true
				}
			}
		case 'd', 'D':
			if !f.foldDocker && i+len("docker") <= n {
				if _, ok := matchFoldPrefix(s, i, "docker"); ok {
					f.foldDocker = true
				}
			}
		case 0xc5:
			if !f.foldSSHPass && i+1 < n && s[i+1] == 0xbf && i+len("sshpass") <= n {
				if _, ok := matchFoldPrefix(s, i, "sshpass"); ok {
					f.foldSSHPass = true
				}
			}
		case 0xe9:
			if !f.otp && i+len("验证码") <= n && s[i:i+len("验证码")] == "验证码" {
				f.otp = true
			}
		}
	}
	return f
}

// An edit replaces s[a:b] with repl.
type edit struct {
	a, b int
	repl string
}

// replaced is the edit that turns s[a:b] into repl, cut down to the part
// that changes (a kept prefix such as "Authorization: " or a URL's host is
// not part of it), on rune boundaries; ok is false when nothing changes.
func replaced(s string, a, b int, repl string) (edit, bool) {
	old := s[a:b]
	if old == repl {
		return edit{}, false
	}
	p := 0
	for p < len(old) && p < len(repl) && old[p] == repl[p] {
		p++
	}
	for p > 0 && p < len(old) && !utf8.RuneStart(old[p]) {
		p--
	}
	q := 0
	for q < len(old)-p && q < len(repl)-p && old[len(old)-1-q] == repl[len(repl)-1-q] {
		q++
	}
	for q > 0 && !utf8.RuneStart(old[len(old)-q]) {
		q--
	}
	return edit{a + p, b - q, repl[p : len(repl)-q]}, true
}

func (r rule) edits(s string) []edit {
	return r.editsImpl(s, redactFeatures{}, false)
}

func (r rule) editsWith(s string, features redactFeatures) []edit {
	return r.editsImpl(s, features, true)
}

func (r rule) editsImpl(s string, features redactFeatures, useFeatures bool) []edit {
	if useFeatures && r.may != nil {
		if !r.may(features) {
			return nil
		}
	} else {
		if len(r.need) > 0 {
			found := false
			for _, lit := range r.need {
				if strings.Contains(s, lit) {
					found = true
					break
				}
			}
			if !found {
				return nil
			}
		}
		if len(r.needFold) > 0 {
			found := false
			for _, lit := range r.needFold {
				if containsFoldASCII(s, lit) {
					found = true
					break
				}
			}
			if !found {
				return nil
			}
		}
	}
	var out []edit
	var subScratch [8]string
	for _, m := range r.re.FindAllStringSubmatchIndex(s, -1) {
		var repl string
		if r.fn == nil {
			repl = string(r.re.ExpandString(nil, r.repl, s, m))
		} else {
			nSub := len(m) / 2
			var sub []string
			if nSub <= len(subScratch) {
				sub = subScratch[:nSub]
			} else {
				sub = make([]string, nSub)
			}
			for k := 0; k < nSub; k++ {
				lo, hi := m[2*k], m[2*k+1]
				if lo >= 0 && hi >= lo {
					sub[k] = s[lo:hi]
				} else {
					sub[k] = ""
				}
			}
			repl = r.fn(sub)
		}
		if e, ok := replaced(s, m[0], m[1], repl); ok {
			out = append(out, e)
		}
	}
	return out
}

// spanEdits masks each span; one that starts inside an earlier one is
// dropped.
func spanEdits(spans []span) []edit {
	var out []edit
	cursor := 0
	for _, sp := range spans {
		if sp.a < cursor {
			continue
		}
		out = append(out, edit{sp.a, sp.b, Mask})
		cursor = sp.b
	}
	return out
}

// apply makes the edits (sorted, not overlapping) to s.
func apply(s string, edits []edit) string {
	if len(edits) == 0 {
		return s
	}
	size := len(s)
	for _, e := range edits {
		size += len(e.repl) - (e.b - e.a)
	}
	var out strings.Builder
	out.Grow(size)
	cursor := 0
	for _, e := range edits {
		out.WriteString(s[cursor:e.a])
		out.WriteString(e.repl)
		cursor = e.b
	}
	out.WriteString(s[cursor:])
	return out.String()
}

// spanSeg maps a contiguous range [curA, curB) of the current pass's text back
// to original s0 bytes. When identity is true, current byte curA+k stands for
// original byte [origA+k, origA+k+1); when false (text inserted by an earlier
// replacement), every byte in [curA, curB) stands for [origA, origB).
type spanSeg struct {
	curA, curB   int
	origA, origB int
	identity     bool
}

func (g spanSeg) loAt(pos int) int {
	if g.identity {
		return g.origA + (pos - g.curA)
	}
	return g.origA
}

func (g spanSeg) hiAt(pos int) int {
	if g.identity {
		return g.origA + (pos - g.curA) + 1
	}
	return g.origB
}

// Spans returns the byte ranges of s that Text masks, sorted, overlaps
// merged (FT124-03: the page covers them on screen while presenting). It
// runs Text's own passes and maps each change back to the text it replaced,
// so a later pass that masks what an earlier one left is counted too.
func Spans(s string) [][2]int {
	s0Len := len(s)
	var segs []spanSeg
	var out [][2]int
	features := scanRedactFeatures(s)
	for _, p := range fastPasses {
		edits := p(s, features)
		if len(edits) == 0 {
			continue
		}
		if segs == nil {
			if s0Len > 0 {
				segs = []spanSeg{{curA: 0, curB: s0Len, origA: 0, origB: s0Len, identity: true}}
			} else {
				segs = []spanSeg{}
			}
		}
		next := make([]spanSeg, 0, len(segs)+2*len(edits))
		si := 0
		outCur := 0
		cursor := 0
		// advanceTo copies untouched segments covering [cursor, limit) into next.
		advanceTo := func(limit int) {
			if cursor >= limit {
				return
			}
			for si < len(segs) && segs[si].curB <= cursor {
				si++
			}
			for si < len(segs) && segs[si].curA < limit {
				g := segs[si]
				a := max(g.curA, cursor)
				b := min(g.curB, limit)
				if b > a {
					origA, origB := g.origA, g.origB
					if g.identity {
						origA = g.origA + (a - g.curA)
						origB = g.origA + (b - g.curA)
					}
					next = append(next, spanSeg{
						curA:     outCur,
						curB:     outCur + (b - a),
						origA:    origA,
						origB:    origB,
						identity: g.identity,
					})
					outCur += b - a
				}
				if g.curB <= limit {
					si++
				} else {
					break
				}
			}
			cursor = limit
		}
		// findSeg returns the segment containing current-text byte index pos.
		findSeg := func(pos int) spanSeg {
			for si < len(segs) && segs[si].curB <= pos {
				si++
			}
			return segs[si]
		}
		for _, e := range edits {
			advanceTo(e.a)
			// The bytes of s0 the edit replaces; an insertion stands where it is.
			oa := s0Len
			if e.a < len(s) {
				oa = findSeg(e.a).loAt(e.a)
			}
			ob := oa
			if e.b > e.a {
				ob = findSeg(e.b - 1).hiAt(e.b - 1)
				out = append(out, [2]int{oa, ob})
			}
			if len(e.repl) > 0 {
				next = append(next, spanSeg{
					curA:     outCur,
					curB:     outCur + len(e.repl),
					origA:    oa,
					origB:    ob,
					identity: false,
				})
				outCur += len(e.repl)
			}
			cursor = e.b
		}
		advanceTo(len(s))
		segs = next
		s = apply(s, edits)
		features = scanRedactFeatures(s)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	merged := out[:0]
	for _, sp := range out {
		if n := len(merged); n > 0 && sp[0] < merged[n-1][1] {
			merged[n-1][1] = max(merged[n-1][1], sp[1])
			continue
		}
		merged = append(merged, sp)
	}
	return merged
}

// Contains reports whether s carries anything Text would mask. Checks that
// only need a yes or no (an export or import that must not carry a secret)
// use it instead of their own pattern list.
func Contains(s string) bool { return Text(s) != s }

// ---------- rule 1: the keyword window ----------

// keywords: Chinese labels match anywhere (Chinese has no word boundary);
// long English words and code labels also at the end of an identifier
// (PGPASSWORD, githubToken); short ones as their own word, after _ / -
// (DB_PASS, X_AK) or at a camel-case hump (appKey, dbPwd, userPass), and
// `t` only as a query parameter (?t=).
var keywordRe = regexp.MustCompile(`(?i)(密码|口令|密钥|秘钥|私钥|令牌|凭证|凭据|验证码)` +
	`|(password|passwd|passphrase|token|secret|credentials?|apikey|authorization|signature|cookie|bearer|sessionid|session_id|(?:verification|one-time|device|user)[ \t]+code)` +
	`|(pwd|pass|key|auth|ak|sk|sign|jwt|ticket|sid)`)

// A keyword cannot match text containing none of its regexp's alphabet, and can
// only start at a rune (or 2-byte ASCII pair) that begins one of keywordRe's
// alternatives. Derive all tables directly from keywordRe via syntax.Parse,
// including Unicode case folds; it is not a second list of credential rules.
var (
	keywordAlphabet      string
	keywordASCIIStart    [128]bool
	keywordPairASCII     [128][128]bool
	keywordNonASCIIStart map[rune]bool
	keywordNonASCIILead  [256][4]uint64
)

func foldRunes(r rune, fold bool) []rune {
	out := []rune{r}
	if !fold {
		return out
	}
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		out = append(out, f)
	}
	return out
}

func firstRunesOf(re *syntax.Regexp, dst map[rune]bool) {
	switch re.Op {
	case syntax.OpLiteral:
		if len(re.Rune) > 0 {
			for _, f := range foldRunes(re.Rune[0], re.Flags&syntax.FoldCase != 0) {
				dst[f] = true
			}
		}
	case syntax.OpCharClass:
		for i := 0; i < len(re.Rune); i += 2 {
			for r := re.Rune[i]; r <= re.Rune[i+1]; r++ {
				dst[r] = true
			}
		}
	case syntax.OpCapture, syntax.OpPlus, syntax.OpRepeat:
		if len(re.Sub) > 0 {
			firstRunesOf(re.Sub[0], dst)
		}
	case syntax.OpAlternate:
		for _, sub := range re.Sub {
			firstRunesOf(sub, dst)
		}
	case syntax.OpConcat:
		if len(re.Sub) > 0 {
			firstRunesOf(re.Sub[0], dst)
		}
	}
}

func collectLeadingPairs(re *syntax.Regexp, first map[rune]bool, pairs map[[2]rune]bool) {
	switch re.Op {
	case syntax.OpCapture:
		if len(re.Sub) > 0 {
			collectLeadingPairs(re.Sub[0], first, pairs)
		}
	case syntax.OpAlternate:
		for _, sub := range re.Sub {
			collectLeadingPairs(sub, first, pairs)
		}
	case syntax.OpLiteral:
		fold := re.Flags&syntax.FoldCase != 0
		if len(re.Rune) >= 1 {
			r0s := foldRunes(re.Rune[0], fold)
			for _, r0 := range r0s {
				first[r0] = true
			}
			if len(re.Rune) >= 2 {
				r1s := foldRunes(re.Rune[1], fold)
				for _, r0 := range r0s {
					for _, r1 := range r1s {
						pairs[[2]rune{r0, r1}] = true
					}
				}
			}
		}
	case syntax.OpConcat:
		if len(re.Sub) == 0 {
			return
		}
		head := re.Sub[0]
		if head.Op == syntax.OpLiteral && len(head.Rune) == 1 && len(re.Sub) >= 2 {
			r0s := foldRunes(head.Rune[0], head.Flags&syntax.FoldCase != 0)
			r1s := map[rune]bool{}
			firstRunesOf(re.Sub[1], r1s)
			for _, r0 := range r0s {
				first[r0] = true
				for r1 := range r1s {
					pairs[[2]rune{r0, r1}] = true
				}
			}
			return
		}
		collectLeadingPairs(head, first, pairs)
	}
}

func init() {
	re, err := syntax.Parse(keywordRe.String(), syntax.Perl)
	if err != nil {
		panic(err) // the same expression has already passed MustCompile
	}
	chars := map[rune]bool{}
	var visit func(*syntax.Regexp)
	visit = func(re *syntax.Regexp) {
		switch re.Op {
		case syntax.OpLiteral:
			for _, r := range re.Rune {
				for _, f := range foldRunes(r, re.Flags&syntax.FoldCase != 0) {
					chars[f] = true
				}
			}
		case syntax.OpCharClass:
			for i := 0; i < len(re.Rune); i += 2 {
				for r := re.Rune[i]; r <= re.Rune[i+1]; r++ {
					chars[r] = true
				}
			}
		case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
			for r := rune(0); r <= utf8.MaxRune; r++ {
				chars[r] = true
			}
		}
		for _, sub := range re.Sub {
			visit(sub)
		}
	}
	visit(re)
	var alphabet strings.Builder
	for r := range chars {
		alphabet.WriteRune(r)
	}
	keywordAlphabet = alphabet.String()

	first := map[rune]bool{}
	pairs := map[[2]rune]bool{}
	collectLeadingPairs(re, first, pairs)
	keywordNonASCIIStart = make(map[rune]bool)
	for r := range first {
		if r < 128 {
			keywordASCIIStart[r] = true
		} else {
			keywordNonASCIIStart[r] = true
		}
	}
	for p := range pairs {
		if p[0] < 128 && p[1] < 128 {
			keywordPairASCII[p[0]][p[1]] = true
		}
	}
	for r := range keywordNonASCIIStart {
		if b := []byte(string(r)); len(b) >= 2 {
			keywordNonASCIILead[b[0]][b[1]>>6] |= 1 << (b[1] & 63)
		}
	}
}

// connectors join a keyword to its value. Longer ones first.
var connectors = []string{"设置为", "就是", "改成", "改为", "设为", "换成", "=>", "->", "→", "是", "为", "：", "＝", ":", "="}

// stops end the clause a keyword's value must be in.
const stops = "\n\r，。；！？、）】」』"

// maxWords is how many words after a keyword may come before its value
// ("the password for prod is x").
const maxWords = 4

// countWords near a token keyword make its number a count, not a token.
var countWords = []string{"用量", "输入", "输出", "消耗", "累计", "上下文", "usage", "context", "input", "output"}

type span struct{ a, b int }

// matchFoldPrefix reports whether s[pos:] begins with lowercase ASCII literal
// lit under Unicode simple case-folding (ASCII A-Z -> a-z, U+017F 'ſ' -> 's',
// U+212A 'K' -> 'k'), returning the ending byte offset in s.
func matchFoldPrefix(s string, pos int, lit string) (int, bool) {
	i := pos
	for j := 0; j < len(lit); j++ {
		if i >= len(s) {
			return 0, false
		}
		c := s[i]
		if c < 128 {
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lit[j] {
				return 0, false
			}
			i++
			continue
		}
		if lit[j] == 's' && i+1 < len(s) && c == 0xc5 && s[i+1] == 0xbf {
			i += 2
			continue
		}
		if lit[j] == 'k' && i+2 < len(s) && c == 0xe2 && s[i+1] == 0x84 && s[i+2] == 0xaa {
			i += 3
			continue
		}
		return 0, false
	}
	return i, true
}

// containsFoldASCII reports whether lowercase ASCII literal sub appears in s
// under Unicode simple case-folding (matching RE2's (?i:...) semantics).
func containsFoldASCII(s, sub string) bool {
	if len(sub) == 0 {
		return true
	}
	first := sub[0]
	firstUpper := first
	if first >= 'a' && first <= 'z' {
		firstUpper = first - ('a' - 'A')
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == first || c == firstUpper {
			if _, ok := matchFoldPrefix(s, i, sub); ok {
				return true
			}
			continue
		}
		if first == 's' && c == 0xc5 && i+1 < len(s) && s[i+1] == 0xbf {
			if _, ok := matchFoldPrefix(s, i, sub); ok {
				return true
			}
		} else if first == 'k' && c == 0xe2 && i+2 < len(s) && s[i+1] == 0x84 && s[i+2] == 0xaa {
			if _, ok := matchFoldPrefix(s, i, sub); ok {
				return true
			}
		}
	}
	return false
}

func matchWordSpaceCode(s string, pos int, word string) (int, bool) {
	i, ok := matchFoldPrefix(s, pos, word)
	if !ok || i >= len(s) || (s[i] != ' ' && s[i] != '\t') {
		return 0, false
	}
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return matchFoldPrefix(s, i, "code")
}

// matchKeywordAt is a deterministic zero-alloc equivalent of
// anchoredKeywordRe.FindStringSubmatchIndex(s[pos:]), returning the end offset
// in s and the matching group (1=Chinese, 2=long English/code label, 3=short
// English, 0=no match).
func matchKeywordAt(s string, pos int) (end int, group int) {
	if pos >= len(s) {
		return 0, 0
	}
	c := s[pos]
	var b0 byte
	if c < 128 {
		b0 = c
		if b0 >= 'A' && b0 <= 'Z' {
			b0 += 'a' - 'A'
		}
	} else if c == 0xc5 && pos+1 < len(s) && s[pos+1] == 0xbf {
		b0 = 's'
	} else if c == 0xe2 && pos+2 < len(s) && s[pos+1] == 0x84 && s[pos+2] == 0xaa {
		b0 = 'k'
	} else {
		rest := s[pos:]
		for _, lit := range chineseKeywords {
			if strings.HasPrefix(rest, lit) {
				return pos + len(lit), 1
			}
		}
		return 0, 0
	}
	switch b0 {
	case 'p':
		if e, ok := matchFoldPrefix(s, pos, "password"); ok {
			return e, 2
		}
		if e, ok := matchFoldPrefix(s, pos, "passwd"); ok {
			return e, 2
		}
		if e, ok := matchFoldPrefix(s, pos, "passphrase"); ok {
			return e, 2
		}
		if e, ok := matchFoldPrefix(s, pos, "pwd"); ok {
			return e, 3
		}
		if e, ok := matchFoldPrefix(s, pos, "pass"); ok {
			return e, 3
		}
	case 't':
		if e, ok := matchFoldPrefix(s, pos, "token"); ok {
			return e, 2
		}
		if e, ok := matchFoldPrefix(s, pos, "ticket"); ok {
			return e, 3
		}
	case 's':
		if e, ok := matchFoldPrefix(s, pos, "secret"); ok {
			return e, 2
		}
		if e, ok := matchFoldPrefix(s, pos, "signature"); ok {
			return e, 2
		}
		if e, ok := matchFoldPrefix(s, pos, "sessionid"); ok {
			return e, 2
		}
		if e, ok := matchFoldPrefix(s, pos, "session_id"); ok {
			return e, 2
		}
		if e, ok := matchFoldPrefix(s, pos, "sk"); ok {
			return e, 3
		}
		if e, ok := matchFoldPrefix(s, pos, "sign"); ok {
			return e, 3
		}
		if e, ok := matchFoldPrefix(s, pos, "sid"); ok {
			return e, 3
		}
	case 'c':
		if e, ok := matchFoldPrefix(s, pos, "credentials"); ok {
			return e, 2
		}
		if e, ok := matchFoldPrefix(s, pos, "credential"); ok {
			return e, 2
		}
		if e, ok := matchFoldPrefix(s, pos, "cookie"); ok {
			return e, 2
		}
	case 'a':
		if e, ok := matchFoldPrefix(s, pos, "apikey"); ok {
			return e, 2
		}
		if e, ok := matchFoldPrefix(s, pos, "authorization"); ok {
			return e, 2
		}
		if e, ok := matchFoldPrefix(s, pos, "auth"); ok {
			return e, 3
		}
		if e, ok := matchFoldPrefix(s, pos, "ak"); ok {
			return e, 3
		}
	case 'b':
		if e, ok := matchFoldPrefix(s, pos, "bearer"); ok {
			return e, 2
		}
	case 'k':
		if e, ok := matchFoldPrefix(s, pos, "key"); ok {
			return e, 3
		}
	case 'j':
		if e, ok := matchFoldPrefix(s, pos, "jwt"); ok {
			return e, 3
		}
	case 'v':
		if e, ok := matchWordSpaceCode(s, pos, "verification"); ok {
			return e, 2
		}
	case 'o':
		if e, ok := matchWordSpaceCode(s, pos, "one-time"); ok {
			return e, 2
		}
	case 'd':
		if e, ok := matchWordSpaceCode(s, pos, "device"); ok {
			return e, 2
		}
	case 'u':
		if e, ok := matchWordSpaceCode(s, pos, "user"); ok {
			return e, 2
		}
	}
	return 0, 0
}

var chineseKeywords = [...]string{"密码", "口令", "密钥", "秘钥", "私钥", "令牌", "凭证", "凭据", "验证码"}

func keywordSpans(s string) []span {
	var spans []span
	cursor, pos := 0, 0
	for pos < len(s) {
		c := s[pos]
		if c < 128 {
			// Fast path for query parameter token: ?t= or &t= (case-insensitive).
			if (c == '?' || c == '&') && pos+2 < len(s) && (s[pos+1] == 't' || s[pos+1] == 'T') && s[pos+2] == '=' {
				a, b := pos+1, pos+2
				if a >= cursor {
					found := valueAfter(s, "t", a, b)
					spans = append(spans, found...)
					pos = b
					if len(found) > 0 {
						cursor = found[len(found)-1].b
						pos = cursor
					}
					continue
				}
			}
			if !keywordASCIIStart[c] {
				pos++
				continue
			}
			if pos+1 >= len(s) {
				break
			}
			if next := s[pos+1]; next < 128 && !keywordPairASCII[c][next] {
				pos++
				continue
			}
		} else {
			r, size := utf8.DecodeRuneInString(s[pos:])
			if !keywordNonASCIIStart[r] {
				pos += size
				continue
			}
		}
		b, group := matchKeywordAt(s, pos)
		if group == 0 {
			if c < 128 {
				pos++
			} else {
				_, size := utf8.DecodeRuneInString(s[pos:])
				pos += size
			}
			continue
		}
		a := pos
		if a < cursor || !isKeywordGroup(s, a, b, group) {
			// A rejected match must not swallow the start of the next one:
			// "accessKey" first matches "sK".
			if c < 128 {
				pos = a + 1
			} else {
				_, size := utf8.DecodeRuneInString(s[a:])
				pos = a + size
			}
			continue
		}
		found := valueAfter(s, strings.ToLower(s[a:b]), a, b)
		spans = append(spans, found...)
		pos = b
		if len(found) > 0 {
			cursor = found[len(found)-1].b
			pos = cursor
		}
	}
	return spans
}

// isKeywordGroup applies the boundary rules of the match's group.
func isKeywordGroup(s string, a, b, group int) bool {
	if group == 1 { // Chinese
		return true
	}
	if continuesWord(s, b) {
		return false
	}
	if group == 2 { // long English word or code label
		return true
	}
	prev := byte(0)
	if a > 0 {
		prev = s[a-1]
	}
	camel := prev >= 'a' && prev <= 'z' && s[a] >= 'A' && s[a] <= 'Z'
	if isPassAkSk(s[a:b]) {
		// Also as a config key of its own: pass=x, sk = x (BG440-01), not
		// inside a word (mask=, task:) or as a verb (pass the test).
		return prev == '_' || prev == '-' || camel || !isAlnum(prev) && keyAssign(s, b)
	}
	return !isAlnum(prev) || camel
}

// isPassAkSk reports whether strings.ToLower(w) is "pass", "ak", or "sk"
// without allocating (matching isKeyword's exact behavior, including U+212A
// 'K' lowercasing to 'k').
func isPassAkSk(w string) bool {
	switch len(w) {
	case 2:
		c0, c1 := w[0], w[1]
		if c0 >= 'A' && c0 <= 'Z' {
			c0 += 'a' - 'A'
		}
		if c1 >= 'A' && c1 <= 'Z' {
			c1 += 'a' - 'A'
		}
		return (c0 == 'a' || c0 == 's') && c1 == 'k'
	case 4:
		if (w[0] == 'p' || w[0] == 'P') && (w[1] == 'a' || w[1] == 'A') &&
			(w[2] == 's' || w[2] == 'S') && (w[3] == 's' || w[3] == 'S') {
			return true
		}
		// 'a' or 's' followed by 3-byte U+212A 'K' (ToLower -> "ak" / "sk").
		c0 := w[0]
		if c0 >= 'A' && c0 <= 'Z' {
			c0 += 'a' - 'A'
		}
		return (c0 == 'a' || c0 == 's') && w[1] == 0xe2 && w[2] == 0x84 && w[3] == 0xaa
	}
	return false
}

// keyAssign reports a value assigned to the key ending at b: "=" (either
// width), or ":" before a secret-looking value; "PASS: TestName" and
// "pass: 3" are test output.
func keyAssign(s string, b int) bool {
	p := skipSpaces(s, b)
	if p >= len(s) {
		return false
	}
	switch r := runeAt(s, p); r {
	case '=', '＝':
		return true
	case ':', '：':
		start, end, _ := valueSpan(s, skipSpaces(s, p+utf8.RuneLen(r)))
		return secretLike(s[start:end])
	}
	return false
}

// continuesWord reports an identifier going on after a keyword: "tokens",
// "keymap", "password-stdin", "secretKeyFromEnv".
func continuesWord(s string, i int) bool {
	if i >= len(s) {
		return false
	}
	if isAlnum(s[i]) {
		return true
	}
	return (s[i] == '-' || s[i] == '_') && i+1 < len(s) && isAlnum(s[i+1])
}

// valueAfter finds the values the keyword s[a:b] introduces. A value right
// after a connector is taken as it is; one further on, or after a plain
// space, only if it reads like a secret. A secret-looking word does not end
// the search: a later "is x" / ": x" in the clause is masked too ("the
// password of db01-prod is x").
func valueAfter(s, kw string, a, b int) []span {
	pos := b
	// The closing quote of a JSON key or a quoted label: "app_secret": "x".
	if pos < len(s) && (s[pos] == '"' || s[pos] == '\'') {
		pos++
	}
	if kw == "authorization" || kw == "cookie" {
		if p := skipSpaces(s, pos); p < len(s) && s[p] == ':' {
			if found := headerValue(s, a, skipSpaces(s, p+1)); len(found) > 0 {
				return found
			}
		}
	}
	// After a flag (--password x) and after "Bearer" the space is the
	// separator.
	flag := startsWithDash(s, a) || kw == "bearer"
	var found []span
	explicit := false
	counting := strings.HasSuffix(kw, "token") && countContext(s, a)
	for words := 0; words < maxWords; words++ {
		pos, explicit = skipConnectors(s, pos, flag, explicit)
		if pos >= len(s) || strings.ContainsRune(stops, runeAt(s, pos)) {
			break
		}
		// A note in parentheses describes the keyword ("password (prod):",
		// "密码（生产）："); it is the value only if nothing follows it.
		if r := runeAt(s, pos); r == '(' || r == '（' {
			inner, after, ok := paren(s, pos)
			if !ok {
				break
			}
			if p := skipSpaces(s, after); connectorAt(s, p) {
				if rest := valueAfter(s, kw, a, after); len(rest) > 0 {
					return append(found, rest...)
				}
			}
			if v := s[inner.a:inner.b]; secretLike(v) || explicit && hasASCIIAlnum(v) && words == 0 {
				found = append(found, inner)
			}
			return found
		}
		start, end, next := valueSpan(s, pos)
		v := s[start:end]
		switch {
		case countWord(v):
			counting = true // "token 用量：4096"
		case v == "" || !hasASCIIAlnum(v):
			// A Chinese word ("密码后继续", "令牌为空") or a lone symbol.
		case strings.HasSuffix(kw, "token") && isNumber(v) && (counting || isCount(v)):
			return found // a count: Token：12,345, token 用量 4096, token: 300
		case explicit && (words == 0 || secretLike(v)):
			return append(found, span{start, end})
		case secretLike(v):
			found = append(found, span{start, end})
		}
		if next == pos {
			_, size := utf8.DecodeRuneInString(s[pos:])
			next = pos + size
		}
		pos, explicit = next, false
	}
	return found
}

// authScheme is a header value's scheme word and the spaces after it
// ("Bearer "). Only known schemes: a letters-only key is not one. token68 is
// one credential after it (RFC 7235); it counts alone only when the value,
// a space or a non-ASCII character (「，然后」) comes after it, so a
// parameter list (username="u", …) is masked whole.
var (
	authScheme = regexp.MustCompile(`^(?i:bearer|basic|digest|negotiate|ntlm|token|apikey|aws4-hmac-sha256)[ \t]+`)
	token68    = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*`)
)

// headerValue is what to mask of an Authorization / Cookie header whose
// value starts at p (BG434-01). The value ends at the quote it is written in
// (-H "Authorization: …", {"Authorization": "…"}) or at the end of the line.
// A known scheme word stays and one token68 credential after it is masked
// alone; anything else (a parameter list, cookies, an unknown scheme) is
// masked up to the value's end.
func headerValue(s string, a, p int) []span {
	end := len(s)
	if nl := strings.IndexAny(s[p:], "\r\n"); nl >= 0 {
		end = p + nl
	}
	n := a // the header name's start: Proxy-Authorization
	for n > 0 && (isAlnum(s[n-1]) || s[n-1] == '-') {
		n--
	}
	q := byte(0)
	if p < end && (s[p] == '"' || s[p] == '\'') {
		q, p = s[p], p+1
	} else if n > 0 && (s[n-1] == '"' || s[n-1] == '\'') {
		q = s[n-1]
	}
	if i := strings.IndexByte(s[p:end], q); q != 0 && i >= 0 {
		end = p + i
	}
	if m := authScheme.FindStringIndex(s[p:end]); m != nil && m[1] < end-p {
		p += m[1]
		if t := p + len(token68.FindString(s[p:end])); t > p && (t == end || s[t] == ' ' || s[t] == '\t' || s[t] >= utf8.RuneSelf) {
			return []span{{p, t}}
		}
	}
	if p < end {
		return []span{{p, end}}
	}
	return nil
}

// paren returns the inside of the parenthesis at pos and where the text
// after its closer starts.
func paren(s string, pos int) (span, int, bool) {
	open, size := utf8.DecodeRuneInString(s[pos:])
	closer := ')'
	if open == '（' {
		closer = '）'
	}
	line := s[pos+size:]
	if nl := strings.IndexAny(line, "\r\n"); nl >= 0 {
		line = line[:nl]
	}
	e := strings.IndexRune(line, closer)
	if e < 0 {
		return span{}, 0, false
	}
	inner := span{pos + size, pos + size + e}
	return inner, inner.b + utf8.RuneLen(closer), true
}

// isCount: a grouped number (12,345) or one of at most three digits.
func isCount(v string) bool {
	return strings.Contains(v, ",") || len(v) <= 3
}

// countContext reports a count word earlier on the keyword's line.
func countContext(s string, a int) bool {
	line := s[:a]
	if nl := strings.LastIndexAny(line, "\r\n"); nl >= 0 {
		line = line[nl+1:]
	}
	for _, w := range countWords {
		if strings.Contains(strings.ToLower(line), w) {
			return true
		}
	}
	return false
}

func countWord(v string) bool {
	for _, w := range countWords {
		if strings.EqualFold(v, w) {
			return true
		}
	}
	return false
}

func skipSpaces(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return i
}

// skipConnectors moves past spaces and joining words. Any of them except a
// plain space makes the next value explicit; after a flag a space does too.
func skipConnectors(s string, pos int, flag, explicit bool) (int, bool) {
	for pos < len(s) {
		if s[pos] == ' ' || s[pos] == '\t' {
			pos++
			if flag {
				explicit = true
			}
			continue
		}
		matched := false
		for _, c := range connectors {
			if strings.HasPrefix(s[pos:], c) {
				pos += len(c)
				explicit, matched = true, true
				break
			}
		}
		if !matched && hasWord(s, pos, "is") {
			pos += 2
			explicit, matched = true, true
		}
		if !matched {
			return pos, explicit
		}
	}
	return pos, explicit
}

// connectorAt reports a joining word at s[pos:] (not a plain space).
func connectorAt(s string, pos int) bool {
	for _, c := range connectors {
		if strings.HasPrefix(s[pos:], c) {
			return true
		}
	}
	return hasWord(s, pos, "is")
}

// hasWord reports the ASCII word w at s[pos:], followed by a space.
func hasWord(s string, pos int, w string) bool {
	return len(s) > pos+len(w) && strings.EqualFold(s[pos:pos+len(w)], w) && (s[pos+len(w)] == ' ' || s[pos+len(w)] == '\t')
}

var closers = map[rune]rune{'`': '`', '\'': '\'', '"': '"', '「': '」', '『': '』', '“': '”', '‘': '’'}

// valueSpan is the value at pos: the inside of a quote that closes on the
// same line, or a bare word up to a space, a quote or Chinese punctuation
// (& and , do not end it). It returns the span to mask and where the next
// word starts.
func valueSpan(s string, pos int) (int, int, int) {
	r, size := utf8.DecodeRuneInString(s[pos:])
	if closer, ok := closers[r]; ok {
		inner := pos + size
		line := s[inner:]
		if nl := strings.IndexAny(line, "\r\n"); nl >= 0 {
			line = line[:nl]
		}
		if e := strings.IndexRune(line, closer); e >= 0 {
			return inner, inner + e, inner + e + utf8.RuneLen(closer)
		}
		pos = inner
	}
	end := pos
	for end < len(s) {
		r, size := utf8.DecodeRuneInString(s[end:])
		if r == ' ' || r == '\t' || r == '"' || r == '\'' || r == '`' || r == '<' || r == '>' || r == ')' || strings.ContainsRune(stops, r) || strings.ContainsRune("：＝（【「『“‘", r) {
			break
		}
		end += size
	}
	next := end
	for end > pos && strings.IndexByte(".,;:!?]}", s[end-1]) >= 0 {
		end-- // sentence punctuation after the value stays
	}
	return pos, end, next
}

// secretLike: a value that reads as a credential even without "=" or "是"
// before it ("密码 hunter2pass"): six or more characters with a digit or a
// symbol. "admin", "continue" and "Google" do not.
func secretLike(v string) bool {
	if len(v) < 6 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c >= '0' && c <= '9' || c >= 0x21 && c <= 0x7e && !isAlnum(c) && strings.IndexByte("-_.()[]{}", c) < 0 {
			return true
		}
	}
	return false
}

func isNumber(v string) bool {
	return v[0] >= '0' && v[0] <= '9' && strings.Trim(v, "0123456789,._") == ""
}

func hasASCIIAlnum(v string) bool {
	for i := 0; i < len(v); i++ {
		if isAlnum(v[i]) {
			return true
		}
	}
	return false
}

// startsWithDash reports a keyword inside a flag word: --jwt-token, -password.
func startsWithDash(s string, a int) bool {
	i := a
	for i > 0 && (isAlnum(s[i-1]) || s[i-1] == '-' || s[i-1] == '_') {
		i--
	}
	return i < a && s[i] == '-'
}

func runeAt(s string, i int) rune {
	r, _ := utf8.DecodeRuneInString(s[i:])
	return r
}

func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// ---------- rule 2: high-entropy strings ----------

// assignment is a run's leading NAME= (BG427-01): a value of key length
// after it is judged alone, since the name's "_" and the "=" would make a
// base32 seed read as a word and an upper-case name with digits make a word
// read as a key.
var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*=`)

// A run of key characters, "/" included: base64 keys hold "/" (an AWS
// secret does about half the time) and are judged whole.
var entropyChar = func() [256]bool {
	var t [256]bool
	for c := 'a'; c <= 'z'; c++ {
		t[c] = true
	}
	for c := 'A'; c <= 'Z'; c++ {
		t[c] = true
	}
	for c := '0'; c <= '9'; c++ {
		t[c] = true
	}
	for _, c := range []byte("_+=./-") {
		t[c] = true
	}
	return t
}()

func isHexByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func isLowerOrDigit(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
}

func isUpperByte(c byte) bool {
	return c >= 'A' && c <= 'Z'
}

// isUUID matches ^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$
// without regex overhead (macOS writes them in upper case: Library/Containers/<UUID>).
func isUUID(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i := 0; i < 36; i++ {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if !isHexByte(s[i]) {
			return false
		}
	}
	return true
}

// matchesNameSegment is a zero-alloc deterministic equivalent of:
// ^(?:[a-z0-9._-]+|[A-Z]?[a-z][a-z0-9]*(?:[A-Z][a-z0-9]+)*[A-Z]{0,4}(?:\.[a-z0-9]+)?|[A-Z0-9_]{1,12}(?:\.[A-Za-z0-9]+)?|)$
func matchesNameSegment(seg string) bool {
	n := len(seg)
	if n == 0 {
		return true
	}
	// Alt 1: ^[a-z0-9._-]+$
	alt1 := true
	for i := 0; i < n; i++ {
		c := seg[i]
		if !(isLowerOrDigit(c) || c == '.' || c == '_' || c == '-') {
			alt1 = false
			break
		}
	}
	if alt1 {
		return true
	}
	// Alt 2: ^[A-Z]?[a-z][a-z0-9]*(?:[A-Z][a-z0-9]+)*[A-Z]{0,4}(?:\.[a-z0-9]+)?$
	{
		i := 0
		if i < n && isUpperByte(seg[i]) {
			i++
		}
		if i < n && seg[i] >= 'a' && seg[i] <= 'z' {
			i++
			for i < n && isLowerOrDigit(seg[i]) {
				i++
			}
			for i < n && isUpperByte(seg[i]) {
				if i+1 < n && isLowerOrDigit(seg[i+1]) {
					i += 2
					for i < n && isLowerOrDigit(seg[i]) {
						i++
					}
					continue
				}
				break
			}
			trailUpper := 0
			for i < n && isUpperByte(seg[i]) {
				trailUpper++
				i++
			}
			if trailUpper <= 4 {
				if i == n {
					return true
				}
				if seg[i] == '.' && i+1 < n {
					i++
					ok := true
					for ; i < n; i++ {
						if !isLowerOrDigit(seg[i]) {
							ok = false
							break
						}
					}
					if ok {
						return true
					}
				}
			}
		}
	}
	// Alt 3: ^[A-Z0-9_]{1,12}(?:\.[A-Za-z0-9]+)?$
	dot := strings.IndexByte(seg, '.')
	stem := seg
	if dot >= 0 {
		stem = seg[:dot]
	}
	if len(stem) >= 1 && len(stem) <= 12 {
		ok := true
		for i := 0; i < len(stem); i++ {
			c := stem[i]
			if !(isUpperByte(c) || (c >= '0' && c <= '9') || c == '_') {
				ok = false
				break
			}
		}
		if ok {
			if dot < 0 {
				return true
			}
			ext := seg[dot+1:]
			if len(ext) > 0 {
				for i := 0; i < len(ext); i++ {
					if !isAlnum(ext[i]) {
						return false
					}
				}
				return true
			}
		}
	}
	return false
}

// nameLike: a segment written as words. Random base62 also fits the
// camel pattern, but its humps are one or two letters ("AbCdEf…"); a name
// of three or more humps has at most a third of such short humps
// ("LoginPageV2Container"). Short names ("v2", "Ad") are names.
func nameLike(seg string) bool {
	if isUUID(seg) {
		return true
	}
	if !matchesNameSegment(seg) {
		return false
	}
	stem := seg
	if dot := strings.IndexByte(seg, '.'); dot >= 0 {
		stem = seg[:dot]
	}
	// Count humps matching `[A-Z]?[a-z0-9]+|[A-Z]+` without allocating.
	humps, short := 0, 0
	for i := 0; i < len(stem); {
		c := stem[i]
		if isLowerOrDigit(c) {
			start := i
			i++
			for i < len(stem) && isLowerOrDigit(stem[i]) {
				i++
			}
			humps++
			if i-start <= 2 {
				short++
			}
		} else if isUpperByte(c) {
			start := i
			if i+1 < len(stem) && isLowerOrDigit(stem[i+1]) {
				i += 2
				for i < len(stem) && isLowerOrDigit(stem[i]) {
					i++
				}
			} else {
				i++
				for i < len(stem) && isUpperByte(stem[i]) {
					i++
				}
			}
			humps++
			if i-start <= 2 {
				short++
			}
		} else {
			i++
		}
	}
	return humps < 3 || short*3 <= humps
}

// entropySpans are the random-looking runs. A run with "/" is a path when
// every segment reads as a name; otherwise its random segments are masked,
// or, outside a URL, the whole run when it is random only as a whole
// (base64 with "/").
func entropySpans(s string) []span {
	var spans []span
	for idx := 0; idx < len(s); {
		if !entropyChar[s[idx]] {
			idx++
			continue
		}
		start := idx
		for idx < len(s) && entropyChar[s[idx]] {
			idx++
		}
		if idx-start < 20 {
			continue
		}
		a, b := trimRun(s, start, idx)
		// A short value stays in the run: it is random only together with
		// its name, and a padded base64 key (Ab…Yz=) is a name with nothing
		// after it.
		if eq := strings.IndexByte(s[a:b], '='); eq > 0 {
			if n := assignment.FindStringIndex(s[a : a+eq+1]); n != nil {
				if va, vb := trimRun(s, a+n[1], b); vb-va >= 20 {
					a, b = va, vb
				}
			}
		}
		if b-a < 20 {
			continue
		}
		if !strings.Contains(s[a:b], "/") {
			if random(s[a:b]) {
				spans = append(spans, span{a, b})
			}
			continue
		}
		var segs []span
		// long: a segment of 20+ characters that is not random (a UUID, a
		// long name) makes the run a path, never one base64 key.
		names, long := true, false
		for i := a; i <= b; {
			e := strings.IndexByte(s[i:b], '/')
			if e < 0 {
				e = b - i
			}
			seg := s[i : i+e]
			name := nameLike(seg)
			if len(seg) >= 20 && !name {
				if random(seg) {
					segs = append(segs, span{i, i + e})
				} else {
					long = true
				}
			}
			if !name {
				names = false
			}
			i += e + 1
		}
		// A URL's path is judged segment by segment: its host and words
		// stay even when one segment is an unusual name.
		url := a >= 3 && s[a-3:a] == "://"
		switch {
		case len(segs) > 0:
			spans = append(spans, segs...)
		case !names && !url && !long && random(s[a:b]):
			spans = append(spans, span{a, b})
		}
	}
	return spans
}

func trimRun(s string, a, b int) (int, int) {
	for a < b && strings.IndexByte("._-/", s[a]) >= 0 {
		a++
	}
	for b > a && strings.IndexByte("._-/", s[b-1]) >= 0 {
		b--
	}
	return a, b
}

func shortAlphaPrefixLen(c string) int {
	limit := min(len(c), 5)
	for i := 0; i < limit; i++ {
		ch := c[i]
		if ch == '-' {
			if i >= 1 && i <= 4 {
				return i + 1
			}
			return 0
		}
		if !((ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z')) {
			return 0
		}
	}
	return 0
}

func isHexRun(s string) bool {
	if len(s) == 0 {
		return true
	}
	for i := 0; i < len(s); i++ {
		if !isHexByte(s[i]) {
			return false
		}
	}
	return true
}

func isPaddedBase64(s string) bool {
	n := len(s)
	if n < 2 || s[n-1] != '=' {
		return false
	}
	pad := 1
	if s[n-2] == '=' {
		pad = 2
	}
	body := n - pad
	if body <= 0 {
		return false
	}
	for i := 0; i < body; i++ {
		ch := s[i]
		if !(isAlnum(ch) || ch == '+' || ch == '/' || ch == '_' || ch == '-') {
			return false
		}
	}
	return true
}

func isEnvAssign(s string) bool {
	n := len(s)
	if n < 2 || s[n-1] != '=' {
		return false
	}
	c0 := s[0]
	if c0 >= 'A' && c0 <= 'Z' {
		for i := 1; i < n-1; i++ {
			ch := s[i]
			if !((ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_') {
				return false
			}
		}
		return true
	}
	if c0 >= 'a' && c0 <= 'z' {
		for i := 1; i < n-1; i++ {
			ch := s[i]
			if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_') {
				return false
			}
		}
		return true
	}
	return false
}

// random decides whether c is a key rather than a word, an id or a path.
// UUIDs need no exception: written in one case with dashes, they never mix
// upper and lower case and are not a dash-free base32 run.
func random(c string) bool {
	if pLen := shortAlphaPrefixLen(c); pLen > 0 {
		// A prefixed hex token (e.g. t-<40 hex>): no commit hash has one.
		if rest := c[pLen:]; len(rest) >= 32 && isHexRun(rest) {
			return true
		}
	}
	var upper, lower, digit, other int
	for i := 0; i < len(c); i++ {
		switch ch := c[i]; {
		case ch >= 'A' && ch <= 'Z':
			upper++
		case ch >= 'a' && ch <= 'z':
			lower++
		case ch >= '0' && ch <= '9':
			digit++
		default:
			other++
		}
	}
	if isHexRun(c) {
		return len(c) > 40 // a commit hash is at most 40 hex digits
	}
	switch {
	case upper > 0 && lower > 0 && digit > 0:
		return true
	case lower == 0 && other == 0 && upper > 0 && digit > 0:
		return true // base32 / AWS-style keys: AKIA…
	case len(c) > 0 && c[len(c)-1] == '=' && upper+lower > 0 && isPaddedBase64(c) && !isEnvAssign(c):
		return true // padded base64
	}
	return false
}

// ---------- structural forms ----------

type rule struct {
	re       *regexp.Regexp
	need     []string // fast literal prefilter: skip regex when none of these appear in s
	needFold []string // fast case-insensitive prefilter: when set, at least one must appear in s
	may      func(redactFeatures) bool
	repl     string
	// fn, when set, rewrites each match instead of repl; sub holds the
	// submatches of that match.
	fn func(sub []string) string
}

// value is one argument value: a quoted string ('…' or "…", spaces allowed)
// or a bare word.
const value = `('[^']*'|"[^"]*"|[^\s'"]+)`

// secretEnd is where a bare value's secret ends (BG416-01): at a clause stop,
// a closing curly quote or a Chinese character, as in
// 「curl -u admin:hunter2，然后重启」. What follows is the sentence and stays.
// A secret that starts with a Chinese character (-p密码1234) is Chinese
// itself and runs to the stop (BG446-01).
func secretEnd(v string) int {
	r0, _ := utf8.DecodeRuneInString(v)
	han := !unicode.Is(unicode.Han, r0)
	for i, r := range v {
		if strings.ContainsRune(stops+"”’", r) || han && unicode.Is(unicode.Han, r) {
			return i
		}
	}
	return len(v)
}

// maskValue masks v and keeps its quotes, so the line stays readable.
func maskValue(v string) string {
	if len(v) >= 2 && (v[0] == '\'' || v[0] == '"') && v[len(v)-1] == v[0] {
		return v[:1] + Mask + v[:1]
	}
	if i := secretEnd(v); i > 0 {
		return Mask + v[i:]
	}
	return v
}

// maskUserPass keeps the name of a name:password value and masks the
// password; a value without a colon is a name only, and one with nothing
// after the colon has no password.
func maskUserPass(v string) string {
	q, inner := "", v
	if len(v) >= 2 && (v[0] == '\'' || v[0] == '"') && v[len(v)-1] == v[0] {
		q, inner = v[:1], v[1:len(v)-1]
	}
	name, pass, ok := strings.Cut(inner, ":")
	end := len(pass)
	if q == "" {
		end = secretEnd(pass)
	}
	if !ok || end == 0 {
		return v
	}
	return q + name + ":" + Mask + pass[end:] + q
}

// maskURLPassword masks the password of a URL's userinfo. The password may
// itself hold "/" or "@" (people paste them unencoded), so the userinfo ends
// at the "@" whose host part holds no other "@"; a userinfo with "?" or "#"
// is a query instead. "host:5173/@vite" is a port and a path, not a name and
// a password: a "password" that is digits up to its first "/" stays.
func maskURLPassword(sub []string) string {
	scheme, rest := sub[1], sub[2]
	at := -1
	for i := len(rest) - 1; i >= 0; i-- {
		if rest[i] != '@' {
			continue
		}
		if strings.ContainsAny(rest[:i], "?#") {
			continue
		}
		at = i
		break
	}
	if at < 0 {
		return sub[0]
	}
	name, pass, ok := strings.Cut(rest[:at], ":")
	// The name may be empty: redis://:password@host (BG433-01).
	if !ok || pass == "" || strings.Contains(name, "/") {
		return sub[0]
	}
	if port, _, slash := strings.Cut(pass, "/"); slash && strings.Trim(port, "0123456789") == "" {
		return sub[0]
	}
	return scheme + name + ":" + Mask + rest[at:]
}

func keepPrefix(m []string) string { return m[1] + maskValue(m[2]) }

var structural = []rule{
	// The password of a URL's userinfo (proxy, git remote): scheme://user:***@.
	{re: regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)([^\s'"<>]+)`), need: []string{"://"}, may: func(f redactFeatures) bool { return f.urlScheme }, fn: maskURLPassword},
	// Bot webhook URLs that carry their token (a UUID) in the path.
	{re: regexp.MustCompile(`(/open-apis/bot/v2/hook/)[\w-]+`), need: []string{botHookNeed}, may: func(f redactFeatures) bool { return f.botHook }, repl: "${1}" + Mask},
	// Vendor key prefixes, whatever the rest looks like (a short or test key
	// is not random enough for rule 2): OpenAI/Anthropic sk-…, Slack xox?-…,
	// GitHub/GitLab tokens, cloud access keys AKLT…, AWS AKIA/ASIA…, a JWT.
	{re: regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`), need: []string{"sk-"}, may: func(f redactFeatures) bool { return f.skPrefix }, repl: Mask},
	{re: regexp.MustCompile(`\bxox[abprs]-[\w-]{10,}`), need: []string{"xox"}, may: func(f redactFeatures) bool { return f.xox }, repl: Mask},
	{re: regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_\w{20,}|glpat-[\w-]{20,})`), need: []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "glpat-"}, may: func(f redactFeatures) bool { return f.ghToken }, repl: Mask},
	{re: regexp.MustCompile(`\bAKLT[A-Za-z0-9_-]{16,}`), need: []string{"AKLT"}, may: func(f redactFeatures) bool { return f.aklt }, repl: Mask},
	{re: regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), need: []string{"AKIA", "ASIA"}, may: func(f redactFeatures) bool { return f.awsKey }, repl: Mask},
	{re: regexp.MustCompile(`\beyJ[\w-]{8,}\.[\w-]{8,}\.[\w-]{8,}`), need: []string{"eyJ"}, may: func(f redactFeatures) bool { return f.eyJ }, repl: Mask},
	// curl -u / -uNAME:PASS / --user name:password, quoted or not.
	{re: regexp.MustCompile(`(\s(?:-u\s*|--user(?:\s+|=)))` + value), need: []string{"-u", "--user"}, may: func(f redactFeatures) bool { return f.dashU }, fn: func(m []string) string { return m[1] + maskUserPass(m[2]) }},
	// -pPASSWORD / -a PASSWORD of the tools where that flag is the password.
	// Only there, and only within that one command (not past | & ;): -p is a
	// prompt or a port elsewhere (claude -p, ssh -p).
	{re: regexp.MustCompile(`((?i:\b(?:mysql|mysqldump|mysqladmin|mariadb)\b)[^\n|&;]*?\s-p)` + value), need: []string{"-p"}, needFold: []string{"mysql", "mariadb"}, may: func(f redactFeatures) bool { return f.dashP && (f.foldMySQL || f.foldMariaDB) }, fn: keepPrefix},
	{re: regexp.MustCompile(`((?i:\bsshpass\b)[^\n|&;]*?\s-p\s*)` + value), need: []string{"-p"}, needFold: []string{"sshpass"}, may: func(f redactFeatures) bool { return f.dashP && f.foldSSHPass }, fn: keepPrefix},
	{re: regexp.MustCompile(`((?i:\bredis-cli\b)[^\n|&;]*?\s-a\s*)` + value), need: []string{"-a"}, needFold: []string{"redis-cli"}, may: func(f redactFeatures) bool { return f.dashA && f.foldRedisCLI }, fn: keepPrefix},
	{re: regexp.MustCompile(`((?i:\bdocker\s+login\b)[^\n|&;]*?\s-p\s*)` + value), need: []string{"-p"}, needFold: []string{"docker"}, may: func(f redactFeatures) bool { return f.dashP && f.foldDocker }, fn: keepPrefix},
}

// ---------- PEM private keys (BG263-01) ----------

// pemEdits replace each private key block: BEGIN to its END, or, with no
// END after it, BEGIN and the key lines that follow it (pemBody).
func pemEdits(s string) []edit {
	if !strings.Contains(s, pemBeginNeed) {
		return nil
	}
	return pemEditsCore(s)
}

func pemEditsWith(s string, f redactFeatures) []edit {
	if !f.pemBegin {
		return nil
	}
	return pemEditsCore(s)
}

func pemEditsCore(s string) []edit {
	begins := pemBegin.FindAllStringIndex(s, -1)
	if len(begins) == 0 {
		return nil
	}
	ends := pemEnd.FindAllStringIndex(s, -1)
	var out []edit
	last := 0
	for _, loc := range begins {
		if loc[0] < last {
			continue
		}
		for len(ends) > 0 && ends[0][0] < loc[1] {
			ends = ends[1:]
		}
		end := loc[1]
		if len(ends) > 0 {
			end = ends[0][1]
		} else {
			n, _ := pemBody(s[loc[1]:])
			end += n
			if n == 0 && strings.HasPrefix(s[end:], " "+Mask) {
				end += len(" " + Mask) // keep an already masked header idempotent
			}
		}
		if e, ok := replaced(s, loc[0], end, pemMask); ok {
			out = append(out, e)
		}
		last = end
	}
	return out
}

// pemBody is how much of s, the text after a BEGIN line's marker, is key
// lines: each a PEM header (Proc-Type, DEK-Info), a blank line before more of
// them, or at least pemLine base64 characters. Lines end in a newline, CRLF,
// or an escaped "\n" (a key inside JSON). open: s could still be a key block
// being written — it ends in key lines, blank lines, the start of a line or
// of the END line, or a key's short last line (one after a full one).
func pemBody(s string) (n int, open bool) {
	body, short := false, false
	for i := 0; ; {
		k := pemBreak(s[i:])
		if k == 0 {
			return n, i == len(s)
		}
		j := i + k
		e := len(s)
		if x := strings.IndexAny(s[j:], "\r\n\\"); x >= 0 {
			e = j + x
		}
		// final: the last line, maybe unfinished (a CR without its LF yet).
		line, final := s[j:e], s[e:] == "" || s[e:] == "\r"
		switch {
		case final && (strings.HasPrefix(line, "-----END") || strings.HasPrefix("-----END", line)):
			// The END line being written (OpenBlock saw no finished one).
			return n, true
		case line == "":
		case short:
			return n, false
		case strings.HasPrefix(line, "Proc-Type:") || strings.HasPrefix(line, "DEK-Info:"):
			n = e
		case len(line) >= pemLine && base64Line(line):
			n, body = e, true
		case base64Line(line) && (final || body):
			// Too short to take: the key's last line, or a line being written.
			short = !final
		default:
			return n, false
		}
		if final {
			return n, true
		}
		i = e
	}
}

// pemBreak is the length of the line break s starts with, or 0.
func pemBreak(s string) int {
	for _, br := range []string{"\r\n", "\n", `\r\n`, `\n`} {
		if strings.HasPrefix(s, br) {
			return len(br)
		}
	}
	return 0
}

func base64Line(s string) bool {
	return strings.Trim(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/=") == ""
}
