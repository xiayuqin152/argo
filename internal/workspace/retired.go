package workspace

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"loom/internal/paths"
	"loom/internal/statefile"
)

// maxRetired bounds retired-tasks.json; the oldest names drop out first.
const maxRetired = 5000

// RetiredName is a task name Loom has used.
type RetiredName struct {
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

// Retired is retired-tasks.json in the config directory: every task name
// Loom created or deleted. A name is not used again, so an Agent CLI that
// keys its session history by path never resumes an old task's history in a
// new one (Orca #14350).
type Retired struct {
	mu   sync.Mutex
	path string
}

// OpenRetired returns the list at the default location.
func OpenRetired() (*Retired, error) {
	dir, err := paths.ConfigDir()
	if err != nil {
		return nil, err
	}
	return &Retired{path: filepath.Join(dir, "retired-tasks.json")}, nil
}

// OpenRetiredAt returns the list backed by path.
func OpenRetiredAt(path string) *Retired { return &Retired{path: path} }

type retiredFile struct {
	Version int           `json:"version"`
	Names   []RetiredName `json:"names"`
}

// retiredKind is retired-tasks.json; it is restored with the workspaces.
var retiredKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText,
	Name: "retired-tasks", Class: "workspaces", Label: "用过的任务名记录",
	Root: statefile.ConfigRoot, Glob: "retired-tasks.json", Current: 1, Legacy: 1,
})

func (r *Retired) read() ([]RetiredName, error) {
	doc, err := retiredKind.Load(r.path)
	if err != nil || doc.Data == nil {
		return nil, err
	}
	var f retiredFile
	if err := json.Unmarshal(doc.Data, &f); err != nil {
		_, err = retiredKind.Reject(r.path, doc, err)
		return nil, err
	}
	return f.Names, nil
}

// Has reports whether name was used.
func (r *Retired) Has(name string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	names, err := r.read()
	if err != nil {
		return false, err
	}
	for _, n := range names {
		if n.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// Add records name as used.
func (r *Retired) Add(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	names, err := r.read()
	if err != nil {
		return err
	}
	for _, n := range names {
		if n.Name == name {
			return nil
		}
	}
	names = append(names, RetiredName{Name: name, At: time.Now().UTC()})
	if len(names) > maxRetired {
		names = names[len(names)-maxRetired:]
	}
	return retiredKind.Write(r.path, retiredFile{Version: retiredKind.Current, Names: names})
}

// Suggest is the first name-2, name-3, … that taken rejects, "" when none
// up to name-99 is free.
func Suggest(name string, taken func(string) bool) string {
	for i := 2; i < 100; i++ {
		if c := name + "-" + strconv.Itoa(i); !taken(c) {
			return c
		}
	}
	return ""
}
