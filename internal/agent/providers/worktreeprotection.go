package providers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"loom/internal/worktrees/protection"
)

// RemoveOptions is what a caller of the task and race removal paths confirmed
// losing. Both flags are explicit: a removal never decides these on its own.
type RemoveOptions struct {
	// Force also deletes files matched by .gitignore.
	Force bool
	// IgnoreProtection deletes despite the non-Git keep reasons a refusal
	// listed (unsaved editor buffers, unresolved or unsent review comments,
	// Tracker/MR links). It never covers an unreadable protection snapshot.
	IgnoreProtection bool
	// IgnoreOccupants confirms that the caller saw the normal/unknown outside
	// processes in the checkout and accepted deleting the directory under them.
	// An external Agent is always refused; Force alone never covers a process.
	IgnoreOccupants bool
}

// The two refusals keep stable identities so callers and tests never match
// message text.
var (
	// ErrWorktreeProtected: the checkout holds non-Git work a deletion would
	// abandon.
	ErrWorktreeProtected = errors.New("工作树有未随 Git 保存的内容")
	// ErrProtectionUnreadable: the keep state could not be read. Deleting
	// anyway could destroy exactly the work it protects, so it never does.
	ErrProtectionUnreadable = errors.New("无法读取非 Git 保留状态")
)

// WorktreeProtection reads the non-Git keep state of the listed worktrees,
// keyed by the requested path. serve sets the in-process readers (the same
// ones the worktree manager uses); every CLI process sets the control socket
// method worktree.protection. Nil means no reader is available and every
// removal is refused.
var WorktreeProtection func(context.Context, []string) (map[string]protection.Protection, error)

// checkWorktreeProtection refuses when deleting the listed checkouts would
// abandon non-Git work. ignore confirms the caller listed and accepted those
// reasons; a read failure is refused either way (fail-closed). A checkout
// whose directory is already gone has nothing to keep and is skipped.
func checkWorktreeProtection(ctx context.Context, paths []string, ignore bool) error {
	existing := make([]string, 0, len(paths))
	for _, path := range paths {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		existing = append(existing, path)
	}
	if len(existing) == 0 {
		return nil
	}
	got, err := readWorktreeProtection(ctx, existing)
	if err != nil {
		return err
	}
	var reasons, unreadable []string
	for _, path := range existing {
		p, ok := got[path]
		switch {
		case !ok:
			unreadable = append(unreadable, path+"：没有返回保留状态")
		case p.Error != "":
			unreadable = append(unreadable, path+"："+p.Error)
		default:
			reasons = append(reasons, p.Lines()...)
		}
	}
	if len(unreadable) > 0 {
		return fmt.Errorf("%w，拒绝删除：%s。可稍后重试；一直失败就先到「工作树管理」复核", ErrProtectionUnreadable, strings.Join(unreadable, "；"))
	}
	if len(reasons) == 0 || ignore {
		return nil
	}
	return fmt.Errorf("%w，拒绝删除：%s。请先到「工作树管理」复核；确认要连同这些内容一起删除，请加 --ignore-protection", ErrWorktreeProtected, strings.Join(reasons, "；"))
}

// readWorktreeProtection is the one place a removal obtains the snapshot, so
// a process that forgot to wire a reader can never delete by accident.
func readWorktreeProtection(ctx context.Context, paths []string) (map[string]protection.Protection, error) {
	if WorktreeProtection == nil {
		return nil, fmt.Errorf("%w，拒绝删除：没有可用的保护读取入口", ErrProtectionUnreadable)
	}
	got, err := WorktreeProtection(ctx, paths)
	if err != nil {
		return nil, fmt.Errorf("%w，拒绝删除：%v", ErrProtectionUnreadable, err)
	}
	return got, nil
}
