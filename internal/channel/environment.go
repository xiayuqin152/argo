package channel

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The interactive shell reads this Argo-owned file at every prompt. Thus an
// already open terminal picks up enable/disable at its next prompt without
// writing to the user's rc files or injecting text into its PTY.
func (m *Manager) EnvironmentFile() string { return filepath.Join(m.opts.Dir, "environment.sh") }

// ManagedTerminalEnv marks the values inherited by a new terminal as ours, so
// its first prompt and later disable can distinguish them from user exports.
func (m *Manager) ManagedTerminalEnv() []string {
	env := m.TerminalEnv()
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		env = append(env, "__argo_bridge_"+key+"="+value)
	}
	return env
}

func (m *Manager) writeEnvironment() error {
	// Lifecycle callers hold opMu across the snapshot and replacement, just
	// as for channels.json. Each attempt owns its temporary file: a stale or
	// overlapping writer must not overwrite another attempt's contents.
	var out strings.Builder
	out.WriteString("# Argo device bridges; managed by Argo.\n")
	for _, key := range []string{"ADB_SERVER_SOCKET", "ANDROID_ADB_SERVER_HOST", "ANDROID_ADB_SERVER_PORT", "USBMUXD_SOCKET_ADDRESS"} {
		owner := "__argo_bridge_" + key
		fmt.Fprintf(&out, "if [ \"${%s+x}\" = x ]; then\n  if [ \"${%s+x}\" = x ] && [ \"$%s\" = \"$%s\" ]; then unset %s; fi\n  unset %s\nfi\n", owner, key, key, owner, key, owner)
	}
	for _, entry := range m.TerminalEnv() {
		key, value, _ := strings.Cut(entry, "=")
		fmt.Fprintf(&out, "if [ \"${%s+x}\" != x ]; then\n", key)
		out.WriteString("export " + key + "='" + strings.ReplaceAll(value, "'", "'\\''") + "'\n")
		fmt.Fprintf(&out, "export __argo_bridge_%s=\"$%s\"\nfi\n", key, key)
	}
	f, err := os.CreateTemp(m.opts.Dir, "environment.sh.tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(out.String()); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), m.EnvironmentFile())
}
