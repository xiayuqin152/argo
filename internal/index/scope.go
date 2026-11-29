package index

import (
	"bytes"
	"strings"
)

// braceTracker follows '{' / '}' nesting for the line-rule languages. A
// declaration that owns a body calls expect; the next '{' opens a scope
// carrying its name. Scopes with members=true (classes, interfaces, impls,
// messages, services ...) allow member declarations; any other scope
// (function bodies, object literals) hides its contents.
type braceTracker struct {
	stack   []bscope
	pending *bscope
	sep     string // container separator; "." when empty
}

type bscope struct {
	name    string
	kind    Kind
	members bool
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
	var parts []string
	for _, s := range b.stack {
		if s.members && s.name != "" {
			parts = append(parts, s.name)
		}
	}
	if b.sep == "" {
		return strings.Join(parts, ".")
	}
	return strings.Join(parts, b.sep)
}

func (b *braceTracker) expect(name string, kind Kind, members bool) {
	b.pending = &bscope{name: name, kind: kind, members: members}
}

// feed updates the nesting with the braces of one (blanked) line. A ';'
// before the next '{' cancels a pending scope ("interface Foo;" style
// forward declarations and Thrift/Java abstract methods).
func (b *braceTracker) feed(line []byte) {
	for _, c := range line {
		switch c {
		case '{':
			if b.pending != nil {
				b.stack = append(b.stack, *b.pending)
				b.pending = nil
			} else {
				b.stack = append(b.stack, bscope{})
			}
		case '}':
			if n := len(b.stack); n > 0 {
				b.stack = b.stack[:n-1]
			}
		case ';':
			b.pending = nil
		}
	}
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
