package debate

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"loom/internal/paths"
	"loom/internal/statefile"
)

// File is review-debates.json: the settings' defaults and every debate.
type File struct {
	Version  int       `json:"version"`
	Settings *Config   `json:"settings,omitempty"`
	Items    []*Debate `json:"items"`
}

var stateKind = statefile.Register(statefile.Kind{
	Text: statefile.UserText, Name: "review-debates", Class: "review-debates", Label: "对抗审阅记录与默认设置",
	Root: statefile.StateRoot, Glob: "review-debates.json", Current: 1,
})

// maxKept bounds the file: the oldest finished debates go first.
const maxKept = 60

var (
	ErrNotFound = errors.New("没有这个对抗审阅")
	ErrFinished = errors.New("这个对抗审阅已经结束")
)

// Store keeps the debates in memory and writes the file on every change.
type Store struct {
	mu      sync.Mutex
	path    string
	items   []*Debate
	conf    *Config
	loadErr error
	untext  func()
	now     func() time.Time
	// changed is called, unlocked, with a copy after every change.
	changed func(Debate)
}

// Open reads review-debates.json from the state directory. A file this build
// cannot write (a newer one) keeps the debates readable and refuses changes.
func Open(changed func(Debate)) (*Store, error) {
	path, err := paths.State("review-debates.json")
	if err != nil {
		return nil, err
	}
	return OpenAt(path, changed)
}

// OpenAt is Open for a given file.
func OpenAt(path string, changed func(Debate)) (*Store, error) {
	s := &Store{path: path, now: time.Now, changed: changed}
	s.mu.Lock()
	err := s.reloadLocked()
	s.mu.Unlock()
	var ro *statefile.ReadOnlyError
	if err != nil && !errors.As(err, &ro) {
		return nil, err
	}
	s.untext = statefile.OnTextRewritten(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		_ = s.reloadLocked()
	})
	return s, nil
}

func (s *Store) Close() {
	if s.untext != nil {
		s.untext()
	}
}

func (s *Store) reloadLocked() error {
	doc, err := stateKind.Load(s.path)
	s.items, s.conf = nil, nil
	if err == nil && doc.Data != nil {
		var f File
		if uerr := json.Unmarshal(doc.Data, &f); uerr != nil {
			if _, qerr := stateKind.Reject(s.path, doc, uerr); qerr != nil {
				err = qerr
			}
		} else {
			s.items, s.conf = f.Items, f.Settings
		}
	}
	if err == nil && doc.ReadOnly {
		err = &statefile.ReadOnlyError{Kind: stateKind, Path: s.path, Version: doc.From}
	}
	s.loadErr = err
	return err
}

func (s *Store) saveLocked() error {
	if s.loadErr != nil {
		return s.loadErr
	}
	return stateKind.Write(s.path, File{Version: 1, Settings: s.conf, Items: s.items})
}

// NewID is a short random id; it is also the marker's stem.
func NewID() string {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return time.Now().Format("150405")
	}
	return "d" + hex.EncodeToString(b[:])
}

// Settings are the defaults a new debate starts from.
func (s *Store) Settings() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conf == nil {
		return DefaultConfig()
	}
	return *s.conf
}

// SetSettings saves new defaults.
func (s *Store) SetSettings(c Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.conf
	s.conf = &c
	if err := s.saveLocked(); err != nil {
		s.conf = prev
		return err
	}
	return nil
}

// Clone is a deep copy.
func (d Debate) Clone() Debate {
	b, _ := json.Marshal(d)
	var out Debate
	_ = json.Unmarshal(b, &out)
	return out
}

// Create adds a debate.
func (s *Store) Create(d Debate) (Debate, error) {
	s.mu.Lock()
	if d.ID == "" {
		d.ID = NewID()
	}
	now := s.now().UTC()
	d.Created, d.Updated = now, now
	prev := slices.Clone(s.items)
	// Leave room for the new entry so pruning can never drop &d itself, even
	// when every older entry is protected.
	s.pruneLocked(maxKept - 1)
	s.items = append(s.items, &d)
	if err := s.saveLocked(); err != nil {
		s.items = prev
		s.mu.Unlock()
		return Debate{}, err
	}
	out := d.Clone()
	s.mu.Unlock()
	s.publish(out)
	return out, nil
}

func (s *Store) pruneLocked(limit int) {
	for len(s.items) > limit {
		drop := slices.IndexFunc(s.items, func(d *Debate) bool { return !d.Busy() && d.Status != StatusBriefReady })
		if drop < 0 {
			return
		}
		s.items = slices.Delete(s.items, drop, drop+1)
	}
}

func (s *Store) publish(d Debate) {
	if s.changed != nil {
		s.changed(d)
	}
}

// Get returns a copy.
func (s *Store) Get(id string) (Debate, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.items {
		if d.ID == id {
			return d.Clone(), true
		}
	}
	return Debate{}, false
}

// List returns copies of one workspace's debates, oldest first; ws "" is all.
func (s *Store) List(ws string) []Debate {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Debate{}
	for _, d := range s.items {
		if ws == "" || d.WS == ws {
			out = append(out, d.Clone())
		}
	}
	return out
}

// ActiveIDs lists the debates that are still going.
func (s *Store) ActiveIDs() []string {
	return s.ids(func(d *Debate) bool { return d.Active() })
}

// BusyIDs lists the debates the engine looks at: the active ones and the
// finished ones that still have a message to write.
func (s *Store) BusyIDs() []string {
	return s.ids(func(d *Debate) bool { return d.Busy() })
}

func (s *Store) ids(keep func(*Debate) bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return nil
	}
	var out []string
	for _, d := range s.items {
		if keep(d) {
			out = append(out, d.ID)
		}
	}
	return out
}

// Update runs fn on the debate under the store's lock and saves the result.
// fn returning an error leaves the debate as it was in memory and on disk.
func (s *Store) Update(id string, fn func(*Debate) error) (Debate, error) {
	s.mu.Lock()
	var cur *Debate
	for _, d := range s.items {
		if d.ID == id {
			cur = d
			break
		}
	}
	if cur == nil {
		s.mu.Unlock()
		return Debate{}, ErrNotFound
	}
	before := cur.Clone()
	if err := fn(cur); err != nil {
		*cur = before
		s.mu.Unlock()
		return Debate{}, err
	}
	cur.Updated = s.now().UTC()
	if err := s.saveLocked(); err != nil {
		*cur = before
		s.mu.Unlock()
		return Debate{}, err
	}
	out := cur.Clone()
	s.mu.Unlock()
	s.publish(out)
	return out, nil
}

// SetTokens records the measured usage without writing the file: it is
// measured again from the transcripts after a restart.
func (s *Store) SetTokens(id string, author, reviewer int64) {
	s.mu.Lock()
	var out Debate
	changed := false
	for _, d := range s.items {
		if d.ID == id && (d.Author.Tokens != author || d.Reviewer.Tokens != reviewer) {
			d.Author.Tokens, d.Reviewer.Tokens = author, reviewer
			out, changed = d.Clone(), true
		}
	}
	s.mu.Unlock()
	if changed {
		s.publish(out)
	}
}
