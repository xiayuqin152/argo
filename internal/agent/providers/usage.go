package providers

// Commands learned from real use (docs/api.md v1.21 revision). When a
// known agent process is seen in an ordinary terminal, ptyd reports the first
// word of the command line the shell itself recorded (OSC 133;E). That word
// is remembered only if the foreground job actually started that executable.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"loom/internal/paths"
	"loom/internal/procid"
)

const (
	usageFileVersion = 1
	usageMaxEntries  = 64
	usageRefresh     = time.Hour
)

type usageEntry struct {
	Engine string    `json:"engine"`
	Stamp  string    `json:"stamp,omitempty"` // observed file identity, absent on older observations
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

// ForegroundProcesses puts the job leader first. A wrapper may still be
// running above the recognised CLI. Only its entry point counts: an alias
// can put the typed word (or even its absolute path) in a CLI argument.
func startupFile(p ForegroundProcess) string {
	if len(p.Argv) == 0 {
		return ""
	}
	if isInterpreterProcess(p.Argv[0]) {
		return interpreterEntrypoint(p.Argv)
	}
	// A native program can choose any argv[0], including an absolute path.
	if p.Start != "" {
		path := procid.ImagePath(p.PID)
		if ProcessStart(p.PID) == p.Start {
			return path
		}
	}
	return ""
}

// LearnStartupCommand records a PATH command only when the foreground job
// confirms the typed word was a file, not a same-name alias or function.
func LearnStartupCommand(engine, commandLine string, leader ForegroundProcess) error {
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
	entry := startupFile(leader)
	if !filepath.IsAbs(entry) {
		return nil
	}
	exe := ExecutableInPath(word, os.Getenv("PATH"), "")
	if exe == "" {
		return nil
	}
	info, err := os.Stat(exe)
	if err != nil {
		return nil
	}
	if entry != exe {
		observed, err := os.Stat(entry)
		if err != nil || !os.SameFile(info, observed) {
			return nil
		}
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
	record := usageEntry{Engine: engine, Stamp: taskFileStamp(info), First: now, Last: now}
	if old, ok := f.Commands[word]; ok && old.Stamp == record.Stamp {
		// The first observed engine stays authoritative: the same command may
		// select a different provider at different times, but its identity in
		// the menu should not flip. A repeat only refreshes the last-use time.
		if now.Sub(old.Last) < usageRefresh {
			return nil
		}
		record.First, record.Engine = old.First, old.Engine
	}
	f.Commands[word] = record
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

// A usage record belongs to the executable that was observed. Older records
// have only the typed word and cannot disambiguate a same-name shell alias.
func learnedCLIs(seen map[string]bool, aliases []CLI) []CLI {
	usageMu.Lock()
	f, _, err := readUsage()
	usageMu.Unlock()
	if err != nil || len(f.Commands) == 0 {
		return nil
	}
	names := make([]string, 0, len(f.Commands))
	for name, entry := range f.Commands {
		if seen[name] || entry.Stamp == "" && slices.ContainsFunc(aliases, func(a CLI) bool { return a.Command == name }) {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]CLI, 0, len(names))
	for _, name := range names {
		entry := f.Commands[name]
		path, err := resolveCommand(name)
		if err != nil {
			continue
		}
		if entry.Stamp != "" {
			info, err := os.Stat(path)
			if err != nil || taskFileStamp(info) != entry.Stamp {
				continue
			}
		}
		out = append(out, CLI{Name: name, Engine: entry.Engine, Command: name, Path: path, Available: true, Source: "usage"})
	}
	return out
}
