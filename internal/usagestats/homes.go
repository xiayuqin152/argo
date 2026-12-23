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
	"syscall"

	"loom/internal/agent/model"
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

// Claude and Codex can share a native home. Their transcript roots differ.
type homeKey struct{ engine, path string }

func (h Home) key() homeKey { return homeKey{h.Engine, h.Path} }

func engineLabel(engine string) string {
	if engine == "codex" {
		return "Codex"
	}
	return "Claude Code"
}

// discoverHomes reads the configured profiles and the CLI detector's latest
// snapshot. Usage polling never starts a CLI probe or executes a wrapper.
func discoverHomes() ([]Home, []UncoveredProfile, []string) {
	var warnings []string
	labels := map[homeKey]map[string]bool{}
	defaults := map[string]homeKey{}
	add := func(key homeKey, label string) {
		if key.path == "" {
			return
		}
		if labels[key] == nil {
			labels[key] = map[string]bool{}
		}
		if label != "" {
			labels[key][label] = true
		}
	}
	resolve := func(p model.Profile) homeKey {
		home, source := providers.EffectiveHome(p)
		if source == providers.HomeSourceUnknown {
			warnings = append(warnings, p.Engine+"："+providers.EffectiveHomeError(p).Error())
		}
		return homeKey{p.Engine, home}
	}
	for _, engine := range []string{"claude", "codex"} {
		defaults[engine] = resolve(model.Profile{Engine: engine})
		add(defaults[engine], "")
	}

	profiles, err := providers.SnapshotProfiles()
	if err != nil {
		warnings = append(warnings, "读取 CLI profile 失败："+err.Error())
	}
	var uncovered []UncoveredProfile
	shared := map[homeKey][]Wrapper{}
	for _, p := range profiles {
		if p.Engine != "claude" && p.Engine != "codex" {
			continue
		}
		name := providers.ProfileID(p)
		if p.NativeHome != "" {
			add(resolve(p), name)
			continue
		}
		key := defaults[p.Engine]
		if providers.IsNativeCommand(p) {
			add(key, name)
			continue
		}
		kind, dir := providers.WrapperUsageHome(p)
		switch kind {
		case providers.WrapperOwnHome:
			p.NativeHome = dir
			add(resolve(p), name)
		case providers.WrapperUnresolvedHome:
			uncovered = append(uncovered, UncoveredProfile{
				Name: name, Engine: p.Engine, Command: p.Command,
				Reason: "包装脚本改写了 home，但 profile 未声明 native_home、脚本里的目录也无法确定；它写入其他目录的 transcript 未计入",
			})
		case providers.WrapperSharedHome:
			// Retain all model rules, but only offer an edit of the
			// profile that a command-only write will actually change.
			command := p.Command
			if target, _ := providers.CommandProfile(profiles, command); target.Name != p.Name {
				command = ""
			}
			shared[key] = append(shared[key], Wrapper{Name: name, Command: command, Models: p.Models})
		}
	}

	var homes []Home
	for key, set := range labels {
		var names []string
		for name := range set {
			names = append(names, name)
		}
		sort.Strings(names)
		label := strings.Join(names, " / ")
		if label == "" {
			label = engineLabel(key.engine)
		}
		list := shared[key]
		sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
		homes = append(homes, Home{Path: key.path, Engine: key.engine, Label: label, Wrappers: list})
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
	s.profileMu.Lock()
	defer s.profileMu.Unlock()
	profiles, err := providers.SnapshotProfiles()
	if err != nil {
		return err
	}
	declared := map[string][]string{}
	for _, p := range profiles {
		declared[p.Engine+"\x00"+providers.ProfileID(p)] = p.Models
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[homeKey]Home, len(s.homeSet))
	for key, home := range s.homeSet {
		next[key] = withDeclaredModels(home, declared)
	}
	s.homeSet = next
	if s.scanRun != nil {
		s.scanRun.declared = declared
	}
	return nil
}

func withDeclaredModels(home Home, declared map[string][]string) Home {
	home.Wrappers = slices.Clone(home.Wrappers)
	for i := range home.Wrappers {
		if models, ok := declared[home.Engine+"\x00"+home.Wrappers[i].Name]; ok {
			home.Wrappers[i].Models = models
		}
	}
	return home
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

// isWorkflowJournal reports whether path ends in subagents/workflows/<run>/journal.jsonl,
// which is Claude Code's Workflow tool event log rather than a model transcript.
func isWorkflowJournal(path string) bool {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(path)), "/")
	n := len(parts)
	return n >= 4 && parts[n-1] == "journal.jsonl" && parts[n-3] == "workflows" && parts[n-4] == "subagents"
}

// IsTranscript reports whether path, below root, is a transcript
// ListTranscripts would list: a .jsonl file with no hidden name on the way.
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
	return !isWorkflowJournal(rel)
}

// TranscriptFile pairs a transcript with the stat used to select it.
type TranscriptFile struct {
	Path    string
	Info    os.FileInfo
	Aliases []string // other names a watcher can report for this file
	link    bool
}

// transcriptID identifies a physical file within an engine. Multiple homes
// may point at the same file. Two copies with identical counters are still
// separate transcripts unless the records themselves carry a shared ID.
type transcriptID struct {
	engine string
	file   fileIdentity
}

// fileIdentity is the device/inode pair used by os.SameFile on Unix.
type fileIdentity [2]uint64

func identityOf(info os.FileInfo) fileIdentity {
	st := info.Sys().(*syscall.Stat_t)
	return fileIdentity{uint64(st.Dev), uint64(st.Ino)}
}

func identifyTranscript(engine string, info os.FileInfo) transcriptID {
	return transcriptID{engine, identityOf(info)}
}

func (f TranscriptFile) preferredTo(prev TranscriptFile, engine string) bool {
	named := SessionOf(engine, f.Path) != ""
	if named != (SessionOf(engine, prev.Path) != "") {
		return named
	}
	return prev.link && !f.link
}

// TranscriptTree contains one home's files and any discovery error.
type TranscriptTree struct {
	Home  Home
	Files []TranscriptFile
	Err   error
}

// ListHomeTranscripts chooses the same path for history and live rates.
// Prefer a native session name over a nameless alias, then a regular name
// over a symlink. Otherwise keep the first home in discovery order.
func ListHomeTranscripts(ctx context.Context, homes []Home) []TranscriptTree {
	trees := make([]TranscriptTree, len(homes))
	owners := make(map[transcriptID]*TranscriptFile)
	for i, home := range homes {
		files, err := listTranscriptEntries(ctx, home.Engine, home.Path)
		if ctx.Err() != nil {
			return nil
		}
		trees[i] = TranscriptTree{Home: home, Files: files, Err: err}
		for j := range files {
			file := &files[j]
			id := identifyTranscript(home.Engine, file.Info)
			if prev := owners[id]; prev != nil {
				if !file.preferredTo(*prev, home.Engine) {
					prev.Aliases = append(prev.Aliases, file.Path)
					file.Path = ""
					continue
				}
				file.Aliases = append(prev.Aliases, prev.Path)
				prev.Path = ""
			}
			owners[id] = file
		}
	}
	for i := range trees {
		trees[i].Files = slices.DeleteFunc(trees[i].Files, func(f TranscriptFile) bool { return f.Path == "" })
	}
	return trees
}

// ListTranscriptFiles lists readable directories' regular transcripts.
func ListTranscriptFiles(engine, home string) []TranscriptFile {
	files, _ := listTranscriptEntries(context.Background(), engine, home)
	return files
}

// ListTranscripts lists every native transcript below a home.
func ListTranscripts(engine, home string) []string {
	entries := ListTranscriptFiles(engine, home)
	paths := make([]string, len(entries))
	for i, e := range entries {
		paths[i] = e.Path
	}
	return paths
}

// A missing transcript root is normal for a CLI never used on this machine.
// Keep other readable directories and report the first access error per home.
func listTranscriptEntries(ctx context.Context, engine, home string) ([]TranscriptFile, error) {
	root := TranscriptRoot(engine, home)
	var files []TranscriptFile
	var firstErr error
	note := func(err error) {
		if firstErr == nil && !os.IsNotExist(err) {
			firstErr = fmt.Errorf("%s: %w", root, err)
		}
	}
	// Follow a linked projects/ or sessions/ root. WalkDir skips directory
	// symlinks within it, including links back to the root.
	err := fs.WalkDir(os.DirFS(root), ".", func(rel string, d os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			note(err)
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && rel != "." {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".jsonl") || strings.HasPrefix(d.Name(), ".") || isWorkflowJournal(rel) {
			return nil
		}
		path := filepath.Join(root, rel)
		var info os.FileInfo
		link := d.Type()&fs.ModeSymlink != 0
		if link {
			info, err = os.Stat(path)
		} else {
			info, err = d.Info()
		}
		if err != nil {
			note(err)
		} else if info.Mode().IsRegular() {
			files = append(files, TranscriptFile{Path: path, Info: info, link: link})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, firstErr
}

// SessionOf is the native session a transcript belongs to: a Claude
// transcript is <session>.jsonl (its subagents live below <session>/subagents/,
// including Workflow agent transcripts under <session>/subagents/workflows/<run>/),
// a Codex rollout ends in the session's uuid. "" when the name does not say.
func SessionOf(engine, path string) string {
	clean := filepath.Clean(path)
	name := strings.TrimSuffix(filepath.Base(clean), ".jsonl")
	if engine == "codex" {
		if len(name) >= 36 && uuidLike(name[len(name)-36:]) {
			return name[len(name)-36:]
		}
		return ""
	}
	if isWorkflowJournal(clean) {
		return ""
	}
	for dir := filepath.Dir(clean); ; dir = filepath.Dir(dir) {
		parent := filepath.Dir(dir)
		if filepath.Base(dir) == "subagents" {
			if sid := filepath.Base(parent); uuidLike(sid) {
				return sid
			}
		}
		if parent == dir {
			break
		}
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
