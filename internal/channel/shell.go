package channel

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"

	"loom/internal/control"
)

// One-shot commands on the phone speak adb's shell protocol v2 when the phone
// has it: stdout, stderr and the exit code come back as separate packets, so
// success is the command's own exit status and a command that was cut short
// (no exit packet) is an error, not silence. Phones without the feature
// (adb before Android 7) get the legacy exec: service, which has no exit code;
// the result says so.

const (
	featureShellV2 = "shell_v2"
	shellV2Service = "shell,v2,raw:" // raw: no pty, so binary output (screencap) is untouched
)

// MaxCommandBytes is the longest command one adb request can carry (the length
// prefix is four hex digits).
const MaxCommandBytes = 0xFFFF - len(shellV2Service)

// Packet ids of the shell protocol (AOSP adb/shell_protocol.h).
const (
	shellIDStdout     = 1
	shellIDStderr     = 2
	shellIDExit       = 3
	shellIDCloseStdin = 4
)

const (
	maxShellPacket = 1 << 20 // adbd sends at most 64 KiB; anything larger is not this protocol
	maxStderrBytes = 64 << 10
)

// Output is what one finished device command produced.
type Output struct {
	Stdout string
	// Stderr is separate only with shell v2; the legacy service merges it into Stdout.
	Stderr string
	Exit   int
	// ExitKnown is false on a phone without shell v2: the legacy service
	// reports no exit code, so success cannot be told from silence.
	ExitKnown bool
}

// Failed reports a command that ran and exited non-zero.
func (o Output) Failed() bool { return o.ExitKnown && o.Exit != 0 }

// Err is nil unless the command exited non-zero; then it carries what the
// command said, under summary.
func (o Output) Err(summary string) error {
	if !o.Failed() {
		return nil
	}
	return &DeviceOutputError{Summary: fmt.Sprintf("%s（退出码 %d）", summary, o.Exit), Output: o.said(2000)}
}

// said is the command's own words (stderr first), bounded for an error line.
func (o Output) said(n int) string {
	var parts []string
	if s := strings.TrimSpace(o.Stderr); s != "" {
		parts = append(parts, s)
	}
	if s := strings.TrimSpace(o.Stdout); s != "" {
		parts = append(parts, s)
	}
	return clip(strings.ToValidUTF8(strings.Join(parts, "\n"), "?"), n)
}

// Run executes one command through the phone's shell and returns what it
// printed and how it ended. The command string is handed to the device's
// shell by adbd; callers must quote arguments that need it. A non-zero exit
// is a result (see Output.Err), not an error here.
func Run(ctx context.Context, socket, serial, command string) (Output, error) {
	res, err := runRaw(ctx, socket, serial, command, MaxExecOutput, "手机命令")
	if err != nil {
		return Output{}, err
	}
	if res.tooLong {
		return Output{}, outputLimitError(MaxExecOutput)
	}
	return res.output(), nil
}

func outputLimitError(limit int64) error {
	return &control.Error{Msg: fmt.Sprintf("手机命令输出超过 %d KiB，已截断；请缩小命令范围", limit>>10), Code: control.CodeFailed}
}

type rawResult struct {
	stdout, stderr []byte
	exit           int
	exitKnown      bool
	tooLong        bool // stdout reached the limit; stdout holds its first limit bytes
	stderrCut      bool // stderr passed maxStderrBytes; the rest was dropped
}

func (r rawResult) output() Output {
	stderr := string(r.stderr)
	if r.stderrCut {
		stderr += "\n…（stderr 超过 64 KiB，已截断）"
	}
	return Output{Stdout: string(r.stdout), Stderr: stderr, Exit: r.exit, ExitKnown: r.exitKnown}
}

// deviceFeatures is the feature list the phone advertised to the adb server
// (host:features answers from the server's own record, no device round trip).
func deviceFeatures(ctx context.Context, socket, serial string) (map[string]bool, error) {
	req := "host:features"
	if serial != "" {
		if !ValidSerial(serial) {
			return nil, usage("设备序列号无效：%q", serial)
		}
		req = "host-serial:" + serial + ":features"
	}
	list, err := Query(ctx, socket, req)
	if err != nil {
		var failure adbFailure
		if errors.As(err, &failure) {
			// Old adb servers do not implement the features host service.
			// Only an explicit unsupported-service reply permits legacy exec;
			// device selection failures and broken channels still propagate.
			msg := strings.ToLower(strings.TrimSpace(string(failure)))
			if msg == "unknown host service" || strings.HasPrefix(msg, "unknown host service:") || msg == "unknown service" || msg == "unknown service: features" {
				return nil, nil
			}
		}
		return nil, DeviceError(err)
	}
	features := map[string]bool{}
	for _, f := range strings.Split(list, ",") {
		if f = strings.TrimSpace(f); f != "" {
			features[f] = true
		}
	}
	return features, nil
}

// runRaw runs command with at most limit bytes of stdout. what names the
// operation in errors ("手机命令", "手机截图").
func runRaw(ctx context.Context, socket, serial, command string, limit int64, what string) (rawResult, error) {
	if strings.TrimSpace(command) == "" {
		return rawResult{}, usage("命令不能为空")
	}
	if len(command) > MaxCommandBytes {
		return rawResult{}, usage("手机命令过长（上限 %d 字节）", MaxCommandBytes)
	}
	features, err := deviceFeatures(ctx, socket, serial)
	if err != nil {
		return rawResult{}, err
	}
	v2 := features[featureShellV2]
	service := "exec:" + command
	if v2 {
		service = shellV2Service + command
	}
	c, err := DeviceStream(ctx, socket, serial, service)
	if err != nil {
		return rawResult{}, err
	}
	defer c.Close()
	// Never half-close after the request. The legacy services have no
	// stdin-EOF message: the adb server treats the client's shutdown as the end
	// of the whole stream and tells the phone to close it, which kills the
	// command. Shell builtins that finish at once still print; any external
	// binary, `input`, screencap and uiautomator come back with zero bytes and
	// no error. With shell v2 stdin is closed in-band instead (a packet), which
	// is what `adb shell < /dev/null` does.
	var writeErr error
	if v2 {
		_, writeErr = c.Write([]byte{shellIDCloseStdin, 0, 0, 0, 0})
	}
	var res rawResult
	var readErr error
	if v2 {
		res, readErr = readShellV2(c, limit)
	} else {
		var b []byte
		b, readErr = io.ReadAll(io.LimitReader(c, limit+1))
		res.tooLong = int64(len(b)) > limit
		if res.tooLong {
			b = b[:limit]
		}
		res.stdout = b
	}
	if res.tooLong {
		return res, nil
	}
	if readErr != nil {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return rawResult{}, fmt.Errorf("%s超时：%w", what, ctx.Err())
			}
			return rawResult{}, fmt.Errorf("%s已取消：%w", what, ctx.Err())
		}
		return rawResult{}, fmt.Errorf("%s连接中断：%w", what, readErr)
	}
	if v2 && !res.exitKnown {
		// The stream ended without the exit packet: the command did not finish.
		said := res.output().said(1000)
		if writeErr != nil && said == "" {
			said = "向手机发送请求失败：" + writeErr.Error()
		}
		return rawResult{}, &DeviceOutputError{Summary: what + "没有返回退出码，连接在命令结束前就断了", Hint: emptyOutputHint, Output: said}
	}
	return res, nil
}

// readShellV2 reads shell-protocol packets until the exit packet or the end of
// the stream. A clean end without an exit packet returns exitKnown=false.
func readShellV2(r io.Reader, limit int64) (rawResult, error) {
	var res rawResult
	var head [5]byte
	var buf []byte
	for {
		if _, err := io.ReadFull(r, head[:]); err != nil {
			if err == io.EOF {
				return res, nil
			}
			return res, err
		}
		n := int(binary.LittleEndian.Uint32(head[1:]))
		if n > maxShellPacket {
			return res, fmt.Errorf("手机返回了无法识别的 shell 分包（长度 %d）", n)
		}
		if cap(buf) < n {
			buf = make([]byte, n)
		}
		data := buf[:n]
		if _, err := io.ReadFull(r, data); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return res, err
		}
		switch head[0] {
		case shellIDStdout:
			if int64(len(res.stdout))+int64(n) > limit {
				res.stdout = append(res.stdout, data[:limit-int64(len(res.stdout))]...)
				res.tooLong = true
				return res, nil
			}
			res.stdout = append(res.stdout, data...)
		case shellIDStderr:
			room := maxStderrBytes - len(res.stderr)
			res.stderr = append(res.stderr, data[:min(n, max(room, 0))]...)
			res.stderrCut = res.stderrCut || n > room
		case shellIDExit:
			if n != 1 {
				return res, fmt.Errorf("手机返回了无法识别的 shell 退出码分包（长度 %d）", n)
			}
			res.exit, res.exitKnown = int(data[0]), true
			return res, nil
		default:
			return res, fmt.Errorf("手机返回了无法识别的 shell 分包（类型 %d）", head[0])
		}
	}
}
