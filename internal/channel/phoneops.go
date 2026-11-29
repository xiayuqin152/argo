package channel

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"os"
	"path"
	"strings"
	"time"
	"unicode/utf8"
)

// Phone operations that speak the adb smart-socket protocol directly over the
// channel socket. They never start or need a dev-machine adb binary: the Mac's
// adb server is the only side that runs adb.

// Limits keep one tool call from exhausting memory or the control line.
const (
	MaxExecOutput    = 1 << 20 // one shell/exec answer
	MaxDumpBytes     = 8 << 20 // raw uiautomator XML; the 4000-node cap is the effective bound
	MaxScreenshotPNG = 8 << 20 // read bound; the 32 Mpx cap bounds the decoded image
	maxSyncChunk     = 64 << 10
	maxRemotePath    = 4096
)

// emptyOutputHint is the next step when a command that always prints something
// came back with nothing: the adb connection ended before it finished.
const emptyOutputHint = "adb 连接在命令结束前就断了；重试一次，反复出现时在 Mac 上用 adb devices 确认手机仍显示 device，并重新插拔 USB 线"

// pngSignature is the 8-byte PNG file header.
var pngSignature = []byte("\x89PNG\r\n\x1a\n")

// ScreenshotPNG captures the device screen, validates it and returns the raw
// PNG plus its decoded image. One decode serves both validation and the MCP
// shrink path; the raw bytes let the CLI save the original.
func ScreenshotPNG(ctx context.Context, socket, serial string) ([]byte, image.Image, int, int, error) {
	res, err := runRaw(ctx, socket, serial, "screencap -p", MaxScreenshotPNG, "手机截图")
	if err != nil {
		return nil, nil, 0, 0, err
	}
	if res.tooLong {
		return nil, nil, 0, 0, fmt.Errorf("手机截图超过 8 MiB")
	}
	out := res.output()
	if out.Failed() {
		return nil, nil, 0, 0, &DeviceOutputError{
			Summary: fmt.Sprintf("screencap 失败（退出码 %d）", out.Exit),
			Hint:    "解锁并点亮屏幕后重试；确认手机没有被其他截屏/投屏占用。",
			Output:  out.said(1000),
		}
	}
	b := res.stdout
	// Some multi-display Android builds print a diagnostic before the PNG on
	// the legacy service's merged stdout/stderr. Keep binary validation below,
	// but exclude this bounded text prefix from the returned image.
	if start := bytes.Index(b, pngSignature); start > 0 && start <= 4096 && utf8.Valid(b[:start]) && !bytes.ContainsRune(b[:start], 0) {
		b = b[start:]
	}
	if len(b) == 0 {
		// screencap always prints a PNG or its own error text. On the legacy
		// service nothing at all means the connection ended before it ran;
		// blaming the screen state would send the user to the wrong place.
		if res.exitKnown {
			return nil, nil, 0, 0, &DeviceOutputError{
				Summary: "screencap 退出码 0 但没有输出任何截图数据",
				Hint:    "解锁并点亮屏幕后重试；确认手机没有被其他截屏/投屏占用。",
			}
		}
		return nil, nil, 0, 0, &DeviceOutputError{
			Summary: "手机没有返回任何截图数据",
			Hint:    emptyOutputHint,
		}
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		if !bytes.HasPrefix(b, pngSignature) {
			// Locked/off screens and screencap failures come back as text,
			// not PNG. Keep the device's own words for the user.
			return nil, nil, 0, 0, &DeviceOutputError{
				Summary: "手机没有返回 PNG 截图",
				Hint:    "解锁并点亮屏幕后重试；确认手机没有被其他截屏/投屏占用。",
				Output:  printable(b, 200),
			}
		}
		return nil, nil, 0, 0, fmt.Errorf("手机 PNG 头无法解析：%w", err)
	}
	if cfg.Width > 16384 || cfg.Height > 16384 || int64(cfg.Width)*int64(cfg.Height) > 32<<20 {
		return nil, nil, 0, 0, fmt.Errorf("截图尺寸超过 32 百万像素上限（%d×%d）", cfg.Width, cfg.Height)
	}
	img, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, nil, 0, 0, fmt.Errorf("手机 PNG 数据不完整：%w", err)
	}
	bounds := img.Bounds()
	return b, img, bounds.Dx(), bounds.Dy(), nil
}

// printable keeps the first n bytes of device text as one readable line.
func printable(b []byte, n int) string {
	if len(b) > n {
		b = b[:n]
	}
	return oneLine(strings.ToValidUTF8(string(b), "?"))
}

// syncFailMessage reads the payload of a FAIL reply (already in id+len).
func syncFailMessage(br *bufio.Reader, reply [8]byte) (string, bool) {
	if string(reply[:4]) != "FAIL" {
		return "", false
	}
	n := binary.LittleEndian.Uint32(reply[4:])
	if n > 4096 {
		n = 4096
	}
	msg := make([]byte, n)
	io.ReadFull(br, msg)
	return oneLine(strings.ToValidUTF8(string(msg), "?")), true
}

// PushFile copies a local file to remotePath on the device with the adb sync
// protocol (SEND/DATA/DONE). The remote file is created with mode 0644.
func PushFile(ctx context.Context, socket, serial, localPath, remotePath string) error {
	_, err := pushFile(ctx, socket, serial, localPath, remotePath)
	return err
}

// pushFile also reports whether the device connection was established. A
// cleanup must not run when no remote file could have been created.
func pushFile(ctx context.Context, socket, serial, localPath, remotePath string) (connected bool, err error) {
	if remotePath == "" || len(remotePath) > maxRemotePath || strings.ContainsRune(remotePath, 0) {
		return false, usage("手机上的目标路径无效")
	}
	f, err := os.Open(localPath)
	if err != nil {
		return false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !st.Mode().IsRegular() {
		return false, usage("APK 必须是普通文件")
	}
	c, err := DeviceStream(ctx, socket, serial, "sync:")
	if err != nil {
		return false, err
	}
	defer c.Close()
	connected = true
	br := bufio.NewReader(c)
	// adbd reports an open/write refusal as FAIL before it closes. If writing
	// fails, read that short reply so disk-full / read-only failures keep
	// their reason instead of surfacing as a broken pipe.
	failWrite := func(err error) error {
		c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		var reply [8]byte
		if _, rerr := io.ReadFull(br, reply[:]); rerr == nil {
			if msg, ok := syncFailMessage(br, reply); ok {
				return &DeviceOutputError{Summary: "手机拒绝了 APK", Hint: "确认设备存储空间和 /data/local/tmp 是否可写后重试。", Output: msg}
			}
		}
		return fmt.Errorf("推送 APK 失败：%w", err)
	}
	spec := remotePath + ",0644"
	var head [8]byte
	copy(head[:4], "SEND")
	binary.LittleEndian.PutUint32(head[4:], uint32(len(spec)))
	if _, err := c.Write(head[:]); err != nil {
		return connected, failWrite(err)
	}
	if _, err := io.WriteString(c, spec); err != nil {
		return connected, failWrite(err)
	}
	buf := make([]byte, maxSyncChunk)
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			var data [8]byte
			copy(data[:4], "DATA")
			binary.LittleEndian.PutUint32(data[4:], uint32(n))
			if _, err := c.Write(data[:]); err != nil {
				return connected, failWrite(err)
			}
			if _, err := c.Write(buf[:n]); err != nil {
				return connected, failWrite(err)
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return connected, fmt.Errorf("读取 APK 失败：%w", rerr)
		}
	}
	var done [8]byte
	copy(done[:4], "DONE")
	binary.LittleEndian.PutUint32(done[4:], uint32(st.ModTime().Unix()))
	if _, err := c.Write(done[:]); err != nil {
		return connected, failWrite(err)
	}
	var reply [8]byte
	if _, err := io.ReadFull(br, reply[:]); err != nil {
		return connected, fmt.Errorf("手机没有确认 APK 已收到：%w", err)
	}
	switch string(reply[:4]) {
	case "OKAY":
		return connected, nil
	case "FAIL":
		if msg, ok := syncFailMessage(br, reply); ok {
			return connected, &DeviceOutputError{Summary: "手机拒绝了 APK", Hint: "确认设备存储空间和 /data/local/tmp 是否可写后重试。", Output: msg}
		}
		return connected, errors.New("手机拒绝了 APK（没有给出原因）")
	}
	return connected, fmt.Errorf("手机返回了无法识别的同步回复：%q", reply[:4])
}

// UINode is the trimmed accessibility tree of one screen.
type UINode struct {
	Class     string   `xml:"class,attr"`
	Text      string   `xml:"text,attr"`
	Desc      string   `xml:"content-desc,attr"`
	ID        string   `xml:"resource-id,attr"`
	Clickable string   `xml:"clickable,attr"`
	Enabled   string   `xml:"enabled,attr"`
	Checked   string   `xml:"checked,attr"`
	Bounds    string   `xml:"bounds,attr"`
	Children  []UINode `xml:"node"`
}

// DumpUITree runs uiautomator dump on the device, reads the XML back and
// returns a trimmed, line-per-node rendering. Only presentation attributes
// that help an Agent locate a control are kept.
func DumpUITree(ctx context.Context, socket, serial string, maxNodes int) (string, error) {
	if maxNodes <= 0 {
		maxNodes = 4000
	}
	// A unique remote file keeps concurrent calls (two sessions, or one Agent
	// issuing two dumps) from overwriting and deleting each other's XML.
	remote := fmt.Sprintf("/data/local/tmp/argo-ui-%d.xml", time.Now().UnixNano())
	// Keep stderr: a locked screen or another UiAutomation owner explains the
	// failure in dump's own words. The exit code is dump's, not rm's. The raw
	// limit is larger than the node cap (4000 nodes x ~450 B ≈ 1.8 MiB), so
	// `max` is the binding limit.
	cmd := "uiautomator dump " + remote + " 2>&1; rc=$?; cat " + remote + " 2>&1; rm -f " + remote + "; exit $rc"
	res, err := runRaw(ctx, socket, serial, cmd, MaxDumpBytes, "手机命令")
	if err != nil {
		return "", err
	}
	if res.tooLong {
		return "", outputLimitError(MaxDumpBytes)
	}
	o := res.output()
	out := o.Stdout
	if o.Failed() {
		return "", &DeviceOutputError{
			Summary: fmt.Sprintf("uiautomator dump 失败（退出码 %d），手机没有返回界面树", o.Exit),
			Hint:    "解锁并点亮屏幕后重试；锁屏、熄屏或已有 UiAutomation 占用时无法读取界面树。",
			Output:  o.said(1000),
		}
	}
	start := strings.Index(out, "<?xml")
	if start < 0 {
		start = strings.Index(out, "<hierarchy")
	}
	if start < 0 {
		if strings.TrimSpace(out) == "" && !o.ExitKnown {
			// dump prints either its result path or an error, so silence on the
			// legacy service means the command never ran to the end.
			return "", &DeviceOutputError{Summary: "uiautomator dump 没有任何输出", Hint: emptyOutputHint}
		}
		return "", &DeviceOutputError{
			Summary: "uiautomator dump 失败，手机没有返回界面树",
			Hint:    "解锁并点亮屏幕后重试；锁屏、熄屏或已有 UiAutomation 占用时无法读取界面树。",
			Output:  clip(o.Stdout+o.Stderr, 1000),
		}
	}
	var root UINode
	if err := xml.Unmarshal([]byte(out[start:]), &root); err != nil {
		return "", fmt.Errorf("界面树无法解析（设备返回了 %d 字节）：%v", len(out), err)
	}
	var b strings.Builder
	n := 0
	var walk func(node UINode, depth int)
	walk = func(node UINode, depth int) {
		if n >= maxNodes || b.Len() > 256<<10 {
			return
		}
		n++
		b.WriteString(strings.Repeat("  ", depth))
		b.WriteString(node.Class)
		if node.ID != "" {
			b.WriteString(" id=" + node.ID)
		}
		if node.Text != "" {
			b.WriteString(" text=" + quoteAttr(oneLine(node.Text)))
		}
		if node.Desc != "" {
			b.WriteString(" desc=" + quoteAttr(oneLine(node.Desc)))
		}
		if node.Bounds != "" {
			b.WriteString(" bounds=" + node.Bounds)
		}
		if node.Clickable == "true" {
			b.WriteString(" clickable")
		}
		if node.Enabled == "false" {
			b.WriteString(" disabled")
		}
		if node.Checked == "true" {
			b.WriteString(" checked")
		}
		b.WriteByte('\n')
		for _, child := range node.Children {
			walk(child, depth+1)
		}
	}
	walk(root, 0)
	if n >= maxNodes || b.Len() > 256<<10 {
		b.WriteString("…（界面树已截断）\n")
	}
	return b.String(), nil
}

func quoteAttr(s string) string {
	if strings.ContainsAny(s, " \t\n\"=") {
		return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	}
	return s
}

// oneLine keeps the rendered tree one line per node and bounds long labels.
func oneLine(s string) string {
	s = strings.NewReplacer("\n", " ", "\r", " ", "\t", " ").Replace(s)
	return clip(s, 300)
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// InstallAPK pushes apk to the device and runs `pm install -r`. It returns the
// package manager output; failure is reported with that output.
func InstallAPK(ctx context.Context, socket, serial, apk string) (string, error) {
	st, err := os.Stat(apk)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", usage("APK 必须是普通文件")
	}
	remote := path.Join("/data/local/tmp", fmt.Sprintf("argo-%d-%s", time.Now().UnixNano(), path.Base(apk)))
	// Registered before the push: a push can fail after writing a partial
	// file (the reply is lost), so cleanup must run even when PushFile errors.
	cleanup := func() error {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		o, err := Run(cleanupCtx, socket, serial, "rm -f "+ShellQuote(remote))
		if err != nil {
			return err
		}
		return o.Err("rm -f 失败")
	}
	connected, pushErr := pushFile(ctx, socket, serial, apk, remote)
	var out Output
	var runErr error
	if pushErr == nil {
		out, runErr = Run(ctx, socket, serial, "pm install -r "+ShellQuote(remote))
	}
	// Clean only when a remote file may exist. Without a connection the
	// cleanup would fail for the same reason and only repeat the error.
	var cleanupErr error
	if connected {
		cleanupErr = cleanup()
	}
	if pushErr != nil {
		return "", withCleanup(pushErr, cleanupErr)
	}
	text := out.Stdout + out.Stderr
	if runErr != nil {
		return text, withCleanup(runErr, cleanupErr)
	}
	if out.Failed() || !strings.Contains(text, "Success") {
		de := &DeviceOutputError{
			Summary: "安装失败",
			Hint:    "确认 APK 与设备架构/签名兼容、设备存储空间足够，并在手机上允许安装。",
			Output:  clip(text, 1000),
		}
		return text, withCleanup(de, cleanupErr)
	}
	if cleanupErr != nil {
		text += "\n（已安装；清理手机上的临时 APK 失败：" + cleanupErr.Error() + "）"
	}
	return text, nil
}

// withCleanup keeps a cleanup failure visible without replacing the original
// install/push failure. DeviceOutputError carries it as its own field: explain
// formats that error type directly, so wrapping the text in fmt.Errorf would
// be dropped.
func withCleanup(err, cleanupErr error) error {
	if cleanupErr == nil {
		return err
	}
	var de *DeviceOutputError
	if errors.As(err, &de) {
		de.Cleanup = clip(cleanupErr.Error(), 300)
		return err
	}
	return fmt.Errorf("%w；清理手机上的临时 APK 失败：%v", err, cleanupErr)
}

// ShellQuote quotes one argument for adbd's `sh -c` command string.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}
