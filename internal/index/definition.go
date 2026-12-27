package index

import (
	"bytes"
	"context"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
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
	// Scan both sides of the cursor by rune, keeping byte offsets for slicing.
	a := len(bytes.TrimRightFunc(l[:i], IsIdentifierPart))
	b := len(l) - len(bytes.TrimLeftFunc(l[i:], IsIdentifierPart))
	first := bytes.IndexFunc(l[a:b], IsIdentifierStart)
	if first < 0 {
		return cursorIdent{}, false
	}
	a += first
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
		k := len(bytes.TrimRightFunc(l[:j], IsIdentifierPart))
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
	// Keep the original slice for "A::B::name", even for long qualifiers.
	for j >= 2 && l[j-1] == ':' && l[j-2] == ':' {
		e := j - 2
		k := len(bytes.TrimRightFunc(l[:e], IsIdentifierPart))
		if k == e {
			break
		}
		j = k
	}
	if j < a {
		id.scopeQ = string(l[j : a-2])
	}
	return id, true
}

type defCand struct {
	location
	root string // empty for the current buffer, whose path is already absolute
	keys [7]int
}

// Keep just the best eligible definitions even for very common names.
// Inserting after equal candidates preserves traversal order.
func (c defCand) insert(list []defCand, limit int, last *matchFile) []defCand {
	before := func(i int) bool {
		other := &list[i]
		if cmp := slices.Compare(c.keys[:], other.keys[:]); cmp != 0 {
			return cmp < 0
		}
		// Only overlapping prefixes need the full absolute path.
		a, b := filepath.FromSlash(c.file.path), filepath.FromSlash(other.file.path)
		if c.root != other.root {
			if !strings.HasPrefix(c.root, other.root) && !strings.HasPrefix(other.root, c.root) {
				return c.root < other.root
			}
			a, b = filepath.Join(c.root, a), filepath.Join(other.root, b)
		}
		if a != b {
			return a < b
		}
		return c.sym.line < other.sym.line
	}
	if len(list) == limit && !before(len(list)-1) {
		return list
	}
	if last.resolve != nil {
		c.real = last.path(c.root, c.file)
		if c.real == "" {
			return list
		}
		for i, old := range list {
			if c.same(old.location) {
				if !before(i) {
					return list
				}
				list = slices.Delete(list, i, i+1)
				break
			}
		}
	}
	if len(list) == limit {
		list = list[:len(list)-1]
	}
	return slices.Insert(list, sort.Search(len(list), before), c)
}

// findDefinitions resolves the identifier at the cursor of the file at
// path (absolute, with the given current content) against the snapshots.
func findDefinitions(ctx context.Context, snaps []rootSnap, filePath string, content []byte, line, column, limit int, resolve resolveFile) ([]Match, error) {
	id, ok := identAtCursor(content, line, column)
	if !ok || limit <= 0 {
		return nil, nil
	}
	lang := LangOf(filePath)
	langFam := langFamily(lang)
	fileDir, fileBase := filepath.Dir(filePath), filepath.Base(filePath)
	ownRoot := -1
	for i, rs := range snaps {
		if within(filePath, rs.root) && (ownRoot < 0 || len(rs.root) > len(snaps[ownRoot].root)) {
			ownRoot = i
		}
	}

	// Resolve Go selectors before applying the result cap. A distant
	// package or receiver type can outrank every local spelling.
	var local []Symbol
	var goImport, recvType, recvPkg string
	if lang == LangGo && id.recv != "" && id.recv == id.dotQ {
		var sel goSelector
		goImport = sel.importedPackage(content, id)
		if goImport == "" {
			// Reuse a full parse for both local declarations and bindings.
			if goMayDeclare(content, id.name) {
				sel.resolve(content, id.start)
				e := newEmitter(content)
				sel.file.emit(e)
				local = e.syms
			}
			recvType, recvPkg = sel.receiverType(content, id)
		}
	} else {
		local = extractLang(lang, content)
	}
	var mods []goModule
	var fallbackWant string
	if goImport != "" || recvPkg != "" {
		mods = goModules(snaps)
		fallbackWant = goPackageNameGuess(goImport)
	}
	testCaller := strings.HasSuffix(filePath, "_test.go")

	scopeSuffix := ""
	if id.scopeQ != "" {
		scopeSuffix = "::" + id.scopeQ
	}
	recvNorm := ""
	if id.recv != "" {
		recvNorm = normName(id.recv)
	}

	// Exact hits arrive in path order. Reuse the directory ranking for
	// consecutive siblings and defer path checks until a hit can rank.
	var prevRoot, prevDir, absDir string
	var sharedDirs int
	makeCand := func(ri int, rootPath string, f *fileData, e *entry, goRank int) defCand {
		dir, base := filepath.Split(filepath.FromSlash(f.path))
		if rootPath != prevRoot || dir != prevDir {
			prevRoot, prevDir = rootPath, dir
			absDir = filepath.Join(rootPath, dir)
			sharedDirs = commonDirs(fileDir, absDir)
		}
		tier := 3
		switch {
		case absDir == fileDir && base == fileBase:
			tier = 0
		case absDir == fileDir:
			tier = 1
		case ri >= 0 && ri == ownRoot:
			tier = 2
		}
		qualMiss := 0
		if id.scopeQ != "" && !(e.container == id.scopeQ || strings.HasSuffix(e.container, scopeSuffix)) {
			qualMiss = 1
		}
		// Imported packages do not supply test-only declarations. Keep
		// them as alternatives for edited code, below production matches.
		testFile := lang == LangGo && strings.HasSuffix(f.path, "_test.go")
		if testFile && !(testCaller && absDir == fileDir) {
			qualMiss = 1
		}
		if recvType != "" && f.lang == LangGo && e.container == recvType {
			if recvPkg == "" && absDir == fileDir {
				goRank = goExact
			} else if recvPkg != "" {
				goRank = goDirRank(mods, ri, path.Dir(f.path), recvPkg)
			}
		}
		if testFile && (goImport != "" || recvPkg != "") {
			goRank = 0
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
		if id.dotQ != "" && goImport == "" && e.container == "" {
			memberMiss = 1 // "x.name" usually names a method or field
		}
		// "creative_meta_operator_->init()" most likely calls
		// CreativeMetaOperator::init.
		recvMiss := 0
		if id.recv != "" && goImport == "" && !nameLikeNorm(recvNorm, lastContainerSegment(e.container)) {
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
		return defCand{
			root: rootPath, location: location{file: f, sym: e},
			keys: [7]int{-goRank, qualMiss, recvMiss, tier, -sharedDirs, langMiss, decl*4 + ctor*2 + memberMiss},
		}
	}

	var cands, self, fallback []defCand
	last := matchFile{resolve: resolve}
	add := func(list *[]defCand, c defCand) {
		*list = c.insert(*list, limit, &last)
	}
	// The current buffer may be unsaved: use its own symbols, not the index.
	cur := &fileData{path: filePath, lang: lang}
	for _, sym := range local {
		if sym.Name != id.name {
			continue
		}
		e := newEntry(sym.Name, sym.Container, sym.Kind, sym.Line, sym.Column)
		c := makeCand(-1, "", cur, &e, 0)
		if sym.Line == id.line && sym.Column == id.col {
			add(&self, c)
		} else {
			add(&cands, c)
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// The same file may be indexed below a parent root and a symlinked
	// nested root. Exclude both copies before ranking the current buffer.
	realFile := filePath
	if ownRoot >= 0 {
		rs := snaps[ownRoot]
		if rs.snap.realRoot != "" && rs.snap.realRoot != rs.root {
			rel, _ := filepath.Rel(rs.root, filePath)
			realFile = filepath.Join(rs.snap.realRoot, rel)
		}
	}

	for ri, rs := range snaps {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		root, current := rs.root, filePath
		if rs.snap.realRoot != "" {
			root, current = rs.snap.realRoot, realFile
		}
		own := ""
		if within(current, root) {
			rel, _ := filepath.Rel(root, current)
			own = filepath.ToSlash(rel)
		}
		var lastDir string
		var rank int
		rs.snap.forEachExactName(id.name, func(f *fileData, e *entry) bool {
			if ctx.Err() != nil {
				return false
			}
			if f.path == own {
				return true
			}
			if goImport != "" {
				if f.lang != LangGo || e.container != "" || e.kind == KindField {
					return true
				}
				dir := path.Dir(f.path)
				if dir != lastDir {
					lastDir = dir
					rank = goDirRank(mods, ri, dir, goImport)
				}
				if rank == 0 {
					if len(cands) == 0 && path.Base(dir) == fallbackWant {
						add(&fallback, makeCand(ri, rs.root, f, e, 0))
					}
					return true
				}
			}
			add(&cands, makeCand(ri, rs.root, f, e, rank))
			return true
		})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(cands) == 0 {
		cands = self
	}
	if len(cands) == 0 {
		// Import not resolvable to an indexed directory (e.g. the standard
		// library): fall back to package-level Go symbols in directories
		// named like the package.
		cands = fallback
	}
	out := make([]Match, len(cands))
	for i, c := range cands {
		out[i] = toMatch(c.root, c.file, c.sym)
		if c.root == "" && ownRoot >= 0 {
			out[i].Root = snaps[ownRoot].root
		}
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
	// The root "." must follow even single-character subdirectories.
	sort.Slice(mods, func(i, j int) bool {
		a, b := mods[i].dir, mods[j].dir
		return a != "." && (b == "." || len(a) > len(b))
	})
	return mods
}

// goDirMatches reports whether the root-relative directory dir of root ri
// is the package with import path imp: via the innermost go.mod module, a
// vendor/ prefix, or, outside any module, a path suffix.
func goDirMatches(mods []goModule, ri int, dir, imp string) bool {
	return goDirRank(mods, ri, dir, imp) != 0
}

const (
	goSuffix = 1
	goExact  = 2
)

// A suffix outside a module is weaker evidence than a go.mod or vendor path.
func goDirRank(mods []goModule, ri int, dir, imp string) int {
	if dir == "vendor" || strings.HasSuffix(dir, "/vendor") {
		if imp == "" {
			return goExact
		}
	} else if i := strings.LastIndex(dir, "/vendor/"); i >= 0 {
		if dir[i+len("/vendor/"):] == imp {
			return goExact
		}
	} else if strings.HasPrefix(dir, "vendor/") {
		if dir[len("vendor/"):] == imp {
			return goExact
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
		rest, ok := strings.CutPrefix(imp, m.path)
		if ok && (rel == "" && rest == "" || rel != "" && strings.HasPrefix(rest, "/") && rest[1:] == rel) {
			return goExact
		}
		return 0
	}
	if dir == imp || len(imp) > len(dir) && imp[len(imp)-len(dir)-1] == '/' && strings.HasSuffix(imp, dir) {
		return goSuffix
	}
	return 0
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
