package index

import (
	"bytes"
	"regexp"
	"strings"
)

// ---- Python ----------------------------------------------------------------

var (
	pyDef    = regexp.MustCompile(`^(?:async\s+)?def\s+([A-Za-z_]\w*)`)
	pyClass  = regexp.MustCompile(`^class\s+([A-Za-z_]\w*)`)
	pyAssign = regexp.MustCompile(`^([A-Za-z_]\w*)\s*(?::[^=]*)?=[^=]`)
)

// extractPython follows indentation. Lines inside an open bracket are
// continuation lines and never start a declaration; docstrings are blanked.
func extractPython(e *emitter, src []byte) {
	clean := blank(src, pySyntax)
	ls, starts := lines(clean)
	type frame struct {
		indent int
		name   string
		class  bool
		cont   string
	}
	var stack []frame
	depth := 0
	for i, raw := range ls {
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
		if len(bytes.TrimSpace(l)) == 0 || l[0] == '@' {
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
		base := starts[i] + ind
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
				stack = append(stack, frame{ind, name, false, nextCont})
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
				stack = append(stack, frame{ind, name, true, nextCont})
				continue
			}
		}
		if inFunc {
			continue
		}
		if eq := bytes.IndexByte(l, '='); eq > 0 && eq+1 < len(l) && l[eq+1] != '=' {
			if m := pyAssign.FindSubmatchIndex(l); m != nil {
				name := string(l[m[2]:m[3]])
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

// ---- Java ------------------------------------------------------------------

const javaMods = `(?:(?:public|protected|private|static|final|abstract|sealed|non-sealed|strictfp|synchronized|native|default|transient|volatile)\s+)*`

var (
	javaType   = regexp.MustCompile(`^` + javaMods + `(class|interface|enum|record|@interface)\s+([A-Za-z_$][\w$]*)`)
	javaMethod = regexp.MustCompile(`^` + javaMods + `(?:<[^>]*>\s*)?([\w$.]+(?:<.*>)?(?:\[\])*)\s+([A-Za-z_$][\w$]*)\s*\(`)
	javaCtor   = regexp.MustCompile(`^` + javaMods + `([A-Za-z_$][\w$]*)\s*\(`)
	javaField  = regexp.MustCompile(`^` + javaMods + `([\w$.]+(?:<.*>)?(?:\[\])*)\s+([A-Za-z_$][\w$]*)\s*(?:=|;|,)`)
	javaEnumC  = regexp.MustCompile(`^([A-Z_][\w$]*)\s*(?:\(|,|;|\{|$)`)
	javaAnnot  = regexp.MustCompile(`^(?:@[\w.]+(?:\([^)]*\))?\s*)+`)
)

var javaNotType = map[string]bool{"return": true, "new": true, "throw": true, "else": true, "case": true, "package": true, "import": true, "yield": true, "assert": true}

func extractJava(e *emitter, src []byte) {
	clean := blank(src, javaSyntax)
	ls, starts := lines(clean)
	var b braceTracker
	for i, raw := range ls {
		if b.canDeclare() {
			l, ind := trimIndent(raw)
			if m := javaAnnot.FindIndex(l); m != nil && !bytes.HasPrefix(l, []byte("@interface")) {
				l = l[m[1]:]
				ind += m[1]
			}
			javaLine(e, &b, l, starts[i]+ind)
		}
		b.feed(raw)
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

const ktMods = `(?:(?:public|private|protected|internal|open|abstract|sealed|data|enum|annotation|inner|value|inline|expect|actual|final|override|suspend|tailrec|operator|infix|external|lateinit|companion|const)\s+)*`

var (
	ktType  = regexp.MustCompile(`^` + ktMods + `(class|interface|object)\s+([A-Za-z_]\w*)`)
	ktComp  = regexp.MustCompile(`^` + ktMods + `object\b`)
	ktFun   = regexp.MustCompile(`^` + ktMods + `fun\s+(?:<[^>]*>\s*)?(?:([\w.]+(?:<[^>]*>)?\??)\.)?([A-Za-z_]\w*|` + "`[^`]+`" + `)\s*\(`)
	ktProp  = regexp.MustCompile(`^` + ktMods + `(val|var)\s+(?:<[^>]*>\s*)?(?:[\w.]+\.)?([A-Za-z_]\w*)`)
	ktAlias = regexp.MustCompile(`^(?:(?:public|private|internal)\s+)?typealias\s+([A-Za-z_]\w*)`)
)

func extractKotlin(e *emitter, src []byte) {
	clean := blank(src, kotlinSyntax)
	ls, starts := lines(clean)
	var b braceTracker
	for i, raw := range ls {
		if b.canDeclare() {
			l, ind := trimIndent(raw)
			if m := javaAnnot.FindIndex(l); m != nil {
				l = l[m[1]:]
				ind += m[1]
			}
			ktLine(e, &b, l, starts[i]+ind)
		}
		b.feed(raw)
	}
}

func ktLine(e *emitter, b *braceTracker, l []byte, base int) {
	if len(l) == 0 {
		return
	}
	cont := b.container()
	top := b.top()
	if m := ktType.FindSubmatchIndex(l); m != nil {
		kind := KindClass
		if bytes.Contains(l[:m[2]], []byte("enum ")) {
			kind = KindEnum
		} else if string(l[m[2]:m[3]]) == "interface" {
			kind = KindInterface
		}
		name := string(l[m[4]:m[5]])
		e.add(name, kind, cont, base+m[4])
		b.expect(name, kind, true)
		return
	}
	if ktComp.Match(l) {
		b.expect("", KindClass, true) // companion object: members belong to the class
		return
	}
	if m := ktFun.FindSubmatchIndex(l); m != nil {
		name := strings.Trim(string(l[m[4]:m[5]]), "`")
		kind := KindFunction
		c := cont
		if m[2] >= 0 {
			c = strings.TrimSuffix(string(l[m[2]:m[3]]), "?")
			if k := strings.IndexByte(c, '<'); k >= 0 {
				c = c[:k]
			}
			kind = KindMethod
		} else if top != nil {
			kind = KindMethod
		}
		e.add(name, kind, c, base+m[4])
		b.expect(name, kind, false)
		return
	}
	if m := ktProp.FindSubmatchIndex(l); m != nil {
		kind := KindProperty
		if top == nil {
			kind = KindVariable
			if bytes.Contains(l[:m[2]], []byte("const ")) || string(l[m[2]:m[3]]) == "val" && isMacroName(string(l[m[4]:m[5]])) {
				kind = KindConstant
			}
		}
		e.add(string(l[m[4]:m[5]]), kind, cont, base+m[4])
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
	rsFn      = regexp.MustCompile(`^` + rsVis + `(?:(?:default|const|async|unsafe|extern(?:\s+"[^"]*")?)\s+)*fn\s+([A-Za-z_]\w*)`)
	rsItem    = regexp.MustCompile(`^` + rsVis + `(?:unsafe\s+)?(struct|enum|union|trait|type|mod)\s+([A-Za-z_]\w*)`)
	rsConst   = regexp.MustCompile(`^` + rsVis + `(const|static)\s+(?:mut\s+)?([A-Za-z_]\w*)`)
	rsMacro   = regexp.MustCompile(`^macro_rules!\s*([A-Za-z_]\w*)`)
	rsField   = regexp.MustCompile(`^` + rsVis + `([A-Za-z_]\w*)\s*:[^:]`)
	rsVariant = regexp.MustCompile(`^([A-Z]\w*)\s*(?:\(|\{|,|=|$)`)
)

func extractRust(e *emitter, src []byte) {
	clean := blank(src, rustSyntax)
	ls, starts := lines(clean)
	b := braceTracker{sep: "::"}
	for i, raw := range ls {
		if b.canDeclare() {
			l, ind := trimIndent(raw)
			if bytes.HasPrefix(l, []byte("#[")) || bytes.HasPrefix(l, []byte("#![")) {
				b.feed(raw)
				continue
			}
			rustLine(e, &b, l, starts[i]+ind)
		}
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
	if name, ok := rustImplTarget(l); ok {
		b.expect(name, KindClass, true) // impl blocks: methods get the type as container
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
// returns "Type".
func rustImplTarget(l []byte) (string, bool) {
	s := l
	if bytes.HasPrefix(s, []byte("unsafe ")) {
		s = bytes.TrimLeft(s[len("unsafe "):], " ")
	}
	if !bytes.HasPrefix(s, []byte("impl")) || len(s) > 4 && isIdentByte(s[4]) {
		return "", false
	}
	s = bytes.TrimLeft(s[4:], " ")
	if len(s) > 0 && s[0] == '<' {
		s = bytes.TrimLeft(s[skipAngles(s, 0):], " ")
	}
	if k := bytes.Index(s, []byte(" for ")); k >= 0 {
		s = bytes.TrimLeft(s[k+5:], " ")
	}
	s = bytes.TrimLeft(s, "&*")
	if bytes.HasPrefix(s, []byte("dyn ")) || bytes.HasPrefix(s, []byte("mut ")) {
		s = s[4:]
	}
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
	return name, name != ""
}

// ---- Thrift ----------------------------------------------------------------

var (
	thriftType    = regexp.MustCompile(`^(struct|union|exception|service|enum|senum)\s+([A-Za-z_]\w*)`)
	thriftTypedef = regexp.MustCompile(`^typedef\s+.*?([A-Za-z_]\w*)\s*(?:\([^)]*\))?\s*[;,]?\s*$`)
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
	protoType    = regexp.MustCompile(`^(message|enum|service|oneof|extend)\s+([A-Za-z_][\w.]*)`)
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

var shFunc = regexp.MustCompile(`^(?:function\s+([A-Za-z_][\w:.-]*)(?:\s*\(\s*\))?|([A-Za-z_][\w:.-]*)\s*\(\s*\))\s*(?:\{|\(|$)`)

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
	ls, starts := lines(src)
	fence := ""
	var titles [7]string
	for i, raw := range ls {
		l, ind := trimIndent(raw)
		if ind > 3 {
			continue
		}
		if fence != "" {
			if bytes.HasPrefix(l, []byte(fence)) {
				fence = ""
			}
			continue
		}
		if bytes.HasPrefix(l, []byte("```")) || bytes.HasPrefix(l, []byte("~~~")) {
			fence = string(l[:3])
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
		text = bytes.TrimSpace(bytes.TrimRight(text, "#"))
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
		e.add(title, KindHeading, cont, starts[i]+ind+bytes.Index(l, text))
		titles[level] = title
		for k := level + 1; k < len(titles); k++ {
			titles[k] = ""
		}
	}
}
