package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// A workspace's details (WN): one Markdown note and a set of titled links
// (requirement / MR / document). They live in the workspace record itself, so
// they are backed up and restored with it and disappear when it is deleted.

// Link is one titled link of a workspace's details. Its identity is the id
// AddLink assigns; the kind is requirement, mr or doc.
type Link struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

// Link kinds the server accepts.
const (
	LinkRequirement = "requirement"
	LinkMR          = "mr"
	LinkDoc         = "doc"
)

// Limits of a note and of the link list.
const (
	maxNotesRunes     = 20000 // Markdown source, runes
	maxLinks          = 50
	maxLinkTitleRunes = 100
	maxLinkURLBytes   = 2000
)

// ErrLinkNotFound is a link id the workspace does not have.
var ErrLinkNotFound = errors.New("链接不存在")

// DetailsForce is the If-Match value for an explicit overwrite of the latest
// details. Every other write names the revision it read.
const DetailsForce = "*"

// DetailsRevision fingerprints the note and links together. A note edit and a
// link edit therefore conflict through the same baseline, while a rename or a
// focus change does not invent a details conflict.
func DetailsRevision(w Workspace) string {
	b, _ := json.Marshal(struct {
		Notes string `json:"notes"`
		Links []Link `json:"links"`
	}{Notes: w.Notes, Links: append([]Link{}, w.Links...)})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// DetailsConflictError carries the latest snapshot at the atomic compare
// point, so the API's 409 cannot itself race another read.
type DetailsConflictError struct {
	Current Workspace
}

func (e *DetailsConflictError) Error() string {
	return "工作区备注或链接在你打开后被修改，请载入最新或明确覆盖"
}

func checkDetailsRevision(f file, w Workspace, revision string) error {
	if revision == DetailsForce || DetailsRevision(w) == revision {
		return nil
	}
	current, err := f.workspace(w)
	if err != nil {
		return err
	}
	return &DetailsConflictError{Current: current}
}

// CleanNotes trims a note and checks it: line endings normalized, at most
// maxNotesRunes runes, no control characters other than newline and tab. An
// empty note is valid (it clears the note).
func CleanNotes(text string) (string, error) {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if utf8.RuneCountInString(text) > maxNotesRunes {
		return "", fmt.Errorf("%w：备注最多 %d 个字", ErrInvalid, maxNotesRunes)
	}
	for _, c := range text {
		if unicode.IsControl(c) && c != '\n' && c != '\t' {
			return "", fmt.Errorf("%w：备注里有控制字符", ErrInvalid)
		}
	}
	return text, nil
}

// CleanLink validates one link as the user gave it: a known kind, a non-empty
// title of at most maxLinkTitleRunes runes, and an absolute http(s) URL. The
// id is assigned by AddLink, so any id in the input is dropped.
func CleanLink(l Link) (Link, error) {
	l.ID = ""
	l.Title = strings.TrimSpace(l.Title)
	switch l.Kind {
	case LinkRequirement, LinkMR, LinkDoc:
	default:
		return l, fmt.Errorf("%w：链接类型必须是 requirement、mr 或 doc", ErrInvalid)
	}
	if l.Title == "" || utf8.RuneCountInString(l.Title) > maxLinkTitleRunes {
		return l, fmt.Errorf("%w：链接标题为 1–%d 个字", ErrInvalid, maxLinkTitleRunes)
	}
	for _, c := range l.Title {
		if unicode.IsControl(c) {
			return l, fmt.Errorf("%w：链接标题里有控制字符", ErrInvalid)
		}
	}
	var err error
	if l.URL, err = cleanHTTPURL(l.URL, "链接", maxLinkURLBytes); err != nil {
		return l, err
	}
	return l, nil
}

// cleanHTTPURL trims and validates an absolute http(s) URL; what names the
// field in the error the user sees.
func cleanHTTPURL(raw, what string, maxBytes int) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(raw) > maxBytes || strings.ContainsAny(raw, " \t\n") {
		return "", fmt.Errorf("%w：%s需要是 http(s) 网址", ErrInvalid, what)
	}
	return raw, nil
}

// SetNotes replaces the workspace's Markdown note if its details still match
// revision; DetailsForce explicitly overwrites the latest details. An empty
// text clears the note.
func (s *Store) SetNotes(id, text, revision string) (Workspace, error) {
	f, unlock, err := s.beginViewUpdate()
	if err != nil {
		return Workspace{}, err
	}
	defer unlock()
	for i := range f.Workspaces {
		w := &f.Workspaces[i]
		if w.ID != id {
			continue
		}
		if err := checkDetailsRevision(f, *w, revision); err != nil {
			return Workspace{}, err
		}
		w.Notes = text
		w.Updated = time.Now().UTC()
		if err := s.write(f); err != nil {
			return Workspace{}, err
		}
		return f.workspace(*w)
	}
	return Workspace{}, ErrNotFound
}

// AddLink appends one validated link (CleanLink) under a fresh id if the
// details still match revision.
func (s *Store) AddLink(id string, l Link, revision string) (Workspace, error) {
	f, unlock, err := s.beginViewUpdate()
	if err != nil {
		return Workspace{}, err
	}
	defer unlock()
	for i := range f.Workspaces {
		w := &f.Workspaces[i]
		if w.ID != id {
			continue
		}
		if err := checkDetailsRevision(f, *w, revision); err != nil {
			return Workspace{}, err
		}
		if len(w.Links) >= maxLinks {
			return Workspace{}, fmt.Errorf("%w：一个工作区最多 %d 个链接", ErrInvalid, maxLinks)
		}
		l.ID = newID()
		w.Links = append(w.Links, l)
		w.Updated = time.Now().UTC()
		if err := s.write(f); err != nil {
			return Workspace{}, err
		}
		return f.workspace(*w)
	}
	return Workspace{}, ErrNotFound
}

// RemoveLink drops one link by id if the details still match revision.
func (s *Store) RemoveLink(id, linkID, revision string) (Workspace, error) {
	f, unlock, err := s.beginViewUpdate()
	if err != nil {
		return Workspace{}, err
	}
	defer unlock()
	for i := range f.Workspaces {
		w := &f.Workspaces[i]
		if w.ID != id {
			continue
		}
		if err := checkDetailsRevision(f, *w, revision); err != nil {
			return Workspace{}, err
		}
		for j, l := range w.Links {
			if l.ID != linkID {
				continue
			}
			w.Links = append(w.Links[:j], w.Links[j+1:]...)
			w.Updated = time.Now().UTC()
			if err := s.write(f); err != nil {
				return Workspace{}, err
			}
			return f.workspace(*w)
		}
		return Workspace{}, ErrLinkNotFound
	}
	return Workspace{}, ErrNotFound
}
