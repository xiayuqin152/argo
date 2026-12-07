package gitx

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseConfigUpstreamsAndUpstreamRefPath(t *testing.T) {
	raw := []byte(`
# comment
; semicolon comment
[core]
	repositoryformatversion = 0
[branch "main"]
	remote = origin
	merge = refs/heads/main
[branch "feat/a/b"]
	remote = upstream
	merge = refs/heads/release/v1
[branch "local-track"]
	remote = .
	merge = refs/heads/main
[branch "cleared"]
	remote = origin
	merge = refs/heads/cleared
[branch "cleared"]
	remote =
[branch "split"]
	remote = origin
[branch "split"]
	merge = refs/heads/dev
`)
	got := ParseConfigUpstreams(raw)
	want := map[string]string{
		"main":        "refs/remotes/origin/main",
		"feat/a/b":    "refs/remotes/upstream/release/v1",
		"local-track": "refs/heads/main",
		"split":       "refs/remotes/origin/dev",
	}
	if len(got) != len(want) {
		t.Fatalf("ParseConfigUpstreams = %v, want %v", got, want)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("ParseConfigUpstreams[%q] = %q, want %q", k, got[k], w)
		}
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if p := UpstreamRefPath(dir, "refs/heads/feat/a/b"); p != "refs/remotes/upstream/release/v1" {
		t.Fatalf("UpstreamRefPath = %q", p)
	}
	if p := UpstreamRefPath(dir, "refs/heads/local-track"); p != "refs/heads/main" {
		t.Fatalf("UpstreamRefPath local = %q", p)
	}
	if p := UpstreamRefPath(dir, "refs/tags/v1"); p != "" {
		t.Fatalf("UpstreamRefPath tag = %q, want empty", p)
	}
	if p := UpstreamRefPath(filepath.Join(dir, "missing"), "refs/heads/main"); p != "" {
		t.Fatalf("UpstreamRefPath missing = %q, want empty", p)
	}
}
