package ios

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"loom/internal/iosscreenshottools"
)

const rsdScreenshotBackendVersion = iosscreenshottools.Version

// The adapter only orchestrates upstream public APIs; RSD, DTX and the
// userspace network stack belong to pymobiledevice3 and its dependencies.
//
//go:embed rsd_screenshot.py
var rsdScreenshotAdapter string

func rsdScreenshotVersion(version string) bool {
	parts := strings.Split(version, ".")
	if len(parts) < 2 {
		return false
	}
	values := make([]int, len(parts))
	for i, part := range parts {
		if part == "" {
			return false
		}
		for _, c := range part {
			if c < '0' || c > '9' {
				return false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return false
		}
		values[i] = n
	}
	return values[0] > 17 || (values[0] == 17 && values[1] >= 4)
}

// limitedDiagnostics drains stderr without allocating unbounded memory.
type limitedDiagnostics struct{ buffer bytes.Buffer }

func (b *limitedDiagnostics) Write(p []byte) (int, error) {
	n := len(p)
	if left := 4096 - b.buffer.Len(); left > 0 {
		b.buffer.Write(p[:min(left, n)])
	}
	return n, nil
}

func (b *limitedDiagnostics) String() string { return b.buffer.String() }

func captureRSDScreenshot(ctx context.Context, socket string, device Device) ([]byte, error) {
	if device.Connection != "USB" {
		return nil, fmt.Errorf("iOS 17.4+ 截图需要通过 USB 连接所选 iPhone")
	}
	// pymobiledevice3 interprets ':' as a TCP endpoint. This entrypoint only
	// accepts the existing authorized Unix socket, never a host/port or default.
	if !filepath.IsAbs(socket) || strings.Contains(socket, ":") || device.UDID == "" {
		return nil, fmt.Errorf("iOS 截图缺少有效的授权 USB socket 或设备序列号")
	}
	python, err := iosscreenshottools.Resolve()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "argo-ios-screenshot-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	output := filepath.Join(dir, "screenshot.png")
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-I", "-c", rsdScreenshotAdapter, device.UDID, socket, output)
	// No inherited transport overrides, Python modules, credentials, pairing
	// cache or proxy settings. The authorized socket is the only device source.
	cmd.Env = []string{
		"HOME=" + dir, "TMPDIR=" + dir, "XDG_DATA_HOME=" + dir,
		"USBMUXD_SOCKET_ADDRESS=" + socket, "LANG=C.UTF-8",
	}
	cmd.Dir = dir
	cmd.Stdout = io.Discard
	var diagnostics limitedDiagnostics
	cmd.Stderr = &diagnostics
	// asyncio unwinds the DVT and userspace tunnel on SIGINT. A wedged helper
	// is killed after two seconds; Run always waits and reaps the process.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("iOS RSD 截图已取消：%w", ctx.Err())
		}
		return nil, fmt.Errorf("iOS RSD 截图失败（pymobiledevice3 %s）：%w %s；请解锁 iPhone、开启开发者模式，并用 Xcode 准备开发者镜像后重试", rsdScreenshotBackendVersion, err, strings.TrimSpace(diagnostics.String()))
	}
	info, err := os.Lstat(output)
	if err != nil {
		return nil, fmt.Errorf("iOS RSD 截图没有生成 PNG：%w", err)
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 16<<20 {
		return nil, fmt.Errorf("iOS RSD 截图不是普通文件，或数据缺失、超过 16 MiB")
	}
	f, err := os.Open(output)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (16<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 16<<20 || !bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return nil, fmt.Errorf("iOS RSD 截图数据不是 PNG，或超过 16 MiB")
	}
	// phone.runIOS applies the existing dimension checks, PNG decoding,
	// resizing and output permissions to this data just like screenshotr.
	return data, nil
}
