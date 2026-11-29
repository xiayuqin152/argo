package index

import (
	"context"
	"path"
	"path/filepath"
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

// identAtCursor finds the identifier at 1-based line and UTF-16 column. A
// cursor just after the identifier also counts.
func identAtCursor(content []byte, line, column int) (cursorIdent, bool) {
	ls, starts := lines(content)
	if line < 1 || line > len(ls) {
		return cursorIdent{}, false
	}
	l := ls[line-1]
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
	id := cursorIdent{name: string(l[a:b]), start: starts[line-1] + a, line: line, col: utf16Len(l[:a]) + 1}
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

// findDefinitions resolves the identifier at the cursor of the file at
// path (absolute, with the given current content) against the snapshots.
func findDefinitions(ctx context.Context, snaps []rootSnap, filePath string, content []byte, line, column int) ([]Match, error) {
	id, ok := identAtCursor(content, line, column)
	if !ok {
		return nil, nil
	}
	lang := LangOf(filePath)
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
	if goImport != "" {
		mods = goModules(snaps)
	}

	var cands []defCand
	consider := func(ri int, rootPath string, f *fileData, e *entry) {
		if e.name != id.name {
			return
		}
		abs := filePath
		if ri >= 0 {
			abs = filepath.Join(rootPath, filepath.FromSlash(f.path))
		}
		c := defCand{root: ri, file: f, sym: e}
		switch {
		case abs == filePath:
			c.tier = 0
		case filepath.Dir(abs) == fileDir:
			c.tier = 1
		case ri >= 0 && ri == ownRoot:
			c.tier = 2
		default:
			c.tier = 3
		}
		if goImport != "" {
			if f.lang != LangGo || e.container != "" || e.kind == KindField {
				return
			}
			if !goDirMatches(mods, ri, path.Dir(f.path), goImport) {
				return
			}
		}
		qualMiss := 0
		if id.scopeQ != "" && !(e.container == id.scopeQ || strings.HasSuffix(e.container, "::"+id.scopeQ)) {
			qualMiss = 1
		}
		langMiss := 0
		if f.lang != lang && !(sameFamily(f.lang, lang)) {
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
		if id.recv != "" && goImport == "" && !nameLike(id.recv, lastSegment(strings.ReplaceAll(e.container, ".", "::"))) {
			recvMiss = 1
		}
		// "Foo::" names the class, not its constructor.
		ctor := 0
		if e.kind == KindMethod || e.kind == KindDeclaration {
			if last := lastSegment(e.container); last == e.name || "~"+last == e.name {
				ctor = 1
			}
		}
		if id.scoped && !isTypeKind(e.kind) {
			ctor = 1
		}
		// Within a tier, nearer directories first.
		c.keys = [6]int{qualMiss, recvMiss, c.tier, -commonDirs(fileDir, filepath.Dir(abs)), langMiss, decl*4 + ctor*2 + memberMiss}
		c.match = Match{Name: e.name, Kind: e.kind, Path: abs, Line: int(e.line), Column: int(e.col), Container: e.container, Lang: f.lang}
		if ri >= 0 {
			c.match.Root = rootPath
		} else if ownRoot >= 0 {
			c.match.Root = snaps[ownRoot].root
		}
		cands = append(cands, c)
	}

	// The current buffer may be unsaved: use its own symbols, not the index.
	cur := &fileData{path: filePath, lang: lang, syms: toEntries(extractLang(lang, content))}
	for k := range cur.syms {
		consider(-1, "", cur, &cur.syms[k])
	}
	for ri, rs := range snaps {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		own := ""
		if within(filePath, rs.root) {
			if r, err := filepath.Rel(rs.root, filePath); err == nil {
				own = filepath.ToSlash(r)
			}
		}
		for _, f := range rs.snap.files {
			if f.path == own {
				continue
			}
			for k := range f.syms {
				if f.syms[k].name == id.name {
					consider(ri, rs.root, f, &f.syms[k])
				}
			}
		}
	}
	if goImport != "" && len(cands) == 0 {
		// Import not resolvable to an indexed directory (e.g. the standard
		// library): fall back to package-level Go symbols in directories
		// named like the package.
		want := goPackageNameGuess(goImport)
		goImport = ""
		for ri, rs := range snaps {
			for _, f := range rs.snap.files {
				if f.lang != LangGo || path.Base(path.Dir(f.path)) != want {
					continue
				}
				for k := range f.syms {
					e := &f.syms[k]
					if e.name == id.name && e.container == "" && e.kind != KindField {
						consider(ri, rs.root, f, e)
					}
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

func sameFamily(a, b Lang) bool {
	fam := func(l Lang) Lang {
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
	return fam(a) == fam(b)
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
		for _, f := range rs.snap.files {
			if f.lang != LangGoMod {
				continue
			}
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
	if i := strings.LastIndex("/"+dir+"/", "/vendor/"); i >= 0 {
		v := ("/" + dir + "/")[i+len("/vendor/"):]
		if strings.TrimSuffix(v, "/") == imp {
			return true
		}
	}
	for _, m := range mods {
		if m.root != ri {
			continue
		}
		if m.dir != "." && dir != m.dir && !strings.HasPrefix(dir, m.dir+"/") {
			continue
		}
		rel := dir
		if m.dir != "." {
			rel = strings.TrimPrefix(strings.TrimPrefix(dir, m.dir), "/")
		} else if dir == "." {
			rel = ""
		}
		full := m.path
		if rel != "" {
			full += "/" + rel
		}
		return full == imp
	}
	return dir == imp || strings.HasSuffix(imp, "/"+dir)
}

func isTypeKind(k Kind) bool {
	switch k {
	case KindClass, KindStruct, KindInterface, KindEnum, KindUnion, KindNamespace, KindType, KindTypedef, KindMessage, KindService, KindTrait, KindException, KindModule:
		return true
	}
	return false
}

// nameLike compares a receiver variable with a type name ignoring case,
// underscores and a leading "m_"/"p_"-style prefix: creative_meta_operator_
// is like CreativeMetaOperator.
func nameLike(recv, typ string) bool {
	norm := func(s string) string {
		s = strings.TrimPrefix(s, "m_")
		return strings.ToLower(strings.ReplaceAll(s, "_", ""))
	}
	r, t := norm(recv), norm(typ)
	if len(r) < 3 || len(t) < 3 {
		return false
	}
	return r == t || strings.HasSuffix(r, t) || strings.HasSuffix(t, r)
}

// commonDirs counts the leading path elements two directories share.
func commonDirs(a, b string) int {
	as := strings.Split(a, string(filepath.Separator))
	bs := strings.Split(b, string(filepath.Separator))
	n := 0
	for n < len(as) && n < len(bs) && as[n] == bs[n] {
		n++
	}
	return n
}
