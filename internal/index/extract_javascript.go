package index

import (
	"bytes"
	"regexp"
)

// ECMAScript also allows $, the two voiced sound marks and join controls.
const jsExtra = `$\x{309B}\x{309C}`
const jsID = `[` + idStartChars + jsExtra + `][` + idPartChars + jsExtra + `\x{200C}\x{200D}]*`

// An arrow in a TypeScript function annotation precedes the assignment.
const jsAssign = `\s*(?::(?:[^=;]|=>)+)?=\s*`

const jsVarName = `^(?:export\s+)?(?:declare\s+)?(const|let|var)\s+(` + jsID + `)`
const jsMemberName = `^(?:(?:public|private|protected|static|readonly|async|abstract|override|declare|get|set|accessor)\s+)*\*?\s*(#?` + jsID + `)\s*\??\s*`

const jsGenericInit = `(?:` + jsAssign + `(?:async)?|\s*:\s*` + jsID + `(?:\.` + jsID + `)*)`

var (
	jsFunction  = regexp.MustCompile(`^(?:export\s+)?(?:default\s+)?(?:declare\s+)?(?:async\s+)?function(?:\s*\*\s*|\s+)(` + jsID + `)` + declEnd)
	jsClass     = regexp.MustCompile(`^(?:export\s+)?(?:default\s+)?(?:declare\s+)?(?:abstract\s+)?class\s+(` + jsID + `)` + declEnd)
	jsInterface = regexp.MustCompile(`^(?:export\s+)?(?:default\s+)?(?:declare\s+)?interface\s+(` + jsID + `)` + declEnd)
	jsType      = regexp.MustCompile(`^(?:export\s+)?(?:declare\s+)?type\s+(` + jsID + `)\s*[<=]`)
	jsEnum      = regexp.MustCompile(`^(?:export\s+)?(?:declare\s+)?(?:const\s+)?enum\s+(` + jsID + `)` + declEnd)
	jsNamespace = regexp.MustCompile(`^(?:export\s+)?(?:declare\s+)?(?:namespace|module)\s+(` + jsID + `(?:\.` + jsID + `)*)` + declEnd)
	jsVar       = regexp.MustCompile(jsVarName + `(?:(` + jsAssign + `)|[\s:,;!]|$)`)
	jsArrowHead = regexp.MustCompile(`^` + jsID + `\s*=>`)
	jsMember    = regexp.MustCompile(jsMemberName + `(?:<.*>)?\s*\(`)
	jsGenVar    = regexp.MustCompile(jsVarName + jsGenericInit + `$`)
	jsGenMember = regexp.MustCompile(jsMemberName + jsGenericInit + `?$`)
	jsProperty  = regexp.MustCompile(`^(?:(?:public|private|protected|static|readonly|override|declare|abstract)\s+)*(#?` + jsID + `)\s*[?!]?(?:(` + jsAssign + `)|\s*(?::|;|$))`)
	jsEnumMem   = regexp.MustCompile(`^(` + jsID + `)\s*(?:=|,|$)`)
)

var jsNotMethod = map[string]bool{
	"if": true, "for": true, "while": true, "switch": true, "catch": true, "return": true,
	"function": true, "super": true, "new": true, "typeof": true, "await": true, "yield": true,
	"else": true, "do": true, "try": true, "throw": true, "delete": true, "void": true,
	"import": true, "export": true, "case": true, "default": true, "with": true, "this": true,
}

// An apostrophe inside a JSX word (It's) does not open a string. JS/TS
// keywords can directly precede a string literal, as in typeof'x'.
func jsApostrophe(src []byte, i int) bool {
	if i == 0 || i+1 == len(src) || !isIdentByte(src[i-1]) || !isIdentByte(src[i+1]) {
		return false
	}
	start := len(bytes.TrimRightFunc(src[:i], IsIdentifierPart))
	switch string(src[start:i]) {
	case "", "as", "await", "case", "default", "delete", "do", "else", "extends", "from", "import",
		"in", "instanceof", "is", "keyof", "module", "new", "of", "return", "satisfies", "throw", "typeof", "void", "yield":
		return false
	}
	return true
}

type jsScope struct {
	braceTracker
	angles  int // nesting in a class or interface header
	scanned int // end of last signature scan, even for an unmatched '<'
}

func extractJS(e *emitter, src []byte, lang Lang) {
	clean := blank(src, jsSyntax)
	foldJS(clean)
	var b jsScope
	for base := 0; base < len(clean); {
		raw, _, _ := bytes.Cut(clean[base:], nlBytes)
		if b.canDeclare() {
			if lang == LangTypeScript && base >= b.scanned {
				raw = b.foldSignature(raw, clean, base)
			}
			l, ind := trimIndent(raw)
			jsLine(e, &b, l, base+ind)
		}
		b.feed(b.body(raw))
		base += len(raw) + 1
	}
}

// Fold generic methods and initializers without treating a comparison as
// the start of a type parameter list. Keep byte offsets into the source.
func (b *jsScope) foldSignature(line, src []byte, base int) []byte {
	open := bytes.IndexByte(line, '<')
	if open < 0 {
		return line
	}
	head := jsGenVar
	if kind := b.topKind(); kind == KindClass || kind == KindInterface {
		head = jsGenMember
	}
	if !head.Match(bytes.TrimSpace(line[:open])) {
		return line
	}
	open += base
	end := skipAngles(src, open)
	b.scanned = end
	tail := bytes.TrimLeft(src[end:], " \t")
	if len(tail) > 0 && (tail[0] == '(' || tail[0] == '=') {
		clear(src[open+1 : end-1])
		line, _, _ = bytes.Cut(src[base:], nlBytes)
	}
	return line
}

// A type constraint may span lines. Only braces outside its angle brackets
// can open the class or interface body.
func (b *jsScope) body(line []byte) []byte {
	if !b.hasPending || !b.pending.members {
		return line
	}
	for i, c := range line {
		switch c {
		case '<':
			b.angles++
		case '>':
			if b.angles > 0 && (i == 0 || line[i-1] != '=') {
				b.angles--
			}
		case '{', '}', ';':
			if b.angles == 0 {
				return line[i:]
			}
		}
	}
	return nil
}

// Hide parameter lists and nested callbacks, including their line breaks.
// Preserve the outer () and all offsets into the original source.
func foldJS(clean []byte) {
	depth, open, brackets := 0, 0, 0
	for i := 0; i < len(clean); i++ {
		switch clean[i] {
		case '\\':
			i++ // escaped parentheses in regular expressions
		case '[':
			brackets++
		case ']':
			brackets = max(0, brackets-1)
		case '(':
			if brackets > 0 {
				continue // a regex character class can contain an unmatched '('
			}
			if depth == 0 {
				open = i
			}
			depth++
		case ')':
			if brackets > 0 {
				continue
			}
			if depth == 1 {
				clear(clean[open+1 : i])
			}
			depth = max(0, depth-1)
		case '=':
			// The initializer may start on the next line.
			for i+1 < len(clean) && isRE2Space(clean[i+1]) {
				i++
				clean[i] = ' '
			}
		}
	}
}

func jsLine(e *emitter, b *jsScope, l []byte, base int) {
	if len(l) == 0 || l[0] == '}' || l[0] == '@' || l[0] == '.' || l[0] == ')' {
		return
	}
	cont := b.container()
	top := b.topKind()
	add := func(r *regexp.Regexp, kind Kind, members bool) bool {
		m := r.FindSubmatchIndex(l)
		if m == nil {
			return false
		}
		name := string(l[m[2]:m[3]])
		e.add(name, kind, cont, base+m[2])
		b.angles = 0
		b.expect(name, kind, members)
		return true
	}
	switch top {
	case KindEnum:
		if m := jsEnumMem.FindSubmatchIndex(l); m != nil {
			e.add(string(l[m[2]:m[3]]), KindEnumMember, cont, base+m[2])
		}
		return
	case KindClass, KindInterface:
		if bytes.IndexByte(l, '(') >= 0 {
			if m := jsMember.FindSubmatchIndex(l); m != nil {
				name := string(l[m[2]:m[3]])
				if !jsNotMethod[name] {
					e.add(name, KindMethod, cont, base+m[2])
					b.expect(name, KindMethod, false)
				}
				return
			}
		}
		if m := jsProperty.FindSubmatchIndex(l); m != nil {
			name := string(l[m[2]:m[3]])
			if !jsNotMethod[name] {
				kind := KindProperty
				if m[4] >= 0 && jsIsFunc(l[m[1]:]) {
					kind = KindMethod
				}
				e.add(name, kind, cont, base+m[2])
			}
		}
		return
	}
	rest := l
	rest, _ = skipRE2Word(rest, "export")
	rest, _ = skipRE2Word(rest, "default")
	rest, _ = skipRE2Word(rest, "declare")
	if len(rest) == 0 {
		return
	}
	var tryVar bool
	switch rest[0] {
	case 'a':
		if r, ok := skipRE2Word(rest, "async"); ok && bytes.HasPrefix(r, []byte("function")) {
			add(jsFunction, KindFunction, false)
		} else if r, ok := skipRE2Word(rest, "abstract"); ok && hasRE2Word(r, "class") {
			add(jsClass, KindClass, true)
		}
	case 'f':
		if bytes.HasPrefix(rest, []byte("function")) {
			add(jsFunction, KindFunction, false)
		}
	case 'c':
		if hasRE2Word(rest, "class") {
			add(jsClass, KindClass, true)
		} else if r, ok := skipRE2Word(rest, "const"); ok {
			if hasRE2Word(r, "enum") && add(jsEnum, KindEnum, true) {
				return
			}
			tryVar = true
		}
	case 'i':
		if hasRE2Word(rest, "interface") {
			add(jsInterface, KindInterface, true)
		}
	case 'e':
		if hasRE2Word(rest, "enum") {
			add(jsEnum, KindEnum, true)
		}
	case 't':
		if hasRE2Word(rest, "type") {
			add(jsType, KindType, false)
		}
	case 'n':
		if hasRE2Word(rest, "namespace") {
			add(jsNamespace, KindNamespace, true)
		}
	case 'm':
		if hasRE2Word(rest, "module") {
			add(jsNamespace, KindNamespace, true)
		}
	case 'l':
		tryVar = hasRE2Word(rest, "let")
	case 'v':
		tryVar = hasRE2Word(rest, "var")
	}
	if !tryVar {
		return
	}
	m := jsVar.FindSubmatchIndex(l)
	if m == nil {
		return
	}
	name := string(l[m[4]:m[5]])
	switch {
	case m[6] >= 0 && jsIsFunc(l[m[1]:]):
		e.add(name, KindFunction, cont, base+m[4])
	case top == KindUnknown || top == KindNamespace:
		kind := KindVariable
		if string(l[m[2]:m[3]]) == "const" {
			kind = KindConstant
		}
		e.add(name, kind, cont, base+m[4])
	}
}

// jsIsFunc recognises function expressions and arrows after folding parentheses.
func jsIsFunc(v []byte) bool {
	if len(v) > 5 && bytes.HasPrefix(v, []byte("async")) && !isIdentByte(v[5]) {
		v = bytes.TrimLeft(v[5:], " \t")
		if bytes.HasPrefix(v, []byte("=>")) { // async is the parameter name
			return true
		}
	}
	if len(v) > 0 && v[0] == '<' {
		v = bytes.TrimLeft(v[skipAngles(v, 0):], " \t")
	}
	switch {
	case bytes.HasPrefix(v, []byte("function")) && (len(v) == 8 || !isIdentByte(v[8])):
		return true
	case len(v) > 0 && v[0] == '(':
		_, tail, _ := bytes.Cut(v, []byte(")"))
		tail = bytes.TrimLeft(tail, " \t")
		return bytes.HasPrefix(tail, []byte("=>")) || len(tail) > 0 && tail[0] == ':' && bytes.Contains(tail, []byte("=>"))
	}
	return jsArrowHead.Match(v)
}
