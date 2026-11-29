package providers

import (
	"context"
	"crypto/sha1"
	"fmt"
	"strings"
	"testing"

	"loom/internal/gitx"
)

// The collision fixture comes from review t1116-194500-ba092d2c. All objects
// and refs are private; no task record or runtime metadata is created.
func TestTaskDiffSourceCommitIDResolution(t *testing.T) {
	repo := newGitRepo(t)
	base := gitFixture(t, repo, "rev-parse", "HEAD")
	tree := gitFixture(t, repo, "rev-parse", "HEAD^{tree}")
	type candidate struct{ hash, body string }
	seen := map[string]candidate{}
	var first, second candidate
	for i := 0; i <= 65536; i++ {
		body := fmt.Sprintf("tree %s\nparent %s\nauthor fixture <fixture@invalid> 1 +0000\ncommitter fixture <fixture@invalid> 1 +0000\n\nsource ambiguity %d\n", tree, base, i)
		hash := fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("commit %d\x00%s", len(body), body))))
		if previous, ok := seen[hash[:4]]; ok {
			first, second = previous, candidate{hash, body}
			break
		}
		seen[hash[:4]] = candidate{hash, body}
	}
	if first.hash == "" {
		t.Fatal("fixture failed to construct two abbreviated IDs")
	}
	for _, c := range []candidate{first, second} {
		out, err := gitx.Run(context.Background(), repo, []byte(c.body), "hash-object", "-t", "commit", "-w", "--stdin")
		if err != nil || strings.TrimSpace(string(out)) != c.hash {
			t.Fatalf("private fixture hash mismatch: %s %v", out, err)
		}
	}
	prefix := first.hash[:4]
	gitFixture(t, repo, "update-ref", "refs/heads/registered", first.hash)
	gitFixture(t, repo, "checkout", "-q", "registered")
	w := &TaskWorktree{Repo: repo, Branch: "registered", BaseCommit: base, Path: repo}
	if ids := strings.Fields(gitFixture(t, repo, "rev-parse", "--disambiguate="+prefix)); len(ids) != 2 {
		t.Fatalf("private fixture lost object ambiguity: %v", ids)
	}
	for _, c := range []candidate{first, second} {
		if id := gitFixture(t, repo, "rev-parse", "--disambiguate="+c.hash[:12]); id != c.hash {
			t.Fatalf("fixture needs a unique short ID: %q", id)
		}
	}
	if ids := gitFixture(t, repo, "rev-parse", "--disambiguate=deadbeef"); ids != "" {
		t.Fatalf("fixture needs an absent ID: %q", ids)
	}
	for _, tc := range []struct {
		name, id, ref, target, status, relation, hash string
	}{
		{name: "ambiguous without ref", id: prefix, status: "unknown", relation: "unknown"},
		{name: "ambiguous tag on registered branch", id: prefix, ref: "refs/tags/" + prefix, target: first.hash, status: "unknown", relation: "unknown"},
		{name: "ambiguous tag on other branch", id: prefix, ref: "refs/tags/" + prefix, target: second.hash, status: "unknown", relation: "unknown"},
		{name: "ambiguous branch ref", id: prefix, ref: "refs/heads/" + prefix, target: first.hash, status: "unknown", relation: "unknown"},
		{name: "full registered SHA", id: first.hash, status: "match", relation: "in_diff", hash: first.hash},
		{name: "full SHA ignores same named tag", id: first.hash, ref: "refs/tags/" + first.hash, target: second.hash, status: "match", relation: "in_diff", hash: first.hash},
		{name: "unique short SHA", id: first.hash[:12], status: "match", relation: "in_diff", hash: first.hash},
		{name: "unique short SHA ignores tag", id: first.hash[:12], ref: "refs/tags/" + first.hash[:12], target: second.hash, status: "match", relation: "in_diff", hash: first.hash},
		{name: "unique short SHA ignores branch", id: first.hash[:12], ref: "refs/heads/" + first.hash[:12], target: second.hash, status: "match", relation: "in_diff", hash: first.hash},
		{name: "full outside SHA", id: second.hash, status: "mismatch", relation: "outside_branch", hash: second.hash},
		{name: "unique outside SHA ignores tag", id: second.hash[:12], ref: "refs/tags/" + second.hash[:12], target: first.hash, status: "mismatch", relation: "outside_branch", hash: second.hash},
		{name: "ref without an object ID", id: "deadbeef", ref: "refs/tags/deadbeef", target: first.hash, status: "unknown", relation: "unknown"},
		{name: "noncommit object", id: tree, status: "unknown", relation: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ref != "" {
				gitFixture(t, repo, "update-ref", tc.ref, tc.target)
				t.Cleanup(func() { gitFixture(t, repo, "update-ref", "-d", tc.ref) })
			}
			s := InspectTaskDiffSource(context.Background(), w, &TaskReport{Commits: []string{tc.id}})
			c := s.ReportCommits[0]
			if s.Error != "" || s.Head != first.hash || s.BaseCommit != base || s.Status != tc.status || c.Relation != tc.relation || c.Hash != tc.hash {
				t.Errorf("commit ID resolution: want %s/%s hash=%q; got %s/%s hash=%q; source=%+v", tc.status, tc.relation, tc.hash, s.Status, c.Relation, c.Hash, s)
			}
		})
	}
}
