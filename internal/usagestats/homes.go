package usagestats

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"loom/internal/agent/providers"
)

// Home is one native transcript directory Argo can see.
type Home struct {
	Path   string
	Engine string // claude | codex
	Label  string // CLI or profile name shown in the rankings
	// Wrappers are the wrapper CLIs that set no home of their own and so
	// write into this one. With any, a session Argo cannot attribute is
	// 「未区分」 rather than the home's label (US-04).
	Wrappers []Wrapper
}

// Wrapper is a wrapper CLI sharing a home, with the model patterns its
// profile declares.
type Wrapper struct {
	Name    string
	Command string
	Models  []string
}

// UncoveredProfile is a wrapper CLI whose native home Argo cannot prove.
type UncoveredProfile struct {
	Name    string `json:"name"`
	Engine  string `json:"engine"`
	Command string `json:"command"`
	Reason  string `json:"reason"`
}

// Source describes one directory that was scanned.
type Source struct {
	Home   string `json:"home"`
	Engine string `json:"engine"`
	Label  string `json:"label"`
	Files  int    `json:"files"`
}

func defaultHome(engine string) (string, error) {
	key, dir := "CLAUDE_CONFIG_DIR", ".claude"
	if engine == "codex" {
		key, dir = "CODEX_HOME", ".codex"
	}
	if path := os.Getenv(key); path != "" {
		return normalizeHome(path)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return normalizeHome(filepath.Join(home, dir))
}

func normalizeHome(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("native home 必须是绝对路径：%s", path)
	}
	path = filepath.Clean(path)
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return path, nil
}

func engineLabel(engine string) string {
	if engine == "codex" {
		return "Codex"
	}
	return "Claude Code"
}

// discoverHomes derives the directories Argo may read from the installed
// profiles. A standard claude/codex command uses the native default; a wrapper
// without native_home is never guessed from its script, and is reported as
// uncovered only when the script itself names a home override.
func discoverHomes() ([]Home, []UncoveredProfile, []string) {
	var warnings []string
	wrappers := map[string][]Wrapper{}
	labels := map[string]map[string]bool{}
	engines := map[string]string{}
	add := func(path, engine, label string) {
		if path == "" {
			return
		}
		norm, err := normalizeHome(path)
		if err != nil {
			warnings = append(warnings, err.Error())
			return
		}
		if prev := engines[norm]; prev != "" && prev != engine {
			warnings = append(warnings, fmt.Sprintf("native home %s 同时属于 %s 和 %s，已按 %s 统计", norm, prev, engine, prev))
			return
		}
		engines[norm] = engine
		if labels[norm] == nil {
			labels[norm] = map[string]bool{}
		}
		if label != "" {
			labels[norm][label] = true
		}
	}

	for _, engine := range []string{"claude", "codex"} {
		home, err := defaultHome(engine)
		if err != nil {
			warnings = append(warnings, err.Error())
			continue
		}
		add(home, engine, "")
	}

	profiles, err := providers.Profiles()
	if err != nil {
		warnings = append(warnings, "读取 CLI profile 失败："+err.Error())
	}
	var uncovered []UncoveredProfile
	shared := map[string][]Wrapper{} // engine → wrappers on its default home
	for _, p := range profiles {
		if p.Engine != "claude" && p.Engine != "codex" {
			continue
		}
		name := p.Name
		if name == "" {
			name = p.Command
		}
		if p.NativeHome != "" {
			add(p.NativeHome, p.Engine, name)
			continue
		}
		if filepath.Base(p.Command) == p.Engine {
			home, err := defaultHome(p.Engine)
			if err != nil {
				warnings = append(warnings, err.Error())
				continue
			}
			add(home, p.Engine, name)
			continue
		}
		kind, dir := providers.WrapperUsageHome(p)
		switch kind {
		case providers.WrapperOwnHome:
			add(dir, p.Engine, name)
		case providers.WrapperUnresolvedHome:
			uncovered = append(uncovered, UncoveredProfile{
				Name: name, Engine: p.Engine, Command: p.Command,
				Reason: "包装脚本改写了 home，但 profile 未声明 native_home、脚本里的目录也无法确定；它写入其他目录的 transcript 未计入",
			})
		case providers.WrapperSharedHome:
			shared[p.Engine] = append(shared[p.Engine], Wrapper{Name: name, Command: p.Command, Models: p.Models})
		}
	}
	for engine, list := range shared {
		if home, err := defaultHome(engine); err == nil {
			if norm, err := normalizeHome(home); err == nil {
				sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
				wrappers[norm] = list
			}
		}
	}

	var homes []Home
	for path, set := range labels {
		var names []string
		for name := range set {
			names = append(names, name)
		}
		sort.Strings(names)
		label := strings.Join(names, " / ")
		if label == "" {
			label = engineLabel(engines[path])
		}
		homes = append(homes, Home{Path: path, Engine: engines[path], Label: label, Wrappers: wrappers[path]})
	}
	sort.Slice(homes, func(i, j int) bool {
		if homes[i].Engine != homes[j].Engine {
			return homes[i].Engine < homes[j].Engine
		}
		return homes[i].Path < homes[j].Path
	})
	sort.Slice(uncovered, func(i, j int) bool { return uncovered[i].Name < uncovered[j].Name })
	return homes, uncovered, warnings
}

// ProfilesChanged applies newly saved model declarations to the wrappers in
// the published home set. Transcript buckets need no rescan: Summary reads the
// declarations from this set, so the next read attributes the same usage to
// the newly claimed CLI. The next background scan still rebuilds all homes.
func (s *Service) ProfilesChanged() error {
	profiles, err := providers.Profiles()
	if err != nil {
		return err
	}
	declared := map[string][]string{}
	for _, p := range profiles {
		declared[p.Engine+"\x00"+providers.ProfileID(p)] = p.Models
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[string]Home, len(s.homeSet))
	for path, home := range s.homeSet {
		home.Wrappers = slices.Clone(home.Wrappers)
		for i := range home.Wrappers {
			if models, ok := declared[home.Engine+"\x00"+home.Wrappers[i].Name]; ok {
				home.Wrappers[i].Models = slices.Clone(models)
			}
		}
		next[path] = home
	}
	s.homeSet = next
	return nil
}

// DiscoverHomes is the set of native homes the usage statistics read, for
// other readers of the same transcripts (the live output rate).
func DiscoverHomes() []Home {
	homes, _, _ := discoverHomes()
	return homes
}

// TranscriptRoot is the directory below a home that holds its transcripts.
func TranscriptRoot(engine, home string) string {
	if engine == "claude" {
		return filepath.Join(home, "projects")
	}
	return filepath.Join(home, "sessions")
}

// IsTranscript reports whether path, below root, is a transcript
// listTranscripts would list: a .jsonl file with no hidden name on the way.
func IsTranscript(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || !strings.HasSuffix(rel, ".jsonl") {
		return false
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

// TranscriptFile pairs a transcript path with any os.FileInfo already obtained
// during directory enumeration (nil on symlinks, where callers os.Stat).
type TranscriptFile struct {
	Path string
	Info os.FileInfo
}

// ListTranscriptFiles lists every native transcript below a home along with
// any regular-file os.FileInfo already carried by os.DirEntry.
func ListTranscriptFiles(engine, home string) []TranscriptFile {
	entries, _ := listTranscriptEntries(nil, engine, home)
	out := make([]TranscriptFile, len(entries))
	for i, e := range entries {
		out[i] = TranscriptFile{Path: e.path, Info: e.info}
	}
	return out
}

// ListTranscripts lists every native transcript below a home.
func ListTranscripts(engine, home string) []string {
	entries, _ := listTranscriptEntries(nil, engine, home)
	paths := make([]string, len(entries))
	for i, e := range entries {
		paths[i] = e.path
	}
	return paths
}

type transcriptEntry struct {
	path string
	info os.FileInfo // populated directly when DirEntry is a regular file
}

// listTranscriptEntries lists every native transcript below a home, honouring
// ctx cancellation and reusing DirEntry.Info() on regular files so the caller
// avoids a second os.Stat syscall per file when DirEntry already carries it.
func listTranscriptEntries(ctx context.Context, engine, home string) ([]transcriptEntry, error) {
	root := TranscriptRoot(engine, home)
	var files []transcriptEntry
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return nil // an unreadable directory is skipped, never fatal
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(d.Name(), ".jsonl") && !strings.HasPrefix(d.Name(), ".") {
			var info os.FileInfo
			if d.Type()&fs.ModeSymlink == 0 {
				info, _ = d.Info()
			}
			files = append(files, transcriptEntry{path: path, info: info})
		}
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	return files, nil
}

// SessionOf is the native session a transcript belongs to: a Claude
// transcript is <session>.jsonl (its subagents live in <session>/subagents/),
// a Codex rollout ends in the session's uuid. "" when the name does not say.
func SessionOf(engine, path string) string {
	name := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if engine == "codex" {
		if len(name) >= 36 && uuidLike(name[len(name)-36:]) {
			return name[len(name)-36:]
		}
		return ""
	}
	if dir := filepath.Dir(path); filepath.Base(dir) == "subagents" {
		name = filepath.Base(filepath.Dir(dir))
	}
	if uuidLike(name) {
		return name
	}
	return ""
}

func uuidLike(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return false
			}
		}
	}
	return true
}
