package server

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"loom/internal/gitx"
	"loom/internal/review"
	"loom/internal/workspace"
)

// gitObjectsMax bounds one POST /api/git/objects request (FT80-01).
const gitObjectsMax = 60

var commitToken = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// gitCommit is one commit a token named. Base is what 「审阅这个提交」
// compares it against: its first parent, or the empty tree for a root commit.
type gitCommit struct {
	Token  string `json:"token"`
	Repo   string `json:"repo,omitempty"` // FT175-01: the checkout it was found in when dir is in none
	SHA    string `json:"sha"`
	Base   string `json:"base"`
	Title  string `json:"title"`
	Author string `json:"author"`
	Time   string `json:"time"`
}

type gitObjectsView struct {
	Top     string      `json:"top"` // "" when dir is in no git work tree
	Commits []gitCommit `json:"commits"`
}

// gitObjects (FT80-01) checks which hex tokens a terminal or an answer shows
// are commits of the repository at dir: one cat-file --batch-check for the
// tokens, one log for the found ones. Only existing commits are answered;
// a blob, a tree, an ambiguous prefix or nothing at all is left out.
// FT175-01: when dir is in no work tree (an Agent at a workspace root) and
// the request names the Agent's run, the repositories it worked in
// (review.TouchedRepos) are asked in turn, one per object store, each
// commit with the checkout it was found in.
func (s *Server) gitObjects(w http.ResponseWriter, r *http.Request) {
	var req struct {
		WS     string   `json:"ws"`
		Dir    string   `json:"dir"`
		Run    string   `json:"run"`
		Tokens []string `json:"tokens"`
	}
	if err := decodeStrict(r, 16<<10, &req); err != nil {
		fail(w, err)
		return
	}
	if len(req.Tokens) > gitObjectsMax {
		fail(w, invalid("一次最多核对 %d 个提交号", gitObjectsMax))
		return
	}
	for _, t := range req.Tokens {
		if !commitToken.MatchString(t) {
			fail(w, invalid("%q 不是 7–40 位小写十六进制提交号", t))
			return
		}
	}
	ws, err := s.workspaceOf(req.WS)
	if err != nil {
		fail(w, err)
		return
	}
	res, err := ws.Resolve(req.Dir)
	if err != nil {
		fail(w, err)
		return
	}
	view := gitObjectsView{Commits: []gitCommit{}}
	top, err := gitx.TopLevel(r.Context(), res.Real)
	if errors.Is(err, gitx.ErrNotWorkTree) {
		if req.Run != "" && runID.MatchString(req.Run) && len(req.Tokens) > 0 {
			view.Commits = s.runCommitObjects(r.Context(), ws, req.Run, req.Tokens)
		}
		writeJSON(w, http.StatusOK, view)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	view.Top = top
	if len(req.Tokens) == 0 {
		writeJSON(w, http.StatusOK, view)
		return
	}
	commits, err := lookupCommits(r.Context(), top, req.Tokens)
	if err != nil {
		fail(w, err)
		return
	}
	view.Commits = commits
	writeJSON(w, http.StatusOK, view)
}

var runID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// runCommitObjects looks tokens up in the repositories run worked in; a
// token found in one is not asked again. Errors leave tokens unanswered.
func (s *Server) runCommitObjects(ctx context.Context, ws workspace.Workspace, run string, tokens []string) []gitCommit {
	out := []gitCommit{}
	repos, err := review.TouchedRepos(ctx, ws, run)
	if err != nil {
		return out
	}
	left := tokens
	seen := map[string]bool{}
	for _, repo := range repos {
		if len(left) == 0 {
			break
		}
		if repo.Common != "" && seen[repo.Common] {
			continue // a worktree of a store already asked
		}
		seen[repo.Common] = true
		found, err := lookupCommits(ctx, repo.Repo, left)
		if err != nil {
			continue
		}
		done := map[string]bool{}
		for _, c := range found {
			c.Repo = repo.Repo
			out = append(out, c)
			done[c.Token] = true
		}
		var rest []string
		for _, t := range left {
			if !done[t] {
				rest = append(rest, t)
			}
		}
		left = rest
	}
	return out
}

// lookupCommits answers the tokens that are commits of the repository at top.
func lookupCommits(ctx context.Context, top string, tokens []string) ([]gitCommit, error) {
	commits := []gitCommit{}
	// One line per token, in order: "<sha> commit", "<token> missing" or
	// "<token> ambiguous".
	out, err := gitx.Run(ctx, top, []byte(strings.Join(tokens, "\n")+"\n"), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	tokenOf := map[string][]string{}
	var shas []string
	for i, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		f := strings.Fields(line)
		if i >= len(tokens) || len(f) != 2 || f[1] != "commit" {
			continue
		}
		if tokenOf[f[0]] == nil {
			shas = append(shas, f[0])
		}
		tokenOf[f[0]] = append(tokenOf[f[0]], tokens[i])
	}
	if len(shas) == 0 {
		return commits, nil
	}
	// %x1f between fields, NUL between commits; a subject is one line.
	args := append([]string{"-c", "log.showSignature=false", "log", "--no-walk=unsorted", "-z", "--format=%H%x1f%P%x1f%an%x1f%aI%x1f%s", "--end-of-options"}, shas...)
	out, err = gitx.Run(ctx, top, nil, args...)
	if err != nil {
		return nil, err
	}
	emptyTree := ""
	for _, rec := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		f := strings.Split(strings.TrimPrefix(rec, "\n"), "\x1f")
		if len(f) != 5 {
			continue
		}
		base, _, _ := strings.Cut(f[1], " ")
		if base == "" {
			if emptyTree == "" {
				// The empty tree of this repository's hash (SHA-1 or SHA-256).
				b, err := gitx.Run(ctx, top, []byte{}, "hash-object", "-t", "tree", "--stdin")
				if err != nil {
					return nil, err
				}
				emptyTree = strings.TrimSpace(string(b))
			}
			base = emptyTree
		}
		for _, t := range tokenOf[f[0]] {
			commits = append(commits, gitCommit{Token: t, SHA: f[0], Base: base, Author: f[2], Time: f[3], Title: f[4]})
		}
	}
	return commits, nil
}
