package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/hostenv"
)

const (
	settingsFile = "statusline-settings.json"
	// chainFile keeps the user's own user-level statusLine command, which
	// Loom's statusLine runs and prints instead of its own line.
	chainFile = "statusline-chain.json"
	// chainTimeout bounds the user's statusLine command.
	chainTimeout   = 3 * time.Second
	maxChainOutput = 64 << 10
)

// statusLine is a settings statusLine of type command.
type statusLine struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Padding *int   `json:"padding,omitempty"`
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

// SettingsEnv names the file of Loom's session settings (statusLine, and the
// bypass prompt flag) in every Claude launch's environment. A wrapper CLI that
// renders its own --settings merges that file's keys into it (docs/api.md
// 「包装器的 statusLine 约定」); Loom never edits the wrapper or its settings.
const SettingsEnv = "LOOM_STATUSLINE_SETTINGS"

// SettingsPath is the run's session settings file that LaunchArgs writes.
func SettingsPath(run string) (string, error) {
	dir, err := store.Dir(run)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, settingsFile), nil
}

// LaunchArgs returns the session-scoped arguments that make a Claude Code
// launch report its statusLine to Loom: `--settings <run dir file>` running
// `<executable> statusline`. When skipDangerous is true the same file also
// carries skipDangerousModePermissionPrompt for Loom's default bypass launch.
//
// Claude Code keeps one --settings source, the last one given, so a wrapper
// CLI that passes its own --settings (a wrapper may render model routing
// into one) would lose it to Loom's. Such launches get no arguments
// and keep their configuration untouched; so do the ones whose CLI cannot be
// resolved or read. The file is still written for every Claude launch: the
// launch environment names it (SettingsEnv) so a wrapper can merge it into
// the settings it renders. cli is the command as the profile names it.
func LaunchArgs(m model.Manifest, executable, cli string, skipDangerous bool, environ ...[]string) ([]string, error) {
	return LaunchArgsWithUserArgs(m, executable, cli, skipDangerous, nil, environ...)
}

// LaunchArgsWithUserArgs is LaunchArgs with additional user-typed CLI arguments
// checked alongside m.Profile.Args so a user-supplied --settings cleanly omits
// Argo's --settings flag while still writing statusline-settings.json for
// LOOM_STATUSLINE_SETTINGS.
func LaunchArgsWithUserArgs(m model.Manifest, executable, cli string, skipDangerous bool, userArgs []string, environ ...[]string) ([]string, error) {
	if m.Profile.Engine != "claude" {
		return nil, nil
	}
	dir, err := store.Dir(m.ID)
	if err != nil {
		return nil, err
	}
	own := statusLine{Type: "command", Command: shellQuote(executable) + " statusline"}
	if chain, ok := userStatusLine(m.NativeHome); ok {
		own.Padding = chain.Padding
		if err := store.Write(m.ID, chainFile, chain); err != nil {
			return nil, err
		}
	} else if err := os.Remove(filepath.Join(dir, chainFile)); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	settings := map[string]any{"statusLine": own}
	if skipDangerous {
		settings["skipDangerousModePermissionPrompt"] = true
	}
	if err := store.Write(m.ID, settingsFile, settings); err != nil {
		return nil, err
	}
	target := cli
	if m.Profile.Path != "" {
		target = m.Profile.Path
	}
	checkArgs := m.Profile.Args
	if len(userArgs) > 0 {
		// Scan profile args and user args before "--" independently so a "--"
		// inside profile args never hides a user-typed --settings flag.
		if hasSettingsFlag(m.Profile.Args) || hasSettingsFlag(userArgs) {
			return nil, nil
		}
		checkArgs = nil
	}
	if ownsSettings(target, checkArgs, environ...) {
		return nil, nil
	}
	return []string{"--settings", filepath.Join(dir, settingsFile)}, nil
}

func hasSettingsFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "--settings" || strings.HasPrefix(a, "--settings=") {
			return true
		}
	}
	return false
}

// StatusLineSupport is the read-only result of inspecting a Claude-family
// CLI's handling of --settings. It is read from the CLI file only: the CLI
// is never run, and no settings file is read, printed or modified.
type StatusLineSupport struct {
	// Path is the resolved executable when Readable.
	Path string
	// Readable is false when the CLI could not be resolved or read; the
	// wrapper fields below are then unknown except ProfileSettings.
	Readable bool
	// Wrapper is true for a shell script (not node/bun) whose content passes
	// its own --settings, so Claude Code would not receive Argo's --settings.
	Wrapper bool
	// ProfileSettings reports that the profile arguments already pass
	// --settings (before "--").
	ProfileSettings bool
	// MergesStatusLine reports that the script mentions
	// LOOM_STATUSLINE_SETTINGS, the documented merge point for Argo's session
	// settings. A false value is a static observation, not proof about what
	// the wrapper does at runtime.
	MergesStatusLine bool
}

// OwnsSettings reports that Argo must not pass its own --settings: the
// profile passes one, the CLI is a wrapper that does, or the CLI cannot be
// resolved or read. Claude Code itself (a native binary or its node entry
// script) does not.
func (s StatusLineSupport) OwnsSettings() bool {
	return s.ProfileSettings || s.Wrapper || !s.Readable
}

// InspectStatusLine reads cli (resolved against environ when given, else the
// current process PATH) and reports whether it owns --settings and whether a
// wrapper script references LOOM_STATUSLINE_SETTINGS. It uses the same rules
// as ownsSettings and never executes the CLI.
func InspectStatusLine(cli string, args []string, environ ...[]string) StatusLineSupport {
	s := StatusLineSupport{ProfileSettings: hasSettingsFlag(args)}
	path, err := lookPathInEnv(cli, environ...)
	if err != nil {
		return s
	}
	f, err := os.Open(path)
	if err != nil {
		return s
	}
	defer f.Close()
	head, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return s
	}
	s.Path, s.Readable = path, true
	if !bytes.HasPrefix(head, []byte("#!")) {
		return s // a native binary
	}
	shebang, _, _ := bytes.Cut(head, []byte("\n"))
	if bytes.Contains(shebang, []byte("node")) || bytes.Contains(shebang, []byte("bun")) {
		return s // Claude Code's own entry script mentions --settings in its help
	}
	s.Wrapper = bytes.Contains(head, []byte("--settings"))
	s.MergesStatusLine = bytes.Contains(head, []byte(SettingsEnv))
	return s
}

// ownsSettings reports that a launch must not get Loom's --settings: the
// profile passes one, or the CLI is a wrapper script that passes one, or the
// CLI cannot be read to tell. Claude Code itself (a native binary, or its
// node entry script) does not.
func ownsSettings(cli string, args []string, environ ...[]string) bool {
	if hasSettingsFlag(args) {
		return true
	}
	return InspectStatusLine(cli, nil, environ...).OwnsSettings()
}

// lookPathInEnv resolves cli against the launch environment's PATH (including
// hostenv.ToolPath user tool directories) rather than only loomd's own PATH,
// so wrapper scripts like claude-wrapper on the login shell's PATH are
// always inspected accurately.
func lookPathInEnv(cli string, environ ...[]string) (string, error) {
	if cli == "" {
		return "", exec.ErrNotFound
	}
	if strings.ContainsRune(cli, filepath.Separator) {
		st, err := os.Stat(cli)
		if err != nil {
			return "", err
		}
		if st.IsDir() || st.Mode()&0111 == 0 {
			return "", exec.ErrNotFound
		}
		return cli, nil
	}
	if len(environ) == 0 {
		return exec.LookPath(cli)
	}
	searchPath := os.Getenv("PATH")
	hasEnvPath := false
	for _, entry := range environ[0] {
		if val, ok := strings.CutPrefix(entry, "PATH="); ok {
			searchPath = val
			hasEnvPath = true
		}
	}
	if !hasEnvPath {
		searchPath = hostenv.ToolPath(searchPath)
	}
	for _, dir := range filepath.SplitList(searchPath) {
		if dir == "" {
			dir = "."
		}
		cand := filepath.Join(dir, cli)
		st, err := os.Stat(cand)
		if err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return cand, nil
		}
	}
	return "", exec.ErrNotFound
}

// userStatusLine is the user's own user-level statusLine command, read (never
// written) from <config dir>/settings.json. Project settings are intentionally
// not chained here: the launch may make the selected directory trusted, but
// this reader still uses only the user-level status line.
func userStatusLine(nativeHome string) (statusLine, bool) {
	dir := nativeHome
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return statusLine{}, false
		}
		dir = filepath.Join(home, ".claude")
	}
	b, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		return statusLine{}, false
	}
	var cfg struct {
		StatusLine *statusLine `json:"statusLine"`
	}
	if json.Unmarshal(b, &cfg) != nil || cfg.StatusLine == nil {
		return statusLine{}, false
	}
	sl := *cfg.StatusLine
	if sl.Type != "command" || strings.TrimSpace(sl.Command) == "" {
		return statusLine{}, false
	}
	return sl, true
}

// runChain runs the run's chained user statusLine with the same input and
// returns its output; ok is false without one, or when it failed, so the
// caller prints Loom's line instead.
func runChain(run string, input []byte) (string, bool) {
	if run == "" {
		return "", false
	}
	var chain statusLine
	if store.Read(run, chainFile, &chain) != nil || chain.Command == "" {
		return "", false
	}
	return runChainCommand(chain.Command, input, chainTimeout)
}

func runChainCommand(command string, input []byte, timeout time.Duration) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Stdin = bytes.NewReader(input)
	var out limitedBuffer
	cmd.Stdout = &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 500 * time.Millisecond
	if err := cmd.Run(); err != nil {
		return "", false
	}
	return out.String(), true
}

// limitedBuffer keeps the first maxChainOutput bytes written to it.
type limitedBuffer struct {
	// Embedding bytes.Buffer would let io.Copy bypass Write via ReadFrom.
	buf bytes.Buffer
}

func (b *limitedBuffer) Len() int       { return b.buf.Len() }
func (b *limitedBuffer) String() string { return b.buf.String() }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := maxChainOutput - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}
