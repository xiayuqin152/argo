package providers

// Commands learned from real use (docs/api.md v1.21 revision). When a
// known agent process is seen in an ordinary terminal, ptyd reports the first
// word of the command line the shell itself recorded (OSC 133;E). That word
// is remembered only if it names an executable, and is offered as an Agent CLI
// with source "usage". A missing command line records nothing: no guessing.

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"loom/internal/paths"
)

const (
	usageFileVersion = 1
	usageMaxEntries  = 64
	usageRefresh     = time.Hour
)

type usageEntry struct {
	Engine string    `json:"engine"`
	First  time.Time `json:"first"`
	Last   time.Time `json:"last"`
}

type usageFile struct {
	Version  int                   `json:"version"`
	Commands map[string]usageEntry `json:"commands"`
}

var usageMu sync.Mutex

func usagePath() (string, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "agent-cli-usage.json"), nil
}

func readUsage() (usageFile, string, error) {
	path, err := usagePath()
	if err != nil {
		return usageFile{}, "", err
	}
	var f usageFile
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return usageFile{Version: usageFileVersion, Commands: map[string]usageEntry{}}, path, nil
	}
	if err != nil {
		return usageFile{}, path, err
	}
	if json.Unmarshal(b, &f) != nil || f.Version != usageFileVersion || f.Commands == nil {
		return usageFile{Version: usageFileVersion, Commands: map[string]usageEntry{}}, path, nil
	}
	return f, path, nil
}

func writeUsage(path string, f usageFile) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(f, "", " ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".agent-cli-usage-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// LearnStartupCommand records the first word of a shell command line that
// started a recognised agent. It only records a real executable; a bare
// prompt word or a shell builtin is not evidence of an agent CLI.
func LearnStartupCommand(engine, commandLine string) error {
	fields := strings.Fields(commandLine)
	if len(fields) == 0 {
		return nil
	}
	word := fields[0]
	if !validStartupWord(word) {
		return nil
	}
	if _, known := agentCommandSpec(word); known {
		return nil // already in the public catalog
	}
	if _, err := exec.LookPath(word); err != nil {
		return nil // an alias/function is handled by the shell source
	}
	if engine != "claude" && engine != "codex" {
		engine = "other"
	}
	usageMu.Lock()
	defer usageMu.Unlock()
	f, path, err := readUsage()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	entry := usageEntry{Engine: engine, First: now, Last: now}
	if old, ok := f.Commands[word]; ok {
		// The first observed engine stays authoritative: the same command may
		// select a different provider at different times, but its identity in
		// the menu should not flip. A repeat only refreshes the last-use time.
		if now.Sub(old.Last) < usageRefresh {
			return nil
		}
		entry.First, entry.Engine = old.First, old.Engine
	}
	f.Commands[word] = entry
	if len(f.Commands) > usageMaxEntries {
		// Drop the least recently used entries; the map is small (64).
		type pair struct {
			name string
			last time.Time
		}
		all := make([]pair, 0, len(f.Commands))
		for name, e := range f.Commands {
			all = append(all, pair{name, e.Last})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].last.After(all[j].last) })
		for _, p := range all[usageMaxEntries:] {
			delete(f.Commands, p.name)
		}
	}
	return writeUsage(path, f)
}

func validStartupWord(word string) bool {
	if word == "" || len(word) > 64 || strings.HasPrefix(word, "-") {
		return false
	}
	if strings.ContainsAny(word, "/\\ \t\r\n") || strings.ContainsFunc(word, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return false
	}
	switch word {
	case "cd", "export", "alias", "unalias", "source", ".", "set", "unset", "echo", "printf",
		"true", "false", "clear", "history", "exit", "pwd", "type", "which", "env", "exec",
		"sudo", "time", "command", "nohup", "bash", "sh", "zsh", "fish", "tmux", "screen":
		return false
	}
	return true
}

// learnedCLIs lists remembered commands as Agent CLIs of source "usage".
func learnedCLIs() []CLI {
	usageMu.Lock()
	f, _, err := readUsage()
	usageMu.Unlock()
	if err != nil || len(f.Commands) == 0 {
		return nil
	}
	names := make([]string, 0, len(f.Commands))
	for name := range f.Commands {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]CLI, 0, len(names))
	for _, name := range names {
		out = append(out, CLI{Name: name, Engine: f.Commands[name].Engine, Command: name, Available: true, Source: "usage"})
	}
	return out
}
