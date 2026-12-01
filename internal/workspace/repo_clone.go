package workspace

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"loom/internal/configxfer"
)

type CloneOptions struct {
	URL    string `json:"url"`
	Parent string `json:"parent"`
}

// cloneSource validates the transport before git can select a remote helper.
// Secrets are used only in a command-scoped URL rewrite: git always receives
// the public URL as its clone operand, including when writing origin's config.
func cloneSource(raw string) (public, name string, err error) {
	bad := func() (string, string, error) {
		return "", "", fmt.Errorf("%w：请输入 Git URL（https、ssh、git、file 或 git@host:path）", ErrInvalid)
	}
	if raw == "" || strings.ContainsAny(raw, "\x00\r\n") || strings.HasPrefix(raw, "-") {
		return bad()
	}
	u, e := url.Parse(raw)
	if e == nil && u.Scheme != "" && strings.Contains(raw, "://") {
		switch u.Scheme {
		case "https", "http", "ssh", "git":
			if u.Hostname() == "" {
				return bad()
			}
		case "file":
			if u.Host != "" && u.Host != "localhost" || !filepath.IsAbs(u.Path) {
				return bad()
			}
		default:
			return bad()
		}
		name = path.Base(strings.TrimRight(u.Path, "/"))
		// git is the public SSH transport account. Keeping it makes a saved
		// origin usable on later fetches; passwords and other userinfo are removed.
		publicGitAccount := u.Scheme == "ssh" && u.User != nil && u.User.Username() == "git"
		credentialURL := *u
		// SecretURL deliberately excludes hostless URLs; file:// fixtures can
		// still carry credential query parameters and use the same policy.
		if credentialURL.Host == "" {
			credentialURL.Host = "localhost"
		}
		if configxfer.SecretURL(credentialURL.String()) {
			u.User, u.RawQuery, u.Fragment, u.RawFragment = nil, "", "", ""
			if publicGitAccount {
				u.User = url.User("git")
			}
		}
		public = u.String()
	} else {
		// SCP-style SSH URLs; arbitrary local paths and ext:: helpers are not URLs.
		m := scpCloneURL.FindStringSubmatch(raw)
		if m == nil {
			return bad()
		}
		name, public = path.Base(strings.TrimRight(m[2], "/")), strings.TrimPrefix(raw, m[1])
		if m[1] == "git@" {
			public = raw
		}
	}
	name = strings.TrimSuffix(name, ".git")
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, "-") || strings.ContainsAny(name, "/\\:\x00") || strings.TrimSpace(name) != name {
		return bad()
	}
	return public, name, nil
}

var scpCloneURL = regexp.MustCompile(`^([A-Za-z0-9_.-]+@)?[A-Za-z0-9_.-]+:([^\s:]+)$`)

// Only native progress counters cross the trust boundary. A remote error can
// echo credentials (even fragments of a URL); it never becomes a log/UI error.
var cloneCounter = regexp.MustCompile(`^(Counting objects|Compressing objects|Receiving objects|Resolving deltas|Updating files|Checking out files):\s+([0-9]{1,2}|100)%`)

// CloneRepository writes a new checkout, never an existing directory. Cancelling
// the request kills git's process group and removes only the directory we made.
// It does not register roots, mark trust, or execute project setup.
func CloneRepository(ctx context.Context, opts CloneOptions, progress func(string)) (dest string, err error) {
	public, name, err := cloneSource(strings.TrimSpace(opts.URL))
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(opts.Parent) {
		return "", fmt.Errorf("%w：目标父目录必须是绝对路径", ErrInvalid)
	}
	parent, err := filepath.EvalSymlinks(opts.Parent)
	if err != nil {
		return "", fmt.Errorf("%w：目标父目录不可用", ErrInvalid)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	dest = filepath.Join(parent, name)
	if err := os.Mkdir(dest, 0700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("%w：目标目录已存在", ErrConflict)
		}
		return "", fmt.Errorf("创建克隆目录失败：%w", err)
	}
	owned, err := os.Lstat(dest)
	if err != nil {
		return "", err
	}
	created := dest
	defer func() {
		if err == nil {
			return
		}
		current, statErr := os.Lstat(created)
		if statErr == nil && os.SameFile(owned, current) {
			if cleanupErr := os.RemoveAll(created); cleanupErr != nil {
				err = fmt.Errorf("%w；半成品目录清理失败：%v", err, cleanupErr)
			}
		}
	}()
	cmd := exec.CommandContext(ctx, "git", "-c", "core.hooksPath=/dev/null", "-c", "protocol.allow=never", "-c", "protocol.file.allow=always", "-c", "protocol.https.allow=always", "-c", "protocol.http.allow=always", "-c", "protocol.ssh.allow=always", "-c", "protocol.git.allow=always", "clone", "--progress", "--no-recurse-submodules", "--template=", "--", public, dest)
	// Ignore inherited git config/filter/ssh-command overrides. Ordinary SSH
	// agent authentication still works, without an interactive credential prompt.
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(key, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_LFS_SKIP_SMUDGE=1", "LC_ALL=C")
	if public != strings.TrimSpace(opts.URL) {
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url."+strings.TrimSpace(opts.URL)+".insteadOf", "GIT_CONFIG_VALUE_0="+public)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	reader, writer := io.Pipe()
	cmd.Stdout, cmd.Stderr = writer, writer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		scanner := bufio.NewScanner(reader)
		scanner.Split(func(b []byte, eof bool) (int, []byte, error) {
			if i := strings.IndexAny(string(b), "\r\n"); i >= 0 {
				return i + 1, b[:i], nil
			}
			if eof && len(b) > 0 {
				return len(b), b, nil
			}
			return 0, nil, nil
		})
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if match := cloneCounter.FindStringSubmatch(line); progress != nil && match != nil {
				progress(match[1] + ": " + match[2] + "%")
			}
		}
		// Drain oversized/untrusted lines as well, so git cannot block on output.
		_, _ = io.Copy(io.Discard, reader)
	}()
	if progress != nil {
		progress("正在克隆…")
	}
	runErr := cmd.Run()
	_ = writer.Close()
	<-readDone
	_ = reader.Close()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if runErr != nil {
		return "", fmt.Errorf("克隆失败，请检查 URL、凭据、SSH 授权和目标磁盘（%s）", cloneExit(runErr))
	}
	return dest, nil
}

func cloneExit(err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return fmt.Sprintf("git exit %d", exit.ExitCode())
	}
	return "git 未启动"
}
