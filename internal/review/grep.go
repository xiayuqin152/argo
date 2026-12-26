package review

import (
	"bytes"
	"context"
	"strconv"
	"unicode/utf8"
)

// Grep limits (v1.9): at most 100 matches, 3 per file.
const (
	GrepMax     = 100
	GrepPerFile = 3
	grepText    = 300 // characters of a matching line kept
	grepQuery   = 200
)

// Match is one grep hit; Path is repo-relative, Line 1-based.
type Match struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

// GrepResult lists matches; Truncated is set when the limit cut it short.
type GrepResult struct {
	Ref       string  `json:"ref"`
	Matches   []Match `json:"matches"`
	Truncated bool    `json:"truncated"`
}

// Grep searches the version ref ("" = tracked files of the working tree)
// for q as a fixed, case-insensitive string, skipping binary files:
// git grep -I -n --fixed-strings -i -e <q> [<ref>] --.
func Grep(ctx context.Context, repo, ref, q string) (GrepResult, error) {
	res := GrepResult{Ref: ref, Matches: []Match{}}
	if q == "" || len(q) > grepQuery {
		return res, invalid("搜索词不能为空，且不超过 %d 字节", grepQuery)
	}
	args := []string{"grep", "-I", "-n", "-z", "--fixed-strings", "-i", "--max-count", strconv.Itoa(GrepPerFile), "-e", q}
	prefix := ""
	if ref != "" {
		sha, err := commitOfBranchOrRef(ctx, repo, ref)
		if err != nil {
			return res, err
		}
		args = append(args, sha)
		prefix = sha + ":"
	}
	args = append(args, "--")
	// With -z each hit is "<sha>:<path>\0<line>\0<text>\n".
	err := streamGit(ctx, repo, '\n', func(rec []byte) bool {
		parts := bytes.SplitN(rec, []byte{0}, 3)
		if len(parts) != 3 {
			return true
		}
		p := string(bytes.TrimPrefix(parts[0], []byte(prefix)))
		n, err := strconv.Atoi(string(parts[1]))
		if err != nil {
			return true
		}
		if len(res.Matches) == GrepMax {
			res.Truncated = true
			return false
		}
		res.Matches = append(res.Matches, Match{Path: p, Line: n, Text: clip(string(parts[2]), grepText)})
		return true
	}, args...)
	return res, err
}

// clip keeps at most n runes of s, never splitting a UTF-8 sequence.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	i := 0
	for k := range s {
		if i == n {
			return s[:k] + "…"
		}
		i++
	}
	return s
}
