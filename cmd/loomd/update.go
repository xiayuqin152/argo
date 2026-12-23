package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"loom/internal/binname"
	"loom/internal/control"
	"loom/internal/corerelease"
	"loom/internal/install"
	"loom/internal/preflight"
	"loom/internal/supervise"
)

type updateVersion struct {
	Version string `json:"version"`
	Build   int    `json:"build"`
	Commit  string `json:"commit"`
}

func versionOf(t preflight.Target) updateVersion {
	return updateVersion{Version: t.Version, Build: t.Build, Commit: t.Commit}
}

type updateResult struct {
	Status    string        `json:"status"`
	Current   updateVersion `json:"current"`
	Target    updateVersion `json:"target"`
	SHA256    string        `json:"sha256"`
	Link      string        `json:"link"`
	Path      string        `json:"path,omitempty"`
	Available bool          `json:"available"`
	Restarted bool          `json:"restarted"`
}

func updateCommand(args []string, stdout io.Writer) error {
	f := flag.NewFlagSet("argo update", flag.ContinueOnError)
	jsonOutput := jsonWanted(args)
	if jsonOutput {
		// main emits the single JSON error, including for malformed flags.
		f.SetOutput(io.Discard)
	}
	check := f.Bool("check", false, "check for an update without downloading or installing it")
	asJSON := f.Bool("json", false, "print a machine-readable result")
	// Resolve both paths from the caller's directory, never through PATH.
	pathFlag := func(name, usage string) *string {
		var path string
		f.Func(name, usage, func(value string) error {
			if value == "" {
				return fmt.Errorf("--%s 需要本地文件路径", name)
			}
			var err error
			path, err = install.AbsPath(value)
			return err
		})
		return &path
	}
	binary := pathFlag("binary", "trusted local Argo executable `PATH` (offline, runs even with --check)")
	link := pathFlag("link", "trusted Argo install link `PATH` (must match the running service's rollback link)")
	if err := parseCommand(f, args); err != nil {
		if jsonOutput && errors.Is(err, flag.ErrHelp) {
			f.SetOutput(os.Stderr)
			f.Usage()
		}
		return err
	}
	if f.NArg() != 0 {
		return usageError(errors.New("usage: argo update [--check] [--binary PATH] [--link PATH] [--json]"))
	}
	ctx, cancel := interruptible()
	defer cancel()
	result, err := updateArgo(ctx, *binary, *link, *check)
	if err != nil {
		return &control.Error{Msg: err.Error(), Code: control.CodeFailed, Err: err}
	}
	if *asJSON {
		return json.NewEncoder(stdout).Encode(result)
	}
	switch result.Status {
	case "current":
		_, err = fmt.Fprintf(stdout, "Argo 已是最新版本 %s（build %d）\n", result.Target.Version, result.Target.Build)
	case "available":
		_, err = fmt.Fprintf(stdout, "Argo 可更新：%s（build %d）→ %s（build %d）\n", result.Current.Version, result.Current.Build, result.Target.Version, result.Target.Build)
	case "installed":
		_, err = fmt.Fprintf(stdout, "已安装 Argo %s（build %d）至 %s，服务未启动\n", result.Target.Version, result.Target.Build, result.Link)
	case "restarted":
		_, err = fmt.Fprintf(stdout, "Argo %s（build %d）已重启并通过首次健康检查，看护进程将继续监测崩溃并按需回退\n", result.Target.Version, result.Target.Build)
	}
	return err
}

func updateArgo(ctx context.Context, binary, link string, check bool) (updateResult, error) {
	var result updateResult
	if runtime.GOOS != "linux" {
		return result, errors.New("argo update 仅支持 Linux")
	}
	if !check || binary != "" {
		if err := requireOperatorCLIWithTargets("argo update", false, "更新本地 Argo 并重启服务属于破坏性运维操作，仅允许用户交互终端直接执行（用户也可在设置 › 关于中更新，或经 POST /api/runtime/argo/update 触发）", link, binary); err != nil {
			return result, err
		}
	}
	instance, err := readUpdateInstance(check, link)
	if err != nil {
		return result, err
	}
	result.Link = instance.Layout.Link
	var release corerelease.Release
	var target preflight.Target
	if binary == "" {
		release, result.Target, result.SHA256, err = fetchLatestRelease(ctx)
	} else {
		if err := validateUpdateFile("--binary", binary); err != nil {
			return result, err
		}
		result.SHA256, err = install.FileSHA(binary)
	}
	if err != nil {
		return result, err
	}
	if err := instance.rejectRolledBack(result.SHA256); err != nil {
		return result, err
	}
	if binary != "" {
		target, err = probeUpdate(ctx, binary)
		if err != nil {
			return result, err
		}
		result.Target = versionOf(target)
	}
	if _, err := install.DirName(result.Target.Version, result.SHA256); err != nil {
		return result, err
	}
	result.Current, err = instance.compare(ctx, result.Target)
	if err != nil {
		return result, err
	}
	if result.Target.Build == result.Current.Build {
		result.Status = "current"
		return result, nil
	}
	if check {
		if binary != "" {
			env, err := preflight.DefaultEnv()
			if err != nil {
				return result, err
			}
			if err := checkUpgrade(env, target, ""); err != nil {
				return result, err
			}
		}
		result.Status, result.Available = "available", true
		return result, nil
	}
	if binary == "" {
		var cleanup func()
		binary, cleanup, target, err = downloadVerifiedRelease(ctx, instance.Layout, release, result.Target)
		if err != nil {
			return result, err
		}
		defer cleanup()
		result.Target = versionOf(target)
	}
	request := updateRequest{Instance: instance, Binary: binary, Target: result.Target, SHA256: result.SHA256}
	if instance.PID == 0 {
		result.Path, err = request.install(ctx, nil)
	} else {
		result.Path, err = request.restart(ctx)
	}
	if err != nil {
		return result, err
	}
	result.Status = "installed"
	if instance.PID != 0 {
		result.Status, result.Restarted = "restarted", true
	}
	return result, nil
}

// fetchLatestRelease fetches the latest Linux release manifest under a 1-minute
// deadline and returns the manifest, target version, and host-arch SHA256.
func fetchLatestRelease(ctx context.Context) (corerelease.Release, updateVersion, string, error) {
	query, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	release, err := corerelease.Latest(query)
	if err != nil {
		return corerelease.Release{}, updateVersion{}, "", err
	}
	target := updateVersion{Version: release.Version, Build: release.Build, Commit: release.Commit}
	sha, err := release.Digest()
	if err != nil {
		return corerelease.Release{}, updateVersion{}, "", err
	}
	return release, target, sha, nil
}

// downloadVerifiedRelease downloads release into layout.Base/.update-* (never
// /tmp, which may be mounted noexec), verifies its SHA256 and version probe,
// and ensures the binary matches expected.
func downloadVerifiedRelease(ctx context.Context, layout install.Layout, release corerelease.Release, expected updateVersion) (binary string, cleanup func(), target preflight.Target, err error) {
	// The version store, unlike /tmp, has to permit execution.
	if err = os.MkdirAll(layout.Base, 0755); err != nil {
		return "", nil, preflight.Target{}, err
	}
	dir, err := os.MkdirTemp(layout.Base, ".update-*")
	if err != nil {
		return "", nil, preflight.Target{}, err
	}
	var once sync.Once
	remove := func() { once.Do(func() { _ = os.RemoveAll(dir) }) }
	ok := false
	defer func() {
		if !ok {
			remove()
		}
	}()
	download, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	binary, err = release.Download(download, dir, nil)
	if err != nil {
		return "", nil, preflight.Target{}, err
	}
	target, err = probeUpdate(ctx, binary)
	if err != nil {
		return "", nil, preflight.Target{}, err
	}
	if !expected.matches(versionOf(target)) {
		return "", nil, preflight.Target{}, fmt.Errorf("下载的 Argo 版本、build 或 commit 与发布清单不符：%+v", versionOf(target))
	}
	ok = true
	return binary, remove, target, nil
}

func validateUpdateFile(option, path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s 必须使用本地文件的绝对路径", option)
	}
	if _, err := install.CheckedExecutable(path); err != nil {
		return fmt.Errorf("%s：%w", option, err)
	}
	return nil
}

func probeUpdate(ctx context.Context, path string) (preflight.Target, error) {
	t, err := preflight.ProbeContext(ctx, path)
	if err := ctx.Err(); err != nil {
		return t, err
	}
	if err != nil {
		return t, fmt.Errorf("%s 不是可运行的 Argo：%w", path, err)
	}
	if t.PTYD <= 0 || t.Build <= 0 || strings.TrimSpace(t.Commit) == "" {
		return t, errors.New("更新目标必须声明有效的 ptyd、正数 build 和 commit")
	}
	return t, nil
}

// The release tag has a v prefix, while older servers report a plain
// version and a short git commit. Make builds also use git --short.
func (v updateVersion) matches(other updateVersion) bool {
	return v.Build == other.Build && corerelease.SameVersion(v.Version, other.Version) &&
		corerelease.SameCommit(v.Commit, other.Commit)
}

func (v updateVersion) allow(next updateVersion) error {
	if next.Build < v.Build || corerelease.Older(next.Version, v.Version) {
		return fmt.Errorf("拒绝降级 Argo %s（build %d）→ %s（build %d）", v.Version, v.Build, next.Version, next.Build)
	}
	if next.Build == v.Build && !v.matches(next) {
		return fmt.Errorf("拒绝替换同一 build %d 的不同版本或 commit（%s %s → %s %s）", v.Build, v.Version, v.Commit, next.Version, next.Commit)
	}
	return nil
}

func (i updateInstance) rejectRolledBack(sha string) error {
	history, err := supervise.LoadRolledBack(i.superviseDir())
	if err != nil {
		return err
	}
	for _, failed := range history {
		if strings.EqualFold(failed.SHA256, sha) {
			return fmt.Errorf("Argo（sha256 %s）上次启动失败，已回滚：%s。请用 argo logs --component supervise 查看记录。确认问题解决后，执行 argo rollbacks clear 再重试", sha, failed.Reason)
		}
	}
	return nil
}

func (i updateInstance) installedLink() (string, error) {
	link := i.Layout.Link
	info, err := os.Lstat(link)
	if err == nil {
		// Switching the image itself would redirect every link using it.
		if info.Mode().IsRegular() && i.Layout.Manages(link) {
			return "", fmt.Errorf("%s 是版本库中的程序，请用 --link PATH 指定安装链接", link)
		}
		return link, nil
	}
	if i.stoppedLink != "" || !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("无法读取 Argo 安装链接（--link）：%w", err)
	}
	// An installation from before the rename may have only loomd.
	// Respect its version without replacing a user's own loomd.
	if legacy := i.Layout.LegacyLink(); legacy != "" && i.Layout.Manages(legacy) {
		return legacy, nil
	}
	return "", nil
}

// The invoking CLI, the installed link and a still-running serve can all
// name different versions. None may authorize a downgrade over the others.
func (i updateInstance) compare(ctx context.Context, next updateVersion) (updateVersion, error) {
	current := versionOf(localTarget())
	if err := current.allow(next); err != nil {
		return current, err
	}
	link, err := i.installedLink()
	if err != nil {
		return current, err
	}
	if link != "" {
		installed, err := installedVersion(ctx, link)
		if err != nil {
			return current, err
		}
		if err := installed.allow(next); err != nil {
			return installed, err
		}
		current = installed
	} else if i.PID == 0 && current.Build == next.Build {
		// The downloaded updater may itself be the candidate. Reporting
		// current requires an installed or running version to compare.
		return current, fmt.Errorf("未找到 Argo 安装 %s，请用 --link PATH 指定原安装链接", i.Layout.Link)
	}
	if i.PID == 0 {
		return current, nil
	}
	// Fetching the manifest can outlive serve. Check its start token before
	// using the PID again. Exe is the rollback path, which may now differ.
	if processGone(i.PID, i.Start) {
		return current, errors.New("Argo 服务实例已改变，请重新检查")
	}
	image := serveImage(i.PID)
	if sameFile(link, image) {
		return current, nil
	}
	running, err := installedVersion(ctx, image)
	if err != nil {
		return current, err
	}
	return running, running.allow(next)
}

func installedVersion(ctx context.Context, path string) (updateVersion, error) {
	if sameFile(path, "/proc/self/exe") {
		return versionOf(localTarget()), nil
	}
	t, err := preflight.ProbeContext(ctx, path)
	if err := ctx.Err(); err != nil {
		return updateVersion{}, err
	}
	if err != nil {
		return updateVersion{}, fmt.Errorf("无法核验现有 Argo %s：%w", path, err)
	}
	if t.PTYD <= 0 || t.Build < 0 {
		return updateVersion{}, fmt.Errorf("现有文件 %s 没有有效的 Argo 版本声明", path)
	}
	return versionOf(t), nil
}

type updateRequest struct {
	Instance updateInstance
	Binary   string
	Target   updateVersion
	SHA256   string

	stageUpdates bool // set by serve from its parent, never by the requesting CLI
}

// Recheck the actual copy and the version floor under the store lock. A
// request from a different CLI cannot substitute its own state declaration.
func (r updateRequest) install(ctx context.Context, acknowledge func(string) error) (string, error) {
	if err := validateUpdateFile("--binary", r.Binary); err != nil {
		return "", err
	}
	i := r.Instance
	check := func(exe string) error {
		if err := i.rejectRolledBack(r.SHA256); err != nil {
			return err
		}
		t, err := probeUpdate(ctx, exe)
		if err != nil {
			return err
		}
		if versionOf(t) != r.Target {
			return errors.New("安装文件与预检的 Argo 版本、build 或 commit 不符")
		}
		current, err := i.compare(ctx, r.Target)
		if err != nil {
			return err
		}
		if current.Build == r.Target.Build {
			return errors.New("Argo 版本已改变，请重新检查")
		}
		if err := admitUpgrade(t, ""); err != nil {
			return err
		}
		if acknowledge != nil {
			if err := acknowledge(exe); err != nil {
				return err
			}
		}
		instance, err := readUpdateInstance(false, i.stoppedLink)
		if err != nil {
			return err
		}
		if instance != i {
			return errors.New("Argo 服务实例已改变，未切换版本")
		}
		return ctx.Err()
	}
	// Only a parent that understands PendingUpdate can publish on ExitUpgrade.
	if r.stageUpdates {
		return r.stage(ctx, check)
	}
	prepared := false
	dir, err := i.Layout.InstallChecked(r.Binary, r.Target.Version, r.SHA256, func(exe, savedPlain string) error {
		if err := check(exe); err != nil || i.PID == 0 {
			return err
		}
		prev := i.Exe
		if savedPlain != "" && sameFile(prev, i.Layout.Link) {
			prev = savedPlain
		}
		if err := i.prepareUpgrade(exe, prev, nil); err != nil {
			return err
		}
		prepared = true
		return nil
	})
	if err != nil {
		if prepared {
			err = errors.Join(err, os.Remove(supervise.UpgradeFile(i.superviseDir())))
		}
		return "", err
	}
	return filepath.Join(dir, binname.Name), nil
}

func (r updateRequest) stage(ctx context.Context, check func(string) error) (string, error) {
	i := r.Instance
	dir, err := i.Layout.StageChecked(r.Binary, r.Target.Version, r.SHA256, func(exe string) error {
		// Remember the installation we check, before waiting for the CLI's ACK.
		link, err := i.Layout.LinkIdentity()
		if err != nil {
			return err
		}
		if err := check(exe); err != nil {
			return err
		}
		p := &supervise.PendingUpdate{PID: i.PID, Version: r.Target.Version, SHA256: r.SHA256, Link: link}
		if err := i.prepareUpgrade(exe, i.Exe, p); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(err, os.Remove(supervise.UpgradeFile(i.superviseDir())))
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, binname.Name), nil
}

func (i updateInstance) prepareUpgrade(exe, prev string, pending *supervise.PendingUpdate) error {
	if prev == exe {
		prev = ""
	}
	u := supervise.Upgrade{Exe: exe, Previous: prev, At: time.Now().UTC(), Pending: pending}
	if err := supervise.WriteUpgrade(i.superviseDir(), u); err != nil {
		return fmt.Errorf("记录升级失败：%w", err)
	}
	return nil
}
