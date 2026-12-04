package sessions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"loom/internal/paths"
	"loom/internal/statefile"
)

var favoritesKind = statefile.Register(statefile.Kind{
	Text: statefile.NoText, Name: "session-favorites", Class: "sessions",
	Label: "会话收藏", Root: statefile.StateRoot, Glob: "session-favorites.json",
	Current: 1, InPlace: true,
})

type favoritesFile struct {
	Version int             `json:"version"`
	Sources map[string]bool `json:"sources"`
}

func isSimpleJSONASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			return false
		}
	}
	return true
}

// SessionSource binds native identity to its canonical home and transcript.
// Appended messages, renamed titles and workspace attribution do not change it.
// Index homes are canonicalized by dedupe before records are indexed.
func SessionSource(s Session) string {
	home := filepath.Clean(s.Home)
	transcript := filepath.Clean(s.Transcript)
	if isSimpleJSONASCII(s.Engine) && isSimpleJSONASCII(s.ID) && isSimpleJSONASCII(home) && isSimpleJSONASCII(transcript) {
		var stack [1024]byte
		buf := stack[:0]
		buf = append(buf, `["`...)
		buf = append(buf, s.Engine...)
		buf = append(buf, `","`...)
		buf = append(buf, s.ID...)
		buf = append(buf, `","`...)
		buf = append(buf, home...)
		buf = append(buf, `","`...)
		buf = append(buf, transcript...)
		buf = append(buf, `"]`...)
		sum := sha256.Sum256(buf)
		return hex.EncodeToString(sum[:])
	}
	b, _ := json.Marshal([4]string{s.Engine, s.ID, home, transcript})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Favorites is an immutable per-request snapshot, shared by filtering and its
// body-search cache key. Each daemon's state directory is the host boundary.
type Favorites struct {
	Revision uint64
	sources  map[string]bool
}

func (f Favorites) Contains(s Session) bool           { return f.ContainsSource(SessionSource(s)) }
func (f Favorites) ContainsSource(source string) bool { return f.sources[source] }

func (ix *Index) favoritesPath() (string, error) {
	if ix.opts.FavoritesPath != "" {
		return ix.opts.FavoritesPath, nil
	}
	return paths.State("session-favorites.json")
}

func readFavorites(path string) (map[string]bool, error) {
	return readFavoritesWith(path, false)
}

func readFavoritesWith(path string, readOnly bool) (map[string]bool, error) {
	load := favoritesKind.Load
	if readOnly {
		load = favoritesKind.LoadReadOnly
	}
	doc, err := load(path)
	if err != nil {
		return nil, err
	}
	if doc.ReadOnly {
		return nil, &statefile.ReadOnlyError{Kind: favoritesKind, Path: path, Version: doc.From}
	}
	data := favoritesFile{}
	if len(doc.Data) > 0 {
		if err := json.Unmarshal(doc.Data, &data); err != nil {
			return nil, fmt.Errorf("读取会话收藏：%w", err)
		}
	}
	if data.Sources == nil {
		data.Sources = map[string]bool{}
	}
	return data.Sources, nil
}

func (ix *Index) loadFavorites() error {
	if ix.favoritesLoaded {
		return nil
	}
	path, err := ix.favoritesPath()
	if err != nil {
		return err
	}
	sources, err := readFavorites(path)
	if err != nil {
		return err
	}
	ix.favorites = sources
	ix.favoritesRevision = 1
	ix.favoritesLoaded = true
	return nil
}

func (ix *Index) Favorites() (Favorites, error) {
	ix.favoritesMu.Lock()
	defer ix.favoritesMu.Unlock()
	if err := ix.loadFavorites(); err != nil {
		return Favorites{}, err
	}
	out := Favorites{Revision: ix.favoritesRevision, sources: make(map[string]bool, len(ix.favorites))}
	for k, v := range ix.favorites {
		out.sources[k] = v
	}
	return out, nil
}

// FavoritesReadOnly uses the process-local view if present, otherwise a quiet
// state read. A cold detail must not publish warnings or migrate favorites.
func (ix *Index) FavoritesReadOnly() (Favorites, error) {
	ix.favoritesMu.Lock()
	defer ix.favoritesMu.Unlock()
	if ix.favoritesLoaded {
		return Favorites{Revision: ix.favoritesRevision, sources: maps.Clone(ix.favorites)}, nil
	}
	path, err := ix.favoritesPath()
	if err != nil {
		return Favorites{}, err
	}
	sources, err := readFavoritesWith(path, true)
	return Favorites{sources: sources}, err
}

var ErrFavoriteSourceChanged = errors.New("会话来源已变化，请刷新后再收藏")

// SetFavorite resolves the indexed native record under the scan gate. The
// client's source is only a comparison token, never a file path or authority.
func (ix *Index) SetFavorite(ctx context.Context, engine, id, source string, favorite bool) error {
	unlock, err := ix.lockScan(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	list, _ := ix.Snapshot()
	var target *Session
	foundID := false
	for _, s := range list {
		if s.Engine != engine || s.ID != id {
			continue
		}
		foundID = true
		if SessionSource(s) == source {
			cp := s
			target = &cp
			break
		}
	}
	if target == nil {
		if !foundID {
			return os.ErrNotExist
		}
		return ErrFavoriteSourceChanged
	}
	if _, err := LocalRecord(*target); err != nil {
		return err
	}
	ix.favoritesMu.Lock()
	defer ix.favoritesMu.Unlock()
	if err := ix.loadFavorites(); err != nil {
		return err
	}
	// Re-read only for a write: a restored, corrupt or newer state file must
	// never be replaced by the daemon's older in-memory view.
	path, err := ix.favoritesPath()
	if err != nil {
		return err
	}
	next, err := readFavorites(path)
	if err != nil {
		return err
	}
	if next[source] == favorite {
		if !maps.Equal(next, ix.favorites) {
			ix.favorites = next
			ix.favoritesRevision++
		}
		return nil
	}
	if favorite {
		next[source] = true
	} else {
		delete(next, source)
	}
	if err := favoritesKind.Write(path, favoritesFile{Version: 1, Sources: next}); err != nil {
		return err
	}
	ix.favorites = next
	ix.favoritesRevision++
	return nil
}
