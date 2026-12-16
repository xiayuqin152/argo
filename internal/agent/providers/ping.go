package providers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"encoding/json"

	"loom/internal/agent/model"
)

// What a connectivity check found (PingResult.Kind).
const (
	PingOK       = "ok"       // the model answered
	PingStart    = "start"    // the CLI itself did not run: not installed, not executable, or it exited before it asked the model anything
	PingAuth     = "auth"     // the model service refused the credentials (401/403, not logged in, no key)
	PingUpstream = "upstream" // the model service or the way to it failed (429, 5xx, overloaded, refused, no route)
	PingTimeout  = "timeout"  // nothing came back in time and the CLI had reported no failure
	PingFailed   = "failed"   // the model service answered with another error (unknown model, bad request)
)

// PingResult is one connectivity check of a CLI (docs/api.md v1.23 「体检」 and
// its section 「CLI 连通探测」): a single headless prompt asking for "pong". It
// spends a little quota, so it runs only when the user clicks or approves.
type PingResult struct {
	CLI    string `json:"cli"`
	OK     bool   `json:"ok"`
	Kind   string `json:"kind"`
	Status int    `json:"status,omitempty"` // the HTTP status the CLI reported, when it reported one
	Ms     int64  `json:"ms"`
	Reply  string `json:"reply"`
	Error  string `json:"error,omitempty"`
}

const pingPrompt = "只回复 pong 这一个词，不要调用任何工具。"

// pingRetryLimit is how many retries of a failing call the check watches
// before it stops the CLI and reports. A CLI retries a refused call itself
// (Claude Code ten times with growing delays, measured on 2.1.289: minutes
// before it says anything on its own), so waiting for its verdict would turn
// every 401 or 503 into a timeout. Two failures in a row with the same
// status are the answer; a call that fails once and then succeeds is not
// reported as a failure.
const pingRetryLimit = 2

// PingCLI sends the ping prompt to cli and waits for its reply (bounded by
// ctx). It starts the CLI the way a task does (the profile's own executable,
// arguments, login-shell alias and declared native home), in a private
// temporary directory, with no tools, and leaves no session behind: the check
// is neither a transcript in the user's history nor usage in the statistics.
func PingCLI(ctx context.Context, cli string) (PingResult, error) {
	p, err := TaskProfile(cli)
	if err != nil {
		return PingResult{}, err
	}
	res := PingResult{CLI: p.Name}
	if p.NativeHome != "" {
		p.NativeHome, _, err = taskHome(p)
		if err != nil {
			return res, err
		}
	}
	dir, err := os.MkdirTemp("", "loom-ping-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(dir)
	output := filepath.Join(dir, "reply.txt")
	args := append([]string(nil), p.Args...)
	switch p.Engine {
	case "claude":
		args = append(args, "--print", "--output-format", "stream-json", "--verbose", "--permission-mode", "dontAsk", "--no-session-persistence", "--tools", "")
	case "codex":
		cliOutput, err := codexLastMessagePath(output)
		if err != nil {
			return res, err
		}
		args = append(args, "exec", "--json", "--skip-git-repo-check", "--ephemeral", "--sandbox", "read-only", "-C", dir, "-o", cliOutput, "-")
	default:
		return res, fmt.Errorf("%s (engine %s) is not a Claude or Codex CLI", p.Name, p.Engine)
	}
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	stream := &pingStream{engine: p.Engine, stop: stop}
	var cmd *exec.Cmd
	if p.Alias {
		argv := LoginShellCommand(append([]string{p.Command}, args...), TaskProfileEnvironment(nil, p)...)
		argv = headlessAliasCommand(argv, dir, "")
		cmd = exec.CommandContext(runCtx, argv[0], argv[1:]...)
	} else {
		command, err := Executable(p)
		if err != nil {
			res.Kind, res.Error = PingStart, p.Command+" 不在 PATH 上，也不在 ~/.local/bin"
			return res, nil
		}
		cmd = exec.CommandContext(runCtx, command, args...)
	}
	cmd.Dir = dir
	cmd.Env = TaskProfileEnvironment(ChildEnvironment(os.Environ()), p)
	cmd.Stdin = strings.NewReader(pingPrompt)
	stderr := &limitedBuffer{}
	cmd.Stdout, cmd.Stderr = stream, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A stopped or cancelled ping ends the wrapper's whole group.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	start := time.Now()
	runErr := cmd.Run()
	res.Ms = time.Since(start).Milliseconds()
	stream.flush()
	reply := stream.reply
	if p.Engine == "codex" {
		if b, err := os.ReadFile(output); err == nil {
			reply = string(b)
		}
	}
	v := stream.verdict(errors.Is(ctx.Err(), context.DeadlineExceeded), runErr, stderr.String(), strings.TrimSpace(reply))
	res.Kind, res.Status = v.Kind, v.Status
	if v.Kind == PingOK {
		res.OK, res.Reply = true, model.Clip(model.OneLine(reply), 200)
		return res, nil
	}
	res.Error = model.Clip(model.OneLine(v.Text), 400)
	return res, nil
}

// pingVerdict is what the CLI's events say about how a check ended.
type pingVerdict struct {
	Kind   string
	Status int
	Text   string
}

var (
	// A status the CLIs write into an error's text: Codex 「unexpected status
	// 401 Unauthorized」 and 「last status: 429 Too Many Requests」, Claude 「API
	// Error: 400 …」.
	pingTextStatus = regexp.MustCompile(`(?i)(?:unexpected status|last status:?|api error:?|http/[\d.]+)\s*(\d{3})\b`)
	// The credentials, not the service: Claude 「Not logged in · Please run
	// /login」, Codex 「Missing environment variable: `KEY`」.
	pingAuthText = regexp.MustCompile(`(?i)not logged in|/login|missing environment variable|invalid[ _-]api[ _-]key|unauthori[sz]ed|authentication_error|permission_error`)
	// The service or the way to it, for a failure that names no status:
	// Codex 「Reconnecting... waiting for network (Connection failed: error
	// sending request)」.
	pingUpstreamText = regexp.MustCompile(`(?i)waiting for network|connection failed|error sending request|connection refused|ECONNREFUSED|ENOTFOUND|EAI_AGAIN|getaddrinfo|no such host|timed out|stream disconnected|overloaded|rate.?limit|service unavailable|bad gateway|too many requests`)
	// Claude's error kinds (api_retry events and API-error messages) that are
	// the service's, not the request's.
	pingUpstreamKinds = map[string]bool{"rate_limit": true, "server_error": true, "overloaded": true}
)

// pingFailure decides a failure from the status the CLI reported (0: none),
// its own error kind ("": none) and its text.
func pingFailure(status int, native, text string) pingVerdict {
	if status == 0 {
		if m := pingTextStatus.FindStringSubmatch(text); m != nil {
			status, _ = strconv.Atoi(m[1])
		}
	}
	v := pingVerdict{Status: status, Text: text}
	switch {
	case status == 401 || status == 403 || native == "authentication_failed" || pingAuthText.MatchString(text):
		v.Kind = PingAuth
	case status == 429 || status >= 500 || pingUpstreamKinds[native] || pingUpstreamText.MatchString(text):
		v.Kind = PingUpstream
	default:
		v.Kind = PingFailed
	}
	return v
}

// pingStream reads the CLI's event stream (Claude stream-json, codex exec
// --json) while it runs; stop ends the CLI once a failure has been seen
// pingRetryLimit times. It is written by the one goroutine exec copies the
// CLI's stdout with and read after Run returns.
type pingStream struct {
	engine string
	stop   func()

	buf     []byte
	raw     string // the last line that was not an event: a wrapper's own words
	native  string // Claude: the error kind of the last API-error message
	last    string // Codex: the last error message
	retries int
	retry   pingVerdict // the last failure the CLI retried
	done    bool
	result  pingVerdict // the CLI's own end: Kind PingOK when the model answered
	reply   string
}

func (s *pingStream) Write(p []byte) (int, error) {
	s.buf = append(s.buf, p...)
	for {
		i := bytes.IndexByte(s.buf, '\n')
		if i < 0 {
			break
		}
		s.line(s.buf[:i])
		s.buf = s.buf[i+1:]
	}
	if len(s.buf) > 1<<20 {
		s.buf = nil // a line this long is no event
	}
	return len(p), nil
}

func (s *pingStream) flush() {
	s.line(s.buf)
	s.buf = nil
}

func (s *pingStream) line(b []byte) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return
	}
	var o object
	if json.Unmarshal(b, &o) != nil {
		s.raw = model.Clip(model.OneLine(string(b)), 300)
		return
	}
	if s.engine == "claude" {
		s.claude(o)
	} else {
		s.codex(o)
	}
}

func (s *pingStream) claude(o object) {
	switch str(o["type"]) {
	case "system":
		if str(o["subtype"]) != "api_retry" {
			return
		}
		status, _ := o["error_status"].(float64)
		native := str(o["error"])
		text := native
		switch {
		case status == 0 && (native == "" || native == "unknown"):
			text = "没有连上模型服务"
		case native == "" || native == "unknown":
			text = fmt.Sprintf("HTTP %d", int(status))
		}
		s.retried(pingFailure(int(status), native, text))
	case "assistant":
		if e := str(o["error"]); e != "" {
			s.native = e
		}
	case "result":
		if failed, _ := o["is_error"].(bool); !failed {
			s.finish(pingVerdict{Kind: PingOK}, str(o["result"]))
			return
		}
		status, _ := o["api_error_status"].(float64)
		s.finish(pingFailure(int(status), s.native, str(o["result"])), "")
	}
}

func (s *pingStream) codex(o object) {
	switch str(o["type"]) {
	case "error":
		if msg := str(o["message"]); strings.HasPrefix(msg, "Reconnecting") {
			s.retried(pingFailure(0, "", msg))
		} else {
			s.last = msg
		}
	case "turn.completed":
		s.finish(pingVerdict{Kind: PingOK}, "")
	case "turn.failed":
		msg := str(nested(o["error"], "message"))
		if msg == "" {
			msg = s.last
		}
		s.finish(pingFailure(0, "", msg), "")
	}
}

// retried records one retry of a failing call. A retry that names no status
// is the transport's (refused, unresolvable, cut off): an API that answered
// with a status would have named it.
func (s *pingStream) retried(v pingVerdict) {
	if v.Kind == PingFailed && v.Status == 0 {
		v.Kind = PingUpstream
	}
	s.retries++
	s.retry = v
	if s.retries == pingRetryLimit {
		s.stop()
	}
}

func (s *pingStream) finish(v pingVerdict, reply string) {
	if !s.done {
		s.done, s.result, s.reply = true, v, reply
	}
}

// verdict is how the check ended: the CLI's own end if it got that far, else
// the failure it was retrying, else a timeout, else the way the process
// ended. reply is the model's answer (Codex writes it to a file).
func (s *pingStream) verdict(deadline bool, runErr error, stderr, reply string) pingVerdict {
	switch {
	case s.done && s.result.Kind != PingOK:
		return s.result
	case s.done && reply != "":
		return pingVerdict{Kind: PingOK}
	case s.done:
		return pingVerdict{Kind: PingFailed, Text: "模型结束了这一轮，但没有回复内容"}
	case s.retries > 0:
		v := s.retry
		v.Text += fmt.Sprintf("；CLI 重试 %d 次仍失败", s.retries)
		return v
	case deadline:
		return pingVerdict{Kind: PingTimeout, Text: "超时没有回复"}
	case runErr != nil:
		var words []string
		if lines := strings.Split(strings.TrimSpace(stderr), "\n"); lines[len(lines)-1] != "" {
			words = append(words, lines[len(lines)-1])
		} else if s.raw != "" {
			words = append(words, s.raw)
		}
		return pingVerdict{Kind: PingStart, Text: strings.Join(append(words, runErr.Error()), "；")}
	}
	return pingVerdict{Kind: PingFailed, Text: "CLI 正常退出但没有回复"}
}
