package gitx

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// FT30-01: each operation git leaves in its directory, with rebase/am
// progress. The real-git shape of rebase-merge is checked end to end in
// internal/server TestGitStatusAndAbortOfAStoppedRebase.
func TestReadOperation(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string // "" content: a directory
		want  *Operation
		busy  string
	}{
		{"none", nil, nil, ""},
		{"rebase -m", map[string]string{"rebase-merge": "", "rebase-merge/msgnum": "3\n", "rebase-merge/end": "7\n"}, &Operation{Kind: "rebase", Step: 3, Total: 7}, "正在 rebase（第 3/7 个提交）；在侧栏、窗格头或状态栏的「rebase 中 3/7」里继续或中止"},
		{"rebase without progress", map[string]string{"rebase-merge": ""}, &Operation{Kind: "rebase"}, "「rebase 中」"},
		{"rebase --apply", map[string]string{"rebase-apply": "", "rebase-apply/next": "2", "rebase-apply/last": "5"}, &Operation{Kind: "rebase", Step: 2, Total: 5}, "rebase 中 2/5"},
		{"am", map[string]string{"rebase-apply": "", "rebase-apply/applying": "x", "rebase-apply/next": "1", "rebase-apply/last": "1"}, &Operation{Kind: "am", Step: 1, Total: 1}, "正在 git am"},
		{"merge", map[string]string{"MERGE_HEAD": "x"}, &Operation{Kind: "merge"}, "正在合并（MERGE_HEAD）；在侧栏、窗格头或状态栏的「合并中」"},
		{"cherry-pick", map[string]string{"CHERRY_PICK_HEAD": "x"}, &Operation{Kind: "cherry-pick"}, "正在 cherry-pick"},
		{"revert", map[string]string{"REVERT_HEAD": "x"}, &Operation{Kind: "revert"}, "正在 revert"},
		{"index.lock wins the reason", map[string]string{"MERGE_HEAD": "x", "index.lock": "x"}, &Operation{Kind: "merge"}, "index.lock 存在"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range slices.Sorted(maps.Keys(c.files)) { // a directory before its files
				content := c.files[name]
				p := filepath.Join(dir, name)
				var err error
				if content == "" {
					err = os.MkdirAll(p, 0755)
				} else {
					err = os.WriteFile(p, []byte(content), 0644)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			got := ReadOperation(dir)
			if (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
				t.Fatalf("ReadOperation = %+v, want %+v", got, c.want)
			}
			if busy := BusyReason(dir); c.busy == "" && busy != "" || !strings.Contains(busy, c.busy) {
				t.Fatalf("BusyReason = %q, want it to contain %q", busy, c.busy)
			}
		})
	}
}
