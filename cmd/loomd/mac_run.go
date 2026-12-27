package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"loom/internal/agent/model"
	"loom/internal/control"
	"loom/internal/mac"
)

func macRunMain(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("argo mac run", flag.ContinueOnError)
	timeout := f.Duration("timeout", 10*time.Minute, "执行超时，最多 1 小时")
	if err := parseCommand(f, args); err != nil {
		return err
	}
	if f.NArg() == 0 || *timeout <= 0 || *timeout > time.Hour {
		return macUsageErr("用法：argo mac run [--timeout 10m] <Mac 工具名称或绝对路径> [参数…]")
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout+2*time.Minute)
	defer cancel()
	argv := append([]string{}, f.Args()[1:]...)
	params := map[string]any{"tool": f.Arg(0), "argv": argv, "timeoutMs": timeout.Milliseconds()}
	stdout, stderr := macOutput{target: os.Stdout}, macOutput{target: os.Stderr}
	defer stdout.close()
	defer stderr.close()
	var reply mac.Reply
	err := control.CallStreamContext(ctx, "mac.run", params, &reply, func(ctx context.Context, c control.Chunk) error {
		if c.Stream == "stderr" {
			return stderr.write(ctx, c.Data)
		}
		return stdout.write(ctx, c.Data)
	})
	if err != nil {
		return enrichMacRunError(f.Arg(0), err)
	}
	var result struct {
		ExitCode *int   `json:"exitCode"`
		Warning  string `json:"warning"`
	}
	if err := json.Unmarshal(reply.Result, &result); err != nil || result.ExitCode == nil || *result.ExitCode < 0 || *result.ExitCode > 255 {
		return fmt.Errorf("Mac 工具未返回有效退出码")
	}
	if result.Warning != "" {
		printMacRunDiagnostic("argo: " + result.Warning)
	}
	if *result.ExitCode != 0 {
		return &control.Error{Msg: fmt.Sprintf("Mac 工具退出码 %d", *result.ExitCode), Code: *result.ExitCode}
	}
	return nil
}

const macRunSplitArgsHint = "（提示：mac run 按参数数组直接执行，不经过 shell；请把命令与参数拆开传，例如：argo mac run -- sh -c '...'）"

func enrichMacRunError(tool string, err error) error {
	if err == nil || strings.HasPrefix(tool, "/") || !strings.ContainsAny(tool, " \t\r\n") {
		return err
	}
	msg := err.Error()
	if strings.Contains(msg, "不经过 shell") {
		return err
	}
	if !strings.Contains(msg, "请使用 Mac 工具名称") && !strings.Contains(msg, "找不到可执行的 Mac 工具") && !strings.Contains(msg, "不在 Mac 允许列表中") {
		return err
	}
	return appendControlErrorHint(err, macRunSplitArgsHint)
}

// The stream context is canceled even on success. Give a slow reader time to
// drain the tail, but don't wait indefinitely on a stalled 2>&1 pipe.
func printMacRunDiagnostic(line string) {
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	out := macOutput{target: os.Stderr}
	defer out.close()
	_ = out.write(ctx, []byte(line+"\n"))
}

// Keep JSON plus its newline within one atomic pipe write. If the reader
// stalls, a deadline can then drop a line but cannot leave half a JSON value.
func macRunErrorJSON(line []byte, failure *control.Error) []byte {
	limit := macPipeBuf()
	if len(line) < limit {
		return line
	}
	if info, err := os.Stderr.Stat(); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return line
	}
	// Reserve space for the envelope. UTF-8 and JSON escaping may require a
	// shorter prefix than the first attempt, which fits plain ASCII.
	for n := limit - 64; len(line) >= limit; n /= 2 {
		line, _ = json.Marshal(map[string]any{
			"code":      failure.Code,
			"error":     model.Clip(failure.Msg, n),
			"truncated": true,
		})
	}
	return line
}

// CallStreamContext delivers chunks serially with one context for the stream.
// Open each output on first use and keep its cancellation hook across chunks.
type macOutput struct {
	target *os.File
	file   *os.File
	stop   func() bool
	raw    syscall.RawConn
	socket bool
}

func (o *macOutput) close() {
	if o.stop != nil {
		o.stop()
		o.file.Close()
	}
}

func (o *macOutput) write(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if o.file == nil && o.raw == nil {
		if err := o.open(ctx); err != nil {
			return err
		}
	}
	var n int
	var err error
	if o.file != nil {
		n, err = o.file.Write(data)
	} else if rawErr := o.raw.Write(func(fd uintptr) bool {
		n, err = writeMacStream(ctx, int(fd), data, o.socket)
		return true
	}); rawErr != nil {
		return rawErr
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, unix.EPIPE) && o.file != o.target {
		// Only os.File.Write on the original fd 1/2 applies Go's SIGPIPE
		// policy. Never replay bytes already accepted by the pipe.
		_, err = o.target.Write(data[n:])
	}
	return err
}

func (o *macOutput) open(ctx context.Context) error {
	info, err := o.target.Stat()
	if err != nil {
		return err
	}
	mode := info.Mode()
	if mode&(os.ModeNamedPipe|os.ModeCharDevice|os.ModeSocket) == 0 {
		o.file = o.target
		return nil
	}
	raw, err := o.target.SyscallConn()
	if err != nil {
		return err
	}
	o.socket = mode&os.ModeSocket != 0
	if !o.socket {
		if err := raw.Control(func(fd uintptr) {
			flags, err := unix.FcntlInt(fd, unix.F_GETFL, 0)
			if err != nil || flags&unix.O_ACCMODE == unix.O_RDONLY {
				// Let Write report the original error without polling a read end.
				o.file = o.target
				return
			}
			o.file = reopenMacOutput(fd, mode)
		}); err != nil {
			return err
		}
	}
	if o.file == nil {
		o.raw = raw
	} else if o.file != o.target {
		o.stop = context.AfterFunc(ctx, func() { o.file.SetWriteDeadline(time.Now()) })
	}
	return nil
}

// A dup would still share status flags with the parent and sibling writers.
// Linux procfs can give us an independent, pollable pipe or PTY slave. Never
// reopen arbitrary devices (opening a PTY master would create another PTY).
func reopenMacOutput(fd uintptr, mode os.FileMode) *os.File {
	if runtime.GOOS != "linux" {
		return nil
	}
	path := fmt.Sprintf("/proc/self/fd/%d", fd)
	if mode&os.ModeCharDevice != 0 {
		name, _ := os.Readlink(path)
		if !strings.HasPrefix(name, "/dev/pts/") || name == "/dev/pts/ptmx" {
			return nil
		}
	}
	f, _ := os.OpenFile(path, os.O_WRONLY|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	return f
}

func macPipeBuf() int {
	if runtime.GOOS == "linux" {
		return 4096
	}
	return 512 // POSIX minimum
}

// Sockets support per-send nonblocking I/O. For inherited pipes and devices
// that cannot be reopened, poll before small writes. Another writer can still
// consume the available space before a blocking write on those descriptors.
func writeMacStream(ctx context.Context, fd int, data []byte, socket bool) (int, error) {
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
	written := 0
	for written < len(data) {
		ready, err := unix.Poll(poll, 50)
		if ctx.Err() != nil {
			return written, ctx.Err()
		}
		if err == unix.EINTR || (err == nil && ready == 0) {
			continue
		}
		if err != nil {
			return written, err
		}
		var n int
		if socket {
			n, err = unix.SendmsgN(fd, data[written:], nil, nil, unix.MSG_DONTWAIT)
		} else {
			n, err = unix.Write(fd, data[written:min(written+macPipeBuf(), len(data))])
		}
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
		written += n
	}
	return written, nil
}
