// Package quickcommands stores the user's quick commands in Argo's private
// state directory. A command is a shell line typed into a terminal, an Agent
// launch with an optional opening prompt, or a message sent to the current
// Agent. Commands are global or belong to one Project, so every Workspace of
// that Project shares them.
//
// The file is quick-commands.json. Every mutation replaces it atomically
// (temporary file, fsync, rename) under one in-process lock, so concurrent
// API calls cannot leave a partial or interleaved document.
//
// The schema is versioned (D68): an older document is upgraded by numbered
// one-shot steps, after its original bytes were copied to
// quick-commands.json.v<N>.bak. When that copy fails the store stays read-only
// instead of rewriting the only copy.
package quickcommands

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"syscall"

	"loom/internal/paths"
	"loom/internal/statefile"
)

// FileName is the state file under $XDG_STATE_HOME/loom.
const FileName = "quick-commands.json"

// Version is the current schema version. Version 2 adds the message kind; an
// older loomd refuses a version 2 file instead of rewriting it without the
// message text. Version 3 adds agent recipes (Prompt may carry {vars}); the
// shape is unchanged, so the 2 → 3 step is SameShape.
const Version = 3

// Command kinds, cwd kinds and targets (docs/api.md v1.30).
const (
	KindShell   = "shell"
	KindAgent   = "agent"
	KindMessage = "message"

	CWDProject = "project"
	CWDPath    = "path"
	CWDCurrent = "current"

	TargetCurrent = "current"
	TargetNew     = "new"
)

// Errors the API maps to statuses.
var (
	ErrNotFound = errors.New("常用命令不存在")
	ErrConflict = errors.New("常用命令数据冲突")
	ErrInvalid  = errors.New("常用命令数据无效")
)

// CWD says where a command runs: the Project default directory, one explicit
// directory, or the directory of the current terminal.
type CWD struct {
	Kind string `json:"kind"`
	Path string `json:"path,omitempty"`
}

// Item is one stored quick command. AppendEnter only applies to shell
// commands; CLI and Prompt only to agent commands; Text only to message
// commands. An agent item whose Prompt contains {vars} is a recipe
// (ExtractVars validates the names when it is saved).
type Item struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Command     string `json:"command,omitempty"`
	AppendEnter bool   `json:"appendEnter"`
	CLI         string `json:"cli,omitempty"`
	Prompt      string `json:"prompt,omitempty"`
	Text        string `json:"text,omitempty"`
	CWD         CWD    `json:"cwd"`
	Target      string `json:"target"`
}

type file struct {
	Version  int               `json:"version"`
	Global   []Item            `json:"global"`
	Projects map[string][]Item `json:"projects,omitempty"`
}

type fileStatStamp struct {
	exists    bool
	dev       uint64
	ino       uint64
	size      int64
	mtime     int64
	ctimeSec  int64
	ctimeNsec int64
	mode      os.FileMode
	uid       uint32
	gid       uint32
}

func statFileStamp(path string) (fileStatStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileStatStamp{exists: false}, nil
		}
		return fileStatStamp{}, err
	}
	stamp := fileStatStamp{
		exists: true,
		size:   info.Size(),
		mtime:  info.ModTime().UnixNano(),
		mode:   info.Mode(),
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		stamp.dev = uint64(st.Dev)
		stamp.ino = uint64(st.Ino)
		stamp.uid = st.Uid
		stamp.gid = st.Gid
		stamp.ctimeSec, stamp.ctimeNsec = fileCtime(st)
	}
	return stamp, nil
}

type fileCache struct {
	valid   bool
	textGen uint64
	stamp   fileStatStamp
	file    file
}

// Store is one quick-commands.json. There is one Store per process.
type Store struct {
	mu   sync.Mutex
	path string
	// readOnly is why mutations are refused (the pre-upgrade backup failed,
	// or a newer build wrote the file), from the last read.
	readOnly error
	cache    fileCache
}

// Open returns the store at the default state location and upgrades an older
// document right away (D68: at start, backup first). A failed upgrade does
// not stop loomd: List still works and ReadOnly says why writes are refused.
func Open() (*Store, error) {
	path, err := paths.State(FileName)
	if err != nil {
		return nil, err
	}
	s := &Store{path: path}
	s.mu.Lock()
	_, _ = s.read()
	s.mu.Unlock()
	return s, nil
}

// ReadOnly is non-nil when mutations are refused.
func (s *Store) ReadOnly() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readOnly
}

// OpenAt returns a store backed by path (tests and isolated runs).
func OpenAt(path string) *Store { return &Store{path: path} }

func empty() file {
	return file{Version: Version, Global: []Item{}, Projects: map[string][]Item{}}
}

func cloneFile(f file) file {
	global := make([]Item, len(f.Global))
	copy(global, f.Global)
	projects := make(map[string][]Item, len(f.Projects))
	for id, list := range f.Projects {
		cp := make([]Item, len(list))
		copy(cp, list)
		projects[id] = cp
	}
	return file{Version: f.Version, Global: global, Projects: projects}
}

// stateKind is quick-commands.json (D68).
var stateKind = statefile.Register(statefile.Kind{
	Text: statefile.UserText,
	Name: "quick-commands", Class: "quickcommands", Label: "常用命令",
	Root: statefile.StateRoot, Glob: FileName, Current: Version, Legacy: 1,
	// 1 → 2: the message kind is new; every version 1 item is valid as is.
	// An older loomd refuses version 2 instead of dropping the message text.
	// 2 → 3: agent recipes only change the Prompt's interpretation; same shape.
	Steps: []statefile.Step{{From: 1, Up: statefile.SameShape}, {From: 2, Up: statefile.SameShape}},
})

var textRewrittenGen atomic.Uint64

var _ = statefile.OnTextRewritten(func() {
	textRewrittenGen.Add(1)
})

var _ = statefile.LockText(stateKind.Name, func(_ string, fn func() error) error {
	defer textRewrittenGen.Add(1)
	return fn()
})

func (s *Store) read() (file, error) {
	gen := textRewrittenGen.Load()
	stamp, statErr := statFileStamp(s.path)
	if statErr == nil && s.cache.valid && s.cache.textGen == gen && s.cache.stamp == stamp && (!stamp.exists || stamp.mode.IsRegular()) {
		s.readOnly = nil
		return s.cache.file, nil
	}
	doc, err := stateKind.Load(s.path)
	s.readOnly = nil
	if doc.ReadOnly && doc.Warning != nil {
		// Writes are refused by the framework too; this says why.
		s.readOnly = errors.New(doc.Warning.Message)
	}
	if err != nil {
		s.cache = fileCache{}
		return empty(), err
	}
	if doc.Data == nil {
		if statErr == nil && !stamp.exists && !doc.ReadOnly && doc.Warning == nil {
			if after, err := statFileStamp(s.path); err == nil && after == stamp && textRewrittenGen.Load() == gen {
				s.cache = fileCache{valid: true, textGen: gen, stamp: stamp, file: empty()}
			} else {
				s.cache = fileCache{}
			}
		} else {
			s.cache = fileCache{}
		}
		return empty(), nil
	}
	var f file
	if err := json.Unmarshal(doc.Data, &f); err != nil {
		s.cache = fileCache{}
		_, err = stateKind.Reject(s.path, doc, err)
		return empty(), err
	}
	if f.Global == nil {
		f.Global = []Item{}
	}
	if f.Projects == nil {
		f.Projects = map[string][]Item{}
	}
	if statErr == nil && stamp.exists && stamp.mode.IsRegular() && doc.From == Version && !doc.ReadOnly && doc.Warning == nil {
		if after, err := statFileStamp(s.path); err == nil && after == stamp && textRewrittenGen.Load() == gen {
			s.cache = fileCache{valid: true, textGen: gen, stamp: stamp, file: cloneFile(f)}
		} else {
			s.cache = fileCache{}
		}
	} else {
		s.cache = fileCache{}
	}
	return f, nil
}

func (s *Store) readMutable() (file, error) {
	f, err := s.read()
	if err != nil {
		return empty(), err
	}
	return cloneFile(f), nil
}

// write replaces the document atomically (0600).
func (s *Store) write(f file) error {
	s.cache = fileCache{}
	f.Version = Version
	if f.Global == nil {
		f.Global = []Item{}
	}
	if err := stateKind.Write(s.path, f); err != nil {
		return err
	}
	s.readOnly = nil
	return nil
}

func newID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// List returns the global commands and the commands of projectID (the
// project list is empty when projectID is ""). Both slices are copies.
func (s *Store) List(projectID string) ([]Item, []Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read()
	if err != nil {
		return nil, nil, err
	}
	global := append([]Item{}, f.Global...)
	var project []Item
	if projectID != "" {
		project = append([]Item{}, f.Projects[projectID]...)
	}
	if project == nil {
		project = []Item{}
	}
	return global, project, nil
}

// Create appends one item to projectID ("" is the global list).
func (s *Store) Create(projectID string, it Item) (Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.readMutable()
	if err != nil {
		return Item{}, err
	}
	it.ID = newID()
	if projectID == "" {
		f.Global = append(f.Global, it)
	} else {
		f.Projects[projectID] = append(f.Projects[projectID], it)
	}
	if err := s.write(f); err != nil {
		return Item{}, err
	}
	return it, nil
}

// find locates id across the global list and every project.
func find(f file, id string) (projectID string, index int, ok bool) {
	for i, it := range f.Global {
		if it.ID == id {
			return "", i, true
		}
	}
	for project, list := range f.Projects {
		for i, it := range list {
			if it.ID == id {
				return project, i, true
			}
		}
	}
	return "", -1, false
}

// Get returns one item and the project list that holds it ("" is global).
func (s *Store) Get(id string) (Item, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read()
	if err != nil {
		return Item{}, "", err
	}
	projectID, index, ok := find(f, id)
	if !ok {
		return Item{}, "", ErrNotFound
	}
	if projectID == "" {
		return f.Global[index], "", nil
	}
	return f.Projects[projectID][index], projectID, nil
}

// Update replaces id with it and moves it to targetProjectID ("": global).
// Within the same list the position is kept; a moved item is appended to the
// target list.
func (s *Store) Update(id, targetProjectID string, it Item) (Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.readMutable()
	if err != nil {
		return Item{}, err
	}
	oldProject, index, ok := find(f, id)
	if !ok {
		return Item{}, ErrNotFound
	}
	it.ID = id
	if oldProject == targetProjectID {
		if oldProject == "" {
			f.Global[index] = it
		} else {
			list := f.Projects[oldProject]
			list[index] = it
			f.Projects[oldProject] = list
		}
	} else {
		if oldProject == "" {
			f.Global = append(f.Global[:index], f.Global[index+1:]...)
		} else {
			list := f.Projects[oldProject]
			list = append(list[:index], list[index+1:]...)
			if len(list) == 0 {
				delete(f.Projects, oldProject)
			} else {
				f.Projects[oldProject] = list
			}
		}
		if targetProjectID == "" {
			f.Global = append(f.Global, it)
		} else {
			f.Projects[targetProjectID] = append(f.Projects[targetProjectID], it)
		}
	}
	if err := s.write(f); err != nil {
		return Item{}, err
	}
	return it, nil
}

// Delete removes id from whichever list holds it.
func (s *Store) Delete(id string) (Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.readMutable()
	if err != nil {
		return Item{}, err
	}
	projectID, index, ok := find(f, id)
	if !ok {
		return Item{}, ErrNotFound
	}
	if projectID == "" {
		it := f.Global[index]
		f.Global = append(f.Global[:index], f.Global[index+1:]...)
		if err := s.write(f); err != nil {
			return Item{}, err
		}
		return it, nil
	}
	list := f.Projects[projectID]
	it := list[index]
	list = append(list[:index], list[index+1:]...)
	if len(list) == 0 {
		delete(f.Projects, projectID)
	} else {
		f.Projects[projectID] = list
	}
	if err := s.write(f); err != nil {
		return Item{}, err
	}
	return it, nil
}

// Restore puts a deleted command back (FT46-05 undo) with its own id at
// index of projectID's list ("" is global), clamped to the list. The id must
// not be in use: a second undo, or an id taken since, is ErrConflict.
func (s *Store) Restore(projectID string, index int, it Item) (Item, error) {
	if !validID(it.ID) {
		return Item{}, fmt.Errorf("%w：缺少或无效的命令 id", ErrInvalid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.readMutable()
	if err != nil {
		return Item{}, err
	}
	if _, _, ok := find(f, it.ID); ok {
		return Item{}, fmt.Errorf("%w：这条命令已经在列表里", ErrConflict)
	}
	list := f.Global
	if projectID != "" {
		list = f.Projects[projectID]
	}
	index = max(0, min(index, len(list)))
	list = append(list[:index:index], append([]Item{it}, list[index:]...)...)
	if projectID == "" {
		f.Global = list
	} else {
		f.Projects[projectID] = list
	}
	if err := s.write(f); err != nil {
		return Item{}, err
	}
	return it, nil
}

// validID is the shape newID makes: 16 lowercase hex digits.
func validID(id string) bool {
	if len(id) != 16 {
		return false
	}
	for _, r := range id {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// Reorder sets the order of projectID's list. ids must name exactly the
// commands already in that list, once each.
func (s *Store) Reorder(projectID string, ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.readMutable()
	if err != nil {
		return err
	}
	var list []Item
	if projectID == "" {
		list = f.Global
	} else {
		list = f.Projects[projectID]
	}
	if len(ids) != len(list) {
		return fmt.Errorf("%w：排序必须列出全部 %d 条命令", ErrInvalid, len(list))
	}
	byID := make(map[string]Item, len(list))
	for _, it := range list {
		byID[it.ID] = it
	}
	out := make([]Item, len(ids))
	seen := map[string]bool{}
	for i, id := range ids {
		it, ok := byID[id]
		if !ok || seen[id] {
			return fmt.Errorf("%w：排序里有未知或重复的命令 id", ErrInvalid)
		}
		seen[id] = true
		out[i] = it
	}
	if projectID == "" {
		f.Global = out
	} else {
		f.Projects[projectID] = out
	}
	return s.write(f)
}

// Path is the store's file (the configuration import backs it up first).
func (s *Store) Path() string { return s.path }

// All returns the global list and every project's list, copied.
func (s *Store) All() ([]Item, map[string][]Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read()
	if err != nil {
		return nil, nil, err
	}
	projects := make(map[string][]Item, len(f.Projects))
	for id, list := range f.Projects {
		projects[id] = append([]Item{}, list...)
	}
	return append([]Item{}, f.Global...), projects, nil
}

// Imported is one command an import writes into ProjectID's list ("" is
// global). A command with the same name in that list is replaced in place
// and keeps its id; any other is appended with a new id.
type Imported struct {
	ProjectID string
	Item      Item
}

// Import writes every imported command in one atomic replacement.
func (s *Store) Import(list []Imported) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.readMutable()
	if err != nil {
		return err
	}
	for _, in := range list {
		target := f.Global
		if in.ProjectID != "" {
			target = f.Projects[in.ProjectID]
		}
		it := in.Item
		replaced := false
		for i := range target {
			if target[i].Name == it.Name {
				it.ID = target[i].ID
				target[i] = it
				replaced = true
				break
			}
		}
		if !replaced {
			it.ID = newID()
			target = append(target, it)
		}
		if in.ProjectID == "" {
			f.Global = target
		} else {
			f.Projects[in.ProjectID] = target
		}
	}
	return s.write(f)
}
