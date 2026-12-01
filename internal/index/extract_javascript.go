package index

import (
	"bytes"
	"regexp"
)

const jsID = `[A-Za-z_$][\w$]*`

var (
	jsFunction  = regexp.MustCompile(`^(?:export\s+)?(?:default\s+)?(?:declare\s+)?(?:async\s+)?function\s*\*?\s*(` + jsID + `)`)
	jsClass     = regexp.MustCompile(`^(?:export\s+)?(?:default\s+)?(?:declare\s+)?(?:abstract\s+)?class\s+(` + jsID + `)`)
	jsInterface = regexp.MustCompile(`^(?:export\s+)?(?:default\s+)?(?:declare\s+)?interface\s+(` + jsID + `)`)
	jsType      = regexp.MustCompile(`^(?:export\s+)?(?:declare\s+)?type\s+(` + jsID + `)\s*(?:<.*>)?\s*=`)
	jsEnum      = regexp.MustCompile(`^(?:export\s+)?(?:declare\s+)?(?:const\s+)?enum\s+(` + jsID + `)`)
	jsNamespace = regexp.MustCompile(`^(?:export\s+)?(?:declare\s+)?(?:namespace|module)\s+(` + jsID + `(?:\.` + jsID + `)*)`)
	jsVar       = regexp.MustCompile(`^(?:export\s+)?(?:declare\s+)?(const|let|var)\s+(` + jsID + `)\s*(?::[^=]+)?(=\s*(.*))?`)
	jsArrowHead = regexp.MustCompile(`^` + jsID + `\s*=>`)
	jsMember    = regexp.MustCompile(`^(?:(?:public|private|protected|static|readonly|async|abstract|override|declare|get|set|accessor)\s+)*\*?\s*(#?` + jsID + `)\s*\??\s*(?:<[^>]*>)?\s*\(`)
	jsArrowProp = regexp.MustCompile(`^(?:(?:public|private|protected|static|readonly|override)\s+)*(#?` + jsID + `)\s*(?::[^=]+)?=\s*(?:async\s+)?(?:\([^)]*\)|` + jsID + `)\s*(?::[^=]+)?=>`)
	jsProperty  = regexp.MustCompile(`^(?:(?:public|private|protected|static|readonly|override|declare|abstract)\s+)*(#?` + jsID + `)\s*[?!]?\s*(?::|=|;|$)`)
	jsEnumMem   = regexp.MustCompile(`^(` + jsID + `)\s*(?:=|,|$)`)
)

var jsNotMethod = map[string]bool{
	"if": true, "for": true, "while": true, "switch": true, "catch": true, "return": true,
	"function": true, "super": true, "new": true, "typeof": true, "await": true, "yield": true,
	"else": true, "do": true, "try": true, "throw": true, "delete": true, "void": true,
	"import": true, "export": true, "case": true, "default": true, "with": true, "this": true,
}

func extractJS(e *emitter, src []byte) {
	clean := blank(src, jsSyntax)
	ls, starts := lines(clean)
	var b braceTracker
	for i, raw := range ls {
		if b.canDeclare() {
			l, ind := trimIndent(raw)
			jsLine(e, &b, l, starts[i]+ind)
		}
		b.feed(raw)
	}
}

func jsLine(e *emitter, b *braceTracker, l []byte, base int) {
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
		if bytes.Index(l, []byte("=>")) >= 0 {
			if m := jsArrowProp.FindSubmatchIndex(l); m != nil {
				e.add(string(l[m[2]:m[3]]), KindMethod, cont, base+m[2])
				return
			}
		}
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
				e.add(name, KindProperty, cont, base+m[2])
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
	value := []byte(nil)
	if m[8] >= 0 {
		value = l[m[8]:m[9]]
	}
	switch {
	case value != nil && jsIsFunc(value):
		e.add(name, KindFunction, cont, base+m[4])
	case top == KindUnknown || top == KindNamespace:
		kind := KindVariable
		if string(l[m[2]:m[3]]) == "const" {
			kind = KindConstant
		}
		e.add(name, kind, cont, base+m[4])
	}
}

// jsIsFunc reports whether the value of a const/let/var is a function:
// a function expression, "x =>", or a parenthesised parameter list that is
// followed by "=>" or continues on the next lines.
func jsIsFunc(v []byte) bool {
	v = bytes.TrimSpace(v)
	v = bytes.TrimPrefix(v, []byte("async "))
	v = bytes.TrimLeft(v, " ")
	if len(v) > 0 && v[0] == '<' {
		v = bytes.TrimLeft(v[skipAngles(v, 0):], " ")
	}
	switch {
	case bytes.HasPrefix(v, []byte("function")) && (len(v) == 8 || !isIdentByte(v[8])):
		return true
	case jsArrowHead.Match(v):
		return true
	case len(v) > 0 && v[0] == '(':
		return bytes.Contains(v, []byte("=>")) || !bytes.ContainsRune(v, ')')
	}
	return false
}
