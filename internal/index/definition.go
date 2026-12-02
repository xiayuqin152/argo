package index

import (
	"bytes"
	"context"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// MaxDefinitions bounds the candidates returned by Definition and Lookup.
const MaxDefinitions = 50

// cursorIdent is the identifier under the cursor and what qualifies it.
type cursorIdent struct {
	name   string
	start  int    // byte offset of the name in content
	line   int    // 1-based
	col    int    // 1-based UTF-16 column of the name start
	dotQ   string // "x" in "x.name"; "." or "->" for other receivers
	recv   string // receiver identifier of "x.name" / "x->name", if any
	scoped bool   // followed by "::" (names a class or namespace)
	scopeQ string // "A::B" in "A::B::name"
}

// lineAt returns the 1-based line of b (without trailing '\n') and its byte
// start offset in b without allocating.
func lineAt(b []byte, line int) ([]byte, int, bool) {
	if line < 1 {
		return nil, 0, false
	}
	start := 0
	for cur := 1; cur < line; cur++ {
		idx := bytes.IndexByte(b[start:], '\n')
		if idx < 0 {
			return nil, 0, false
		}
		start += idx + 1
	}
	idx := bytes.IndexByte(b[start:], '\n')
	if idx < 0 {
		return b[start:], start, true
	}
	return b[start : start+idx], start, true
}

// identAtCursor finds the identifier at 1-based line and UTF-16 column. A
// cursor just after the identifier also counts.
func identAtCursor(content []byte, line, column int) (cursorIdent, bool) {
	l, lineStart, ok := lineAt(content, line)
	if !ok {
		return cursorIdent{}, false
	}
	i := byteOffsetOfColumn(l, column)
	if i >= len(l) || !isIdentByte(l[i]) {
		if i > 0 && i-1 < len(l) && isIdentByte(l[i-1]) {
			i--
		} else {
			return cursorIdent{}, false
		}
	}
	a, b := i, i
	for a > 0 && isIdentByte(l[a-1]) {
		a--
	}
	for b < len(l) && isIdentByte(l[b]) {
		b++
	}
	for a < b && isDigit(l[a]) {
		a++ // not an identifier start
	}
	if a == b {
		return cursorIdent{}, false
	}
	id := cursorIdent{name: string(l[a:b]), start: lineStart + a, line: line, col: utf16Len(l[:a]) + 1}
	id.scoped = b+1 < len(l) && l[b] == ':' && l[b+1] == ':'
	if a > 0 && l[a-1] == '~' {
		id.name = "~" + id.name
		a--
	}
	// "x.name" (also "x?.name" and "x->name").
	j := a
	switch {
	case j > 0 && l[j-1] == '.':
		j--
		if j > 0 && l[j-1] == '?' {
			j--
		}
	case j > 1 && l[j-1] == '>' && l[j-2] == '-':
		j -= 2
	}
	if j < a {
		// dotQ is the receiver identifier, or "." / "->" when the receiver is
		// an expression; only a plain identifier can name a Go package.
		k := j
		for k > 0 && isIdentByte(l[k-1]) {
			k--
		}
		id.recv = string(l[k:j])
		switch {
		case l[j] == '-':
			id.dotQ = "->"
		case k == j:
			id.dotQ = "."
		default:
			id.dotQ = id.recv
		}
		return id, true
	}
	// "A::B::name".
	var segs []string
	for j >= 2 && l[j-1] == ':' && l[j-2] == ':' {
		k := j - 2
		e := k
		for k > 0 && isIdentByte(l[k-1]) {
			k--
		}
		if k == e {
			break
		}
		segs = append([]string{string(l[k:e])}, segs...)
		j = k
	}
	id.scopeQ = strings.Join(segs, "::")
	return id, true
}

type defCand struct {
	root  int // index into snaps; -1 for the current buffer
	file  *fileData
	sym   *entry
	tier  int
	keys  [6]int
	match Match
}

type rawDefCand struct {
	root int
	file *fileData
	sym  *entry
}

// findDefinitions resolves the identifier at the cursor of the file at
// path (absolute, with the given current content) against the snapshots.
func findDefinitions(ctx context.Context, snaps []rootSnap, filePath string, content []byte, line, column int) ([]Match, error) {
	id, ok := identAtCursor(content, line, column)
	if !ok {
		return nil, nil
	}
	lang := LangOf(filePath)
	langFam := langFamily(lang)
	fileDir := filepath.Dir(filePath)
	ownRoot := -1
	for i, rs := range snaps {
		if within(filePath, rs.root) && (ownRoot < 0 || len(rs.root) > len(snaps[ownRoot].root)) {
			ownRoot = i
		}
	}

	// Go "pkg.Name": resolve pkg through the file's imports.
	goImport := ""
	if lang == LangGo && id.dotQ != "" && id.dotQ != "." && id.dotQ != "->" {
		if imps := goImports(content); imps != nil {
			goImport = imps[id.dotQ]
		}
	}
	var mods []goModule
	fallbackWant := ""
	if goImport != "" {
		mods = goModules(snaps)
		fallbackWant = goPackageNameGuess(goImport)
	}

	scopeSuffix := ""
	if id.scopeQ != "" {
		scopeSuffix = "::" + id.scopeQ
	}
	wantMask := charMask(id.name)
	recvNorm := ""
	if id.recv != "" {
		recvNorm = normName(id.recv)
	}

	makeCand := func(ri int, rootPath string, f *fileData, e *entry, resolveGoImport bool) defCand {
		abs := filePath
		absDir := fileDir
		if ri >= 0 {
			abs = filepath.Join(rootPath, filepath.FromSlash(f.path))
			absDir = filepath.Dir(abs)
		}
		c := defCand{root: ri, file: f, sym: e}
		switch {
		case abs == filePath:
			c.tier = 0
		case absDir == fileDir:
			c.tier = 1
		case ri >= 0 && ri == ownRoot:
			c.tier = 2
		default:
			c.tier = 3
		}
		qualMiss := 0
		if id.scopeQ != "" && !(e.container == id.scopeQ || strings.HasSuffix(e.container, scopeSuffix)) {
			qualMiss = 1
		}
		langMiss := 0
		if f.lang != lang && langFamily(f.lang) != langFam {
			langMiss = 1
		}
		decl := 0
		if e.kind == KindDeclaration {
			decl = 1
		}
		memberMiss := 0
		if id.dotQ != "" && !resolveGoImport && e.container == "" {
			memberMiss = 1 // "x.name" usually names a method or field
		}
		// "creative_meta_operator_->init()" most likely calls
		// CreativeMetaOperator::init.
		recvMiss := 0
		if id.recv != "" && !resolveGoImport && !nameLikeNorm(recvNorm, lastContainerSegment(e.container)) {
			recvMiss = 1
		}
		// "Foo::" names the class, not its constructor.
		ctor := 0
		if e.kind == KindMethod || e.kind == KindDeclaration {
			if last := lastSegment(e.container); last == e.name || (len(e.name) == len(last)+1 && e.name[0] == '~' && e.name[1:] == last) {
				ctor = 1
			}
		}
		if id.scoped && !isTypeKind(e.kind) {
			ctor = 1
		}
		// Within a tier, nearer directories first.
		c.keys = [6]int{qualMiss, recvMiss, c.tier, -commonDirs(fileDir, absDir), langMiss, decl*4 + ctor*2 + memberMiss}
		c.match = Match{Name: e.name, Kind: e.kind, Path: abs, Line: int(e.line), Column: int(e.col), Container: e.container, Lang: f.lang}
		if ri >= 0 {
			c.match.Root = rootPath
		} else if ownRoot >= 0 {
			c.match.Root = snaps[ownRoot].root
		}
		return c
	}

	var cands []defCand
	// The current buffer may be unsaved: use its own symbols, not the index.
	if goImport == "" || goDirMatches(mods, -1, path.Dir(filePath), goImport) {
		cur := &fileData{path: filePath, lang: lang, syms: toEntries(extractLang(lang, content))}
		for k := range cur.syms {
			e := &cur.syms[k]
			if e.mask != wantMask || e.name != id.name {
				continue
			}
			if goImport != "" && (cur.lang != LangGo || e.container != "" || e.kind == KindField) {
				continue
			}
			cands = append(cands, makeCand(-1, "", cur, e, goImport != ""))
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ownPaths := make([]string, len(snaps))
	for ri, rs := range snaps {
		if within(filePath, rs.root) {
			if r, err := filepath.Rel(rs.root, filePath); err == nil {
				ownPaths[ri] = filepath.ToSlash(r)
			}
		}
	}

	type defChunk struct {
		snap     int
		from, to int
	}
	var chunks []defChunk
	if goImport != "" {
		const chunkFiles = 4096
		for si, rs := range snaps {
			n := len(rs.snap.files)
			for from := 0; from < n; from += chunkFiles {
				chunks = append(chunks, defChunk{snap: si, from: from, to: min(from+chunkFiles, n)})
			}
		}
	} else {
		const chunkSyms = 16 << 10
		for si, rs := range snaps {
			from, n := 0, 0
			for fi, f := range rs.snap.files {
				n += len(f.syms)
				if n >= chunkSyms {
					chunks = append(chunks, defChunk{snap: si, from: from, to: fi + 1})
					from, n = fi+1, 0
				}
			}
			if from < len(rs.snap.files) {
				chunks = append(chunks, defChunk{snap: si, from: from, to: len(rs.snap.files)})
			}
		}
	}

	if len(chunks) > 0 {
		chunkCands := make([][]defCand, len(chunks))
		var chunkFallback [][]rawDefCand
		var foundPrimary atomic.Bool
		if goImport != "" {
			chunkFallback = make([][]rawDefCand, len(chunks))
			if len(cands) > 0 {
				foundPrimary.Store(true)
			}
		}

		scanChunk := func(ci int) {
			ch := chunks[ci]
			rs := snaps[ch.snap]
			own := ownPaths[ch.snap]
			var localCands []defCand
			if goImport != "" {
				var localFallback []rawDefCand
				lastDir := ""
				lastPrimary := false
				lastFallback := false
				primSet := foundPrimary.Load()
				for _, f := range rs.snap.files[ch.from:ch.to] {
					if f.lang != LangGo {
						continue
					}
					dir := path.Dir(f.path)
					if dir != lastDir {
						lastDir = dir
						lastPrimary = goDirMatches(mods, ch.snap, dir, goImport)
						lastFallback = path.Base(dir) == fallbackWant
					}
					wantPrimary := lastPrimary && f.path != own
					wantFallback := lastFallback && !primSet
					if wantFallback && foundPrimary.Load() {
						primSet = true
						wantFallback = false
					}
					if !wantPrimary && !wantFallback {
						continue
					}
					for k := range f.syms {
						e := &f.syms[k]
						if e.mask != wantMask || e.name != id.name || e.container != "" || e.kind == KindField {
							continue
						}
						if wantPrimary {
							localCands = append(localCands, makeCand(ch.snap, rs.root, f, e, true))
							if !primSet {
								foundPrimary.Store(true)
								primSet = true
								wantFallback = false
							}
						} else if wantFallback {
							localFallback = append(localFallback, rawDefCand{root: ch.snap, file: f, sym: e})
						}
					}
				}
				chunkCands[ci] = localCands
				if !primSet && len(localFallback) > 0 {
					chunkFallback[ci] = localFallback
				}
				return
			}
			for _, f := range rs.snap.files[ch.from:ch.to] {
				if f.path == own {
					continue
				}
				for k := range f.syms {
					e := &f.syms[k]
					if e.mask == wantMask && e.name == id.name {
						localCands = append(localCands, makeCand(ch.snap, rs.root, f, e, false))
					}
				}
			}
			chunkCands[ci] = localCands
		}

		workers := min(runtime.GOMAXPROCS(0), 16, len(chunks))
		if workers == 1 {
			for ci := range chunks {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				scanChunk(ci)
			}
		} else {
			var next atomic.Int64
			var wg sync.WaitGroup
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						ci := int(next.Add(1) - 1)
						if ci >= len(chunks) || ctx.Err() != nil {
							return
						}
						scanChunk(ci)
					}
				}()
			}
			wg.Wait()
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		for _, cc := range chunkCands {
			cands = append(cands, cc...)
		}
		if goImport != "" && len(cands) == 0 {
			// Import not resolvable to an indexed directory (e.g. the standard
			// library): fall back to package-level Go symbols in directories
			// named like the package.
			for _, fb := range chunkFallback {
				for _, rc := range fb {
					cands = append(cands, makeCand(rc.root, snaps[rc.root].root, rc.file, rc.sym, false))
				}
			}
		}
	}

	// Drop the declaration under the cursor itself when anything else exists.
	if len(cands) > 1 {
		out := cands[:0]
		for _, c := range cands {
			if c.root == -1 && int(c.sym.line) == id.line && int(c.sym.col) == id.col {
				continue
			}
			out = append(out, c)
		}
		if len(out) > 0 {
			cands = out
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		for k := range a.keys {
			if a.keys[k] != b.keys[k] {
				return a.keys[k] < b.keys[k]
			}
		}
		if a.match.Path != b.match.Path {
			return a.match.Path < b.match.Path
		}
		return a.match.Line < b.match.Line
	})
	if len(cands) > MaxDefinitions {
		cands = cands[:MaxDefinitions]
	}
	out := make([]Match, len(cands))
	for i, c := range cands {
		out[i] = c.match
	}
	return out, nil
}

func langFamily(l Lang) Lang {
	switch l {
	case LangC, LangCPP, LangObjC:
		return LangCPP
	case LangJavaScript, LangTypeScript:
		return LangTypeScript
	case LangJava, LangKotlin:
		return LangJava
	}
	return l
}

func sameFamily(a, b Lang) bool {
	return langFamily(a) == langFamily(b)
}

// within reports whether p is root or below it.
func within(p, root string) bool {
	return p == root || strings.HasPrefix(p, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator))
}

type goModule struct {
	root int    // snapshot index
	dir  string // root-relative directory of go.mod ("." for the root)
	path string // module path
}

func goModules(snaps []rootSnap) []goModule {
	var mods []goModule
	for ri, rs := range snaps {
		for _, f := range rs.snap.goMods {
			for _, e := range f.syms {
				if e.kind == KindModule {
					mods = append(mods, goModule{root: ri, dir: path.Dir(f.path), path: e.name})
				}
			}
		}
	}
	// Longest directory first so the innermost module wins.
	sort.Slice(mods, func(i, j int) bool { return len(mods[i].dir) > len(mods[j].dir) })
	return mods
}

// goDirMatches reports whether the root-relative directory dir of root ri
// is the package with import path imp: via the innermost go.mod module, a
// vendor/ prefix, or, outside any module, a path suffix.
func goDirMatches(mods []goModule, ri int, dir, imp string) bool {
	if dir == "vendor" || strings.HasSuffix(dir, "/vendor") {
		if imp == "" {
			return true
		}
	} else if i := strings.LastIndex(dir, "/vendor/"); i >= 0 {
		if dir[i+len("/vendor/"):] == imp {
			return true
		}
	} else if strings.HasPrefix(dir, "vendor/") {
		if dir[len("vendor/"):] == imp {
			return true
		}
	}
	for _, m := range mods {
		if m.root != ri {
			continue
		}
		if m.dir != "." && dir != m.dir && !(len(dir) > len(m.dir) && dir[len(m.dir)] == '/' && strings.HasPrefix(dir, m.dir)) {
			continue
		}
		rel := dir
		if m.dir != "." {
			rel = strings.TrimPrefix(strings.TrimPrefix(dir, m.dir), "/")
		} else if dir == "." {
			rel = ""
		}
		if rel == "" {
			return m.path == imp
		}
		return len(imp) == len(m.path)+1+len(rel) &&
			imp[:len(m.path)] == m.path &&
			imp[len(m.path)] == '/' &&
			imp[len(m.path)+1:] == rel
	}
	if dir == imp {
		return true
	}
	return len(imp) > len(dir) && imp[len(imp)-len(dir)-1] == '/' && strings.HasSuffix(imp, dir)
}

func isTypeKind(k Kind) bool {
	switch k {
	case KindClass, KindStruct, KindInterface, KindEnum, KindUnion, KindNamespace, KindType, KindTypedef, KindMessage, KindService, KindTrait, KindException, KindModule:
		return true
	}
	return false
}

// lastContainerSegment returns the last "::" or "." separated segment of s,
// matching lastSegment(strings.ReplaceAll(s, ".", "::")) with zero allocations.
func lastContainerSegment(s string) string {
	for j := len(s) - 1; j >= 0; j-- {
		switch s[j] {
		case '.':
			if j+1 < len(s) && s[j+1] == ':' {
				return s[j+2:]
			}
			return s[j+1:]
		case ':':
			if j > 0 && s[j-1] == ':' {
				return s[j+1:]
			}
		}
	}
	return s
}

func normName(s string) string {
	s = strings.TrimPrefix(s, "m_")
	return strings.ToLower(strings.ReplaceAll(s, "_", ""))
}

// nameLikeNorm compares a pre-normalized receiver variable with a type name
// ignoring case, underscores and a leading "m_" prefix.
func nameLikeNorm(recvNorm, typ string) bool {
	if len(recvNorm) < 3 {
		return false
	}
	if isASCII(typ) {
		typ = strings.TrimPrefix(typ, "m_")
		if len(typ) < 3 {
			return false
		}
		var stackBuf [128]byte
		var tb []byte
		if len(typ) <= len(stackBuf) {
			tb = stackBuf[:0]
		} else {
			tb = make([]byte, 0, len(typ))
		}
		for i := 0; i < len(typ); i++ {
			c := typ[i]
			if c == '_' {
				continue
			}
			tb = append(tb, lowerByte(c))
		}
		if len(tb) < 3 {
			return false
		}
		if len(recvNorm) >= len(tb) {
			off := len(recvNorm) - len(tb)
			for i := 0; i < len(tb); i++ {
				if recvNorm[off+i] != tb[i] {
					return false
				}
			}
			return true
		}
		off := len(tb) - len(recvNorm)
		for i := 0; i < len(recvNorm); i++ {
			if tb[off+i] != recvNorm[i] {
				return false
			}
		}
		return true
	}
	t := normName(typ)
	if len(t) < 3 {
		return false
	}
	return recvNorm == t || strings.HasSuffix(recvNorm, t) || strings.HasSuffix(t, recvNorm)
}

// nameLike compares a receiver variable with a type name ignoring case,
// underscores and a leading "m_"-style prefix: creative_meta_operator_
// is like CreativeMetaOperator.
func nameLike(recv, typ string) bool {
	return nameLikeNorm(normName(recv), typ)
}

// commonDirs counts the leading path elements two directories share.
func commonDirs(a, b string) int {
	const sep = filepath.Separator
	n := 0
	for {
		ia := strings.IndexByte(a, sep)
		ib := strings.IndexByte(b, sep)
		var sa, sb string
		if ia < 0 {
			sa = a
		} else {
			sa = a[:ia]
		}
		if ib < 0 {
			sb = b
		} else {
			sb = b[:ib]
		}
		if sa != sb {
			return n
		}
		n++
		if ia < 0 || ib < 0 {
			return n
		}
		a = a[ia+1:]
		b = b[ib+1:]
	}
}
