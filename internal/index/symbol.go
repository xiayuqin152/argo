// Package index builds and queries a per-root symbol index for loomd.
//
// The development machine has no gopls/clangd/ctags, so symbols are
// extracted by this package: Go files with go/parser, everything else with
// line/statement rules. Each root directory gets one Index persisted under
// $XDG_CACHE_HOME/loom/index/<sha256(root)[:16]>/; nothing is written into
// the root itself. A Manager owns the indexes of many roots, builds them in
// the background with bounded concurrency and answers Symbols, Outline,
// Definition and Status queries.
//
// Positions are 1-based. Columns count UTF-16 code units, which is what
// Monaco uses for its column numbers.
package index

import (
	"bytes"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Kind is the kind of a symbol. It marshals to JSON as a lower-case string.
type Kind uint8

const (
	KindUnknown Kind = iota
	KindFunction
	KindMethod
	KindClass
	KindStruct
	KindInterface
	KindEnum
	KindUnion
	KindNamespace
	KindType
	KindTypedef
	KindConstant
	KindVariable
	KindField
	KindMacro
	KindModule
	KindHeading
	KindDeclaration
	KindMessage
	KindService
	KindProperty
	KindTrait
	KindException
	KindEnumMember
	kindCount
)

var kindNames = [kindCount]string{
	KindUnknown:     "unknown",
	KindFunction:    "function",
	KindMethod:      "method",
	KindClass:       "class",
	KindStruct:      "struct",
	KindInterface:   "interface",
	KindEnum:        "enum",
	KindUnion:       "union",
	KindNamespace:   "namespace",
	KindType:        "type",
	KindTypedef:     "typedef",
	KindConstant:    "constant",
	KindVariable:    "variable",
	KindField:       "field",
	KindMacro:       "macro",
	KindModule:      "module",
	KindHeading:     "heading",
	KindDeclaration: "declaration",
	KindMessage:     "message",
	KindService:     "service",
	KindProperty:    "property",
	KindTrait:       "trait",
	KindException:   "exception",
	KindEnumMember:  "enum_member",
}

func (k Kind) String() string {
	if k < kindCount {
		return kindNames[k]
	}
	return kindNames[KindUnknown]
}

// MarshalText makes Kind a JSON string.
func (k Kind) MarshalText() ([]byte, error) { return []byte(k.String()), nil }

// UnmarshalText parses the string form produced by MarshalText.
func (k *Kind) UnmarshalText(b []byte) error {
	for i, n := range kindNames {
		if n == string(b) {
			*k = Kind(i)
			return nil
		}
	}
	*k = KindUnknown
	return nil
}

// Lang identifies the extractor used for a file.
type Lang string

const (
	LangGo         Lang = "go"
	LangGoMod      Lang = "gomod"
	LangC          Lang = "c"
	LangCPP        Lang = "cpp"
	LangObjC       Lang = "objc"
	LangPython     Lang = "python"
	LangJavaScript Lang = "javascript"
	LangTypeScript Lang = "typescript"
	LangJava       Lang = "java"
	LangKotlin     Lang = "kotlin"
	LangRust       Lang = "rust"
	LangThrift     Lang = "thrift"
	LangProto      Lang = "proto"
	LangShell      Lang = "shell"
	LangMarkdown   Lang = "markdown"
)

var langByExt = map[string]Lang{
	".go":       LangGo,
	".c":        LangC,
	".h":        LangCPP,
	".cc":       LangCPP,
	".cpp":      LangCPP,
	".cxx":      LangCPP,
	".c++":      LangCPP,
	".hpp":      LangCPP,
	".hh":       LangCPP,
	".hxx":      LangCPP,
	".h++":      LangCPP,
	".ipp":      LangCPP,
	".inl":      LangCPP,
	".tcc":      LangCPP,
	".cu":       LangCPP,
	".cuh":      LangCPP,
	".m":        LangObjC,
	".mm":       LangObjC,
	".py":       LangPython,
	".pyi":      LangPython,
	".pyw":      LangPython,
	".js":       LangJavaScript,
	".jsx":      LangJavaScript,
	".mjs":      LangJavaScript,
	".cjs":      LangJavaScript,
	".ts":       LangTypeScript,
	".tsx":      LangTypeScript,
	".mts":      LangTypeScript,
	".cts":      LangTypeScript,
	".java":     LangJava,
	".kt":       LangKotlin,
	".kts":      LangKotlin,
	".rs":       LangRust,
	".thrift":   LangThrift,
	".proto":    LangProto,
	".sh":       LangShell,
	".bash":     LangShell,
	".zsh":      LangShell,
	".md":       LangMarkdown,
	".markdown": LangMarkdown,
}

// LangOf returns the language of a file by its name, or "" when no
// extractor handles it.
func LangOf(path string) Lang {
	base := filepath.Base(path)
	if base == "go.mod" {
		return LangGoMod
	}
	return langByExt[strings.ToLower(filepath.Ext(base))]
}

// Symbol is one symbol inside a file.
type Symbol struct {
	Name      string `json:"name"`
	Kind      Kind   `json:"kind"`
	Container string `json:"container,omitempty"`
	Line      int    `json:"line"`
	Column    int    `json:"column"`
}

// Extract returns the symbols of one file. The language is chosen from the
// path; unknown languages yield nil. It never fails: malformed input gives
// the symbols that could be recognised.
func Extract(path string, content []byte) []Symbol {
	lang := LangOf(path)
	if lang == "" {
		return nil
	}
	return extractLang(lang, content)
}

var utf8BOM = []byte("\ufeff")

func extractLang(lang Lang, content []byte) []Symbol {
	// Keep line offsets relative to the same bytes as the extractor. A BOM
	// contributes one UTF-16 column on the first line, not indentation.
	content, bom := bytes.CutPrefix(content, utf8BOM)
	e := newEmitter(content)
	switch lang {
	case LangGo:
		extractGo(e, content)
	case LangGoMod:
		extractGoMod(e, content)
	case LangC, LangCPP, LangObjC:
		extractCPP(e, content, lang == LangObjC)
	case LangPython:
		extractPython(e, content)
	case LangJavaScript, LangTypeScript:
		extractJS(e, content, lang)
	case LangJava, LangKotlin:
		extractJVM(e, content, lang)
	case LangRust:
		extractRust(e, content)
	case LangThrift:
		extractThrift(e, content)
	case LangProto:
		extractProto(e, content)
	case LangShell:
		extractShell(e, content)
	case LangMarkdown:
		extractMarkdown(e, content)
	}
	sort.SliceStable(e.syms, func(i, j int) bool {
		a, b := e.syms[i], e.syms[j]
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Column < b.Column
	})
	if bom {
		for i := 0; i < len(e.syms) && e.syms[i].Line == 1; i++ {
			e.syms[i].Column++
		}
	}
	return e.syms
}

// emitter converts byte offsets into line/UTF-16 column positions and makes
// owned copies of names so a symbol never pins a whole file in memory.
type emitter struct {
	src        []byte
	lineStarts []int
	syms       []Symbol
	interned   map[string]string
	colOff     int // previous byte offset and its UTF-16 units from line start
	colUnits   int
}

func newEmitter(src []byte) *emitter {
	starts := make([]int, 1, bytes.Count(src, nlBytes)+1)
	for i, c := range src {
		if c == '\n' {
			starts = append(starts, i+1)
		}
	}
	return &emitter{src: src, lineStarts: starts}
}

// line uses the same offsets for the source and its newline-preserving copy.
func (e *emitter) line(src []byte, i int) []byte {
	end := len(src)
	if i+1 < len(e.lineStarts) {
		end = e.lineStarts[i+1] - 1
	}
	return src[e.lineStarts[i]:end]
}

func (e *emitter) intern(s string) string {
	if s == "" {
		return ""
	}
	if v, ok := e.interned[s]; ok {
		return v
	}
	if e.interned == nil {
		e.interned = map[string]string{}
	}
	v := strings.Clone(s)
	e.interned[v] = v
	return v
}

// pos returns the 1-based line and UTF-16 column of a byte offset.
func (e *emitter) pos(off int) (int, int) {
	lo, hi := 0, len(e.lineStarts)
	for hi-lo > 1 {
		mid := (lo + hi) / 2
		if e.lineStarts[mid] <= off {
			lo = mid
		} else {
			hi = mid
		}
	}
	// Avoid rescanning the entire line for each field in generated code.
	start, units := e.lineStarts[lo], 0
	if start < e.colOff && e.colOff < off && utf8.RuneStart(e.src[e.colOff]) {
		start, units = e.colOff, e.colUnits
	}
	units += utf16Len(e.src[start:off])
	e.colOff, e.colUnits = off, units
	return lo + 1, units + 1
}

func (e *emitter) add(name string, kind Kind, container string, off int) {
	if name == "" || off < 0 || off > len(e.src) {
		return
	}
	line, col := e.pos(off)
	e.syms = append(e.syms, Symbol{
		Name:      strings.Clone(name),
		Kind:      kind,
		Container: e.intern(container),
		Line:      line,
		Column:    col,
	})
}

// utf16Len counts the UTF-16 code units of b.
func utf16Len(b []byte) int {
	n := 0
	for len(b) > 0 {
		if b[0] < utf8.RuneSelf {
			n++
			b = b[1:]
			continue
		}
		r, size := utf8.DecodeRune(b)
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
		b = b[size:]
	}
	return n
}

// byteOffsetOfColumn converts a 1-based UTF-16 column within line into a
// byte offset inside line. Columns past the end clamp to len(line).
func byteOffsetOfColumn(line []byte, column int) int {
	units := column - 1
	i := 0
	for i < len(line) && units > 0 {
		if line[i] < utf8.RuneSelf {
			i++
			units--
			continue
		}
		r, size := utf8.DecodeRune(line[i:])
		i += size
		if r >= 0x10000 {
			units -= 2
		} else {
			units--
		}
	}
	return i
}

// IsIdentifierStart reports whether r can start a name in cross-language
// navigation, including JavaScript's '$' and Unicode Other_ID_Start.
func IsIdentifierStart(r rune) bool {
	return r == '_' || r == '$' || unicode.IsLetter(r) || unicode.In(r, unicode.Nl, unicode.Other_ID_Start)
}

// IsIdentifierPart also accepts continuation characters such as middle dot
// and JavaScript's zero-width joiners.
func IsIdentifierPart(r rune) bool {
	if uint(r) < utf8.RuneSelf {
		return isIdentByte(byte(r))
	}
	return IsIdentifierStart(r) || unicode.In(r, unicode.Nd, unicode.Mn, unicode.Mc, unicode.Pc,
		unicode.Other_ID_Continue, unicode.Join_Control)
}

func isIdentByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9')
}

func isIdentStart(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}
