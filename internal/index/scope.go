package index

import "bytes"

// RE2's \w is ASCII-only. Include Unicode letters, marks, digits and the
// Other_ID_Start/Continue characters used by Python, Rust and JavaScript.
const (
	idStartChars = `_\pL\p{Nl}\x{1885}\x{1886}\x{2118}\x{212E}`
	idPartChars  = idStartChars + `\p{Nd}\p{Mn}\p{Mc}\p{Pc}\x{B7}\x{387}\x{1369}-\x{1371}\x{19DA}`
	unicodeID    = `[` + idStartChars + `][` + idPartChars + `]*`
	// Don't emit a valid prefix of a malformed name.
	declEnd = `(?:$|[\s(\[<{:,;=])`
)

// braceTracker follows '{' / '}' nesting for the line-rule languages. A
// declaration that owns a body calls expect; the next '{' opens a scope
// carrying its name. Scopes with members=true (classes, interfaces, impls,
// messages, services ...) allow member declarations; any other scope
// (function bodies, object literals) hides its contents.
type braceTracker struct {
	stack      []bscope
	pending    bscope
	hasPending bool
	sep        string // container separator; "." when empty
}

type bscope struct {
	name    string
	kind    Kind
	members bool
	cont    string
}

func (b *braceTracker) top() *bscope {
	if n := len(b.stack); n > 0 {
		return &b.stack[n-1]
	}
	return nil
}

// canDeclare reports whether a declaration at the current position is
// visible: at top level or directly inside a member scope.
func (b *braceTracker) canDeclare() bool {
	t := b.top()
	return t == nil || t.members
}

// topKind returns the kind of the innermost scope, or KindUnknown at top
// level.
func (b *braceTracker) topKind() Kind {
	if t := b.top(); t != nil {
		return t.kind
	}
	return KindUnknown
}

func (b *braceTracker) container() string {
	if n := len(b.stack); n > 0 {
		return b.stack[n-1].cont
	}
	return ""
}

func (b *braceTracker) expect(name string, kind Kind, members bool) {
	b.pending = bscope{name: name, kind: kind, members: members}
	b.hasPending = true
}

// feed updates the nesting with the braces of one (blanked) line. A ';'
// before the next '{' cancels a pending scope ("interface Foo;" style
// forward declarations and Thrift/Java abstract methods).
func (b *braceTracker) feed(line []byte) {
	for _, c := range line {
		switch c {
		case '{':
			var sc bscope
			if b.hasPending {
				sc = b.pending
				b.hasPending = false
			}
			parent := b.container()
			if sc.members && sc.name != "" {
				if parent == "" {
					sc.cont = sc.name
				} else {
					sep := b.sep
					if sep == "" {
						sep = "."
					}
					sc.cont = parent + sep + sc.name
				}
			} else {
				sc.cont = parent
			}
			b.stack = append(b.stack, sc)
		case '}':
			if n := len(b.stack); n > 0 {
				b.stack = b.stack[:n-1]
			}
		case ';':
			b.hasPending = false
		}
	}
}

// isRE2Space reports whether c matches RE2's \s ([\t\n\f\r ]).
func isRE2Space(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f'
}

// hasRE2Word reports whether s begins with word followed by at least one RE2
// whitespace byte (\s).
func hasRE2Word(s []byte, word string) bool {
	n := len(word)
	if len(s) <= n || !isRE2Space(s[n]) {
		return false
	}
	for i := 0; i < n; i++ {
		if s[i] != word[i] {
			return false
		}
	}
	return true
}

// skipRE2Word strips a leading word followed by one or more RE2 whitespace
// bytes (\s+), returning the remainder and whether the prefix matched.
func skipRE2Word(s []byte, word string) ([]byte, bool) {
	if !hasRE2Word(s, word) {
		return s, false
	}
	i := len(word) + 1
	for i < len(s) && isRE2Space(s[i]) {
		i++
	}
	return s[i:], true
}

// trimIndent returns the line without leading blanks and the number of
// bytes removed.
func trimIndent(l []byte) ([]byte, int) {
	t := bytes.TrimLeft(l, " \t")
	return t, len(l) - len(t)
}

// skipAngles returns the index after the '>' matching the '<' at s[i].
func skipAngles(s []byte, i int) int {
	depth := 0
	for ; i < len(s); i++ {
		switch s[i] {
		case '<':
			depth++
		case '>':
			if i > 0 && (s[i-1] == '=' || s[i-1] == '-') {
				continue // arrow in a function type
			}
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return i
}

// identAt returns the identifier starting at s[i] (after blanks) and its
// start index.
func identAt(s []byte, i int) (string, int) {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	j := i
	for j < len(s) && isIdentByte(s[j]) {
		j++
	}
	if j == i || !isIdentStart(s[i]) {
		return "", i
	}
	return string(s[i:j]), i
}
