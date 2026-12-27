package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/agent/model"
)

// CLI is an agent CLI found on the user's PATH (api.md v1.21): the public
// commands of the agent catalog, wrappers around them (recognised from their
// content), shell aliases/functions that name one, and commands learned from
// actual use. No private wrapper name is special-cased.
type CLI struct {
	Name      string `json:"name"`
	Engine    string `json:"engine"` // claude, codex or other
	Command   string `json:"command"`
	Path      string `json:"path"`
	Version   string `json:"version"`
	Available bool   `json:"available"`
	// Source says how the CLI was found: path, wrapper, alias, usage or
	// config. The UI labels these.
	Source string `json:"source,omitempty"`
	// Alias marks an entry that only exists in the login shell; launching it
	// must go through $SHELL -ilc so the alias or function expands.
	Alias bool `json:"alias,omitempty"`
	// Links are the other commands that resolve to the same file (symlink
	// aliases such as fake-claude → fake-cc). The list shows the file once,
	// under Command, but a terminal can run it under any of these names, so
	// process recognition knows them too.
	Links     []string          `json:"links,omitempty"`
	real      string            // Path with symlinks resolved
	linkPaths map[string]string // detected invocation path by alternate command
}

const (
	probeTimeout  = 3 * time.Second
	probeParallel = 4
	probeOutput   = 64 << 10
	scriptMax     = 256 << 10
	rescanEvery   = time.Minute
)

// excludedCLI reports backup copies and helper scripts that are never agent
// entry points: foo.bak*, foo.old, foo-real, foo-task, foo.wrapper*, …
func excludedCLI(name string) bool {
	if strings.HasPrefix(name, ".") || strings.HasSuffix(name, "~") {
		return true
	}
	for _, s := range []string{".bak", ".wrapper", ".orig", ".swp", ".disabled"} {
		if strings.Contains(name, s) {
			return true
		}
	}
	for _, s := range []string{".old", "-real", "-task"} {
		if strings.HasSuffix(name, s) {
			return true
		}
	}
	return false
}

// CLIDirs are the directories searched for agent CLIs, in order: PATH, then
// ~/.local/bin. LOOM_CLI_PATH (colon-separated) replaces both.
func CLIDirs() []string {
	list := filepath.SplitList(os.Getenv("LOOM_CLI_PATH"))
	if len(list) == 0 {
		list = filepath.SplitList(os.Getenv("PATH"))
		if home, err := os.UserHomeDir(); err == nil {
			list = append(list, home+"/.local/bin")
		}
	}
	seen := map[string]bool{}
	var dirs []string
	for _, d := range list {
		if d = cleanCLIPath(d); d != "" && !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	return dirs
}

// ExecutableInPath resolves a bare CLI name. Relative PATH entries belong
// to the terminal's cwd and are ignored when there is no terminal.
func ExecutableInPath(name, pathEnv, cwd string) string {
	for _, dir := range filepath.SplitList(pathEnv) {
		if !filepath.IsAbs(dir) && cwd != "" {
			dir = cwd + "/" + dir
		}
		if dir = cleanCLIPath(dir); dir != "" {
			if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
				return path
			}
		}
	}
	return ""
}

// Candidate is a file that passed screening.
type Candidate struct {
	Command string
	Path    string
	Hint    string // engine from the script's content, else from the name
	// Source is path for a public command found on PATH and wrapper for a
	// script recognised by what it invokes.
	Source string
	// Native is an official CLI itself (a binary or the npm-installed node
	// script): the only candidates ever run (`--version`). Wrappers are judged
	// by their content and other engines by name, without running them — a
	// script like agy may start local services before it execs anything.
	Native bool
	real   string
	size   int64
	mtime  int64
}

// ScreenCLIs lists the candidates in dirs without running anything: the
// first executable of each name (as the shell would pick it) that is a public
// catalog command, or a script that invokes one directly, through an official
// package, or through another recognised wrapper.
func ScreenCLIs(dirs []string) []Candidate {
	seen := map[string]bool{}
	nonWrapper := map[string]bool{}
	var hdr [shebangHeaderMax]byte
	var out []Candidate
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if seen[name] {
				continue
			}
			path := filepath.Join(dir, name)
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() || info.Mode()&0111 == 0 {
				continue
			}
			seen[name] = true
			if excludedCLI(name) {
				continue
			}
			hint, source, native, ok := screenCLI(dirs, name, path, info.Size(), &hdr, nonWrapper)
			if !ok {
				continue
			}
			real, err := filepath.EvalSymlinks(path)
			if err != nil {
				continue
			}
			if source == "" {
				source = "path"
			}
			out = append(out, Candidate{Command: name, Path: path, Hint: hint, Source: source, Native: native, real: real, size: info.Size(), mtime: info.ModTime().UnixNano()})
		}
	}
	return out
}

// screenCLI reads (never runs) a file: its engine hint, how it was found,
// whether it is an official CLI, and whether it is a candidate at all.
func screenCLI(dirs []string, name, path string, size int64, hdr *[shebangHeaderMax]byte, nonWrapper map[string]bool) (hint, source string, native, ok bool) {
	spec, known := agentCommandSpec(name)
	// Only the two fully integrated engines are probed with --version. Other
	// public CLIs are identified by name/content; running every agent binary
	// on the PATH would make a miss-triggered refresh slow and is not needed.
	self := known && (name == "claude" || name == "codex")
	hint, source = spec.Engine, "path"
	if size > scriptMax { // larger files are binaries, not wrapper scripts
		return hint, source, self, known
	}
	shebang, head, isScript, keep := readScriptCandidate(path, size, hdr, func(sb []byte) bool {
		if self && bytes.Contains(sb, []byte("node")) {
			return false
		}
		return shellOrNodeShebang(sb)
	})
	if !isScript {
		// A binary (or too big to be a wrapper script). The public command is
		// the official CLI itself; an unknown binary is not an agent.
		nonWrapper[path] = true
		return hint, source, self, known
	}
	if self && bytes.Contains(shebang, []byte("node")) {
		return hint, source, true, true // the npm-installed CLI itself
	}
	if !keep {
		nonWrapper[path] = true
		return hint, source, false, known
	}
	// A shell script named like a public CLI may be the vendor installer or a
	// user wrapper; only its content decides. It is never run.
	if engine, _, matched := analyzeWrapperBytes(path, head, dirs, 0, nil, nonWrapper); matched {
		return engine, "wrapper", false, true
	}
	return hint, source, false, known
}

// CLIProbeCommand starts a non-interactive check in the user's home, with
// PWD derived from Dir instead of the daemon's original working directory.
func CLIProbeCommand(ctx context.Context, path string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir, _ = os.UserHomeDir()
	cmd.Env = ChildEnvironment(cmd.Environ())
	return cmd
}

// probeCLI runs an official CLI itself (never a wrapper) as `<path>
// --version` with no other arguments, no terminal and an empty stdin, in its
// own session, killed with everything it started after probeTimeout. "Claude
// Code" in the output is the claude engine and "codex-cli" is codex; any
// other successful run keeps the candidate's catalog engine.
func probeCLI(path string) (engine, version string, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	cmd := CLIProbeCommand(ctx, path, "--version")
	var out limitedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out // stdin stays /dev/null
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	text := model.Clean(out.String())
	for _, line := range strings.Split(text, "\n") {
		if line = model.OneLine(line); line != "" {
			version = model.Clip(line, 80)
			break
		}
	}
	switch {
	case strings.Contains(text, "Claude Code"):
		return "claude", version, true
	case strings.Contains(text, "codex-cli"):
		return "codex", version, true
	case err == nil:
		return "other", version, true
	}
	return "", "", false
}

type limitedBuffer struct {
	// Embedding bytes.Buffer would let io.Copy bypass Write via ReadFrom.
	buf   bytes.Buffer
	limit int // 0 uses probeOutput
}

func (b *limitedBuffer) String() string { return b.buf.String() }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	limit := b.limit
	if limit == 0 {
		limit = probeOutput
	}
	if room := limit - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// The probe cache: ~/.cache/loom/clis.json, by path, valid while the file
// behind the path keeps its target, size and mtime.
type cliCacheEntry struct {
	Real    string `json:"real"`
	Size    int64  `json:"size"`
	MTime   int64  `json:"mtime"`
	Engine  string `json:"engine"`
	Version string `json:"version"`
	OK      bool   `json:"ok"`
	Hint    string `json:"hint"`
	Source  string `json:"source,omitempty"`
	Native  bool   `json:"native,omitempty"` // probed with --version
}

// Version 3 reused probe results across different login paths and homes.
const cliCacheVersion = 4

const maxRecentCLIStamps = 7

type cliCacheSlot struct {
	ProbeStamp string                   `json:"probe_stamp"`
	Entries    map[string]cliCacheEntry `json:"entries"`
	AliasStamp string                   `json:"alias_stamp,omitempty"`
	Aliases    []CLI                    `json:"aliases,omitempty"`
}

type cliCache struct {
	Version      int                      `json:"version"`
	ProbeStamp   string                   `json:"probe_stamp"`
	Entries      map[string]cliCacheEntry `json:"entries"`
	AliasStamp   string                   `json:"alias_stamp,omitempty"`
	Aliases      []CLI                    `json:"aliases,omitempty"`
	RecentStamps []cliCacheSlot           `json:"recent_stamps,omitempty"`
}

func cliStampHomeOwner(stamp string) string {
	owner, _, _ := strings.Cut(stamp, "|PATH=")
	return owner
}

func cliCachePath() (string, error) {
	if xdg := os.Getenv("XDG_CACHE_HOME"); xdg != "" {
		if !filepath.IsAbs(xdg) {
			return "", errors.New("XDG_CACHE_HOME must be absolute")
		}
		return filepath.Join(xdg, "loom", "clis.json"), nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "loom", "clis.json"), nil
}

func cliProbeStamp(dirs []string) string {
	home, _ := os.UserHomeDir()
	return fmt.Sprintf("%s|%q", cliEnvironmentStamp(home), dirs)
}

func readCLICacheFile(path string, dirs []string) cliCache {
	var c cliCache
	stamp := cliProbeStamp(dirs)
	if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &c) == nil && c.Version == cliCacheVersion {
		if c.ProbeStamp == stamp {
			if c.Entries == nil {
				c.Entries = map[string]cliCacheEntry{}
			}
			return c
		}
		for _, slot := range c.RecentStamps {
			if slot.ProbeStamp == stamp {
				entries := slot.Entries
				if entries == nil {
					entries = map[string]cliCacheEntry{}
				}
				return cliCache{
					Version:      cliCacheVersion,
					ProbeStamp:   stamp,
					Entries:      entries,
					AliasStamp:   slot.AliasStamp,
					Aliases:      slot.Aliases,
					RecentStamps: c.RecentStamps,
				}
			}
		}
	}
	return cliCache{Version: cliCacheVersion, ProbeStamp: stamp, Entries: map[string]cliCacheEntry{}}
}

func writeCLICacheFile(path string, c cliCache) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	c.Version = cliCacheVersion
	if c.Entries == nil {
		c.Entries = map[string]cliCacheEntry{}
	}
	owner := cliStampHomeOwner(c.ProbeStamp)
	var kept []cliCacheSlot
	addSlot := func(s cliCacheSlot) {
		if s.ProbeStamp == "" || s.ProbeStamp == c.ProbeStamp || cliStampHomeOwner(s.ProbeStamp) != owner {
			return
		}
		for _, existing := range kept {
			if existing.ProbeStamp == s.ProbeStamp {
				return
			}
		}
		if len(kept) < maxRecentCLIStamps {
			kept = append(kept, s)
		}
	}
	var prev cliCache
	if b, rerr := os.ReadFile(path); rerr == nil && json.Unmarshal(b, &prev) == nil && prev.Version == cliCacheVersion {
		addSlot(cliCacheSlot{
			ProbeStamp: prev.ProbeStamp,
			Entries:    prev.Entries,
			AliasStamp: prev.AliasStamp,
			Aliases:    prev.Aliases,
		})
		for _, slot := range prev.RecentStamps {
			addSlot(slot)
		}
	}
	for _, slot := range c.RecentStamps {
		addSlot(slot)
	}
	c.RecentStamps = kept
	b, err := json.MarshalIndent(c, "", " ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".clis-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func readCLICache(path string) map[string]cliCacheEntry {
	return readCLICacheFile(path, CLIDirs()).Entries
}

func detectCandidatesMatchCache(cands []Candidate, entries map[string]cliCacheEntry) bool {
	if len(cands) != len(entries) {
		return false
	}
	for _, c := range cands {
		e, ok := entries[c.Path]
		if !ok || !e.matches(c) || e.Native != c.Native || e.Hint != c.Hint || e.Source != c.Source {
			return false
		}
	}
	return true
}

func writeCLICache(path string, entries map[string]cliCacheEntry) error {
	return writeCLICacheFile(path, cliCache{ProbeStamp: cliProbeStamp(CLIDirs()), Entries: entries})
}

func (e cliCacheEntry) matches(c Candidate) bool {
	return e.Real == c.real && e.Size == c.size && e.MTime == c.mtime
}

// buildCLIs turns probed candidates into the CLI list: one per real file
// (fake-claude → fake-cc is listed once), known names first in their order,
// then by name.
func buildCLIs(cands []Candidate, entries map[string]cliCacheEntry) []CLI {
	type ranked struct {
		CLI
		rank int
	}
	byReal := map[string]ranked{}
	named := map[string]map[string]string{} // real file → command → invocation path
	for _, c := range cands {
		e, ok := entries[c.Path]
		if !ok || !e.matches(c) {
			continue
		}
		if named[c.real] == nil {
			named[c.real] = make(map[string]string)
		}
		named[c.real][c.Command] = c.Path
		rank, name, _, _ := knownCLI(c.Command)
		source := e.Source
		if source == "" {
			source = c.Source
		}
		r := ranked{CLI: CLI{Name: name, Engine: e.Engine, Command: c.Command, Path: c.Path, Version: e.Version, Available: e.OK, Source: source, real: c.real}, rank: rank}
		if !e.OK {
			r.Engine = c.Hint
			if r.Engine == "" {
				r.Engine = "other"
			}
		}
		if old, ok := byReal[c.real]; ok && (old.rank < r.rank || old.rank == r.rank && (len(old.Command) < len(r.Command) || len(old.Command) == len(r.Command) && old.Command < r.Command)) {
			continue
		}
		byReal[c.real] = r
	}
	list := make([]ranked, 0, len(byReal))
	for real, r := range byReal {
		r.linkPaths = named[real]
		delete(r.linkPaths, r.Command)
		for command := range r.linkPaths {
			r.Links = append(r.Links, command)
		}
		slices.Sort(r.Links)
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].rank != list[j].rank {
			return list[i].rank < list[j].rank
		}
		return list[i].Command < list[j].Command
	})
	out := make([]CLI, len(list))
	for i, r := range list {
		out[i] = r.CLI
	}
	return out
}

// Standalone discovery takes configured alias engines as optional hints.
// Catalog callers validate the configuration and pass the same snapshot
// through lookup, cache invalidation and the asynchronous scan.
func aliasHints() []model.Profile {
	configured, _ := configuredProfiles()
	return configured
}

// RefreshCLIs screens dirs and probes the candidates whose cache entry is
// missing or stale, at most probeParallel at a time, then rewrites the cache.
func RefreshCLIs(dirs []string, cachePath string) ([]CLI, error) {
	return refreshCLIs(dirs, cachePath, false, aliasHints())
}

func refreshCLIs(dirs []string, cachePath string, forceAliases bool, configured []model.Profile) ([]CLI, error) {
	cands := ScreenCLIs(dirs)
	oldCache := readCLICacheFile(cachePath, dirs)
	old := oldCache.Entries
	shell := currentShell()
	rcStamp, reusable := shellRCStamp(shell)
	wantAliasStamp := ""
	if reusable {
		wantAliasStamp = aliasCacheStamp(rcStamp, dirs, configured)
	} else {
		rcStamp = ""
	}
	type detectAliasResult struct {
		aliases    []CLI
		aliasStamp string
	}
	// The login-shell scan is the slowest independent source; reuse cached
	// aliases when rc files and dirs are unchanged, otherwise run it beside the
	// file probes so a refresh takes max(probe, shell), not their sum.
	extras := make(chan detectAliasResult, 1)
	if !forceAliases && wantAliasStamp != "" && oldCache.AliasStamp == wantAliasStamp && detectCandidatesMatchCache(cands, old) {
		extras <- detectAliasResult{
			aliases:    oldCache.Aliases,
			aliasStamp: oldCache.AliasStamp,
		}
	} else {
		go func() {
			aliases, reason := discoverShellCLIsCached(shell, rcStamp, dirs, forceAliases, configured)
			if reason == "" {
				extras <- detectAliasResult{
					aliases:    aliases,
					aliasStamp: wantAliasStamp,
				}
				return
			}
			extras <- detectAliasResult{}
		}()
	}
	entries := make(map[string]cliCacheEntry, len(cands))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, probeParallel)
	var toProbe []Candidate
	for _, c := range cands {
		if e, ok := old[c.Path]; ok && e.matches(c) && e.Native == c.Native && e.Hint == c.Hint && e.Source == c.Source {
			entries[c.Path] = e
			continue
		}
		if !c.Native {
			// judged from its content or name; not run, no version
			entries[c.Path] = cliCacheEntry{Real: c.real, Size: c.size, MTime: c.mtime, Engine: c.Hint, OK: c.Hint != "", Hint: c.Hint, Source: c.Source}
			continue
		}
		toProbe = append(toProbe, c)
	}
	// Start the probes only after the sequential map writes above: the probe
	// goroutines share the map (under mu), so no writer may run beside them.
	for _, c := range toProbe {
		wg.Add(1)
		go func(c Candidate) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			engine, version, ok := probeCLI(c.Path)
			if ok && engine == "other" && c.Hint != "" {
				engine = c.Hint
			}
			mu.Lock()
			entries[c.Path] = cliCacheEntry{Real: c.real, Size: c.size, MTime: c.mtime, Engine: engine, Version: version, OK: ok, Hint: c.Hint, Source: c.Source, Native: true}
			mu.Unlock()
		}(c)
	}
	wg.Wait()
	clis := buildCLIs(cands, entries)
	// Shell aliases/functions and commands learned from real use are not files;
	// they are merged after the cache and never matter for PATH probing.
	ar := <-extras
	clis = mergeExtraCLIs(clis, ar.aliases, dirs)
	outCache := cliCache{
		ProbeStamp: oldCache.ProbeStamp,
		Entries:    entries,
	}
	if ar.aliasStamp != "" {
		outCache.AliasStamp = ar.aliasStamp
		outCache.Aliases = ar.aliases
	}
	return clis, writeCLICacheFile(cachePath, outCache)
}

const aliasProfileSuffix = " (alias)"

// Learned commands are files too. Merge them with PATH entries before
// naming aliases, so a shell definition never replaces a real executable.
func mergeExtraCLIs(base, aliases []CLI, dirs []string) []CLI {
	seen := map[string]bool{}
	for _, c := range base {
		seen[c.Command] = true
		for _, link := range c.Links {
			seen[link] = true
		}
	}
	// A link to a native binary may have neither the public command name
	// nor a wrapper signature of its own. Reuse the same-file lookup used
	// for configured commands before any usage entry claims its name.
	search := strings.Join(dirs, string(filepath.ListSeparator))
	for _, a := range aliases {
		if len(base) == 0 || seen[a.Command] || excludedCLI(a.Command) {
			continue
		}
		if path := ExecutableInPath(a.Command, search, ""); path != "" {
			if i := matchCLI(base, nil, path); i >= 0 {
				base[i].Links = append(base[i].Links, a.Command)
				if base[i].linkPaths == nil {
					base[i].linkPaths = make(map[string]string)
				}
				base[i].linkPaths[a.Command] = path
				seen[a.Command] = true
			}
		}
	}
	out := base
	for _, c := range learnedCLIs(seen, aliases) {
		seen[c.Command] = true
		out = append(out, c)
	}
	for _, c := range aliases {
		if seen[c.Command] {
			c.Name += aliasProfileSuffix
		}
		out = append(out, c)
	}
	return out
}

// cachedCLIs is the cache as it stands, for the entries whose files have not
// changed; it runs nothing.
func cachedCLIs(cachePath string, configured []model.Profile) []CLI {
	dirs := CLIDirs()
	c := readCLICacheFile(cachePath, dirs)
	var cands []Candidate
	for path, e := range c.Entries {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			continue
		}
		cands = append(cands, Candidate{Command: filepath.Base(path), Path: path, Hint: e.Hint, Source: e.Source, Native: e.Native, real: real, size: info.Size(), mtime: info.ModTime().UnixNano()})
	}
	clis := buildCLIs(cands, c.Entries)
	if len(c.Aliases) != 0 {
		rcStamp, reusable := shellRCStamp(currentShell())
		if !reusable || c.AliasStamp != aliasCacheStamp(rcStamp, dirs, configured) {
			c.Aliases = nil
		}
	}
	return mergeExtraCLIs(clis, c.Aliases, dirs)
}

// The detector serves the last result and refreshes in the background, so
// no request waits for a probe.
var detector struct {
	sync.Mutex
	key      string
	clis     []CLI
	scanned  time.Time
	running  bool
	finished chan struct{}
}

func cliDetectionKey(dirs []string, cachePath string, configured []model.Profile) string {
	rcStamp, _ := shellRCStamp(currentShell())
	return aliasCacheStamp(rcStamp, dirs, configured) + "|" + cachePath
}

// cachedDetectedCLIs only reads a matching in-memory or on-disk snapshot.
// In particular, a cold or stale snapshot does not schedule a refresh.
func cachedDetectedCLIs(configured []model.Profile) []CLI {
	cachePath, err := cliCachePath()
	if err != nil {
		return nil
	}
	key := cliDetectionKey(CLIDirs(), cachePath, configured)
	detector.Lock()
	if detector.key == key {
		clis := append([]CLI(nil), detector.clis...)
		detector.Unlock()
		return clis
	}
	detector.Unlock()
	return cachedCLIs(cachePath, configured)
}

// DetectedCLIs returns the agent CLIs found so far and starts a background
// refresh when the last one is older than rescanEvery.
func DetectedCLIs() []CLI {
	return detectCLIs(false, aliasHints()).clis
}

// A launch must wait for the same pass that supplied its partial catalog.
// The process PATH can change while a login shell is running.
type cliSnapshot struct {
	clis    []CLI
	pending <-chan struct{}
	cold    bool
}

func waitCLIPass(ctx context.Context, pending <-chan struct{}) error {
	if pending != nil {
		select {
		case <-pending:
		case <-ctx.Done():
		}
	}
	return ctx.Err()
}

func detectCLIs(forceAliases bool, configured []model.Profile) cliSnapshot {
	dirs := CLIDirs()
	cachePath, err := cliCachePath()
	if err != nil {
		return cliSnapshot{}
	}
	key := cliDetectionKey(dirs, cachePath, configured)
	detector.Lock()
	defer detector.Unlock()
	if detector.key != key {
		detector.key, detector.clis, detector.scanned, detector.running = key, cachedCLIs(cachePath, configured), time.Time{}, false
	}
	if !detector.running && (forceAliases || time.Since(detector.scanned) >= rescanEvery) {
		detector.running = true
		done := make(chan struct{})
		detector.finished = done
		go func() {
			defer close(done)
			clis, err := refreshCLIs(dirs, cachePath, forceAliases, configured)
			detector.Lock()
			defer detector.Unlock()
			if detector.finished == done {
				detector.clis, detector.scanned, detector.running = clis, time.Now(), false
			}
			if err != nil {
				log.Printf("agent CLI cache: %v", err)
			}
		}()
	}
	result := cliSnapshot{clis: slices.Clone(detector.clis)}
	if detector.running {
		result.pending, result.cold = detector.finished, detector.scanned.IsZero()
	}
	return result
}

// WaitDetectedCLIs waits for any in-flight background CLI detection pass to
// finish without starting a new one.
func WaitDetectedCLIs() {
	waitDetectedCLIs(context.Background())
}

func waitDetectedCLIs(ctx context.Context) error {
	detector.Lock()
	done := detector.finished
	detector.Unlock()
	return waitCLIPass(ctx, done)
}

// DetectCLIsNow waits for a fresh detection pass; one already running counts
// (task start looks a CLI up again right after its own first read started it).
func DetectCLIsNow() {
	detector.Lock()
	detector.scanned = time.Time{}
	detector.Unlock()
	waitCLIPass(context.Background(), detectCLIs(false, aliasHints()).pending)
}

// RescanCLIs waits for a pass that starts after the call (FT8-02
// 「重新检测」): one already running may have listed the directories before a
// CLI was installed, so it is waited out first, not reused.
func RescanCLIs() {
	RescanCLIsContext(context.Background())
}

// RescanCLIsContext lets a disconnected client leave a shared scan running.
func RescanCLIsContext(ctx context.Context) error {
	if err := waitDetectedCLIs(ctx); err != nil {
		return err
	}
	return waitCLIPass(ctx, detectCLIs(true, aliasHints()).pending)
}
