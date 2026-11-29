package gitx

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Operation is a git command stopped half way in a work tree: a rebase, merge,
// cherry-pick, revert or am waiting for the user to resolve, continue or
// abort. Step/Total are the rebase/am progress ("3/7"), 0 when git keeps none.
type Operation struct {
	Kind  string `json:"kind"` // rebase, merge, cherry-pick, revert, am
	Step  int    `json:"step,omitempty"`
	Total int    `json:"total,omitempty"`
}

// OperationKinds are the kinds Abort accepts.
var OperationKinds = []string{"rebase", "merge", "cherry-pick", "revert", "am"}

// ReadOperation reads the in-progress operation from a git directory (the
// worktree's own one for a linked worktree). Stat and two tiny reads, no git
// process. nil when nothing is in progress.
func ReadOperation(gitDir string) *Operation {
	exists := func(name string) bool {
		_, err := os.Lstat(filepath.Join(gitDir, name))
		return err == nil
	}
	num := func(name string) int {
		raw, err := os.ReadFile(filepath.Join(gitDir, name))
		if err != nil {
			return 0
		}
		n, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		return n
	}
	switch {
	case exists("rebase-merge"):
		return &Operation{Kind: "rebase", Step: num("rebase-merge/msgnum"), Total: num("rebase-merge/end")}
	case exists("rebase-apply"):
		kind := "rebase"
		if exists("rebase-apply/applying") {
			kind = "am"
		}
		return &Operation{Kind: kind, Step: num("rebase-apply/next"), Total: num("rebase-apply/last")}
	case exists("MERGE_HEAD"):
		return &Operation{Kind: "merge"}
	case exists("CHERRY_PICK_HEAD"):
		return &Operation{Kind: "cherry-pick"}
	case exists("REVERT_HEAD"):
		return &Operation{Kind: "revert"}
	}
	return nil
}

// OperationFiles are the git-directory entries ReadOperation looks at; their
// appearance or removal changes the answer (watchers and status caches).
var OperationFiles = []string{"rebase-merge", "rebase-apply", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD"}

// Label is the short Chinese name of the operation with its progress:
// 「rebase 中 3/7」, 「合并中」.
func (o Operation) Label() string {
	name := map[string]string{"rebase": "rebase 中", "merge": "合并中", "cherry-pick": "cherry-pick 中", "revert": "revert 中", "am": "git am 中"}[o.Kind]
	if name == "" {
		name = o.Kind + " 中"
	}
	if o.Step > 0 && o.Total > 0 {
		name += fmt.Sprintf(" %d/%d", o.Step, o.Total)
	}
	return name
}

// BusyReason names an in-progress operation or a held index lock: why a
// snapshot of this work tree must wait. The operation names where the user
// continues or aborts it.
func BusyReason(gitDir string) string {
	if _, err := os.Lstat(filepath.Join(gitDir, "index.lock")); err == nil {
		return "index.lock 存在，另一个 git 操作正在进行"
	}
	op := ReadOperation(gitDir)
	if op == nil {
		return ""
	}
	what := map[string]string{"rebase": "正在 rebase", "merge": "正在合并（MERGE_HEAD）", "cherry-pick": "正在 cherry-pick", "revert": "正在 revert", "am": "正在 git am"}[op.Kind]
	if op.Step > 0 && op.Total > 0 {
		what += fmt.Sprintf("（第 %d/%d 个提交）", op.Step, op.Total)
	}
	return what + "；在侧栏、窗格头或状态栏的「" + op.Label() + "」里继续或中止"
}
