// Package iosscreenshottools provisions the screenshot executor on the host
// running Argo, independently of the Mac-owned USB bridge.
package iosscreenshottools

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"loom/internal/devicetools"
	"loom/internal/fetch"
)

const (
	ID            = "ios-screenshot"
	Version       = "11.52.1"
	PythonVersion = "3.13.17"
)

//go:embed requirements.txt
var requirements string

var spec = devicetools.Spec{
	ID: "pymobiledevice3", PublicID: ID, Version: Version,
	BinRelPaths: []string{"bin/python3"},
}

func Spec() devicetools.Spec { return spec }

func Resolve() (string, error) {
	active, cfg, err := spec.Active()
	if err != nil {
		return "", err
	}
	if cfg.Disabled {
		return "", fmt.Errorf("iOS 17.4+ 截图后端已禁用，请启用截图执行主机的设备工具")
	}
	if cfg.Path != "" {
		info, err := os.Stat(cfg.Path)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
			return "", fmt.Errorf("iOS 截图 Python 路径不可执行，请在截图执行主机设置中修复")
		}
		return cfg.Path, nil
	}
	if active.Version != Version && !strings.HasPrefix(active.Version, Version+"+") {
		return "", fmt.Errorf("iOS 截图需要 pymobiledevice3 %s，当前配置版本为 %s", Version, active.Version)
	}
	if path := active.InstalledBinary("bin/python3"); path != "" {
		return path, nil
	}
	return "", fmt.Errorf("缺少 iOS 17.4+ 截图后端 pymobiledevice3 %s；请在设置的「截图执行主机」中安装；截图不会自动安装依赖", Version)
}

const probe = `import importlib.metadata,sys
if importlib.metadata.version("pymobiledevice3") != "11.52.1": raise SystemExit(1)
from pymobiledevice3.remote.userspace_tunnel import UserspaceRsdTunnel
from pymobiledevice3.services.dvt.instruments.dvt_provider import DvtProvider
from pymobiledevice3.services.dvt.instruments.screenshot import Screenshot
`

// Validate runs an offline import/version probe; it never discovers a device.
func Validate(ctx context.Context, python string) error {
	info, err := os.Stat(python)
	if !filepath.IsAbs(python) || err != nil || !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
		return fmt.Errorf("请选择 Python 可执行文件的绝对路径")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "argo-ios-tool-probe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := runTool(ctx, python, privateEnvironment(dir), "-I", "-c", probe); err != nil {
		return fmt.Errorf("Python 环境必须完整提供 pymobiledevice3 %s 及其 userspace/DVT 依赖（离线检查失败）：%w", Version, err)
	}
	return nil
}

func privateEnvironment(dir string) []string {
	return []string{"HOME=" + dir, "TMPDIR=" + dir, "XDG_DATA_HOME=" + dir,
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LANG=C.UTF-8", "PIP_CONFIG_FILE=" + os.DevNull}
}

func toolCommand(ctx context.Context, python string, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, python, args...)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// venv may launch ensurepip. All subprocesses belong to this new group;
	// cancellation kills that owned group before the installation is removed.
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func runTool(ctx context.Context, python string, env []string, args ...string) error {
	cmd := toolCommand(ctx, python, env, args...)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Install is called only by an explicit authorized device-tools update.
// A generation directory gives venv its final absolute path from the start.
// Failed generations are removed; activation is the only visible switch.
func Install(ctx context.Context, client *http.Client) (string, error) {
	artifact, err := RuntimeFor(devicetools.CurrentPlatform())
	if err != nil {
		return "", err
	}
	return install(ctx, client, artifact, requirements)
}

// InstallLocked installs using a per-tool lock already acquired by the caller
// (e.g. handleDeviceToolsUpdate after TryAcquireLock).
func InstallLocked(ctx context.Context, client *http.Client, toolLock *devicetools.ToolLock) (string, error) {
	if toolLock == nil || toolLock.ID() != ID {
		return "", fmt.Errorf("未持有设备工具 %s 的安装锁", ID)
	}
	artifact, err := RuntimeFor(devicetools.CurrentPlatform())
	if err != nil {
		return "", err
	}
	return installLocked(ctx, client, artifact, requirements)
}

func install(ctx context.Context, client *http.Client, artifact devicetools.Artifact, lock string) (string, error) {
	toolLock, err := devicetools.AcquireLock(ctx, ID)
	if err != nil {
		return "", err
	}
	defer toolLock.Release()
	return installLocked(ctx, client, artifact, lock)
}

func installLocked(ctx context.Context, client *http.Client, artifact devicetools.Artifact, lock string) (string, error) {
	dir, err := devicetools.DataDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	root, err := os.MkdirTemp(dir, spec.ID+"-"+Version+"+")
	if err != nil {
		return "", err
	}
	complete := false
	defer func() {
		if !complete {
			os.RemoveAll(root)
		}
	}()
	archive, err := devicetools.Download(ctx, client, artifact, root)
	if err != nil {
		return "", fmt.Errorf("下载固定 Python runtime：%w", err)
	}
	defer os.Remove(archive)
	if err := extractRuntime(archive, filepath.Join(root, "runtime")); err != nil {
		return "", err
	}
	basePython := filepath.Join(root, "runtime", "python", "bin", "python3")
	work := filepath.Join(root, ".install")
	if err := os.Mkdir(work, 0700); err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	env := privateEnvironment(work)
	if err := runTool(ctx, basePython, env, "-I", "-m", "venv", root); err != nil {
		return "", fmt.Errorf("创建私有 Python 环境：%w", err)
	}
	python := filepath.Join(root, "bin", "python3")
	lockPath := filepath.Join(root, "requirements.txt")
	if err := os.WriteFile(lockPath, []byte(lock), 0600); err != nil {
		return "", err
	}
	wheels := filepath.Join(work, "wheels")
	settings, err := fetch.LoadNetworkSettings()
	if err != nil {
		return "", err
	}
	proxy, _, _, err := settings.Configured()
	if err != nil {
		return "", err
	}
	if proxy != nil {
		env = append(env, "HTTPS_PROXY="+proxy.String(), "HTTP_PROXY="+proxy.String())
	}
	env = append(env, "NO_PROXY="+strings.Join(settings.NoProxyList(), ","))
	if err := runTool(ctx, python, env, "-I", "-m", "pip", "--isolated", "download", "--disable-pip-version-check", "--no-input", "--no-cache-dir", "--index-url", "https://pypi.org/simple", "--require-hashes", "--only-binary=:all:", "--dest", wheels, "-r", lockPath); err != nil {
		return "", fmt.Errorf("下载固定截图依赖失败（检查服务主机网络设置，未激活）：%w", err)
	}
	if err := runTool(ctx, python, privateEnvironment(work), "-I", "-m", "pip", "--isolated", "install", "--disable-pip-version-check", "--no-input", "--no-cache-dir", "--no-compile", "--no-index", "--find-links", wheels, "--require-hashes", "--only-binary=:all:", "--report", filepath.Join(root, "install-report.json"), "-r", lockPath); err != nil {
		return "", fmt.Errorf("离线安装固定截图依赖失败（未激活）：%w", err)
	}
	if err := Validate(ctx, python); err != nil {
		return "", err
	}
	notice, _ := json.MarshalIndent(map[string]any{"python": PythonVersion + "+20261021", "runtime": artifact, "pymobiledevice3": Version, "upstream": "https://pypi.org/project/pymobiledevice3/11.52.1/", "license": "GPL-3.0-or-later; runtime and dependency licenses retained in runtime/ and site-packages/*dist-info/"}, "", "  ")
	if err := os.WriteFile(filepath.Join(root, "THIRD-PARTY-NOTICES.json"), notice, 0600); err != nil {
		return "", err
	}
	active := spec
	active.Version = strings.TrimPrefix(filepath.Base(root), spec.ID+"-")
	if err := active.Activate(); err != nil {
		return "", err
	}
	complete = true
	return python, nil
}
