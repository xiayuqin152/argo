package index

import (
	"bytes"
	"regexp"
	"strings"
)

// ---- Python ----------------------------------------------------------------

var (
	pyDef    = regexp.MustCompile(`^(?:async\s+)?def\s+(` + unicodeID + `)` + declEnd)
	pyClass  = regexp.MustCompile(`^class\s+(` + unicodeID + `)` + declEnd)
	pyAssign = regexp.MustCompile(`^(` + unicodeID + `)\s*(?:=[^=]|:\s*[^=\s])`)
)

// extractPython follows indentation. Lines inside an open bracket are
// continuation lines and never start a declaration; docstrings are blanked.
func extractPython(e *emitter, src []byte) {
	clean := blank(src, pySyntax)
	type frame struct {
		indent int
		class  bool
		cont   string
	}
	var stack []frame
	depth := 0
	for i, start := range e.lineStarts {
		raw := e.line(clean, i)
		atStart := depth == 0
		for _, c := range raw {
			switch c {
			case '(', '[', '{':
				depth++
			case ')', ']', '}':
				if depth > 0 {
					depth--
				}
			}
		}
		if !atStart {
			continue
		}
		l, ind := trimIndent(raw)
		// The closing quotes of a docstring can be less indented than its class.
		if len(bytes.TrimSpace(l)) == 0 || l[0] == '@' || l[0] == '"' || l[0] == '\'' {
			continue
		}
		for len(stack) > 0 && stack[len(stack)-1].indent >= ind {
			stack = stack[:len(stack)-1]
		}
		cont := ""
		inClass, inFunc := false, false
		if n := len(stack); n > 0 {
			top := stack[n-1]
			cont = top.cont
			inClass = top.class
			inFunc = !top.class
		}
		base := start + ind
		if hasRE2Word(l, "def") || hasRE2Word(l, "async") {
			if m := pyDef.FindSubmatchIndex(l); m != nil {
				name := string(l[m[2]:m[3]])
				if !inFunc {
					kind := KindFunction
					if inClass {
						kind = KindMethod
					}
					e.add(name, kind, cont, base+m[2])
				}
				nextCont := name
				if cont != "" {
					nextCont = cont + "." + name
				}
				stack = append(stack, frame{ind, false, nextCont})
				continue
			}
		}
		if hasRE2Word(l, "class") {
			if m := pyClass.FindSubmatchIndex(l); m != nil {
				name := string(l[m[2]:m[3]])
				if !inFunc {
					e.add(name, KindClass, cont, base+m[2])
				}
				nextCont := name
				if cont != "" {
					nextCont = cont + "." + name
				}
				stack = append(stack, frame{ind, true, nextCont})
				continue
			}
		}
		if inFunc {
			continue
		}
		if bytes.IndexAny(l, "=:") > 0 {
			if m := pyAssign.FindSubmatchIndex(l); m != nil {
				name := string(l[m[2]:m[3]])
				switch name {
				case "else", "try", "except", "finally":
					continue // one-line suite, not a type annotation
				}
				kind := KindVariable
				switch {
				case inClass:
					kind = KindField
				case isMacroName(name):
					kind = KindConstant
				}
				e.add(name, kind, cont, base+m[2])
			}
		}
	}
}

// ---- Java and Kotlin -------------------------------------------------------

// Annotations can occur between modifiers, including Kotlin use-site targets.
const jvmAnnot = `@(?:\w+:)?[\w.\pL$]+(?:\([^)]*\))?\s*`
const javaID = `[\pL\p{Nl}\p{Sc}\p{Pc}][\pL\p{Nl}\p{Sc}\p{Pc}\p{Nd}\p{Mn}\p{Mc}\p{Cf}]*`
const javaTypedName = `([\w\pL$.]+(?:<.*>)?(?:\[\])*)\s+(` + javaID + `)`

var (
	javaMod    = regexp.MustCompile(`^(?:` + jvmAnnot + `|(?:public|protected|private|static|final|abstract|sealed|non-sealed|strictfp|synchronized|native|default|transient|volatile)\s+)`)
	javaType   = regexp.MustCompile(`^(class|interface|enum|record|@interface)\s+(` + javaID + `)` + declEnd)
	javaMethod = regexp.MustCompile(`^(?:<[^(){};]*>\s*)?` + javaTypedName + `\s*\(`)
	javaCtor   = regexp.MustCompile(`^(` + javaID + `)\s*\(`)
	javaField  = regexp.MustCompile(`^` + javaTypedName + `\s*(?:=|;|,)`)
	javaEnumC  = regexp.MustCompile(`^([\p{Lu}\p{Lo}_][\pL\p{Nd}\p{Mn}\p{Mc}_$]*)\s*(?:\(|,|;|\{|$)`)
)

var javaNotType = map[string]bool{"return": true, "new": true, "throw": true, "else": true, "case": true, "package": true, "import": true, "yield": true, "assert": true}

func extractJVM(e *emitter, src []byte, lang Lang) {
	sy, mod := javaSyntax, javaMod
	if lang == LangKotlin {
		sy, mod = kotlinSyntax, ktMod
	}
	clean := blank(src, sy)
	var b braceTracker
	depth := 0
	for i, start := range e.lineStarts {
		raw := e.line(clean, i)
		if depth == 0 && b.canDeclare() {
			l, _ := trimIndent(raw)
			for len(l) > 0 && !hasRE2Word(l, "@interface") {
				n := len(mod.Find(l))
				if n == 0 {
					break
				}
				l = l[n:]
			}
			ind := len(raw) - len(l)
			if lang == LangKotlin {
				ktLine(e, &b, l, start+ind, raw[:ind])
			} else {
				javaLine(e, &b, l, start+ind)
			}
		}
		// Ignore parameters and braces in annotations or default lambdas.
		// Only val/var in a Kotlin primary constructor declare members.
		for j, c := range raw {
			switch {
			case c == '(' || depth > 0 && c == '{':
				depth++
			case depth > 0 && (c == ')' || c == '}'):
				depth--
			case depth == 0 && (c == '{' || c == '}' || c == ';'):
				b.feed(raw[j : j+1])
			case c == 'v' && lang == LangKotlin && depth == 1 && b.hasPending && b.pending.members:
				if m := ktCtorProp.FindSubmatchIndex(raw[j:]); m != nil && (j == 0 || !isIdentByte(raw[j-1])) {
					cont := b.pending.name
					if parent := b.container(); parent != "" {
						cont = parent + "." + cont
					}
					e.add(string(raw[j+m[2]:j+m[3]]), KindProperty, cont, start+j+m[2])
				}
			}
		}
	}
}

func javaLine(e *emitter, b *braceTracker, l []byte, base int) {
	if len(l) == 0 {
		return
	}
	cont := b.container()
	top := b.top()
	if m := javaType.FindSubmatchIndex(l); m != nil {
		kind := KindClass
		switch string(l[m[2]:m[3]]) {
		case "interface", "@interface":
			kind = KindInterface
		case "enum":
			kind = KindEnum
		}
		name := string(l[m[4]:m[5]])
		e.add(name, kind, cont, base+m[4])
		b.expect(name, kind, true)
		return
	}
	if top == nil {
		return
	}
	if top.kind == KindEnum {
		if m := javaEnumC.FindSubmatchIndex(l); m != nil && string(l[m[2]:m[3]]) != top.name {
			e.add(string(l[m[2]:m[3]]), KindEnumMember, cont, base+m[2])
			return
		}
	}
	if m := javaMethod.FindSubmatchIndex(l); m != nil && !javaNotType[string(l[m[2]:m[3]])] {
		name := string(l[m[4]:m[5]])
		e.add(name, KindMethod, cont, base+m[4])
		b.expect(name, KindMethod, false)
		return
	}
	if m := javaCtor.FindSubmatchIndex(l); m != nil && string(l[m[2]:m[3]]) == top.name {
		e.add(top.name, KindMethod, cont, base+m[2])
		b.expect(top.name, KindMethod, false)
		return
	}
	if m := javaField.FindSubmatchIndex(l); m != nil && !javaNotType[string(l[m[2]:m[3]])] {
		e.add(string(l[m[4]:m[5]]), KindField, cont, base+m[4])
	}
}

// ---- Kotlin ----------------------------------------------------------------

const ktID = `[\pL_][\pL\p{Nd}_]*`
const ktReceiver = `(?:<[^>]*>\s*)?(?:([\pL\p{Nd}_.]+)(?:<[^>]*>)?\??\.)?`

var (
	ktMod      = regexp.MustCompile(`^(?:` + jvmAnnot + `|(?:public|private|protected|internal|open|abstract|sealed|data|enum|annotation|inner|value|inline|expect|actual|final|override|suspend|tailrec|operator|infix|external|lateinit|companion|const)\s+)`)
	ktType     = regexp.MustCompile(`^(class|(?:fun\s+)?interface|object)\s+(` + ktID + `)` + declEnd)
	ktComp     = regexp.MustCompile(`^object\b`)
	ktFun      = regexp.MustCompile(`^fun\s+` + ktReceiver + `(` + ktID + "|`[^`]+`" + `)\s*\(`)
	ktProp     = regexp.MustCompile(`^(val|var)\s+` + ktReceiver + `(` + ktID + `)` + declEnd)
	ktCtorProp = regexp.MustCompile(`^(?:val|var)\s+(` + ktID + `)` + declEnd)
	ktAlias    = regexp.MustCompile(`^typealias\s+(` + ktID + `)` + declEnd)
)

func ktHasModifier(mods []byte, word string) bool {
	for field := range bytes.FieldsSeq(mods) {
		if string(field) == word {
			return true
		}
	}
	return false
}

func ktLine(e *emitter, b *braceTracker, l []byte, base int, mods []byte) {
	if len(l) == 0 {
		return
	}
	cont := b.container()
	top := b.top()
	if m := ktType.FindSubmatchIndex(l); m != nil {
		kind := KindClass
		if ktHasModifier(mods, "enum") {
			kind = KindEnum
		} else if bytes.HasSuffix(l[m[2]:m[3]], []byte("interface")) {
			kind = KindInterface
		}
		name := string(l[m[4]:m[5]])
		e.add(name, kind, cont, base+m[4])
		b.expect(name, kind, true)
		return
	}
	if ktComp.Match(l) && ktHasModifier(mods, "companion") {
		b.expect("", KindClass, true) // companion object: members belong to the class
		return
	}
	if m := ktFun.FindSubmatchIndex(l); m != nil {
		name := strings.Trim(string(l[m[4]:m[5]]), "`")
		kind := KindFunction
		c := cont
		if m[2] >= 0 {
			c = string(l[m[2]:m[3]])
			kind = KindMethod
		} else if top != nil {
			kind = KindMethod
		}
		e.add(name, kind, c, base+m[4])
		b.expect(name, kind, false)
		return
	}
	if m := ktProp.FindSubmatchIndex(l); m != nil {
		b.hasPending = false // a preceding bodyless class ends here
		name := string(l[m[6]:m[7]])
		kind := KindProperty
		if m[4] >= 0 {
			cont = string(l[m[4]:m[5]])
		} else if top == nil {
			kind = KindVariable
			if ktHasModifier(mods, "const") || string(l[m[2]:m[3]]) == "val" && isMacroName(name) {
				kind = KindConstant
			}
		}
		e.add(name, kind, cont, base+m[6])
		return
	}
	if m := ktAlias.FindSubmatchIndex(l); m != nil {
		e.add(string(l[m[2]:m[3]]), KindTypedef, cont, base+m[2])
		return
	}
	if top != nil && top.kind == KindEnum {
		if m := javaEnumC.FindSubmatchIndex(l); m != nil {
			e.add(string(l[m[2]:m[3]]), KindEnumMember, cont, base+m[2])
		}
	}
}

// ---- Rust ------------------------------------------------------------------

const rsVis = `(?:pub(?:\s*\([^)]*\))?\s+)?`

var (
	rsAttr    = regexp.MustCompile(`^(?:#!?\[[^]]*\]\s*)+`)
	rsFn      = regexp.MustCompile(`^` + rsVis + `(?:(?:default|const|async|unsafe|extern(?:\s+"[^"]*")?)\s+)*fn\s+(` + unicodeID + `)` + declEnd)
	rsItem    = regexp.MustCompile(`^` + rsVis + `(?:unsafe\s+)?(struct|enum|union|trait|type|mod)\s+(` + unicodeID + `)` + declEnd)
	rsConst   = regexp.MustCompile(`^` + rsVis + `(const|static)\s+(?:mut\s+)?(` + unicodeID + `)` + declEnd)
	rsMacro   = regexp.MustCompile(`^macro_rules!\s*(` + unicodeID + `)` + declEnd)
	rsField   = regexp.MustCompile(`^` + rsVis + `(` + unicodeID + `)\s*:[^:]`)
	rsVariant = regexp.MustCompile(`^(` + unicodeID + `)\s*(?:\(|\{|,|=|$)`)
	rsFor     = regexp.MustCompile(`\sfor\s+`)
	rsRef     = regexp.MustCompile(`^(?:&\s*(?:'` + unicodeID + `\s*)?(?:mut\s+)?|\*\s*(?:mut|const)\s+)*(?:dyn\s+)?`)
)

func extractRust(e *emitter, src []byte) {
	clean := blank(src, rustSyntax)
	b := braceTracker{sep: "::"}
	parens := 0
	for i, start := range e.lineStarts {
		raw := e.line(clean, i)
		// Tuple variant arguments and the rest of a multiline header
		// (including const parameters) are not separate declarations.
		if parens == 0 && !b.hasPending && b.canDeclare() {
			l, ind := trimIndent(raw)
			if len(l) > 0 && l[0] == '#' {
				n := len(rsAttr.Find(l))
				l, ind = l[n:], ind+n
			}
			if name, impl := rustImplTarget(clean[start+ind:]); impl {
				b.expect(name, KindClass, name != "")
			} else {
				rustLine(e, &b, l, start+ind)
			}
		}
		parens = max(0, parens+bytes.Count(raw, []byte("("))-bytes.Count(raw, []byte(")")))
		b.feed(raw)
	}
}

func rustLine(e *emitter, b *braceTracker, l []byte, base int) {
	if len(l) == 0 {
		return
	}
	cont := b.container()
	top := b.topKind()
	if m := rsFn.FindSubmatchIndex(l); m != nil {
		kind := KindFunction
		if top == KindTrait || top == KindClass {
			kind = KindMethod
		}
		name := string(l[m[2]:m[3]])
		e.add(name, kind, cont, base+m[2])
		b.expect(name, kind, false)
		return
	}
	if m := rsItem.FindSubmatchIndex(l); m != nil {
		name := string(l[m[4]:m[5]])
		var kind Kind
		switch string(l[m[2]:m[3]]) {
		case "struct":
			kind = KindStruct
		case "enum":
			kind = KindEnum
		case "union":
			kind = KindUnion
		case "trait":
			kind = KindTrait
		case "type":
			kind = KindType
		case "mod":
			kind = KindModule
		}
		e.add(name, kind, cont, base+m[4])
		if kind != KindType {
			b.expect(name, kind, true)
		}
		return
	}
	if m := rsConst.FindSubmatchIndex(l); m != nil {
		kind := KindConstant
		if string(l[m[2]:m[3]]) == "static" {
			kind = KindVariable
		}
		e.add(string(l[m[4]:m[5]]), kind, cont, base+m[4])
		return
	}
	if m := rsMacro.FindSubmatchIndex(l); m != nil {
		e.add(string(l[m[2]:m[3]]), KindMacro, cont, base+m[2])
		return
	}
	switch top {
	case KindStruct, KindUnion:
		if m := rsField.FindSubmatchIndex(l); m != nil {
			e.add(string(l[m[2]:m[3]]), KindField, cont, base+m[2])
		}
	case KindEnum:
		if m := rsVariant.FindSubmatchIndex(l); m != nil {
			e.add(string(l[m[2]:m[3]]), KindEnumMember, cont, base+m[2])
		}
	}
}

// rustImplTarget parses "impl<T> Trait<X> for path::Type<T> where ..." and
// returns "Type". Even an unfinished impl owns the rest of the header,
// so its continuation lines never rescan the same suffix.
func rustImplTarget(src []byte) (string, bool) {
	s, _ := skipRE2Word(src, "unsafe")
	if !bytes.HasPrefix(s, []byte("impl")) || len(s) > 4 && isIdentByte(s[4]) {
		return "", false
	}
	// A trait and its target may appear on different lines.
	if end := bytes.IndexAny(s, "{;"); end >= 0 {
		s = s[:end]
	}
	s = bytes.TrimSpace(s[4:])
	if len(s) > 0 && s[0] == '<' {
		s = bytes.TrimSpace(s[skipAngles(s, 0):])
	}
	if m := rsFor.FindIndex(s); m != nil {
		s = s[m[1]:]
	}
	s = s[len(rsRef.Find(s)):]
	name := ""
	for i := 0; i < len(s); {
		id, at := identAt(s, i)
		if id == "" {
			break
		}
		name = id
		i = at + len(id)
		if i+1 < len(s) && s[i] == ':' && s[i+1] == ':' {
			i += 2
			continue
		}
		break
	}
	return name, true
}

// ---- Thrift ----------------------------------------------------------------

var (
	thriftType    = regexp.MustCompile(`^(struct|union|exception|service|enum|senum)\s+([A-Za-z_]\w*)` + declEnd)
	thriftTypedef = regexp.MustCompile(`^typedef\s+.*?[\s>]([A-Za-z_]\w*)\s*(?:\([^)]*\))?\s*[;,]?\s*$`)
	thriftConst   = regexp.MustCompile(`^const\s+.*?\s([A-Za-z_]\w*)\s*=`)
	thriftEnumVal = regexp.MustCompile(`^([A-Za-z_]\w*)\s*(?:=|,|;|\(|$)`)
	thriftFieldID = regexp.MustCompile(`^-?\d+\s*:\s*(?:(?:required|optional)\s+)?`)
	thriftOneway  = regexp.MustCompile(`^(?:oneway\s+)?`)
)

func extractThrift(e *emitter, src []byte) {
	clean := blank(src, thriftSyntax)
	ls, starts := lines(clean)
	var b braceTracker
	for i, raw := range ls {
		if b.canDeclare() {
			l, ind := trimIndent(raw)
			thriftLine(e, &b, l, starts[i]+ind)
		}
		b.feed(raw)
	}
}

func thriftLine(e *emitter, b *braceTracker, l []byte, base int) {
	if len(l) == 0 {
		return
	}
	cont := b.container()
	top := b.topKind()
	if m := thriftType.FindSubmatchIndex(l); m != nil {
		var kind Kind
		switch string(l[m[2]:m[3]]) {
		case "struct":
			kind = KindStruct
		case "union":
			kind = KindUnion
		case "exception":
			kind = KindException
		case "service":
			kind = KindService
		case "enum", "senum":
			kind = KindEnum
		}
		name := string(l[m[4]:m[5]])
		e.add(name, kind, cont, base+m[4])
		b.expect(name, kind, true)
		return
	}
	switch top {
	case KindUnknown:
		if m := thriftTypedef.FindSubmatchIndex(l); m != nil {
			e.add(string(l[m[2]:m[3]]), KindTypedef, "", base+m[2])
		} else if m := thriftConst.FindSubmatchIndex(l); m != nil {
			e.add(string(l[m[2]:m[3]]), KindConstant, "", base+m[2])
		}
	case KindEnum:
		if m := thriftEnumVal.FindSubmatchIndex(l); m != nil {
			e.add(string(l[m[2]:m[3]]), KindEnumMember, cont, base+m[2])
		}
	case KindStruct, KindUnion, KindException:
		if m := thriftFieldID.FindIndex(l); m != nil {
			if name, at := typeThenName(l, m[1]); name != "" {
				e.add(name, KindField, cont, base+at)
			}
		}
	case KindService:
		m := thriftOneway.FindIndex(l)
		if name, at := typeThenName(l, m[1]); name != "" && at+len(name) < len(l) && bytes.HasPrefix(bytes.TrimLeft(l[at+len(name):], " \t"), []byte("(")) {
			e.add(name, KindMethod, cont, base+at)
		}
	}
}

// typeThenName parses "<type> <name>" starting at l[i], where the type may
// be "map<string, list<i64>>" or "base.Base", and returns the name.
func typeThenName(l []byte, i int) (string, int) {
	ty, at := identAt(l, i)
	if ty == "" {
		return "", 0
	}
	j := at + len(ty)
	for j < len(l) && (l[j] == '.' || isIdentByte(l[j])) {
		j++
	}
	k := j
	for k < len(l) && (l[k] == ' ' || l[k] == '\t') {
		k++
	}
	if k < len(l) && l[k] == '<' {
		j = skipAngles(l, k)
	}
	return identAt(l, j)
}

// ---- Protocol Buffers --------------------------------------------------------

var (
	protoType    = regexp.MustCompile(`^(message|enum|service|oneof|extend)\s+([A-Za-z_][\w.]*)` + declEnd)
	protoRPC     = regexp.MustCompile(`^rpc\s+([A-Za-z_]\w*)\s*\(`)
	protoField   = regexp.MustCompile(`^(?:(?:optional|required|repeated)\s+)?(?:map\s*<[^>]*>|[A-Za-z_.][\w.]*)\s+([A-Za-z_]\w*)\s*=\s*\d+`)
	protoEnumVal = regexp.MustCompile(`^([A-Za-z_]\w*)\s*=\s*-?(?:0x)?[\dA-Fa-f]+`)
	protoSkip    = regexp.MustCompile(`^(?:option|reserved|extensions)\b`)
	protoPackage = regexp.MustCompile(`^package\s+([A-Za-z_][\w.]*)\s*;`)
)

func extractProto(e *emitter, src []byte) {
	clean := blank(src, protoSyntax)
	ls, starts := lines(clean)
	var b braceTracker
	for i, raw := range ls {
		if b.canDeclare() {
			l, ind := trimIndent(raw)
			protoLine(e, &b, l, starts[i]+ind)
		}
		b.feed(raw)
	}
}

func protoLine(e *emitter, b *braceTracker, l []byte, base int) {
	if len(l) == 0 || protoSkip.Match(l) {
		return
	}
	cont := b.container()
	top := b.topKind()
	if m := protoType.FindSubmatchIndex(l); m != nil {
		name := string(l[m[4]:m[5]])
		switch string(l[m[2]:m[3]]) {
		case "oneof":
			e.add(name, KindField, cont, base+m[4])
			b.expect("", KindStruct, true) // oneof members are fields of the message
		case "extend":
			b.expect("", KindStruct, true)
		case "message":
			e.add(name, KindMessage, cont, base+m[4])
			b.expect(name, KindMessage, true)
		case "enum":
			e.add(name, KindEnum, cont, base+m[4])
			b.expect(name, KindEnum, true)
		case "service":
			e.add(name, KindService, cont, base+m[4])
			b.expect(name, KindService, true)
		}
		return
	}
	switch top {
	case KindUnknown:
		if m := protoPackage.FindSubmatchIndex(l); m != nil {
			e.add(string(l[m[2]:m[3]]), KindNamespace, "", base+m[2])
		}
	case KindService:
		if m := protoRPC.FindSubmatchIndex(l); m != nil {
			e.add(string(l[m[2]:m[3]]), KindMethod, cont, base+m[2])
		}
	case KindEnum:
		if m := protoEnumVal.FindSubmatchIndex(l); m != nil {
			e.add(string(l[m[2]:m[3]]), KindEnumMember, cont, base+m[2])
		}
	case KindMessage, KindStruct:
		if m := protoField.FindSubmatchIndex(l); m != nil {
			e.add(string(l[m[2]:m[3]]), KindField, cont, base+m[2])
		}
	}
}

// ---- Shell -------------------------------------------------------------------

const shID = `[` + idStartChars + `][` + idPartChars + `:.-]*`

var shFunc = regexp.MustCompile(`^(?:function\s+(` + shID + `)(?:\s*\(\s*\))?|(` + shID + `)\s*\(\s*\))\s*(?:\{|\(|$)`)

func extractShell(e *emitter, src []byte) {
	clean := blank(src, shSyntax)
	ls, starts := lines(clean)
	for i, raw := range ls {
		l, ind := trimIndent(raw)
		m := shFunc.FindSubmatchIndex(l)
		if m == nil {
			continue
		}
		g := 2
		if m[2] < 0 {
			g = 4
		}
		e.add(string(l[m[g]:m[g+1]]), KindFunction, "", starts[i]+ind+m[g])
	}
}

// ---- Markdown ----------------------------------------------------------------

// extractMarkdown records ATX headings outside fenced code blocks; the
// container is the nearest enclosing heading.
func extractMarkdown(e *emitter, src []byte) {
	var fence []byte
	var titles [7]string
	for i, start := range e.lineStarts {
		raw := e.line(src, i)
		l, ind := trimIndent(raw)
		if ind > 3 {
			continue
		}
		if bytes.HasPrefix(l, []byte("```")) || bytes.HasPrefix(l, []byte("~~~")) {
			n := 3
			for n < len(l) && l[n] == l[0] {
				n++
			}
			if fence == nil {
				fence = l[:n]
			} else if bytes.HasPrefix(l, fence) && len(bytes.TrimSpace(l[n:])) == 0 {
				fence = nil
			}
			continue
		}
		if fence != nil {
			continue
		}
		level := 0
		for level < len(l) && l[level] == '#' {
			level++
		}
		if level == 0 || level > 6 || level < len(l) && l[level] != ' ' && l[level] != '\t' {
			continue
		}
		text := bytes.TrimSpace(l[level:])
		// A closing hash sequence must be separated from the title.
		if t := bytes.TrimRight(text, "#"); len(t) == 0 || t[len(t)-1] == ' ' || t[len(t)-1] == '\t' {
			text = bytes.TrimSpace(t)
		}
		if len(text) == 0 {
			continue
		}
		cont := ""
		for k := level - 1; k >= 1; k-- {
			if titles[k] != "" {
				cont = titles[k]
				break
			}
		}
		title := string(text)
		e.add(title, KindHeading, cont, start+ind+bytes.Index(l, text))
		titles[level] = title
		for k := level + 1; k < len(titles); k++ {
			titles[k] = ""
		}
	}
}
