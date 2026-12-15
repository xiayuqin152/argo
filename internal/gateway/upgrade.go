package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"loom/internal/binname"
	"loom/internal/diskspace"
	"loom/internal/install"
	"loom/internal/preflight"
)

// MaxUpgrade bounds an uploaded loomd.
const MaxUpgrade = 256 << 20

// upgradeTimeout bounds the whole upload.
const upgradeTimeout = 10 * time.Minute

// handleUpgrade receives {sha256, size} and then exactly size bytes: a new
// loomd. It is verified, probed with `version --json`, installed as
// InstallRoot/<version>-<sha8>/loomd, and Link is switched to it by renaming
// a fresh symlink over it (the atomic form of ln -sfn); the previous
// version's directory stays for rollback. A Link that is a plain file (make
// install) is first kept as InstallRoot/previous-<sha8>/loomd. After the
// reply, Restart re-executes serve with the new binary; ptyd and its
// terminals are separate processes and keep running. Before installing,
// Preflight (D68) refuses a binary that cannot read this machine's state,
// and one that would strand live terminals unless the header's
// confirmTerminals is the code for exactly those terminals (the refusal
// lists them and carries the code; force alone is no confirmation). A lower
// build is refused unless the header says allowDowngrade (the Mac asks the
// user first), so an old Mac app cannot silently push its older loomd over
// a newer one. The same numbered build from another commit is refused unless
// the header's replaceCommit names the running commit, and a binary the supervisor rolled back is
// refused outright.
func (g *Gateway) handleUpgrade(s *stream, h header) {
	defer s.Close()
	want := strings.ToLower(h.SHA256)
	if b, err := hex.DecodeString(want); err != nil || len(b) != sha256.Size {
		s.fail(CodeBadRequest, "upgrade 需要 64 位十六进制 sha256")
		return
	}
	if h.Size <= 0 || h.Size > MaxUpgrade {
		s.fail(CodeBadRequest, fmt.Sprintf("upgrade 的 size 必须在 1 到 %d 字节之间", MaxUpgrade))
		return
	}
	if g.o.InstallRoot == "" || g.o.Link == "" || g.o.Restart == nil {
		s.fail(CodeUnavailable, "这个 Argo 不支持远程升级")
		return
	}
	for _, rb := range g.rolledBack() {
		if rb.SHA256 == want {
			s.fail(CodeFailed, RolledBackRefusal(rb))
			g.o.Logf("gateway: device %s upgrade refused: %s was rolled back before", s.device, want[:8])
			return
		}
	}
	if !g.BeginUpgrade() {
		s.fail(CodeBusy, "另一个升级正在进行")
		return
	}
	s.SetDeadline(time.Now().Add(upgradeTimeout))
	info, exe, err := g.install(io.LimitReader(s, h.Size), h.Size, want, h)
	if err != nil {
		g.o.Logf("gateway: device %s upgrade refused: %v", s.device, err)
		// The claim ends before the client hears the refusal: it retries the
		// moment it reads the reply, and must not meet this upgrade's own
		// busy flag.
		g.CancelUpgrade()
		refuseUpgrade(s, err)
		return
	}
	g.o.Logf("gateway: device %s installed argo %s at %s; restarting serve", s.device, info.Version, exe)
	s.reply(map[string]any{"ok": true, "version": info.Version, "commit": info.Commit, "ptyd": info.PTYD, "build": info.Build, "path": exe})
	// upgrading stays set: this serve is about to exec the new binary.
	g.o.Restart(exe, h.ConfirmTerminals)
}

// refuseUpgrade answers a failed install with the reason the Mac shows.
func refuseUpgrade(s *stream, err error) {
	var ue *upgradeError
	var pe *preflight.Error
	switch {
	case errors.As(err, &pe) && pe.Code == "ptyd":
		s.reply(map[string]any{"ok": false, "code": CodePTYD, "error": pe.Msg, "terminals": pe.Report.Stranded, "confirm": pe.Report.Confirm})
	case errors.As(err, &pe):
		s.fail(CodeState, pe.Msg)
	case errors.As(err, &ue):
		s.fail(ue.code, ue.msg)
	default:
		s.fail(CodeFailed, "升级失败："+err.Error())
	}
}

// RolledBack is a loomd binary that failed its health check after an upgrade
// and was rolled back by the supervisor.
type RolledBack struct {
	SHA256 string `json:"sha256"`
	Reason string `json:"reason"`
}

func (g *Gateway) rolledBack() []RolledBack {
	if g.o.RolledBack == nil {
		return []RolledBack{}
	}
	return append([]RolledBack{}, g.o.RolledBack()...)
}

// RolledBackRefusal is the gateway's answer to a push of a rolled-back
// binary; the Mac shows it verbatim.
func RolledBackRefusal(rb RolledBack) string {
	return fmt.Sprintf("这个版本的 Argo（sha256 %s）上次在远程上启动失败，已回滚：%s。不会再安装它，继续使用远程上现有的版本；详情见 argo logs --component supervise。确认原因已排除后，在远程执行 argo rollbacks clear 再重新连接。",
		rb.SHA256[:8], rb.Reason)
}

type upgradeError struct{ code, msg string }

func (e *upgradeError) Error() string { return e.msg }

func (g *Gateway) install(r io.Reader, size int64, want string, h header) (preflight.Target, string, error) {
	root := g.o.InstallRoot
	if err := os.MkdirAll(root, 0755); err != nil {
		return preflight.Target{}, "", err
	}
	// IN-08: the upload and the installed copy both live under root until
	// the temp file is removed, so refuse before reading a byte when that
	// does not fit; a full disk mid-way is named the same way.
	if err := diskspace.Need(root, 2*size); err != nil {
		return preflight.Target{}, "", &upgradeError{CodeFailed, err.Error()}
	}
	f, err := os.CreateTemp(root, ".upload-*")
	if err != nil {
		return preflight.Target{}, "", err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hash), r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if msg := diskspace.Message(err, root); msg != "" {
		return preflight.Target{}, "", &upgradeError{CodeFailed, msg}
	}
	if err != nil {
		return preflight.Target{}, "", fmt.Errorf("接收文件：%w", err)
	}
	if n != size {
		return preflight.Target{}, "", &upgradeError{CodeBadRequest, fmt.Sprintf("上传不完整：收到 %d / %d 字节", n, size)}
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != want {
		return preflight.Target{}, "", &upgradeError{CodeBadRequest, "sha256 不符：收到的文件是 " + got}
	}
	if err := os.Chmod(tmp, 0755); err != nil {
		return preflight.Target{}, "", err
	}
	info, err := preflight.Probe(tmp)
	if err != nil {
		return preflight.Target{}, "", &upgradeError{CodeBadRequest, "上传的文件不是可运行的 Argo：" + err.Error()}
	}
	if info.Build < g.o.Build && !h.AllowDowngrade {
		return info, "", &upgradeError{CodeFailed, fmt.Sprintf(
			"拒绝降级：远程上运行的是较新的 Argo（build %d），这台 Mac 上的 Argo 自带的是 build %d。请把这台 Mac 上的 Argo 升级到新版本；确实要回退时，在新版 Argo 里确认降级，或者按 README「回退到旧版本」手动操作。",
			g.o.Build, info.Build)}
	}
	// Build 0 carries no number (make install, old binaries), so only two
	// numbered builds can collide.
	if info.Build == g.o.Build && info.Build > 0 && info.Commit != g.o.Commit && (h.ReplaceCommit == "" || h.ReplaceCommit != g.o.Commit) {
		return info, "", &upgradeError{CodeFailed, fmt.Sprintf(
			"拒绝替换：远程上运行的 Argo 和这台 Mac 上的 Argo 自带的 build 号相同（build %d），但来自不同的提交（%s → %s），多半是另一台 Mac 推送的。Argo 不会自动覆盖；确实要换成这台 Mac 自带的版本时，在新版 Argo 的状态栏点「替换…」确认。",
			g.o.Build, shortCommit(g.o.Commit), shortCommit(info.Commit))}
	}
	if err := g.preflight(info, h.ConfirmTerminals); err != nil {
		return info, "", err
	}
	layout := install.Layout{Base: root, Link: g.o.Link}
	dir, err := layout.Install(tmp, info.Version)
	if msg := diskspace.Message(err, root); msg != "" {
		return info, "", &upgradeError{CodeFailed, msg}
	}
	if err != nil {
		return info, "", err
	}
	return info, filepath.Join(dir, binname.Name), nil
}

func shortCommit(c string) string {
	if c == "" {
		return "未知"
	}
	return c[:min(7, len(c))]
}

// preflight runs Options.Preflight; without one (tests) the only rule is
// that the new binary attaches the running ptyd.
func (g *Gateway) preflight(t preflight.Target, confirm string) error {
	if g.o.Preflight != nil {
		return g.o.Preflight(t, confirm)
	}
	if !t.Attachable(g.o.PTYD) {
		return &upgradeError{CodePTYD, fmt.Sprintf("新版 ptyd 协议 v%d 接不回正在运行的 v%d", t.PTYD, g.o.PTYD)}
	}
	return nil
}

// UpgradeGuard serializes local updates with gateway uploads through the
// restart. A successful handover retains the claim until serve exits.
type UpgradeGuard struct{ busy atomic.Bool }

func (g *UpgradeGuard) BeginUpgrade() bool { return g.busy.CompareAndSwap(false, true) }
func (g *UpgradeGuard) CancelUpgrade()     { g.busy.Store(false) }
func (g *UpgradeGuard) Upgrading() bool    { return g.busy.Load() }
