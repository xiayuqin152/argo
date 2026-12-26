package usagestats

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"

	"loom/internal/paths"
)

// titleWorkers bounds how many run titles are resolved at once. Resolving
// one can parse a whole native transcript (BG101-01: 150 ended runs used to
// be parsed one after another inside every summary).
const titleWorkers = 2

// titleEntry is a resolved run title and the transcript state it was read
// from; a transcript with another size or mtime makes it stale.
type titleEntry struct {
	Title   string `json:"t,omitempty"`
	Path    string `json:"p,omitempty"`
	Size    int64  `json:"s,omitempty"`
	MTimeNS int64  `json:"m,omitempty"`
}

// titleCache names the 按 Agent rows without ever waiting for a transcript.
// A summary takes what is known (the manual rename, the stored title, else
// the run id) and queues the rest for a few background workers; names are
// kept in usage-titles.json next to the usage index.
type titleCache struct {
	file string
	src  func(run string) string

	mu     sync.Mutex
	loaded bool
	// stamp is the file as this process last read or wrote it; another
	// writer (loomd ext purge) changes it and the entries are read again.
	stamp   fileStamp
	entries map[string]titleEntry
	queue   []titleJob
	pending map[string]bool
	running int
	dirty   bool
	// fresh are the runs looked up since the names were last saved or
	// re-read: a save over a file another process changed (the purge)
	// keeps the file and adds only these (BG123-02). The value is the
	// gen of the lookup.
	fresh map[string]uint64
	// gen counts recorded lookups; a save clears only what it wrote, so a
	// name recorded during the write stays dirty (BG233-01).
	gen uint64
	// rev changes whenever entries are loaded from disk, merged, or resolved,
	// so callers caching derived summaries know when names may differ.
	rev uint64
	// lastErr is the last failed write, logged once (BG221-01).
	lastErr string
	write   func(path string, b []byte) error // writePrivate; tests slow it
	logf    func(format string, args ...any)
	// scrub cleans a title before it is shown or saved (BG123-01: after
	// the internal-data purge, internal links must not come back from a
	// run title or a session's first message). Nil keeps titles as is.
	scrub func(string) string
}

type titleJob struct {
	run string
	key titleEntry // the transcript state before the lookup
}

func newTitleCache(stateFile string, src func(string) string, scrub func(string) string) *titleCache {
	return &titleCache{
		file:    filepath.Join(filepath.Dir(stateFile), "usage-titles.json"),
		src:     src,
		entries: map[string]titleEntry{},
		pending: map[string]bool{},
		fresh:   map[string]uint64{},
		write:   writePrivate,
		logf:    log.Printf,
		scrub:   scrub,
	}
}

func (c *titleCache) clean(title string) string {
	if c.scrub == nil || title == "" {
		return title
	}
	return c.scrub(title)
}

// transcriptKey is the identity of a transcript's current contents.
func transcriptKey(path string) titleEntry {
	key := titleEntry{Path: path}
	if info, err := os.Stat(path); err == nil {
		key.Size, key.MTimeNS = info.Size(), info.ModTime().UnixNano()
	}
	return key
}

func (k titleEntry) same(o titleEntry) bool {
	return k.Path == o.Path && k.Size == o.Size && k.MTimeNS == o.MTimeNS
}

// revision reports the current title-cache state generation after syncing
// with disk. Callers include it in derived-summary cache keys.
func (c *titleCache) revision() uint64 {
	if c == nil || c.src == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loadLocked()
	c.syncLocked()
	return c.rev
}

// sync refreshes the title cache from disk once before a batch of lookups.
func (c *titleCache) sync() {
	if c == nil || c.src == nil {
		return
	}
	c.mu.Lock()
	c.loadLocked()
	c.syncLocked()
	c.mu.Unlock()
}

// name is the run's row name now. transcript is the run's main transcript.
func (c *titleCache) name(run Run, transcript string) string {
	return c.lookupName(run, transcript, true)
}

// nameSynced is name when the caller already invoked sync for this batch.
func (c *titleCache) nameSynced(run Run, transcript string) string {
	return c.lookupName(run, transcript, false)
}

func (c *titleCache) lookupName(run Run, transcript string, doSync bool) string {
	if c == nil {
		if run.Title != "" {
			return run.Title
		}
		return run.ID
	}
	if run.Title != "" {
		return c.clean(run.Title)
	}
	if c.src == nil {
		return run.ID
	}
	key := transcriptKey(transcript)
	c.mu.Lock()
	defer c.mu.Unlock()
	if doSync {
		c.loadLocked()
		c.syncLocked()
	} else {
		c.loadLocked()
	}
	e, ok := c.entries[run.ID]
	if !ok || !e.same(key) {
		c.enqueueLocked(titleJob{run: run.ID, key: key})
	} else if c.dirty && c.running == 0 {
		c.startLocked() // retry a failed write
	}
	if e.Title != "" {
		return e.Title // possibly stale until its lookup lands
	}
	return run.ID
}

func (c *titleCache) enqueueLocked(job titleJob) {
	if c.pending[job.run] {
		return
	}
	c.pending[job.run] = true
	c.queue = append(c.queue, job)
	if c.running < titleWorkers {
		c.startLocked()
	}
}

func (c *titleCache) startLocked() {
	c.running++
	go c.work()
}

func (c *titleCache) work() {
	for {
		c.mu.Lock()
		if len(c.queue) == 0 {
			// The last worker writes the names before it stops counting
			// as running, so idle means they are on disk too.
			if c.running == 1 && c.dirty {
				c.mu.Unlock()
				if c.save() == nil {
					continue // lookups queued during the write
				}
				// Failed: stay dirty and stop; the next summary retries.
				c.mu.Lock()
			}
			c.running--
			c.mu.Unlock()
			return
		}
		job := c.queue[0]
		c.queue[0] = titleJob{}
		c.queue = c.queue[1:]
		if len(c.queue) == 0 {
			c.queue = nil
		}
		c.mu.Unlock()

		title := c.clean(c.src(job.run))

		c.mu.Lock()
		e := job.key
		e.Title = title
		c.entries[job.run] = e
		c.gen++
		c.rev++
		c.fresh[job.run] = c.gen
		delete(c.pending, job.run)
		c.dirty = true
		c.mu.Unlock()
	}
}

// idle reports that no lookup is queued or running and the names are saved.
func (c *titleCache) idle() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.running == 0 && len(c.queue) == 0 && !c.dirty
}

func (c *titleCache) loadLocked() {
	if c.loaded {
		return
	}
	c.loaded = true
	c.entries, c.stamp = readTitles(c.file)
	c.rev++
}

// syncLocked reads the file again when another process changed it since
// this one last read or wrote it, so a purged name is neither shown nor
// written back from memory; the run is looked up again.
func (c *titleCache) syncLocked() {
	if now := stampOf(c.file); now != c.stamp {
		c.mergeFileLocked()
	}
}

// mergeFileLocked takes the file as it is now, plus the names this process
// looked up since its last save or read.
func (c *titleCache) mergeFileLocked() {
	entries, stamp := readTitles(c.file)
	for run := range c.fresh {
		if e, ok := c.entries[run]; ok {
			entries[run] = e
		}
	}
	c.entries, c.stamp = entries, stamp
	c.rev++
}

type fileStamp struct {
	size    int64
	mtimeNS int64
}

func stampOf(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{size: info.Size(), mtimeNS: info.ModTime().UnixNano()}
}

func readTitles(path string) (map[string]titleEntry, fileStamp) {
	entries := map[string]titleEntry{}
	stamp := stampOf(path)
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &entries)
		if entries == nil {
			entries = map[string]titleEntry{}
		}
	}
	return entries, stamp
}

// TitlesFile is where loomd keeps the 按 Agent names.
func TitlesFile() (string, error) { return paths.State("usage-titles.json") }

// PurgeTitles removes the names drop matches from a titles file (loomd ext
// purge: a run title can carry an internal link) and reports how many went.
// A missing file is nothing to remove. A running loomd notices the change
// and looks those runs up again instead of writing them back.
func PurgeTitles(path string, drop func(title string) bool) (int, error) {
	entries, _ := readTitles(path)
	removed := 0
	for run, e := range entries {
		if e.Title != "" && drop(e.Title) {
			delete(entries, run)
			removed++
		}
	}
	if removed == 0 {
		return 0, nil
	}
	b, err := json.Marshal(entries)
	if err != nil {
		return 0, err
	}
	if err := writePrivate(path, b); err != nil {
		return 0, err
	}
	return removed, nil
}

// save writes the names once the workers are done. A file another process
// changed meanwhile (the purge) is merged first, so its removals stay. A
// failed write keeps the names dirty for the next summary to retry and is
// logged once per distinct error (BG221-01).
func (c *titleCache) save() error {
	c.mu.Lock()
	if stampOf(c.file) != c.stamp {
		c.mergeFileLocked()
	}
	b, err := json.Marshal(c.entries)
	gen := c.gen
	c.mu.Unlock()
	if err == nil {
		err = c.write(c.file, b)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		if msg := err.Error(); msg != c.lastErr {
			c.lastErr = msg
			c.logf("usage: 写 %s 失败，下次统计重试：%v", c.file, err)
		}
		return err
	}
	c.lastErr = ""
	for run, g := range c.fresh {
		if g <= gen {
			delete(c.fresh, run)
		}
	}
	c.dirty = c.gen != gen
	c.stamp = stampOf(c.file)
	return nil
}

func writePrivate(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := paths.PrivateDir(dir); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".usage-titles-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
