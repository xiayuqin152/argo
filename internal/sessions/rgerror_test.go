package sessions

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/apierr"
)

// ERR-余 / audit S46: a ripgrep failure is a Chinese summary with rg's own
// stderr as the detail (it used to be 「ripgrep 搜索失败：exit status 2」 and
// the stderr was dropped).
func TestRGFailureKeepsItsStderrAsDetail(t *testing.T) {
	ix, home, _ := newIndex(t)
	writeClaudeSession(t, home, "5f0c6a7e-0000-4000-8000-000000000001", claudeJSONL(t, claudeRecord("user", "needle", "2026-10-31T13:00:00Z")))
	rg := filepath.Join(t.TempDir(), "rg")
	script := "#!/bin/sh\ncase \" $* \" in *' --json '*) ;; *) echo \"fake rg: called without --json: $*\" >&2; exit 99;; esac\n" +
		"echo 'rg: /x/a.jsonl: Input/output error (os error 5)' >&2\nexit 2\n"
	if err := os.WriteFile(rg, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := ix.Search(context.Background(), SearchOptions{Query: "needle", RG: rg})
	b := apierr.BodyOf(fmt.Errorf("正文搜索失败：%w", err))
	if err == nil || b.Error != "正文搜索失败：ripgrep 搜索失败（退出码 2）" || b.Code != "rg_failed" || b.Detail != "ripgrep 搜索失败：rg: /x/a.jsonl: Input/output error (os error 5)" {
		t.Fatalf("%v → %+v", err, b)
	}
}

// The real rg's failure shape: exit 2 and a stderr line, read by the same
// runner the search uses.
func TestRealRGFailureShape(t *testing.T) {
	rg := searchRG(t)
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable files")
	}
	f := filepath.Join(t.TempDir(), "locked.jsonl")
	if err := os.WriteFile(f, []byte("needle\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	_, matches, waitErr, stderr, err := runRGBatch(context.Background(), rg, []string{"--json", "needle", f}, func(string) bool { return true }, func(rgEvent) {})
	if err != nil || !rgFailed(waitErr, matches) {
		t.Fatalf("rg on an unreadable file: %v %v", waitErr, err)
	}
	e := &rgError{err: waitErr, stderr: strings.TrimSpace(stderr)}
	if e.Summary() != "ripgrep 搜索失败（退出码 2）" || !strings.Contains(e.Error(), "Permission denied") {
		t.Fatalf("summary %q, error %q", e.Summary(), e.Error())
	}
}
