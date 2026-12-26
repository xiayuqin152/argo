package index

import (
	"bytes"
	"unicode/utf8"
)

// syntax describes the comment and string-literal lexemes of a language so
// that blank can hide them before the line rules run. Hiding them removes
// false positives such as "class Foo" inside a comment or a string.
type syntax struct {
	lineComments []string // e.g. "//", "#", "--"
	blockOpen    string   // e.g. "/*"
	blockClose   string   // e.g. "*/"
	nestedBlock  bool     // block comments nest (Rust, Kotlin)
	quotes       string   // single-line string delimiters, e.g. `"'`
	multiline    bool     // quoted strings may span lines (shell)
	javascript   bool     // template literals and JSX text
	triple       bool     // """...""" and '''...''' (Python, Kotlin, Java)
	cppRaw       bool     // R"delim(...)delim"
	rustRaw      bool     // r"..." r#"..."#
	charLiteral  bool     // ' starts a literal only as 'x' or '\x' (Rust lifetimes, C++ digit separators)
	hashWord     bool     // "#" starts a comment only at the start of a word (shell)
	interest     [256]bool
}

func initSyntax(sy syntax) syntax {
	for _, lc := range sy.lineComments {
		if len(lc) > 0 {
			sy.interest[lc[0]] = true
		}
	}
	if len(sy.blockOpen) > 0 {
		sy.interest[sy.blockOpen[0]] = true
	}
	for i := 0; i < len(sy.quotes); i++ {
		sy.interest[sy.quotes[i]] = true
	}
	if sy.triple {
		sy.interest['"'] = true
		sy.interest['\''] = true
	}
	if sy.cppRaw {
		sy.interest['"'] = true
	}
	if sy.rustRaw {
		sy.interest['r'] = true
	}
	if sy.javascript {
		sy.interest['`'] = true
	}
	return sy
}

var (
	cSyntax      = initSyntax(syntax{lineComments: []string{"//"}, blockOpen: "/*", blockClose: "*/", quotes: `"'`, cppRaw: true, charLiteral: true})
	jsSyntax     = initSyntax(syntax{lineComments: []string{"//"}, blockOpen: "/*", blockClose: "*/", quotes: `"'`, javascript: true})
	javaSyntax   = initSyntax(syntax{lineComments: []string{"//"}, blockOpen: "/*", blockClose: "*/", quotes: `"'`, triple: true, charLiteral: true})
	kotlinSyntax = initSyntax(syntax{lineComments: []string{"//"}, blockOpen: "/*", blockClose: "*/", nestedBlock: true, quotes: `"'`, triple: true, charLiteral: true})
	rustSyntax   = initSyntax(syntax{lineComments: []string{"//"}, blockOpen: "/*", blockClose: "*/", nestedBlock: true, quotes: `"'`, rustRaw: true, charLiteral: true})
	pySyntax     = initSyntax(syntax{lineComments: []string{"#"}, quotes: `"'`, triple: true})
	thriftSyntax = initSyntax(syntax{lineComments: []string{"//", "#"}, blockOpen: "/*", blockClose: "*/", quotes: `"'`})
	protoSyntax  = initSyntax(syntax{lineComments: []string{"//"}, blockOpen: "/*", blockClose: "*/", quotes: `"'`})
	shSyntax     = initSyntax(syntax{lineComments: []string{"#"}, quotes: `"'`, multiline: true, hashWord: true})
)

// blank returns a copy of src in which comment text and the contents of
// string literals are replaced by spaces. Newlines and the delimiting quote
// characters are kept, so byte offsets and line numbers are unchanged.
func blank(src []byte, sy syntax) []byte {
	out := make([]byte, len(src))
	copy(out, src)
	n := len(src)
	fill := func(from, to int) {
		for k := from; k < to && k < n; k++ {
			if out[k] != '\n' {
				out[k] = ' '
			}
		}
	}
	has := func(i int, s string) bool {
		return s != "" && i+len(s) <= n && string(src[i:i+len(s)]) == s
	}
	i := 0
	for i < n {
		for i < n && !sy.interest[src[i]] {
			i++
		}
		if i >= n {
			break
		}
		c := src[i]
		// Line comments.
		matched := false
		for _, lc := range sy.lineComments {
			if !has(i, lc) {
				continue
			}
			if sy.hashWord && lc == "#" && i > 0 && src[i-1] != ' ' && src[i-1] != '\t' && src[i-1] != '\n' && src[i-1] != ';' {
				continue
			}
			j := i
			for j < n && src[j] != '\n' {
				j++
			}
			fill(i, j)
			i = j
			matched = true
			break
		}
		if matched {
			continue
		}
		// Block comments.
		if has(i, sy.blockOpen) {
			depth := 0
			j := i
			for j < n {
				if has(j, sy.blockOpen) && (depth == 0 || sy.nestedBlock) {
					depth++
					j += len(sy.blockOpen)
					continue
				}
				if has(j, sy.blockClose) {
					depth--
					j += len(sy.blockClose)
					if depth == 0 {
						break
					}
					continue
				}
				j++
			}
			fill(i, j)
			i = j
			continue
		}
		// Triple-quoted strings.
		if sy.triple && (has(i, `"""`) || has(i, `'''`)) {
			q := string(src[i : i+3])
			j := i + 3
			for j < n && !has(j, q) {
				if src[j] == '\\' {
					j++
				}
				j++
			}
			fill(i+3, j)
			i = j + 3
			continue
		}
		// C++ raw strings: R"delim( ... )delim".
		if sy.cppRaw && c == '"' && i > 0 && src[i-1] == 'R' && (i < 2 || !isIdentByte(src[i-2]) || src[i-2] == '8' || src[i-2] == 'u' || src[i-2] == 'U' || src[i-2] == 'L') {
			j := i + 1
			for j < n && j-i <= 17 && src[j] != '(' && src[j] != '"' && src[j] != '\n' {
				j++
			}
			if j < n && src[j] == '(' {
				end := ")" + string(src[i+1:j]) + `"`
				k := j + 1
				for k < n && !has(k, end) {
					k++
				}
				fill(i+1, k+len(end)-1)
				i = k + len(end)
				continue
			}
		}
		// Rust raw strings: r"..." r#"..."#.
		if sy.rustRaw && c == 'r' && (i == 0 || !isIdentByte(src[i-1])) {
			j := i + 1
			for j < n && src[j] == '#' {
				j++
			}
			if j < n && src[j] == '"' {
				end := `"` + string(src[i+1:j])
				k := j + 1
				for k < n && !has(k, end) {
					k++
				}
				fill(j+1, k)
				i = k + len(end)
				continue
			}
		}
		if sy.javascript && c == '`' {
			j := i + 1
			for j < n && src[j] != '`' {
				if src[j] == '\\' {
					j++
				}
				j++
			}
			fill(i+1, j)
			i = j + 1
			continue
		}
		if c < 0x80 && containsByte(sy.quotes, c) {
			if c == '\'' && sy.javascript && jsApostrophe(src, i) {
				i++
				continue
			}
			if c == '\'' && sy.charLiteral {
				// 'x', '\n', '\u{1F600}', but not 'a lifetimes or 1'000 separators.
				if i > 0 && isIdentByte(src[i-1]) {
					i++
					continue
				}
				j := i + 1
				if j < n && src[j] == '\\' {
					j += 2
					for j < n && j-i < 12 && src[j] != '\'' && src[j] != '\n' {
						j++
					}
				} else if j < n {
					_, size := decodeRuneAt(src, j)
					j += size
				}
				if j < n && src[j] == '\'' {
					fill(i+1, j)
					i = j + 1
					continue
				}
				i++
				continue
			}
			j := i + 1
			for j < n && src[j] != c && (sy.multiline || src[j] != '\n') {
				// Shell single quotes have no escapes.
				if src[j] == '\\' && !(sy.multiline && c == '\'') {
					j++
				}
				j++
			}
			fill(i+1, j)
			if j < n && src[j] == c {
				j++
			}
			i = j
			continue
		}
		i++
	}
	return out
}

func containsByte(s string, c byte) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			return true
		}
	}
	return false
}

func decodeRuneAt(b []byte, i int) (rune, int) {
	if b[i] < 0x80 {
		return rune(b[i]), 1
	}
	r, size := utf8.DecodeRune(b[i:])
	return r, size
}

var nlBytes = []byte{'\n'}

// lines splits b into lines without the trailing newline and returns the
// byte offset of each line start.
func lines(b []byte) ([][]byte, []int) {
	n := bytes.Count(b, nlBytes) + 1
	ls := make([][]byte, 0, n)
	starts := make([]int, 0, n)
	start := 0
	for {
		idx := bytes.IndexByte(b[start:], '\n')
		if idx < 0 {
			ls = append(ls, b[start:])
			starts = append(starts, start)
			return ls, starts
		}
		ls = append(ls, b[start:start+idx])
		starts = append(starts, start)
		start += idx + 1
	}
}
