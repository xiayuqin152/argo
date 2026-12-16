package review

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"loom/internal/paths"
	"loom/internal/statefile"
)

// Thread states (v1.12): 待回答 / 已回答 / 已解决.
const (
	StatusPending  = "pending"  // 待回答: the last message is the user's
	StatusAnswered = "answered" // 已回答: the last message is an Agent's
	StatusResolved = "resolved" // 已解决
)

// Sides of a diff a note is on.
const (
	SideNew = "new" // head version line numbers
	SideOld = "old" // base version line numbers
)

// Message is one entry of a thread. Author is "user" or "agent:<run>".
type Message struct {
	Author  string    `json:"author"`
	CLIName string    `json:"cliName,omitempty"`
	Body    string    `json:"body"`
	At      time.Time `json:"at"`
}

// Anchor is what a note points at, kept to relocate it after edits: the
// selected lines and up to 3 lines before and after them.
type Anchor struct {
	Before   []string `json:"before"`
	Selected string   `json:"selected"`
	After    []string `json:"after"`
}

// MRLink ties a note to an MR (v1.11).
type MRLink struct {
	URL string `json:"url"`
	// Draft: an MR draft of the note (DraftID) may still be on the MR, kept
	// when loomd could not tell whether a publish went through (RP-3).
	Draft     bool   `json:"draft,omitempty"`
	DraftID   string `json:"draftId,omitempty"`
	Published bool   `json:"published,omitempty"` // published to the MR
	Head      string `json:"head,omitempty"`      // MR head commit it was written on
}

// Note is one discussion thread on a file and line range.
type Note struct {
	ID        string    `json:"id"`
	Repo      string    `json:"repo"`
	Path      string    `json:"path"` // repo-relative
	Side      string    `json:"side"`
	Ref       string    `json:"ref,omitempty"` // version the lines are in; "" = working tree
	StartLine int       `json:"startLine"`
	EndLine   int       `json:"endLine"`
	Anchor    Anchor    `json:"anchor"`
	Messages  []Message `json:"messages"`
	Status    string    `json:"status"`
	Outdated  bool      `json:"outdated"`
	// From names who wrote the note when it is not the user (an Agent's
	// review comment, v1.11 「来自 <Agent 名>」).
	From        string     `json:"from,omitempty"`
	SentToAgent bool       `json:"sentToAgent"`
	SentAt      *time.Time `json:"sentAt,omitempty"`
	// SentTo is who the thread was last sent to (RV-04): a follow-up in the
	// thread goes to the same Agent while it is still there.
	SentTo *SentTo `json:"sentTo,omitempty"`
	// SentBase is the working-tree snapshot taken when the thread was last
	// sent with 让 Agent 改 (FT71-03), SentLines where its anchor was in it
	// (nil: not found there), FixTo who it was sent to then (an ask later
	// moves SentTo only, BG142-01). Touched is computed on listing, never
	// stored: whether those lines changed since (TouchedYes/TouchedNo, ""
	// unknown or not applicable).
	SentBase  string    `json:"sentBase,omitempty"`
	SentLines *Lines    `json:"sentLines,omitempty"`
	FixTo     *SentTo   `json:"fixTo,omitempty"`
	Touched   string    `json:"touched,omitempty"`
	Unread    bool      `json:"unread"` // an Agent answered and the user has not looked
	MR        *MRLink   `json:"mr,omitempty"`
	Created   time.Time `json:"created"`
	Updated   time.Time `json:"updated"`
}

// SentTo names the target of a send: an Agent run and its terminal, or the
// CLI of a read-only answer task, with the name the user saw.
type SentTo struct {
	Run      string `json:"run,omitempty"`
	Terminal string `json:"terminal,omitempty"`
	CLI      string `json:"cli,omitempty"`
	Name     string `json:"name,omitempty"`
}

var sentToID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

func (t *SentTo) check() error {
	if t == nil {
		return nil
	}
	for _, v := range []string{t.Run, t.Terminal, t.CLI} {
		if v != "" && !sentToID.MatchString(v) {
			return invalid("发送目标不合法")
		}
	}
	if t.Run == "" && t.Terminal == "" && t.CLI == "" {
		return invalid("发送目标不合法")
	}
	if len(t.Name) > 200 {
		t.Name = t.Name[:200]
	}
	return nil
}

// notesFile is ~/.local/state/loom/notes/<repo key>.json.
type notesFile struct {
	Version int               `json:"version"`
	Repo    string            `json:"repo"`
	Notes   []Note            `json:"notes"`
	Viewed  map[string]string `json:"viewed,omitempty"` // path → blob id
	Since   *SincePoint       `json:"since,omitempty"`  // the last review point (RV-01)
}

var notesTextGen atomic.Uint64

// openNotes lists the Notes stores opened in this process: the purge of
// internal data rewrites notes/<key>.json holding the lock of every store on
// its directory, so none of their read-modify-writes interleaves with it
// (BG212-02) and their cached entries are invalidated under lock.
var openNotes struct {
	mu     sync.Mutex
	stores []*Notes
}

func init() {
	statefile.OnTextRewritten(func() {
		notesTextGen.Add(1)
	})
	statefile.LockText(notesKind.Name, func(path string, fn func() error) error {
		dir := filepath.Clean(filepath.Dir(path))
		key, isNoteFile := strings.CutSuffix(filepath.Base(path), ".json")
		openNotes.mu.Lock()
		var held []*Notes
		for _, n := range openNotes.stores {
			if filepath.Clean(n.dir) == dir {
				held = append(held, n)
			}
		}
		openNotes.mu.Unlock()
		for _, n := range held {
			n.mu.Lock()
			defer n.mu.Unlock()
		}
		defer func() {
			for _, n := range held {
				if isNoteFile {
					delete(n.cache, key)
				} else {
					clear(n.cache)
				}
			}
			notesTextGen.Add(1)
		}()
		return fn()
	})
}

type cachedNotesFile struct {
	info os.FileInfo
	gen  uint64
	doc  notesFile
}

// Notes stores threads per repository with atomic 0600 writes.
type Notes struct {
	mu    sync.Mutex
	dir   string
	now   func() time.Time
	cache map[string]cachedNotesFile
}

func openNotesAt(dir string) *Notes {
	n := &Notes{dir: filepath.Clean(dir), now: time.Now}
	openNotes.mu.Lock()
	openNotes.stores = append(openNotes.stores, n)
	openNotes.mu.Unlock()
	return n
}

// OpenNotes uses $XDG_STATE_HOME/loom/notes.
func OpenNotes() (*Notes, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return nil, err
	}
	return openNotesAt(filepath.Join(dir, "notes")), nil
}

// RepoKey names a repository's notes file: 16 hex of sha256(top level).
func RepoKey(repo string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(repo)))
	return hex.EncodeToString(sum[:8])
}

var noteID = regexp.MustCompile(`^([0-9a-f]{16})-[0-9a-f]{8}$`)

// ValidNoteID reports whether id has the form <repo key>-<8 hex>.
func ValidNoteID(id string) bool { return noteID.MatchString(id) }

// ErrNoNote is a thread id that does not exist.
var ErrNoNote = errors.New("讨论串不存在")

func (n *Notes) file(key string) string { return filepath.Join(n.dir, key+".json") }

// notesKind is notes/<repo key>.json (D68); A2 wrote it without a version.
// One repository's file being unreadable never affects another's.
var notesKind = statefile.Register(statefile.Kind{
	Text: statefile.UserText,
	Name: "review-notes", Class: "review", Label: "审阅评论",
	Root: statefile.StateRoot, Glob: "notes/*.json", Current: 1, Legacy: 1,
	Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}},
})

func sameNotesFile(a, b os.FileInfo) bool {
	return a != nil && b != nil &&
		os.SameFile(a, b) &&
		a.Size() == b.Size() &&
		a.Mode() == b.Mode() &&
		a.ModTime().Equal(b.ModTime()) &&
		sameFileCtime(a, b)
}

func cloneNote(src Note) Note {
	dst := src
	dst.Anchor.Before = slices.Clone(src.Anchor.Before)
	dst.Anchor.After = slices.Clone(src.Anchor.After)
	dst.Messages = slices.Clone(src.Messages)
	if src.SentAt != nil {
		v := *src.SentAt
		dst.SentAt = &v
	}
	if src.SentTo != nil {
		v := *src.SentTo
		dst.SentTo = &v
	}
	if src.SentLines != nil {
		v := *src.SentLines
		dst.SentLines = &v
	}
	if src.FixTo != nil {
		v := *src.FixTo
		dst.FixTo = &v
	}
	if src.MR != nil {
		v := *src.MR
		dst.MR = &v
	}
	return dst
}

func cloneNotesFile(src notesFile) notesFile {
	dst := src
	if src.Notes != nil {
		dst.Notes = make([]Note, len(src.Notes))
		for i := range src.Notes {
			dst.Notes[i] = cloneNote(src.Notes[i])
		}
	}
	if src.Viewed != nil {
		dst.Viewed = make(map[string]string, len(src.Viewed))
		for k, v := range src.Viewed {
			dst.Viewed[k] = v
		}
	}
	if src.Since != nil {
		v := *src.Since
		dst.Since = &v
	}
	return dst
}

// readView returns the parsed notes file from the stat-stamp-validated cache
// when the on-disk file has not changed. Callers hold n.mu and must not mutate
// the returned slices, maps, or pointers.
func (n *Notes) readView(key string) (notesFile, error) {
	path := n.file(key)
	gen := notesTextGen.Load()
	info, statErr := os.Stat(path)
	if errors.Is(statErr, os.ErrNotExist) {
		delete(n.cache, key)
		return notesFile{}, nil
	}
	if statErr == nil && info.Mode().IsRegular() && n.cache != nil {
		if e, ok := n.cache[key]; ok && e.gen == gen && sameNotesFile(e.info, info) {
			return e.doc, nil
		}
	}
	var f notesFile
	doc, err := notesKind.Load(path)
	if err != nil || doc.Data == nil {
		delete(n.cache, key)
		return f, err
	}
	if err := json.Unmarshal(doc.Data, &f); err != nil {
		delete(n.cache, key)
		_, err = notesKind.Reject(path, doc, err)
		return notesFile{}, err
	}
	// Never edit a misplaced document or route a reply to an ambiguous
	// thread. Keep the file intact for recovery.
	if RepoKey(f.Repo) != key {
		return notesFile{}, invalid("评论文件与仓库路径不匹配")
	}
	seen := make(map[string]bool, len(f.Notes))
	for i, note := range f.Notes {
		if note.Repo != f.Repo || !ValidNoteID(note.ID) || !strings.HasPrefix(note.ID, key) ||
			seen[note.ID] || len(note.Messages) == 0 || checkRelPath(note.Path) != nil ||
			!validLineRange(note.StartLine, note.EndLine) {
			return notesFile{}, invalid("评论文件中第 %d 条记录无效或重复", i+1)
		}
		seen[note.ID] = true
	}
	if statErr == nil && info.Mode().IsRegular() && doc.From == notesKind.Current && !doc.ReadOnly && doc.Warning == nil {
		if after, err := os.Stat(path); err == nil && sameNotesFile(info, after) && notesTextGen.Load() == gen {
			if n.cache == nil {
				n.cache = map[string]cachedNotesFile{}
			}
			n.cache[key] = cachedNotesFile{info: info, gen: gen, doc: f}
		} else {
			delete(n.cache, key)
		}
	} else {
		delete(n.cache, key)
	}
	return f, nil
}

func (n *Notes) read(key string) (notesFile, error) {
	f, err := n.readView(key)
	if err != nil {
		return notesFile{}, err
	}
	return cloneNotesFile(f), nil
}

// write saves f as the repository's file. It writes only a change (UD-13):
// content equal to the file's is left alone, and a file left without
// threads, viewed marks and review point is removed rather than written
// empty (no file stands for an unused repository).
func (n *Notes) write(key string, f notesFile) error {
	path := n.file(key)
	delete(n.cache, key)
	if len(f.Notes) == 0 && len(f.Viewed) == 0 && f.Since == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	f.Version = notesKind.Current
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(bytes.TrimRight(old, "\n"), b) {
		return nil
	}
	gen := notesTextGen.Load()
	if err := notesKind.WriteRaw(path, b); err != nil {
		return err
	}
	if after, err := os.Stat(path); err == nil && after.Mode().IsRegular() && after.Size() == int64(len(b)+1) && notesTextGen.Load() == gen {
		if n.cache == nil {
			n.cache = map[string]cachedNotesFile{}
		}
		n.cache[key] = cachedNotesFile{info: after, gen: gen, doc: cloneNotesFile(f)}
	}
	return nil
}

// errUnchanged from an update function: nothing changed, keep the file
// as it is (no write, no fsync).
var errUnchanged = errors.New("unchanged")

// update runs fn on the repository's file under the lock and saves it.
func (n *Notes) update(repo string, fn func(*notesFile) error) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	key := RepoKey(repo)
	f, err := n.read(key)
	if err != nil {
		return err
	}
	f.Repo = repo
	if err := fn(&f); err != nil {
		if errors.Is(err, errUnchanged) {
			return nil
		}
		return err
	}
	return n.write(key, f)
}

// byID finds the note's file from the id prefix and edits the note.
func (n *Notes) byID(id string, fn func(*notesFile, *Note) error) (Note, error) {
	m := noteID.FindStringSubmatch(id)
	if m == nil {
		return Note{}, ErrNoNote
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	f, err := n.read(m[1])
	if err != nil {
		return Note{}, err
	}
	for i := range f.Notes {
		if f.Notes[i].ID == id {
			out := f.Notes[i]
			before := contentOf(out)
			if err := fn(&f, &f.Notes[i]); err != nil {
				return Note{}, err
			}
			if i < len(f.Notes) && f.Notes[i].ID == id { // not deleted
				if contentOf(f.Notes[i]) == before {
					return out, nil // a no-op edit is no update (UD-13)
				}
				out = f.Notes[i]
			}
			return out, n.write(m[1], f)
		}
	}
	return Note{}, ErrNoNote
}

// contentOf is a note without its Updated time, to tell a real edit.
func contentOf(note Note) string {
	note.Updated = time.Time{}
	b, _ := json.Marshal(note)
	return string(b)
}

// Get returns one note.
func (n *Notes) Get(id string) (Note, error) {
	m := noteID.FindStringSubmatch(id)
	if m == nil {
		return Note{}, ErrNoNote
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	f, err := n.readView(m[1])
	if err != nil {
		return Note{}, err
	}
	for _, note := range f.Notes {
		if note.ID == id {
			return cloneNote(note), nil
		}
	}
	return Note{}, ErrNoNote
}

// List returns the repository's notes ordered by path and line; path ""
// means all files, open drops resolved threads.
func (n *Notes) List(repo, path string, open bool) ([]Note, error) {
	n.mu.Lock()
	f, err := n.readView(RepoKey(repo))
	if err != nil {
		n.mu.Unlock()
		return nil, err
	}
	out := []Note{}
	for _, note := range f.Notes {
		if (path == "" || note.Path == path) && (!open || note.Status != StatusResolved) {
			out = append(out, cloneNote(note))
		}
	}
	n.mu.Unlock()
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].StartLine < out[j].StartLine
	})
	return out, nil
}

// limits on stored text
const (
	maxBody     = 64 << 10
	maxSelected = 64 << 10
	maxNotes    = 5000
)

// MaxNotes is the per-repository note cap (Settings › 数据与隐私 shows it).
const MaxNotes = maxNotes

// NewNote is what creating a thread takes.
type NewNote struct {
	Path         string  `json:"path"`
	Side         string  `json:"side"`
	Ref          string  `json:"ref"`
	StartLine    int     `json:"startLine"`
	EndLine      int     `json:"endLine"`
	Anchor       Anchor  `json:"anchor"`
	ExpectedText *string `json:"expectedText,omitempty"` // displayed patch selection, including an empty line
	Body         string  `json:"body"`
	MR           string  `json:"mr,omitempty"`
	MRHead       string  `json:"mrHead,omitempty"`
}

func (in *NewNote) check() error {
	if in.Side == "" {
		in.Side = SideNew
	}
	if in.Side != SideNew && in.Side != SideOld {
		return invalid("side 只能是 new 或 old")
	}
	if err := checkRelPath(in.Path); err != nil {
		return err
	}
	if in.Ref != "" {
		if err := checkRef(in.Ref); err != nil {
			return err
		}
	}
	if in.MRHead != "" {
		if err := checkRef(in.MRHead); err != nil {
			return err
		}
	}
	if !validLineRange(in.StartLine, in.EndLine) {
		return invalid("行号不合法")
	}
	if strings.TrimSpace(in.Body) == "" || len(in.Body) > maxBody {
		return invalid("评论内容不能为空，且不超过 64 KiB")
	}
	if len(in.Anchor.Selected) > maxSelected || len(in.Anchor.Before) > 3 || len(in.Anchor.After) > 3 {
		return invalid("锚点过大")
	}
	return nil
}

// checkRelPath accepts a clean repo-relative path.
func checkRelPath(p string) error {
	if p == "" || filepath.IsAbs(p) || filepath.Clean(p) != p || p == ".." || strings.HasPrefix(p, "../") || strings.ContainsRune(p, 0) {
		return invalid("path 必须是仓库内的相对路径")
	}
	return nil
}

// Allocate under the store lock so a collision cannot alias another thread.
func (f *notesFile) newID(random io.Reader) (string, error) {
	prefix := RepoKey(f.Repo) + "-"
	var b [4]byte
	for {
		if _, err := io.ReadFull(random, b[:]); err != nil {
			return "", err
		}
		id := prefix + hex.EncodeToString(b[:])
		if !slices.ContainsFunc(f.Notes, func(n Note) bool { return n.ID == id }) {
			return id, nil
		}
	}
}

// Create adds a thread whose first message is from author.
func (n *Notes) Create(repo string, in NewNote, author, cli string) (Note, error) {
	if err := in.check(); err != nil {
		return Note{}, err
	}
	now := n.now().UTC()
	note := Note{
		Repo: repo, Path: in.Path, Side: in.Side, Ref: in.Ref,
		StartLine: in.StartLine, EndLine: in.EndLine, Anchor: in.Anchor,
		Messages: []Message{{Author: author, CLIName: cli, Body: in.Body, At: now}},
		Created:  now, Updated: now,
	}
	if author != AuthorUser {
		note.From = author
		if cli != "" {
			note.From = cli + " (" + author + ")"
		}
		note.Unread = true
	}
	if in.MR != "" {
		note.MR = &MRLink{URL: in.MR, Head: in.MRHead}
	}
	note.Status = statusOf(note)
	err := n.update(repo, func(f *notesFile) error {
		if len(f.Notes) >= maxNotes {
			return invalid("该仓库的评论已达上限 %d 条", maxNotes)
		}
		id, err := f.newID(rand.Reader)
		if err != nil {
			return err
		}
		note.ID = id
		f.Notes = append(f.Notes, note)
		return nil
	})
	return note, err
}

// AuthorUser is the user's author name.
const AuthorUser = "user"

// AgentAuthor is the author name of an Agent run.
func AgentAuthor(run string) string { return "agent:" + run }

func statusOf(note Note) string {
	if note.Status == StatusResolved {
		return StatusResolved
	}
	if len(note.Messages) > 0 && note.Messages[len(note.Messages)-1].Author != AuthorUser {
		return StatusAnswered
	}
	return StatusPending
}

// Reply appends a message. A reply reopens a resolved thread.
func (n *Notes) Reply(id, author, cli, body string) (Note, error) {
	if strings.TrimSpace(body) == "" || len(body) > maxBody {
		return Note{}, invalid("回复内容不能为空，且不超过 64 KiB")
	}
	return n.byID(id, func(_ *notesFile, note *Note) error {
		now := n.now().UTC()
		note.Messages = append(note.Messages, Message{Author: author, CLIName: cli, Body: body, At: now})
		note.Updated = now
		note.Status = ""
		note.Status = statusOf(*note)
		note.Unread = author != AuthorUser
		if author == AuthorUser {
			note.SentToAgent = false // a follow-up has not been sent yet
		}
		return nil
	})
}

// Patch is an edit of a thread; nil fields stay.
type Patch struct {
	Body     *string `json:"body,omitempty"`     // replaces the first message (the user's)
	Resolved *bool   `json:"resolved,omitempty"` // resolve or reopen
	Read     *bool   `json:"read,omitempty"`     // clear the unread mark
	// Reanchor puts the thread on these lines of its file's current content
	// (the service reads the file; Update ignores it).
	Reanchor *Lines `json:"reanchor,omitempty"`
}

// Lines is a 1-based inclusive line range.
type Lines struct {
	StartLine int `json:"startLine"`
	EndLine   int `json:"endLine"`
}

func validLineRange(start, end int) bool { return start >= 1 && end >= start }

// Update applies a patch. Editing the body clears the sent mark (v1.10).
func (n *Notes) Update(id string, p Patch) (Note, error) {
	return n.applyPatch(id, p, nil)
}

// The service reads the anchor outside the lock. Commit the entire edit
// together so an invalid body cannot leave a thread on different lines.
func (n *Notes) applyPatch(id string, p Patch, anchor *Anchor) (Note, error) {
	return n.byID(id, func(_ *notesFile, note *Note) error {
		if p.Body != nil {
			if strings.TrimSpace(*p.Body) == "" || len(*p.Body) > maxBody {
				return invalid("评论内容不能为空，且不超过 64 KiB")
			}
			if note.Messages[0].Author != AuthorUser {
				return invalid("只能编辑自己写的评论")
			}
			if note.Messages[0].Body != *p.Body {
				note.Messages[0].Body = *p.Body
				note.SentToAgent, note.SentAt = false, nil
				note.SentBase, note.SentLines, note.FixTo = "", nil, nil
			}
		}
		if anchor != nil {
			note.StartLine, note.EndLine = p.Reanchor.StartLine, p.Reanchor.EndLine
			note.Anchor, note.Outdated = *anchor, false
		}
		if p.Resolved != nil {
			note.Status = ""
			if *p.Resolved {
				note.Status = StatusResolved
			}
			note.Status = statusOf(*note)
		}
		if p.Read != nil && *p.Read {
			note.Unread = false
		}
		note.Updated = n.now().UTC()
		return nil
	})
}

// sentFix is what a confirmed 让 Agent 改 send records on its threads (FT71-03).
type sentFix struct {
	base  string            // the send's working-tree snapshot
	lines map[string]*Lines // by note id: its anchor in the snapshot
	point SincePoint        // review point, recorded with the confirmed send
}

// An edit, a different selection or a new user turn needs its own send.
// Agent replies and automatic line moves can arrive before confirmation.
type sendVersion struct {
	first, selected [sha256.Size]byte
	lastUser        int
}

func versionForSend(note Note) sendVersion {
	v := sendVersion{
		first:    sha256.Sum256([]byte(note.Messages[0].Body)),
		selected: sha256.Sum256([]byte(note.Anchor.Selected)),
	}
	for i := len(note.Messages) - 1; i > 0; i-- {
		if note.Messages[i].Author == AuthorUser {
			v.lastUser = i
			break
		}
	}
	return v
}

// MarkSent records that the notes went to an Agent; to (nil: unknown)
// becomes the threads' follow-up target. fix (nil for an ask) records the
// send's snapshot; an ask keeps a thread's earlier one. Notes sharing a repo
// file are updated in one locked read-modify-write instead of per-ID fsyncs.
func (n *Notes) MarkSent(ids []string, to *SentTo, fix *sentFix) error {
	return n.markSent(ids, to, fix, nil)
}

func (n *Notes) markSent(ids []string, to *SentTo, fix *sentFix, versions map[string]sendVersion) error {
	if len(ids) == 0 {
		return nil
	}
	now := n.now().UTC()
	var repoOrder []string
	byRepo := map[string][]string{}
	for _, id := range ids {
		m := noteID.FindStringSubmatch(id)
		if m == nil {
			return ErrNoNote
		}
		key := m[1]
		if _, seen := byRepo[key]; !seen {
			repoOrder = append(repoOrder, key)
		}
		byRepo[key] = append(byRepo[key], id)
	}
	for _, key := range repoOrder {
		if err := func() error {
			n.mu.Lock()
			defer n.mu.Unlock()
			f, err := n.read(key)
			if err != nil {
				return err
			}
			index := make(map[string]int, len(f.Notes))
			for i := range f.Notes {
				index[f.Notes[i].ID] = i
			}
			for _, id := range byRepo[key] {
				i, ok := index[id]
				if !ok {
					return ErrNoNote
				}
				note := &f.Notes[i]
				if versions != nil && versionForSend(*note) != versions[id] {
					return invalid("评论已修改，请刷新后核对投递结果")
				}
				note.SentToAgent, note.SentAt = true, &now
				if to != nil {
					t := *to
					note.SentTo = &t
				}
				if fix != nil {
					note.SentBase, note.SentLines, note.FixTo = fix.base, fix.lines[id], nil
					if to != nil {
						t := *to
						note.FixTo = &t
					}
				}
			}
			if fix != nil {
				f.advance(fix.point)
			}
			return n.write(key, f)
		}(); err != nil {
			return err
		}
	}
	return nil
}

// SetMR records MR draft/publish state.
func (n *Notes) SetMR(id string, fn func(*MRLink)) (Note, error) {
	return n.byID(id, func(_ *notesFile, note *Note) error {
		if note.MR == nil {
			note.MR = &MRLink{}
		}
		fn(note.MR)
		note.Updated = n.now().UTC()
		return nil
	})
}

// Delete removes a thread.
func (n *Notes) Delete(id string) error {
	_, err := n.byID(id, func(f *notesFile, note *Note) error {
		for i := range f.Notes {
			if &f.Notes[i] == note {
				f.Notes = append(f.Notes[:i], f.Notes[i+1:]...)
				break
			}
		}
		return nil
	})
	return err
}

// relocate moves the new-side notes to the current content (content
// returns the lines of path at ref, "" = working tree) and returns all notes.
// Disk and git reads run outside n.mu so concurrent note operations across
// repositories are not blocked.
func (n *Notes) relocate(repo string, content func(ref, path string) ([]string, bool)) ([]Note, error) {
	key := RepoKey(repo)
	n.mu.Lock()
	f, err := n.read(key)
	n.mu.Unlock()
	if err != nil {
		return nil, err
	}
	type moved struct {
		from       *Note
		start, end int
		outdated   bool
	}
	changes := map[string]moved{}
	for i := range f.Notes {
		note := &f.Notes[i]
		if note.Side != SideNew {
			continue // old-side lines are in a fixed base version
		}
		lines, ok := content(note.Ref, note.Path)
		if !ok {
			continue
		}
		start, end, found := Relocate(lines, *note)
		if !found {
			start, end = note.StartLine, note.EndLine
		}
		if start != note.StartLine || end != note.EndLine || note.Outdated == found {
			changes[note.ID] = moved{from: note, start: start, end: end, outdated: !found}
		}
	}
	if len(changes) == 0 {
		return f.Notes, nil // RV-06: a read writes the file only when a thread moved
	}
	var out []Note
	err = n.update(repo, func(cur *notesFile) error {
		applied := false
		for i := range cur.Notes {
			note := &cur.Notes[i]
			m, ok := changes[note.ID]
			// A reanchor or another refresh may have moved this thread
			// during the file read. Replies and read marks can merge.
			if !ok || note.StartLine != m.from.StartLine || note.EndLine != m.from.EndLine ||
				note.Outdated != m.from.Outdated || note.Anchor.Selected != m.from.Anchor.Selected ||
				!slices.Equal(note.Anchor.Before, m.from.Anchor.Before) || !slices.Equal(note.Anchor.After, m.from.Anchor.After) {
				continue
			}
			note.StartLine, note.EndLine, note.Outdated = m.start, m.end, m.outdated
			applied = true
		}
		out = append(out, cur.Notes...)
		if !applied {
			return errUnchanged
		}
		return nil
	})
	return out, err
}

// Relocate finds where a note's selected lines are in lines (1-based
// result): unchanged when they are still at its line numbers; otherwise
// the occurrence whose surrounding 3 lines match best, nearest to the old
// position on ties. Not found means the note is outdated.
func Relocate(lines []string, note Note) (int, int, bool) {
	if !validLineRange(note.StartLine, note.EndLine) {
		return note.StartLine, note.EndLine, false
	}
	sel := strings.Split(note.Anchor.Selected, "\n")
	at := func(i int) bool { // sel matches lines[i:]
		if i < 0 || i > len(lines)-len(sel) {
			return false
		}
		for k, s := range sel {
			if strings.TrimRight(lines[i+k], "\r") != strings.TrimRight(s, "\r") {
				return false
			}
		}
		return true
	}
	if at(note.StartLine - 1) {
		return note.StartLine, note.StartLine + len(sel) - 1, true
	}
	best, bestScore, bestDist := -1, -1, 0
	for i := 0; i+len(sel) <= len(lines); i++ {
		if !at(i) {
			continue
		}
		score := 0
		for k, b := range note.Anchor.Before {
			j := i - len(note.Anchor.Before) + k
			if j >= 0 && lines[j] == b {
				score++
			}
		}
		for k, a := range note.Anchor.After {
			j := i + len(sel) + k
			if j < len(lines) && lines[j] == a {
				score++
			}
		}
		dist := i - (note.StartLine - 1)
		if dist < 0 {
			dist = -dist
		}
		if score > bestScore || score == bestScore && dist < bestDist {
			best, bestScore, bestDist = i, score, dist
		}
	}
	if best < 0 {
		return note.StartLine, note.EndLine, false
	}
	return best + 1, best + len(sel), true
}

// SetViewed records (or clears, blob "") a file's 「已看」 mark: the blob id
// it was viewed at, so a changed file is no longer viewed.
func (n *Notes) SetViewed(repo, path, blob string) error {
	return n.update(repo, func(f *notesFile) error {
		f.setViewed(path, blob)
		return nil
	})
}

func (f *notesFile) setViewed(path, blob string) {
	if blob == "" {
		delete(f.Viewed, path)
		return
	}
	if f.Viewed == nil {
		f.Viewed = map[string]string{}
	}
	f.Viewed[path] = blob
}

// A delayed snapshot or receipt must not roll back a newer review point.
func (f *notesFile) advance(p SincePoint) {
	if p.Commit != "" && (f.Since == nil || p.At.After(f.Since.At)) {
		f.Since = &p
	}
}

// SetSince records repo's review point.
func (n *Notes) SetSince(repo string, p SincePoint) error {
	return n.update(repo, func(f *notesFile) error {
		f.Since = &p
		return nil
	})
}

// Since is repo's review point, nil before the first one.
func (n *Notes) Since(repo string) (*SincePoint, error) {
	n.mu.Lock()
	f, err := n.readView(RepoKey(repo))
	var out *SincePoint
	if f.Since != nil {
		v := *f.Since
		out = &v
	}
	n.mu.Unlock()
	return out, err
}

// Reanchor moves a thread onto lines of the current content (RV-08: an
// outdated thread re-attached by the user); it is no longer outdated.
func (n *Notes) Reanchor(id string, start, end int, a Anchor) (Note, error) {
	if !validLineRange(start, end) {
		return Note{}, invalid("行号不合法")
	}
	return n.applyPatch(id, Patch{Reanchor: &Lines{start, end}}, &a)
}

// Viewed returns the marked paths with their recorded blob ids.
func (n *Notes) Viewed(repo string) (map[string]string, error) {
	n.mu.Lock()
	f, err := n.readView(RepoKey(repo))
	if err != nil {
		n.mu.Unlock()
		return nil, err
	}
	out := make(map[string]string, len(f.Viewed))
	for k, v := range f.Viewed {
		out[k] = v
	}
	n.mu.Unlock()
	return out, nil
}

// FixedBy lists the threads last sent to Agent run with 让 Agent 改, across
// all repositories.
func (n *Notes) FixedBy(run string) ([]Note, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	keys, err := n.keys()
	if err != nil {
		return nil, err
	}
	var out []Note
	for _, key := range keys {
		f, err := n.readView(key)
		if err != nil {
			log.Printf("review: %v", err) // one damaged file does not hide the others
			continue
		}
		for _, note := range f.Notes {
			if note.FixTo != nil && note.FixTo.Run == run {
				out = append(out, cloneNote(note))
			}
		}
	}
	return out, nil
}

var notesKey = regexp.MustCompile(`^[0-9a-f]{16}$`)

// keys are the repository keys that have a notes file.
func (n *Notes) keys() ([]string, error) {
	entries, err := os.ReadDir(n.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if key, ok := strings.CutSuffix(e.Name(), ".json"); ok && e.Type().IsRegular() && notesKey.MatchString(key) {
			out = append(out, key)
		}
	}
	return out, nil
}

// Dir is the directory holding the notes files.
func (n *Notes) Dir() string { return n.dir }

// Purged is what Purge removed from one repository's notes file.
type Purged struct {
	Repo string   `json:"repo"`
	File string   `json:"file"`
	IDs  []string `json:"ids"`
}

// Purge deletes every stored thread for which drop reports true, across all
// repositories, and rewrites the affected files. Other threads and the
// 「已看」 marks stay.
// ScrubNotes is Purge for one notes document held outside the store (a
// backup copy): it returns the document without the notes drop selects,
// its version unchanged, and how many went.
func ScrubNotes(b []byte, drop func(Note) bool) ([]byte, int, error) {
	var f notesFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, 0, err
	}
	kept := f.Notes[:0:0]
	for _, note := range f.Notes {
		if !drop(note) {
			kept = append(kept, note)
		}
	}
	gone := len(f.Notes) - len(kept)
	if gone == 0 {
		return b, 0, nil
	}
	f.Notes = kept
	out, err := json.MarshalIndent(f, "", "  ")
	return append(out, '\n'), gone, err
}

func (n *Notes) Purge(drop func(Note) bool) ([]Purged, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	keys, err := n.keys()
	if err != nil {
		return nil, err
	}
	var out []Purged
	for _, key := range keys {
		f, err := n.read(key)
		if err != nil {
			return out, err
		}
		kept := f.Notes[:0:0]
		p := Purged{Repo: f.Repo, File: n.file(key)}
		for _, note := range f.Notes {
			if drop(note) {
				p.IDs = append(p.IDs, note.ID)
			} else {
				kept = append(kept, note)
			}
		}
		if len(p.IDs) == 0 {
			continue
		}
		f.Notes = kept
		if err := n.write(key, f); err != nil {
			return out, err
		}
		out = append(out, p)
	}
	return out, nil
}
