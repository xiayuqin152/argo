package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/browser"
	"loom/internal/control"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/workspace"
)

// CallerWorkspace binds control-socket caller metadata, never UI selection
// (loomd browser, loomd index).
// Run and terminal must each resolve and agree with any explicit scope.
func (s *Server) CallerWorkspace(ctx context.Context, c control.Caller, explicit string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ws := explicit
	bind := func(bound string) error {
		if bound == "" {
			return fmt.Errorf("caller 没有 workspace 绑定")
		}
		if ws != "" && ws != bound {
			return fmt.Errorf("workspace 与可信 caller 元数据不一致")
		}
		ws = bound
		return nil
	}
	for _, run := range []string{c.TaskRun, c.Run} {
		if run == "" {
			continue
		}
		m, err := store.Manifest(run)
		if err != nil {
			return "", fmt.Errorf("读取 caller run：%w", err)
		}
		if err = bind(m.WorkspaceID); err != nil {
			return "", err
		}
	}
	if c.Terminal != "" {
		if s.PTY == nil {
			return "", fmt.Errorf("terminal metadata 不可用")
		}
		term, err := s.PTY.GetContext(ctx, c.Terminal)
		if err != nil {
			return "", fmt.Errorf("读取 caller terminal：%w", err)
		}
		term = s.resolveExternalTerminal(term, ws)
		if err = bind(term.WS); err != nil {
			return "", err
		}
	}
	if ws == "" {
		return "", fmt.Errorf("未绑定的 CLI 需要 --workspace <id>")
	}
	if _, err := s.workspaceOf(ws); err != nil {
		return "", err
	}
	return ws, nil
}

// BrowserUpload checks `loomd browser upload` paths for a caller with the
// same scope the Mac's later GET /api/download applies (downloadPath →
// artifact.NewScope): the workspace roots, then for the caller's terminal the
// directory an Agent terminal was created in (never its live cwd) and temp
// files its recent output names. A path accepted here therefore downloads;
// each must also be a regular file within the browser upload limits.
func (s *Server) BrowserUpload(ctx context.Context, c browser.Caller, paths []string) ([]browser.UploadFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ws, err := s.workspaceOf(c.WS)
	if err != nil {
		return nil, err
	}
	usage := func(format string, args ...any) error {
		return &control.Error{Msg: fmt.Sprintf(format, args...), Code: control.CodeUsage}
	}
	var total int64
	out := make([]browser.UploadFile, 0, len(paths))
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			return nil, usage("上传路径必须是绝对路径：%s", p)
		}
		terminal := ""
		real, _, err := s.downloadPath(ws, p, "")
		if errors.Is(err, workspace.ErrForbidden) && c.Terminal != "" {
			terminal = c.Terminal
			real, _, err = s.downloadPath(ws, p, terminal)
		}
		switch {
		case errors.Is(err, os.ErrNotExist):
			return nil, usage("找不到文件：%s", p)
		case errors.Is(err, workspace.ErrForbidden), ptyd.NotFound(err):
			return nil, &browser.Fault{Message: "只能上传工作区、Agent 启动目录里的文件，或该终端最近输出里出现的临时文件：" + p, Code: "forbidden", Status: 403, Exit: 1}
		case err != nil:
			return nil, usage("读取文件失败：%s：%v", p, err)
		}
		st, err := os.Stat(real)
		if err != nil {
			return nil, usage("读取文件失败：%s：%v", p, err)
		}
		if !st.Mode().IsRegular() {
			return nil, usage("不是普通文件：%s", p)
		}
		if st.Size() > browser.MaxUploadFileBytes {
			return nil, usage("文件超过 50 MiB：%s", p)
		}
		total += st.Size()
		if total > browser.MaxUploadTotalBytes {
			return nil, usage("一次上传的文件合计超过 100 MiB")
		}
		out = append(out, browser.UploadFile{Path: p, Name: filepath.Base(p), Size: st.Size(), Terminal: terminal})
	}
	return out, nil
}

type screenshotSaveTarget struct {
	realAncestor  string
	missing       []string // leaf-to-ancestor order; missing[len-1] is direct child of realAncestor
	realParent    string
	canonicalPath string
}

// BrowserCheckScreenshotSavePath validates a screenshot savePath up front
// against the caller's allowed write roots (workspace roots, Agent terminal's
// creation-time CWD, and workspace browser downloads directory) before asking
// the Mac to capture.
func (s *Server) BrowserCheckScreenshotSavePath(ctx context.Context, c browser.Caller, path string) (string, error) {
	target, err := s.resolveScreenshotSaveTarget(ctx, c, path)
	if err != nil {
		return "", err
	}
	return target.canonicalPath, nil
}

// BrowserSaveScreenshot writes a validated PNG to path inside the caller's
// allowed write roots by pinning directory file descriptors component-by-component
// with O_NOFOLLOW|O_DIRECTORY, creating missing parent directories via Mkdirat,
// staging into a 0600 O_EXCL temp file in the pinned directory, and committing
// atomically via Renameat.
func (s *Server) BrowserSaveScreenshot(ctx context.Context, c browser.Caller, path string, png []byte) (string, error) {
	target, err := s.resolveScreenshotSaveTarget(ctx, c, path)
	if err != nil {
		return "", err
	}
	return saveScreenshotToTarget(target, path, png)
}

func saveScreenshotToTarget(target screenshotSaveTarget, origPath string, png []byte) (string, error) {
	dirfd, err := pinScreenshotParentDir(target, origPath)
	if err != nil {
		return "", err
	}
	defer unix.Close(dirfd)

	leafBase := filepath.Base(target.canonicalPath)
	if err := checkScreenshotLeafAt(dirfd, leafBase, origPath); err != nil {
		return "", err
	}

	tmp, tmpBase, err := createScreenshotTempAt(dirfd, target.realParent)
	if err != nil {
		return "", err
	}
	committed := false
	defer func() {
		if !committed {
			_ = unlinkAtIgnoringEINTR(dirfd, tmpBase, 0)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("设置截图权限失败：%w", err)
	}
	if _, err := tmp.Write(png); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("写入截图失败：%w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("落盘截图失败：%w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("关闭截图临时文件失败：%w", err)
	}
	if err := checkScreenshotLeafAt(dirfd, leafBase, origPath); err != nil {
		return "", err
	}
	if err := renameAtIgnoringEINTR(dirfd, tmpBase, dirfd, leafBase); err != nil {
		return "", fmt.Errorf("保存截图失败：%w", err)
	}
	committed = true
	return target.canonicalPath, nil
}

func pinScreenshotParentDir(target screenshotSaveTarget, origPath string) (int, error) {
	dirfd, err := openIgnoringEINTR("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("核验截图目录失败：%w", err)
	}
	parts := strings.FieldsFunc(target.realAncestor, func(r rune) bool { return r == '/' })
	for _, part := range parts {
		next, err := openAtIgnoringEINTR(dirfd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			retErr := classifyScreenshotDirErr(dirfd, part, err, origPath, "核验截图目录失败")
			_ = unix.Close(dirfd)
			return -1, retErr
		}
		_ = unix.Close(dirfd)
		dirfd = next
	}
	for i := len(target.missing) - 1; i >= 0; i-- {
		seg := target.missing[i]
		next, err := openAtIgnoringEINTR(dirfd, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) {
			if mkerr := mkdirAtIgnoringEINTR(dirfd, seg, 0o700); mkerr != nil && !errors.Is(mkerr, unix.EEXIST) {
				_ = unix.Close(dirfd)
				return -1, fmt.Errorf("创建截图目录失败：%w", mkerr)
			}
			next, err = openAtIgnoringEINTR(dirfd, seg, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}
		if err != nil {
			retErr := classifyScreenshotDirErr(dirfd, seg, err, origPath, "检查截图目录失败")
			_ = unix.Close(dirfd)
			return -1, retErr
		}
		_ = unix.Close(dirfd)
		dirfd = next
	}
	return dirfd, nil
}

func classifyScreenshotDirErr(dirfd int, name string, err error, origPath, fallbackPrefix string) error {
	if errors.Is(err, unix.ELOOP) {
		return &browser.Fault{Message: "保存路径包含符号链接目录：" + origPath, Code: "forbidden", Status: 403, Exit: 1}
	}
	if errors.Is(err, unix.ENOTDIR) {
		var st unix.Stat_t
		if ferr := fstatatIgnoringEINTR(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); ferr == nil {
			if uint32(st.Mode)&unix.S_IFMT == unix.S_IFLNK {
				return &browser.Fault{Message: "保存路径包含符号链接目录：" + origPath, Code: "forbidden", Status: 403, Exit: 1}
			}
			return &control.Error{Msg: "保存路径的父级不是目录：" + origPath, Code: control.CodeUsage}
		}
	}
	return fmt.Errorf("%s：%w", fallbackPrefix, err)
}

func checkScreenshotLeafAt(dirfd int, base, origPath string) error {
	var st unix.Stat_t
	err := fstatatIgnoringEINTR(dirfd, base, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return &browser.Fault{Message: "无法访问保存路径：" + origPath, Code: "forbidden", Status: 403, Exit: 1}
	}
	mode := uint32(st.Mode) & unix.S_IFMT
	if mode == unix.S_IFLNK {
		return &browser.Fault{Message: "保存路径不能是符号链接：" + origPath, Code: "forbidden", Status: 403, Exit: 1}
	}
	if mode != unix.S_IFREG {
		return &control.Error{Msg: "保存路径已存在且不是普通文件：" + origPath, Code: control.CodeUsage}
	}
	return nil
}

func createScreenshotTempAt(dirfd int, parentPath string) (*os.File, string, error) {
	for range 64 {
		var rnd [8]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return nil, "", fmt.Errorf("生成截图临时文件名失败：%w", err)
		}
		tmpBase := ".argo-shot-" + hex.EncodeToString(rnd[:]) + ".tmp"
		fd, err := openAtIgnoringEINTR(dirfd, tmpBase, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return nil, "", fmt.Errorf("创建截图临时文件失败：%w", err)
		}
		return os.NewFile(uintptr(fd), filepath.Join(parentPath, tmpBase)), tmpBase, nil
	}
	return nil, "", fmt.Errorf("创建截图临时文件失败：临时文件名冲突")
}

func openIgnoringEINTR(path string, mode int, perm uint32) (int, error) {
	for {
		fd, err := unix.Open(path, mode, perm)
		if err != unix.EINTR {
			return fd, err
		}
	}
}

func openAtIgnoringEINTR(dirfd int, path string, flags int, mode uint32) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, path, flags, mode)
		if err != unix.EINTR {
			return fd, err
		}
	}
}

func mkdirAtIgnoringEINTR(dirfd int, path string, mode uint32) error {
	for {
		err := unix.Mkdirat(dirfd, path, mode)
		if err != unix.EINTR {
			return err
		}
	}
}

func fstatatIgnoringEINTR(dirfd int, path string, stat *unix.Stat_t, flags int) error {
	for {
		err := unix.Fstatat(dirfd, path, stat, flags)
		if err != unix.EINTR {
			return err
		}
	}
}

func renameAtIgnoringEINTR(olddirfd int, oldpath string, newdirfd int, newpath string) error {
	for {
		err := unix.Renameat(olddirfd, oldpath, newdirfd, newpath)
		if err != unix.EINTR {
			return err
		}
	}
}

func unlinkAtIgnoringEINTR(dirfd int, path string, flags int) error {
	for {
		err := unix.Unlinkat(dirfd, path, flags)
		if err != unix.EINTR {
			return err
		}
	}
}

func (s *Server) resolveScreenshotSaveTarget(ctx context.Context, c browser.Caller, path string) (screenshotSaveTarget, error) {
	if err := ctx.Err(); err != nil {
		return screenshotSaveTarget{}, err
	}
	usage := func(format string, args ...any) error {
		return &control.Error{Msg: fmt.Sprintf(format, args...), Code: control.CodeUsage}
	}
	forbidden := func(msg string) error {
		return &browser.Fault{Message: msg, Code: "forbidden", Status: 403, Exit: 1}
	}
	if path == "" || !filepath.IsAbs(path) || len(path) > 4096 ||
		strings.ContainsAny(path, "\x00\r\n") ||
		strings.HasSuffix(path, "/") || strings.HasSuffix(path, string(filepath.Separator)) ||
		strings.HasSuffix(path, "/.") || strings.HasSuffix(path, "/..") {
		return screenshotSaveTarget{}, usage("保存路径应为非空绝对文件路径（最多 4096 字节，不能以 / 结尾）：%s", path)
	}
	ws, err := s.workspaceOf(c.WS)
	if err != nil {
		return screenshotSaveTarget{}, err
	}
	rawRoots := append([]string(nil), ws.Paths()...)
	if dlDir, err := paths.BrowserDownloads(ws.ID); err == nil {
		rawRoots = append(rawRoots, dlDir)
	}
	if c.Terminal != "" && s.PTY != nil {
		info, err := s.PTY.GetContext(ctx, c.Terminal)
		if err == nil {
			info = s.resolveExternalTerminal(info, ws.ID)
			if info.WS != ws.ID {
				return screenshotSaveTarget{}, forbidden("终端不属于当前 workspace，拒绝保存截图：" + path)
			}
			if len(info.Agent) > 0 && info.CWD != "" {
				rawRoots = append(rawRoots, info.CWD)
			}
		} else if !ptyd.NotFound(err) {
			return screenshotSaveTarget{}, err
		}
	}
	roots := make([]string, 0, len(rawRoots))
	for _, r := range rawRoots {
		if cr, ok := canonicalRoot(r); ok {
			roots = append(roots, cr)
		}
	}
	clean := filepath.Clean(path)
	parent := filepath.Dir(clean)
	base := filepath.Base(clean)
	if base == "" || base == "." || base == ".." || base == "/" {
		return screenshotSaveTarget{}, usage("保存路径不是合法文件名：%s", path)
	}
	var missing []string
	cur := parent
	var realAncestor string
	for {
		_, lerr := os.Lstat(cur)
		if lerr == nil {
			ra, rerr := filepath.EvalSymlinks(cur)
			if rerr != nil {
				return screenshotSaveTarget{}, forbidden("保存路径包含无效符号链接或不可访问目录：" + path)
			}
			rfi, serr := os.Stat(ra)
			if serr != nil || !rfi.IsDir() {
				if !withinAnyRoot(ra, roots) {
					return screenshotSaveTarget{}, forbidden("只能将截图保存到工作区、Agent 启动目录或浏览器下载目录内：" + path)
				}
				return screenshotSaveTarget{}, usage("保存路径的父级不是目录：%s", path)
			}
			realAncestor = ra
			break
		}
		if !errors.Is(lerr, os.ErrNotExist) && !errors.Is(lerr, unix.ENOTDIR) {
			return screenshotSaveTarget{}, forbidden("无法访问保存路径：" + path)
		}
		nextParent := filepath.Dir(cur)
		if nextParent == cur {
			return screenshotSaveTarget{}, forbidden("只能将截图保存到工作区、Agent 启动目录或浏览器下载目录内：" + path)
		}
		missing = append(missing, filepath.Base(cur))
		cur = nextParent
	}
	realParent := realAncestor
	for i := len(missing) - 1; i >= 0; i-- {
		realParent = filepath.Join(realParent, missing[i])
	}
	if !withinAnyRoot(realParent, roots) {
		return screenshotSaveTarget{}, forbidden("只能将截图保存到工作区、Agent 启动目录或浏览器下载目录内：" + path)
	}
	canonicalPath := filepath.Join(realParent, base)
	if len(missing) == 0 {
		if err := checkScreenshotLeaf(canonicalPath, path); err != nil {
			return screenshotSaveTarget{}, err
		}
	}
	return screenshotSaveTarget{
		realAncestor:  realAncestor,
		missing:       missing,
		realParent:    realParent,
		canonicalPath: canonicalPath,
	}, nil
}

func checkScreenshotLeaf(canonicalPath, origPath string) error {
	fi, err := os.Lstat(canonicalPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &browser.Fault{Message: "无法访问保存路径：" + origPath, Code: "forbidden", Status: 403, Exit: 1}
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return &browser.Fault{Message: "保存路径不能是符号链接：" + origPath, Code: "forbidden", Status: 403, Exit: 1}
	}
	if !fi.Mode().IsRegular() {
		return &control.Error{Msg: "保存路径已存在且不是普通文件：" + origPath, Code: control.CodeUsage}
	}
	return nil
}

func canonicalRoot(root string) (string, bool) {
	if !filepath.IsAbs(root) {
		return "", false
	}
	clean := filepath.Clean(root)
	if real, err := filepath.EvalSymlinks(clean); err == nil {
		return real, true
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	var tail []string
	p := clean
	for {
		if _, lerr := os.Lstat(p); lerr == nil {
			real, err := filepath.EvalSymlinks(p)
			if err != nil {
				return "", false
			}
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return real, true
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return "", false
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", false
		}
		tail = append(tail, filepath.Base(p))
		p = parent
	}
}

func withinAnyRoot(p string, roots []string) bool {
	for _, r := range roots {
		rel, err := filepath.Rel(r, p)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// BrowserAgentLabel names a browser caller in the Mac authorization prompt:
// "<profile> · <title>" for an Agent run, the terminal otherwise.
func (s *Server) BrowserAgentLabel(c browser.Caller) string {
	if c.Run != "" {
		v, err := s.agentSnapshot(c.Run)
		if err != nil {
			return "Agent " + c.Run
		}
		var lead model.Agent
		if len(v.Snapshot.Agents) > 0 {
			lead = v.Snapshot.Agents[0]
		}
		name := v.Manifest.Profile.Name
		if name == "" {
			name = "Agent"
		}
		if title := agentTitle(v.Manifest, v.Snapshot, lead, ""); title != "" {
			return name + " · " + title
		}
		return name
	}
	if c.Terminal != "" {
		return "终端 " + c.Terminal
	}
	return ""
}
