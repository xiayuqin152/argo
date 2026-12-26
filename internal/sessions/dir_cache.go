package sessions

import (
	"os"
	"sync"
	"time"

	"loom/internal/agent/providers"
)

const (
	// codexDirCacheCap bounds the number of cached directory manifests. When
	// full the map is cleared; the next scan repopulates only what it visits.
	codexDirCacheCap = 4096
	// codexDirStableAge keeps recently modified (including today's hot) date
	// directories on the ordinary read path, avoiding coarse filesystem clock
	// windows where a just-added entry could look unchanged.
	codexDirStableAge = 10 * time.Second
)

// codexReadDir and claudeReadDir are readSessionDir; tests substitute them to
// observe directory enumerations directly.
var (
	codexReadDir  = readSessionDir
	claudeReadDir = readSessionDir
)

// codexDirManifest is one directory's sorted direct contents, keyed by the
// directory's own Lstat stamp. For a leaf directory it lets a warm scan reuse
// the transcript list without opening the directory; for an intermediate
// directory it lets the scan reuse the direct subdirectory names while still
// re-checking each child directory's own stamp.
type codexDirManifest struct {
	stamp   providers.TranscriptStamp
	files   []string
	subdirs []string
}

type codexDirManifestCache struct {
	mu      sync.Mutex
	entries map[string]codexDirManifest
}

var codexDirManifests = &codexDirManifestCache{entries: make(map[string]codexDirManifest)}

// lookup returns path's manifest only when the directory is a real directory,
// its own stamp is unchanged, and its modification time is older than the
// stable-age window. Recent directories always fall through to a fresh read.
func (c *codexDirManifestCache) lookup(path string, info os.FileInfo, now time.Time) (codexDirManifest, bool) {
	if info == nil || !info.Mode().IsDir() || now.Sub(info.ModTime()) <= codexDirStableAge {
		return codexDirManifest{}, false
	}
	stamp := providers.StampTranscript(info)
	c.mu.Lock()
	ent, ok := c.entries[path]
	c.mu.Unlock()
	if !ok || ent.stamp != stamp {
		return codexDirManifest{}, false
	}
	return ent, true
}

func (c *codexDirManifestCache) store(path string, info os.FileInfo, files, subdirs []string) {
	if info == nil || !info.Mode().IsDir() {
		return
	}
	ent := codexDirManifest{
		stamp:   providers.StampTranscript(info),
		files:   append([]string(nil), files...),
		subdirs: append([]string(nil), subdirs...),
	}
	c.mu.Lock()
	if len(c.entries) >= codexDirCacheCap {
		clear(c.entries)
	}
	c.entries[path] = ent
	c.mu.Unlock()
}

func (c *codexDirManifestCache) reset() {
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}
