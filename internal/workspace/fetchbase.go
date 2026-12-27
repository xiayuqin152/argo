package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"loom/internal/configfile"
	"loom/internal/gitx"
	"loom/internal/paths"
)

// LocalMainFastForwardKey is config.json's switch for the optional safe
// fast-forward of the matching local default branch when a task worktree is
// created. Absent or false: off.
const LocalMainFastForwardKey = "git.fastForwardLocalMain"

// localMainFastForwardDefault is deliberately off: a fast-forward moves the
// user's branch and working tree, which must never happen as a surprise of
// creating a workspace or a task. The user turns it on in Settings.
const localMainFastForwardDefault = false

// DefaultLocalMainFastForward is the value before the user changes it.
func DefaultLocalMainFastForward() bool { return localMainFastForwardDefault }

// LocalMainFastForwardEnabled reads the switch. An unreadable or malformed
// config.json is an error, not a silent "off"; callers report it as the
// reason the branch was not fast-forwarded.
func LocalMainFastForwardEnabled() (bool, error) {
	cfg, _, err := configfile.Read()
	if err != nil {
		return false, err
	}
	raw, ok := cfg[LocalMainFastForwardKey]
	if !ok || string(raw) == "null" {
		return false, nil
	}
	var on bool
	if err := json.Unmarshal(raw, &on); err != nil {
		return false, fmt.Errorf("config.json 里的 %q 必须是 true 或 false", LocalMainFastForwardKey)
	}
	return on, nil
}

// SetLocalMainFastForward writes the switch through config.json's one
// read-modify-write path.
func SetLocalMainFastForward(on bool) error {
	return configfile.Update(func(cfg map[string]json.RawMessage) error {
		raw, err := json.Marshal(on)
		if err != nil {
			return err
		}
		if old, ok := cfg[LocalMainFastForwardKey]; ok && string(old) == string(raw) {
			return configfile.ErrNoChange
		}
		cfg[LocalMainFastForwardKey] = raw
		return nil
	})
}

// FastForward is the outcome of the optional safe fast-forward of a
// repository's local default branch, done right after a task's creation
// fetched origin's default branch. Updated reports whether the branch moved;
// Reason why it did not; Text is the one line the page and the CLI show.
type FastForward struct {
	Updated bool   `json:"updated"`
	Branch  string `json:"branch,omitempty"`
	From    string `json:"from,omitempty"`
	To      string `json:"to,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Text    string `json:"text"`
}

// WritersIn lists live writers (Agent terminals, running tasks) that started
// in or now are inside path; nil means no source is known. cmd/loomd wires it
// to ptyd's terminals and the running tasks, the same evidence task worktree
// removal uses. An error means the check cannot be made, so the caller skips.
var WritersIn func(path string) ([]string, error)

// FetchTimeout bounds one repository's remote round trips (default branch
// lookup and fetch) before a task worktree is created.
var FetchTimeout = 15 * time.Second

// ErrFetch marks a remote that could not be read; the message carries git's
// own output so credential and proxy problems are reported as git saw them.
var ErrFetch = errors.New("获取远端失败")

// RemoteBase is the base a new task worktree of one repository starts from.
type RemoteBase struct {
	Root     string `json:"root"`
	Base     string `json:"base"`               // origin/<default branch>; the local branch without origin; the task branch when it exists
	Commit   string `json:"commit,omitempty"`   // what Base names after the fetch
	Fetched  bool   `json:"fetched"`            // Base was just fetched from origin
	Existing bool   `json:"existing,omitempty"` // the task branch exists and is checked out as it is
	NoRemote bool   `json:"noRemote,omitempty"` // the repository has no origin remote
	Local    string `json:"local"`              // the repository's current branch, the fallback the user may choose
	// FastForward is the optional safe fast-forward of the local default
	// branch that matched the fetched one; nil when the switch is off, no
	// fetch happened, or the repository has no origin (WF-FF).
	FastForward *FastForward `json:"fastForward,omitempty"`
}

// FetchError is ErrFetch with the local branch the user may continue from.
type FetchError struct {
	Local string
	Msg   string
}

func (e *FetchError) Error() string { return e.Msg }
func (e *FetchError) Unwrap() error { return ErrFetch }

// FetchRemoteBase fetches only the default branch of origin into its
// remote-tracking ref and returns it as the base of a new task branch. Git
// runs with the user's own configuration (credentials, proxy, ssh); nothing
// is written to it. A task branch that already exists needs no base and is
// not fetched; a repository without origin keeps its current branch.
func FetchRemoteBase(ctx context.Context, root, branch string) (RemoteBase, error) {
	if !isTopLevel(root) {
		return RemoteBase{}, fmt.Errorf("%w：%s 不是 git 仓库的顶层目录", ErrInvalid, root)
	}
	if branch != "" && !gitx.ValidBranch(branch) {
		return RemoteBase{}, fmt.Errorf("%w：分支名不合法 %q", ErrInvalid, branch)
	}
	rb := RemoteBase{Root: root, Local: currentBranch(root)}
	if branch != "" && gitx.BranchExists(root, branch) {
		rb.Base, rb.Existing = branch, true
		return rb, nil
	}
	remotes, err := gitx.Run(ctx, root, nil, "remote")
	if err != nil {
		return RemoteBase{}, err
	}
	if !hasLine(string(remotes), "origin") {
		rb.Base, rb.NoRemote = rb.Local, true
		return rb, nil
	}
	ctx, cancel := context.WithTimeout(ctx, FetchTimeout)
	defer cancel()
	failed := func(what string, err error) error {
		msg := err.Error()
		var ge *gitx.Error
		if errors.As(err, &ge) && ge.Stderr != "" {
			msg = ge.Stderr
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			msg = fmt.Sprintf("超过 %d 秒没有完成，已停止。%s", int(FetchTimeout.Round(time.Second)/time.Second), msg)
		}
		return &FetchError{Local: rb.Local, Msg: fmt.Sprintf("%s失败：%s", what, strings.TrimSpace(msg))}
	}
	name, err := originDefault(ctx, root)
	if err != nil {
		return RemoteBase{}, failed("读取 origin 的默认分支", err)
	}
	refspec := "+refs/heads/" + name + ":refs/remotes/origin/" + name
	if _, err := gitx.Run(ctx, root, nil, "fetch", "--no-tags", "origin", refspec); err != nil {
		return RemoteBase{}, failed("git fetch origin "+name+" ", err)
	}
	rb.Base, rb.Fetched = "origin/"+name, true
	if rb.Commit, err = revCommit(root, "refs/remotes/"+rb.Base); err != nil {
		return RemoteBase{}, fmt.Errorf("%w：fetch 后仓库 %s 里没有 %s", ErrFetch, root, rb.Base)
	}
	rb.FastForward = fastForwardWithSwitch(ctx, root, rb.Base)
	return rb, nil
}

// SyncLocalDefault fetches origin's default branch and safely fast-forwards
// the matching local branch when the switch is on (WF-FF). Creation paths
// that do their own fetch (the page's task-base) get the same result from
// FetchRemoteBase; this one is for the CLI task worktree, which had no fetch
// before it planned its base. Anything unsafe is a skip reason, never an
// error: the worktree is still created.
func SyncLocalDefault(ctx context.Context, root string) *FastForward {
	on, err := LocalMainFastForwardEnabled()
	if err != nil {
		return ffSkip("", "读取「创建时安全快进本地默认分支」设置失败："+oneLine(err.Error())+"，未快进")
	}
	if !on {
		return nil
	}
	if !isTopLevel(root) {
		return nil
	}
	rb, err := FetchRemoteBase(ctx, root, "")
	if err != nil {
		return ffSkip("", oneLine(err.Error())+"，未快进")
	}
	return rb.FastForward
}

// fastForwardWithSwitch reads the switch and runs the safe fast-forward.
func fastForwardWithSwitch(ctx context.Context, root, remoteRef string) *FastForward {
	on, err := LocalMainFastForwardEnabled()
	if err != nil {
		return ffSkip("", "读取「创建时安全快进本地默认分支」设置失败："+oneLine(err.Error())+"，未快进")
	}
	if !on {
		return nil
	}
	return fastForwardLocal(ctx, root, remoteRef)
}

// fastForwardLocal moves refs/heads/<branch> forward to the fetched
// remote-tracking ref only when that cannot lose or disturb the user's work:
// no local commits, one checkout, no operation in progress, a clean main
// checkout with no live writer, and no ignored local file the merge would
// replace. Every refusal is a skip with its reason; nil is never returned here.
func fastForwardLocal(ctx context.Context, root, remoteRef string) *FastForward {
	_, branch, ok := strings.Cut(remoteRef, "/")
	if !ok || !gitx.ValidBranch(branch) {
		return ffSkip(branch, fmt.Sprintf("无法识别的基线 %q，未快进", remoteRef))
	}
	if !gitx.BranchExists(root, branch) {
		return ffSkip(branch, fmt.Sprintf("本地没有 %s 分支，未快进", branch))
	}
	fullRemoteRef := "refs/remotes/" + remoteRef
	want, err := revCommit(root, fullRemoteRef)
	if err != nil {
		return ffSkip(branch, fmt.Sprintf("没有 %s，未快进", remoteRef))
	}
	old, err := revCommit(root, "refs/heads/"+branch)
	if err != nil {
		return ffSkip(branch, fmt.Sprintf("读取本地 %s 失败，未快进", branch))
	}
	if old == want {
		return ffSkip(branch, fmt.Sprintf("本地 %s 已是最新", branch))
	}
	// Local commits the remote does not have: never move the branch.
	if _, err := gitx.Run(ctx, root, nil, "merge-base", "--is-ancestor", want, old); err == nil {
		ahead := "?"
		if out, err := gitx.Run(ctx, root, nil, "rev-list", "--count", want+".."+old); err == nil {
			ahead = strings.TrimSpace(string(out))
		}
		return ffSkip(branch, fmt.Sprintf("本地 %s 有 %s 个未推送提交，未快进", branch, ahead))
	}
	// Anything else that is not a pure fast-forward is a divergence.
	if _, err := gitx.Run(ctx, root, nil, "merge-base", "--is-ancestor", old, want); err != nil {
		return ffSkip(branch, fmt.Sprintf("本地 %s 与 %s 已分叉，未快进", branch, remoteRef))
	}
	trees, err := listWorktrees(ctx, root)
	if err != nil || len(trees) == 0 {
		return ffSkip(branch, "读取主检出失败，未快进")
	}
	main := trees[0]
	var holders []string
	for _, t := range trees {
		if t.Branch == "refs/heads/"+branch {
			holders = append(holders, t.Path)
		}
	}
	if len(holders) > 1 {
		return ffSkip(branch, fmt.Sprintf("本地 %s 检出在多个 worktree，未快进", branch))
	}
	onMain := len(holders) == 1 && paths.SameDir(holders[0], main.Path)
	if len(holders) == 1 && !onMain {
		return ffSkip(branch, fmt.Sprintf("本地 %s 检出在另一个 worktree，未快进", branch))
	}
	gitDir, _, ok := gitx.Dirs(main.Path)
	if !ok {
		return ffSkip(branch, "读取主检出失败，未快进")
	}
	if op := gitx.ReadOperation(gitDir); op != nil {
		what := map[string]string{"rebase": "rebase", "merge": "合并", "cherry-pick": "cherry-pick", "revert": "revert", "am": "git am"}[op.Kind]
		return ffSkip(branch, fmt.Sprintf("主检出正在 %s，未快进", what))
	}
	if _, err := os.Lstat(filepath.Join(gitDir, "index.lock")); err == nil {
		return ffSkip(branch, "主检出的 index.lock 存在（另一个 git 操作正在进行），未快进")
	}
	st, err := gitx.ReadWorkTreeStatus(ctx, main.Path, 0, 0)
	if err != nil {
		return ffSkip(branch, "读取主检出状态失败，未快进")
	}
	if changed := st.Tracked + st.Untracked; changed > 0 {
		return ffSkip(branch, fmt.Sprintf("主检出有 %d 个未提交改动，未快进", changed))
	}
	if WritersIn != nil {
		names, err := WritersIn(main.Path)
		if err != nil {
			return ffSkip(branch, "无法确认主检出没有活跃写入者，未快进")
		}
		if len(names) > 0 {
			return ffSkip(branch, fmt.Sprintf("主检出里有活跃写入者（%s），未快进", strings.Join(names, "、")))
		}
	}
	if onMain {
		// git treats ignored files as expendable: `merge --ff-only` replaces
		// them without asking. Refuse only when this merge would actually
		// touch one, so a large ignored tree (node_modules) does not turn the
		// feature off.
		overwritten, err := ignoredMergeOverwrites(ctx, main.Path, old, want)
		if err != nil {
			return ffSkip(branch, "无法确认主检出里被忽略的本地文件是否会被覆盖，未快进")
		}
		if len(overwritten) > 0 {
			return ffSkip(branch, fmt.Sprintf("主检出里有 %d 个被忽略的本地文件会被这次快进覆盖（%s），未快进",
				len(overwritten), pathList(overwritten)))
		}
		// The main checkout has the branch: move the branch and its working
		// tree together, exactly as git merge --ff-only does. Pass the
		// validated commit OID rather than the mutable remote ref so a
		// concurrent fetch cannot fast-forward past ignoredMergeOverwrites.
		if _, err := gitx.Run(ctx, main.Path, nil, "merge", "--ff-only", want); err != nil {
			return ffSkip(branch, "更新本地 "+branch+" 失败："+oneLine(err.Error())+"，未快进")
		}
	} else {
		// No checkout has the branch: moving the ref alone touches no file.
		// The old value makes the update refuse if the branch moved meanwhile.
		if _, err := gitx.Run(ctx, root, nil, "update-ref", "-m", "argo: fast-forward "+branch+" to "+remoteRef, "refs/heads/"+branch, want, old); err != nil {
			return ffSkip(branch, "更新本地 "+branch+" 失败："+oneLine(err.Error())+"，未快进")
		}
	}
	if now, err := revCommit(root, "refs/heads/"+branch); err != nil || now != want {
		return ffSkip(branch, "快进后本地 "+branch+" 不在预期提交，未快进")
	}
	return ffDone(branch, old, want, remoteRef)
}

// ignoredMergeOverwrites lists the paths a fast-forward would add or modify in
// the main checkout that are ignored, untracked files there. git replaces
// those without asking, so the caller skips instead of losing user data. Only
// the paths the merge touches are inspected: an ignored node_modules nowhere
// near the merge is not a reason to skip, and it is never walked.
//
// When incoming commits introduce tracked files under a new directory (e.g.
// out/x.txt), git merge --ff-only also silently unlinks a local ignored file
// or symlink at an ancestor path (e.g. out). We inspect ancestor components
// top-down with os.Lstat and only pass non-directory ancestors to git ls-files;
// real directories are never passed as pathspecs so unrelated ignored trees
// inside them (such as sub/node_modules) are never walked.
func ignoredMergeOverwrites(ctx context.Context, main, old, want string) ([]string, error) {
	out, err := gitx.Run(ctx, main, nil, "diff", "--name-only", "--no-renames", "--diff-filter=d", "-z", old, want)
	if err != nil {
		return nil, err
	}
	changed := splitNUL(out)
	query := make([]string, 0, len(changed))
	queued := make(map[string]bool, len(changed))
	addQuery := func(p string) {
		if p != "" && !queued[p] {
			queued[p] = true
			query = append(query, p)
		}
	}
	const (
		ancDir  = 1
		ancStop = 2
	)
	ancStatus := map[string]int{}
	for _, p := range changed {
		blocked := false
		for i := 0; i < len(p); i++ {
			if p[i] != '/' || i == 0 {
				continue
			}
			anc := p[:i]
			if st, ok := ancStatus[anc]; ok {
				if st == ancStop {
					blocked = true
					break
				}
				continue
			}
			info, statErr := os.Lstat(filepath.Join(main, filepath.FromSlash(anc)))
			if statErr == nil {
				if info.IsDir() {
					ancStatus[anc] = ancDir
					continue
				}
				ancStatus[anc] = ancStop
				addQuery(anc)
				blocked = true
				break
			}
			if errors.Is(statErr, os.ErrNotExist) || errors.Is(statErr, syscall.ENOTDIR) {
				ancStatus[anc] = ancStop
				blocked = true
				break
			}
			return nil, statErr
		}
		if !blocked {
			addQuery(p)
		}
	}
	var hits []string
	seenHit := map[string]bool{}
	// A large fast-forward can name more paths than one command line holds.
	for len(query) > 0 {
		n := min(len(query), 512)
		batch := query[:n]
		query = query[n:]
		args := append([]string{"--literal-pathspecs", "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--"}, batch...)
		out, err := gitx.Run(ctx, main, nil, args...)
		if err != nil {
			return nil, err
		}
		for _, hit := range splitNUL(out) {
			if !seenHit[hit] {
				seenHit[hit] = true
				hits = append(hits, hit)
			}
		}
	}
	return hits, nil
}

func splitNUL(out []byte) []string {
	var paths []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

// pathList names at most three paths of a refusal reason, one line.
func pathList(paths []string) string {
	const max = 3
	shown := paths[:min(len(paths), max)]
	text := strings.Join(shown, "、")
	if len(paths) > max {
		text += " 等"
	}
	return text
}

func ffSkip(branch, reason string) *FastForward {
	return &FastForward{Branch: branch, Reason: reason, Text: reason}
}

func ffDone(branch, from, to, remoteRef string) *FastForward {
	short := func(sha string) string {
		if len(sha) > 8 {
			return sha[:8]
		}
		return sha
	}
	return &FastForward{
		Updated: true, Branch: branch, From: from, To: to,
		Text: fmt.Sprintf("本地 %s 已快进到 %s（%s → %s）", branch, remoteRef, short(from), short(to)),
	}
}

// oneLine flattens git's multi-line message for a one-line result.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// checkout is one entry of `git worktree list`: the main checkout first.
type checkout struct {
	Path   string
	Branch string // refs/heads/<branch>; empty when detached or bare
}

func listWorktrees(ctx context.Context, dir string) ([]checkout, error) {
	out, err := gitx.Run(ctx, dir, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var list []checkout
	var cur checkout
	flush := func() {
		if cur.Path != "" {
			list = append(list, cur)
		}
		cur = checkout{}
	}
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			cur.Path = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "branch "):
			cur.Branch = strings.TrimPrefix(line, "branch ")
		}
	}
	flush()
	return list, nil
}

// originDefault is the branch origin/HEAD names: the local record of it, else
// what the remote reports.
func originDefault(ctx context.Context, root string) (string, error) {
	if out, err := gitx.Run(ctx, root, nil, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"); err == nil {
		if name, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "refs/remotes/origin/"); ok && gitx.ValidBranch(name) {
			return name, nil
		}
	}
	out, err := gitx.Run(ctx, root, nil, "ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		ref, head, ok := strings.Cut(strings.TrimPrefix(line, "ref: "), "\t")
		if ok && head == "HEAD" && strings.HasPrefix(line, "ref: ") {
			if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok && gitx.ValidBranch(name) {
				return name, nil
			}
		}
	}
	return "", errors.New("origin 没有报告默认分支（HEAD）")
}

func hasLine(s, want string) bool {
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) == want {
			return true
		}
	}
	return false
}

// FetchRefs updates, before a comparison (WF-13), the remote-tracking refs
// the comparison names: "<remote>/<branch>" of a configured remote, and for
// an empty ref the default base, origin's default branch, unless the
// current branch has a recorded task base (gitx.BranchBase). Local
// branches, tags and commits need nothing. Only those refspecs are fetched,
// without tags, within FetchTimeout for all of them; git uses the user's own
// configuration and nothing is written to it. The result lists the
// "<remote>/<branch>" refs that were fetched.
func FetchRefs(ctx context.Context, root string, refs []string) ([]string, error) {
	if !isTopLevel(root) {
		return nil, fmt.Errorf("%w：%s 不是 git 仓库的顶层目录", ErrInvalid, root)
	}
	out, err := gitx.Run(ctx, root, nil, "remote")
	if err != nil {
		return nil, err
	}
	remotes := strings.Fields(string(out))
	ctx, cancel := context.WithTimeout(ctx, FetchTimeout)
	defer cancel()
	failed := func(what string, err error) error {
		msg := err.Error()
		var ge *gitx.Error
		if errors.As(err, &ge) && ge.Stderr != "" {
			msg = ge.Stderr
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			msg = fmt.Sprintf("超过 %d 秒没有完成，已停止。%s", int(FetchTimeout.Round(time.Second)/time.Second), msg)
		}
		return &FetchError{Local: currentBranch(root), Msg: fmt.Sprintf("%s失败：%s", what, strings.TrimSpace(msg))}
	}
	fetched := []string{}
	for _, ref := range refs {
		remote, branch := "", ""
		if ref == "" {
			if base := gitx.BranchBase(ctx, root, currentBranch(root)); base != "" {
				if _, err := revCommit(root, base); err == nil {
					continue
				}
			}
			if !slices.Contains(remotes, "origin") {
				continue
			}
			name, err := originDefault(ctx, root)
			if err != nil {
				return nil, failed("读取 origin 的默认分支", err)
			}
			remote, branch = "origin", name
		} else {
			r, b, ok := strings.Cut(ref, "/")
			if !ok || !slices.Contains(remotes, r) || !gitx.ValidBranch(b) {
				continue
			}
			remote, branch = r, b
		}
		name := remote + "/" + branch
		if slices.Contains(fetched, name) {
			continue
		}
		refspec := "+refs/heads/" + branch + ":refs/remotes/" + name
		if _, err := gitx.Run(ctx, root, nil, "fetch", "--no-tags", remote, refspec); err != nil {
			return nil, failed("git fetch "+remote+" "+branch+" ", err)
		}
		fetched = append(fetched, name)
	}
	return fetched, nil
}
