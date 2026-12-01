package index

import (
	"bytes"
	"strings"
)

// C/C++ (and the C side of Objective-C) are scanned as a token stream split
// into statements at top-level ';', '{' and '}'. Comments and literals are
// blanked first, preprocessor lines are removed (keeping only the first
// branch of #if/#else so braces stay balanced), and function bodies are
// skipped wholesale. A statement opening a '{' is a namespace, a type, a
// function definition or an initializer; a statement ending in ';' is a
// typedef/using alias, a function declaration (KindDeclaration) or a
// variable/field.

type ctok struct {
	s    string
	off  int
	kind byte // 'i' identifier, 'n' number, 's' string/char literal, 'p' punctuation
}

type cscopeKind uint8

const (
	csNamespace cscopeKind = iota
	csClass
	csExtern
)

type cscope struct {
	kind    cscopeKind
	name    string // "" for anonymous namespaces/types
	typedef bool   // opened by "typedef struct ... {"
	cont    string
}

var cppNonNames = map[string]bool{
	"if": true, "for": true, "while": true, "switch": true, "catch": true, "return": true,
	"sizeof": true, "alignof": true, "decltype": true, "static_assert": true, "new": true,
	"delete": true, "throw": true, "else": true, "do": true, "case": true, "typeid": true,
	"noexcept": true, "alignas": true, "__attribute__": true, "__declspec": true, "defined": true,
	"const": true, "volatile": true, "override": true, "final": true, "default": true,
	"using": true, "typedef": true, "template": true, "typename": true, "class": true,
	"struct": true, "union": true, "enum": true, "namespace": true, "public": true,
	"private": true, "protected": true, "virtual": true, "static": true, "inline": true,
	"explicit": true, "constexpr": true, "extern": true, "friend": true, "mutable": true,
	"register": true, "thread_local": true, "goto": true, "break": true, "continue": true,
	"co_return": true, "co_await": true, "co_yield": true, "requires": true, "auto": true,
	"void": true, "int": true, "char": true, "bool": true, "long": true, "short": true,
	"unsigned": true, "signed": true, "float": true, "double": true,
}

func extractCPP(e *emitter, src []byte, objc bool) {
	clean := blank(src, cSyntax)
	clean = cppPreprocess(e, clean)
	hasObjC := objc
	if !hasObjC && bytes.IndexByte(clean, '@') >= 0 {
		hasObjC = bytes.Contains(clean, []byte("@interface")) || bytes.Contains(clean, []byte("@implementation")) || bytes.Contains(clean, []byte("@protocol"))
	}
	if hasObjC {
		extractObjCLines(e, clean)
	}
	toks := cppTokenize(string(clean))
	s := cppScanner{e: e, toks: toks, objc: hasObjC}
	s.run()
}

// cppPreprocess records #define macros and blanks every directive line and
// every line of a non-first #if branch (or of an "#if 0" branch).
func cppPreprocess(e *emitter, clean []byte) []byte {
	type frame struct{ skipping, kept bool }
	var stack []frame
	skipping := func() bool {
		for _, f := range stack {
			if f.skipping {
				return true
			}
		}
		return false
	}
	ls, starts := lines(clean)
	lastIfndef := ""
	for i := 0; i < len(ls); i++ {
		l := ls[i]
		t := bytes.TrimLeft(l, " \t")
		if len(t) == 0 || t[0] != '#' {
			if skipping() {
				blankRange(clean, starts[i], starts[i]+len(l))
			}
			continue
		}
		// Join continuation lines.
		end := i
		for end < len(ls)-1 && bytes.HasSuffix(bytes.TrimRight(ls[end], " \t"), []byte(`\`)) {
			end++
		}
		d := bytes.TrimLeft(t[1:], " \t")
		word := leadingIdent(d)
		rest := bytes.TrimLeft(d[len(word):], " \t")
		switch string(word) {
		case "if", "ifdef", "ifndef":
			zero := string(word) == "if" && len(rest) > 0 && rest[0] == '0' && (len(rest) == 1 || !isIdentByte(rest[1]))
			stack = append(stack, frame{skipping: zero, kept: !zero})
			if string(word) == "ifndef" {
				lastIfndef = string(leadingIdent(rest))
			}
		case "elif", "else", "elifdef", "elifndef":
			if n := len(stack); n > 0 {
				stack[n-1].skipping = stack[n-1].kept
				stack[n-1].kept = true
			}
		case "endif":
			if n := len(stack); n > 0 {
				stack = stack[:n-1]
			}
		case "define":
			name := leadingIdent(rest)
			guard := string(name) == lastIfndef && len(bytes.TrimSpace(rest[len(name):])) == 0
			if len(name) > 0 && !guard && !skipping() {
				e.add(string(name), KindMacro, "", starts[i]+len(l)-len(rest))
			}
		}
		if string(word) != "ifndef" {
			lastIfndef = ""
		}
		for k := i; k <= end; k++ {
			blankRange(clean, starts[k], starts[k]+len(ls[k]))
		}
		i = end
	}
	return clean
}

func blankRange(b []byte, from, to int) {
	for k := from; k < to; k++ {
		if b[k] != '\n' {
			b[k] = ' '
		}
	}
}

func leadingIdent(b []byte) []byte {
	i := 0
	for i < len(b) && isIdentByte(b[i]) && (i > 0 || isIdentStart(b[i])) {
		i++
	}
	return b[:i]
}

// extractObjCLines handles @interface/@implementation/@protocol, method
// lines starting with - or +, and @property.
func extractObjCLines(e *emitter, clean []byte) {
	ls, starts := lines(clean)
	class := ""
	for i, l := range ls {
		t := bytes.TrimLeft(l, " \t")
		base := starts[i] + len(l) - len(t)
		switch {
		case len(t) > 1 && t[0] == '@':
			word := leadingIdent(t[1:])
			rest := t[1+len(word):]
			restTrim := bytes.TrimLeft(rest, " \t")
			name := leadingIdent(restTrim)
			nameOff := base + 1 + len(word) + len(rest) - len(restTrim)
			switch string(word) {
			case "interface", "protocol":
				if len(name) == 0 || bytes.HasSuffix(bytes.TrimSpace(t), []byte(";")) {
					continue
				}
				class = string(name)
				after := bytes.TrimLeft(restTrim[len(name):], " \t")
				if len(after) > 0 && after[0] == '(' {
					continue // category: methods belong to class
				}
				kind := KindClass
				if string(word) == "protocol" {
					kind = KindInterface
				}
				e.add(class, kind, "", nameOff)
			case "implementation":
				class = string(name)
			case "end":
				class = ""
			case "property":
				body := bytes.TrimRight(bytes.TrimSpace(t), ";")
				j := len(body)
				for j > 0 && isIdentByte(body[j-1]) {
					j--
				}
				if j < len(body) {
					e.add(string(body[j:]), KindProperty, class, base+j)
				}
			}
		case len(t) > 1 && (t[0] == '-' || t[0] == '+') && class != "":
			r := bytes.TrimLeft(t[1:], " \t")
			if len(r) == 0 || r[0] != '(' {
				continue
			}
			close := bytes.IndexByte(r, ')')
			if close < 0 {
				continue
			}
			after := r[close+1:]
			afterTrim := bytes.TrimLeft(after, " \t")
			name := leadingIdent(afterTrim)
			if len(name) == 0 {
				continue
			}
			kind := KindMethod
			if bytes.HasSuffix(bytes.TrimSpace(t), []byte(";")) {
				kind = KindDeclaration
			}
			off := base + len(t) - len(afterTrim)
			e.add(string(name), kind, class, off)
		}
	}
}

func cppTokenize(s string) []ctok {
	toks := make([]ctok, 0, len(s)/6)
	n := len(s)
	for i := 0; i < n; {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			i++
		case isIdentStart(c):
			j := i + 1
			for j < n && isIdentByte(s[j]) {
				j++
			}
			toks = append(toks, ctok{s[i:j], i, 'i'})
			i = j
		case c >= '0' && c <= '9':
			j := i + 1
			for j < n && (isIdentByte(s[j]) || s[j] == '.' || s[j] == '\'') {
				j++
			}
			toks = append(toks, ctok{s[i:j], i, 'n'})
			i = j
		case c == '"' || c == '\'':
			j := i + 1
			for j < n && s[j] != c && s[j] != '\n' {
				j++
			}
			if j < n && s[j] == c {
				j++
			}
			toks = append(toks, ctok{s[i:j], i, 's'})
			i = j
		case c == ':' && i+1 < n && s[i+1] == ':':
			toks = append(toks, ctok{"::", i, 'p'})
			i += 2
		case c == '-' && i+1 < n && s[i+1] == '>':
			toks = append(toks, ctok{"->", i, 'p'})
			i += 2
		default:
			toks = append(toks, ctok{s[i : i+1], i, 'p'})
			i++
		}
	}
	return toks
}

type cppScanner struct {
	e      *emitter
	toks   []ctok
	objc   bool
	scopes []cscope
	// afterTypedefBody is set when a "typedef struct {...}" body closed; the
	// next ';' statement names the typedef.
	afterTypedefBody bool
}

func (s *cppScanner) container() string {
	if n := len(s.scopes); n > 0 {
		return s.scopes[n-1].cont
	}
	return ""
}

func (s *cppScanner) pushScope(sc cscope) {
	parent := s.container()
	if sc.name != "" && sc.kind != csExtern {
		sc.cont = joinScope(parent, sc.name)
	} else {
		sc.cont = parent
	}
	s.scopes = append(s.scopes, sc)
}

func (s *cppScanner) inClass() (string, bool) {
	if n := len(s.scopes); n > 0 && s.scopes[n-1].kind == csClass {
		return s.scopes[n-1].name, true
	}
	return "", false
}

func joinScope(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "::" + b
}

// skipBlock returns the index after the '}' matching the '{' at i.
func (s *cppScanner) skipBlock(i int) int {
	depth := 0
	for ; i < len(s.toks); i++ {
		switch s.toks[i].s {
		case "{":
			depth++
		case "}":
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return i
}

func (s *cppScanner) run() {
	toks := s.toks
	paren := 0
	stmt := make([]ctok, 0, 64)
	for i := 0; i < len(toks); {
		t := toks[i]
		if t.kind != 'p' {
			stmt = append(stmt, t)
			i++
			continue
		}
		switch t.s {
		case "(", "[":
			paren++
		case ")", "]":
			if paren > 0 {
				paren--
			}
		case ";":
			if paren == 0 {
				s.statement(stmt)
				stmt = stmt[:0]
				i++
				continue
			}
		case "{":
			if paren > 0 {
				i = s.skipBlock(i)
				continue
			}
			i = s.open(stmt, i)
			stmt = stmt[:0]
			continue
		case "}":
			paren = 0
			stmt = stmt[:0]
			if n := len(s.scopes); n > 0 {
				if s.scopes[n-1].typedef {
					s.afterTypedefBody = true
				}
				s.scopes = s.scopes[:n-1]
			}
			i++
			continue
		}
		stmt = append(stmt, t)
		i++
	}
}

// open handles a statement followed by '{' at toks[i] and returns the index
// to continue scanning from.
func (s *cppScanner) open(raw []ctok, i int) int {
	s.afterTypedefBody = false
	h := cppNormalize(raw)
	if len(h) == 0 || s.objcNoise(h) {
		return s.skipBlock(i)
	}
	cont := s.container()
	switch {
	case h[0].s == "namespace" || (h[0].s == "inline" && len(h) > 1 && h[1].s == "namespace"):
		var names []string
		prefix := cont
		for _, t := range h[1:] {
			if t.kind == 'i' && t.s != "namespace" && t.s != "inline" {
				s.e.add(t.s, KindNamespace, prefix, t.off)
				names = append(names, t.s)
				prefix = joinScope(prefix, t.s)
			}
		}
		s.pushScope(cscope{kind: csNamespace, name: strings.Join(names, "::")})
		return i + 1
	case h[0].s == "extern" && len(h) == 2 && h[1].kind == 's':
		s.pushScope(cscope{kind: csExtern})
		return i + 1
	}
	typedef := false
	if h[0].s == "typedef" {
		typedef = true
		h = h[1:]
		if len(h) == 0 {
			return s.skipBlock(i)
		}
	}
	if kind, ok := cppTypeKeyword(h[0].s); ok && cppTopParen(h) < 0 {
		name, off := cppTypeName(h)
		if kind == KindEnum {
			if name != "" {
				s.e.add(name, KindEnum, cont, off)
			}
			end := s.skipBlock(i)
			s.enumerators(i+1, end-1, joinScope(cont, name))
			if typedef {
				s.afterTypedefBody = true
			}
			return end
		}
		if name != "" {
			s.e.add(name, kind, cont, off)
		}
		s.pushScope(cscope{kind: csClass, name: name, typedef: typedef})
		return i + 1
	}
	if f, ok := s.parseFunc(h, true); ok {
		s.emitFunc(f, false)
		return s.skipBlock(i)
	}
	// Initializers: "T name = {", "T name{", "T name[] = {".
	if !typedef {
		s.variables(h)
	}
	return s.skipBlock(i)
}

func (s *cppScanner) objcNoise(h []ctok) bool {
	if !s.objc {
		return false
	}
	if h[0].s == "-" || h[0].s == "+" {
		return true
	}
	for _, t := range h {
		if t.s == "@" {
			return true
		}
	}
	return false
}

// statement handles a statement terminated by ';'.
func (s *cppScanner) statement(raw []ctok) {
	if s.afterTypedefBody {
		s.afterTypedefBody = false
		for k := len(raw) - 1; k >= 0; k-- {
			if raw[k].kind == 'i' {
				s.e.add(raw[k].s, KindTypedef, s.container(), raw[k].off)
				break
			}
		}
		return
	}
	h := cppNormalize(raw)
	if len(h) == 0 || s.objcNoise(h) {
		return
	}
	cont := s.container()
	switch h[0].s {
	case "typedef":
		h = h[1:]
		// Function pointer: typedef R (*Name)(...);
		for k := 0; k+2 < len(h); k++ {
			if h[k].s == "(" && (h[k+1].s == "*" || h[k+1].s == "^") && h[k+2].kind == 'i' {
				s.e.add(h[k+2].s, KindTypedef, cont, h[k+2].off)
				return
			}
		}
		last := -1
		depth := 0
		for k, t := range h {
			switch t.s {
			case "(", "[", "<":
				depth++
			case ")", "]", ">":
				depth--
			}
			if depth == 0 && t.kind == 'i' && !cppNonNames[t.s] {
				last = k
			}
		}
		if last > 0 {
			s.e.add(h[last].s, KindTypedef, cont, h[last].off)
		}
		return
	case "using":
		if len(h) >= 3 && h[1].kind == 'i' && h[2].s == "=" {
			s.e.add(h[1].s, KindTypedef, cont, h[1].off)
		}
		return
	case "friend", "static_assert", "template", "return", "goto", "break", "continue", "delete", "namespace":
		return
	}
	if _, ok := cppTypeKeyword(h[0].s); ok && cppTopParen(h) < 0 {
		// Forward declaration ("class Foo;") or "struct Foo foo;": skip.
		return
	}
	if f, ok := s.parseFunc(h, false); ok {
		s.emitFunc(f, true)
		return
	}
	s.variables(h)
}

type cppFunc struct {
	name      string
	off       int
	qualifier string
}

// parseFunc recognises "<return type> [Qual::]name(params) ..." in a
// normalised header. definition is true when the header precedes '{'.
func (s *cppScanner) parseFunc(h []ctok, definition bool) (cppFunc, bool) {
	p := -1
	angle := 0
	nameEnd := -1 // index after the name tokens (start of the parameter list)
	for k := 0; k < len(h); k++ {
		t := h[k]
		if t.s == "operator" {
			// operator==, operator(), operator new, operator bool ...
			j := k + 1
			if j+1 < len(h) && h[j].s == "(" && h[j+1].s == ")" {
				j += 2
			} else {
				for j < len(h) && h[j].s != "(" {
					j++
				}
			}
			if j >= len(h) || h[j].s != "(" {
				return cppFunc{}, false
			}
			name := "operator"
			for _, x := range h[k+1 : j] {
				if x.kind == 'i' {
					name += " "
				}
				name += x.s
			}
			chainStart, qual := cppQualifier(h, k)
			prior := h[:chainStart]
			if !cppHasType(prior) && qual == "" {
				if _, in := s.inClass(); !in {
					return cppFunc{}, false
				}
			}
			return cppFunc{name: name, off: t.off, qualifier: qual}, true
		}
		switch t.s {
		case "=":
			if angle == 0 {
				return cppFunc{}, false
			}
		case "<":
			if k > 0 && (h[k-1].kind == 'i') {
				angle++
			}
		case ">":
			if angle > 0 {
				angle--
			}
		case "(":
			if angle == 0 {
				p = k
				nameEnd = k
			}
		}
		if p >= 0 {
			break
		}
	}
	if p <= 0 {
		return cppFunc{}, false
	}
	nt := h[nameEnd-1]
	if nt.kind != 'i' || cppNonNames[nt.s] {
		return cppFunc{}, false
	}
	head := nameEnd - 1
	dtor := head > 0 && h[head-1].s == "~"
	if dtor {
		head--
	}
	chainStart, qual := cppQualifier(h, head)
	prior := h[:chainStart]
	className, inClass := s.inClass()
	ctor := dtor || (qual != "" && lastSegment(qual) == nt.s) || (inClass && nt.s == className)
	if !ctor && !cppHasType(prior) {
		return cppFunc{}, false
	}
	for _, t := range prior {
		if t.s == "." || t.s == "->" || t.s == "return" || t.s == "," || t.s == "(" {
			return cppFunc{}, false
		}
	}
	if !definition && cppArgsLookLikeValues(h[p:]) {
		return cppFunc{}, false
	}
	name := nt.s
	if dtor {
		name = "~" + name
	}
	return cppFunc{name: name, off: nt.off, qualifier: qual}, true
}

func (s *cppScanner) emitFunc(f cppFunc, declaration bool) {
	cont := s.container()
	_, inClass := s.inClass()
	kind := KindFunction
	if f.qualifier != "" || inClass {
		kind = KindMethod
	}
	if declaration {
		kind = KindDeclaration
	}
	s.e.add(f.name, kind, joinScope(cont, f.qualifier), f.off)
}

// cppQualifier walks back from the name at index k over "A::B<T>::" and
// returns the index where the chain starts and the qualifier "A::B".
func cppQualifier(h []ctok, k int) (int, string) {
	var segs []string
	j := k
	for j >= 1 && h[j-1].s == "::" {
		q := j - 2
		if q >= 0 && h[q].s == ">" {
			depth := 0
			for ; q >= 0; q-- {
				if h[q].s == ">" {
					depth++
				} else if h[q].s == "<" {
					depth--
					if depth == 0 {
						break
					}
				}
			}
			q--
		}
		if q < 0 || h[q].kind != 'i' {
			j-- // leading "::" names the global scope
			break
		}
		segs = append(segs, h[q].s)
		j = q
	}
	for a, b := 0, len(segs)-1; a < b; a, b = a+1, b-1 {
		segs[a], segs[b] = segs[b], segs[a]
	}
	return j, strings.Join(segs, "::")
}

func lastSegment(q string) string {
	if i := strings.LastIndex(q, "::"); i >= 0 {
		return q[i+2:]
	}
	return q
}

// cppHasType reports whether the tokens before a function name contain a
// return type.
func cppHasType(prior []ctok) bool {
	for _, t := range prior {
		if t.kind == 'i' || t.s == "*" || t.s == "&" || t.s == ">" {
			return true
		}
	}
	return false
}

// cppArgsLookLikeValues reports whether "(...)" holds constructor arguments
// rather than parameters, as in "Foo g_foo(1, "x");".
func cppArgsLookLikeValues(h []ctok) bool {
	depth := 0
	for k, t := range h {
		switch t.s {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				return false
			}
		}
		if depth == 1 && (t.kind == 'n' || t.kind == 's') && (k == 0 || h[k-1].s != "=") {
			return true
		}
	}
	return false
}

func cppTypeKeyword(s string) (Kind, bool) {
	switch s {
	case "class":
		return KindClass, true
	case "struct":
		return KindStruct, true
	case "union":
		return KindUnion, true
	case "enum":
		return KindEnum, true
	}
	return 0, false
}

// cppTopParen returns the index of the first '(' outside template brackets.
func cppTopParen(h []ctok) int {
	angle := 0
	for k, t := range h {
		switch t.s {
		case "<":
			if k > 0 && h[k-1].kind == 'i' {
				angle++
			}
		case ">":
			if angle > 0 {
				angle--
			}
		case "(":
			if angle == 0 {
				return k
			}
		}
	}
	return -1
}

// cppTypeName returns the name in "class [MACRO] Name [final] [: bases]".
func cppTypeName(h []ctok) (string, int) {
	name, off := "", -1
	angle := 0
	for _, t := range h[1:] {
		switch {
		case t.s == "<":
			angle++
		case t.s == ">":
			if angle > 0 {
				angle--
			}
		case angle > 0:
		case t.s == ":":
			return name, off
		case t.kind == 'i' && t.s != "final" && t.s != "class" && t.s != "struct" && t.s != "sealed":
			name, off = t.s, t.off
		}
	}
	return name, off
}

// variables records variable (or field) declarators of a statement.
func (s *cppScanner) variables(h []ctok) {
	if len(h) < 2 || h[0].kind != 'i' {
		return
	}
	switch h[0].s {
	case "return", "delete", "throw", "goto", "case", "default", "else", "if", "while", "for", "do", "switch":
		return
	}
	kind := KindVariable
	if _, in := s.inClass(); in {
		kind = KindField
	}
	cont := s.container()
	first := true
	process := func(part []ctok) bool {
		isFirst := first
		first = false
		// The name is the last identifier before '=', '[', '{', ':' or the end,
		// outside template brackets.
		end := len(part)
		angle := 0
		for k, t := range part {
			if t.s == "<" && k > 0 && part[k-1].kind == 'i' {
				angle++
			} else if t.s == ">" && angle > 0 {
				angle--
			}
			if angle == 0 && (t.s == "=" || t.s == "[" || t.s == "{" || t.s == ":" || t.s == "(") {
				end = k
				break
			}
		}
		if end == 0 {
			return true
		}
		t := part[end-1]
		if t.kind != 'i' || cppNonNames[t.s] {
			return true
		}
		if isFirst && !cppHasType(part[:end-1]) {
			return false
		}
		if isFirst && end >= 2 && part[end-2].s == "::" {
			return false // "Foo::bar = 1;" is an assignment or out-of-class static
		}
		s.e.add(t.s, kind, cont, t.off)
		return true
	}
	// Stream declarators split at top-level commas.
	depth := 0
	begin := 0
	for k, t := range h {
		switch t.s {
		case "(", "[", "{":
			depth++
		case ")", "]", "}":
			depth--
		case "<":
			if k > 0 && h[k-1].kind == 'i' {
				depth++
			}
		case ">":
			if depth > 0 {
				depth--
			}
		case ",":
			if depth == 0 {
				if !process(h[begin:k]) {
					return
				}
				begin = k + 1
			}
		}
	}
	process(h[begin:])
}

// enumerators records the enumerators between toks[from] and toks[to].
func (s *cppScanner) enumerators(from, to int, container string) {
	depth := 0
	expect := true
	for k := from; k < to && k < len(s.toks); k++ {
		t := s.toks[k]
		switch t.s {
		case "(", "{", "[":
			depth++
		case ")", "}", "]":
			depth--
		case ",":
			if depth == 0 {
				expect = true
			}
			continue
		}
		if expect && depth == 0 && t.kind == 'i' {
			s.e.add(t.s, KindEnumMember, container, t.off)
		}
		if t.kind != 'p' || t.s != "[" {
			expect = false
		}
	}
}

// cppNormalize drops access labels, template headers, attributes and a
// leading macro invocation that precedes the real declaration.
func cppNormalize(h []ctok) []ctok {
	h = cppDropAttributes(h)
	for changed := true; changed && len(h) > 0; {
		changed = false
		switch {
		case len(h) >= 2 && h[1].s == ":" && (h[0].s == "public" || h[0].s == "private" || h[0].s == "protected" || h[0].s == "signals" || h[0].s == "slots" || h[0].s == "Q_SIGNALS" || h[0].s == "Q_SLOTS"):
			h = h[2:]
			changed = true
		case len(h) >= 3 && h[2].s == ":" && (h[0].s == "public" || h[0].s == "private" || h[0].s == "protected") && (h[1].s == "slots" || h[1].s == "Q_SLOTS"):
			h = h[3:]
			changed = true
		case h[0].s == "template":
			if len(h) > 1 && h[1].s == "<" {
				depth := 0
				k := 1
				for ; k < len(h); k++ {
					if h[k].s == "<" {
						depth++
					} else if h[k].s == ">" {
						depth--
						if depth == 0 {
							break
						}
					}
				}
				h = h[min(k+1, len(h)):]
			} else {
				h = h[1:]
			}
			changed = true
		case len(h) >= 3 && h[0].kind == 'i' && isMacroName(h[0].s) && h[1].s == "(":
			k := matchParen(h, 1)
			if k > 0 && k+1 < len(h) && (h[k+1].kind == 'i' || h[k+1].s == "~" || h[k+1].s == "::") {
				h = h[k+1:]
				changed = true
			}
		}
	}
	return h
}

func cppDropAttributes(h []ctok) []ctok {
	needs := false
	for k, t := range h {
		if t.s == "__attribute__" || t.s == "__declspec" || t.s == "alignas" || (t.s == "[" && k+1 < len(h) && h[k+1].s == "[") {
			needs = true
			break
		}
	}
	if !needs {
		return h
	}
	out := make([]ctok, 0, len(h))
	for k := 0; k < len(h); k++ {
		t := h[k]
		if (t.s == "__attribute__" || t.s == "__declspec" || t.s == "alignas") && k+1 < len(h) && h[k+1].s == "(" {
			if e := matchParen(h, k+1); e > 0 {
				k = e
				continue
			}
		}
		if t.s == "[" && k+1 < len(h) && h[k+1].s == "[" {
			depth := 0
			j := k
			for ; j < len(h); j++ {
				if h[j].s == "[" {
					depth++
				} else if h[j].s == "]" {
					depth--
					if depth == 0 {
						break
					}
				}
			}
			k = j
			continue
		}
		out = append(out, t)
	}
	return out
}

func matchParen(h []ctok, open int) int {
	depth := 0
	for k := open; k < len(h); k++ {
		switch h[k].s {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				return k
			}
		}
	}
	return -1
}

func isMacroName(s string) bool {
	letter := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			letter = true
		case c == '_' || (c >= '0' && c <= '9'):
		default:
			return false
		}
	}
	return letter && len(s) >= 2
}
