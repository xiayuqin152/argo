package server

// BG104-03: a pasted screenshot goes out as its upload path in the message
// text (FT22-01). A message that waits — in a run's queue or scheduled up to
// laterMax ahead — would name a file the seven-day sweep or the size trim
// already removed. Both skip the upload directories the queue files of the
// runs still name; once the message went out or was withdrawn the directory
// is cleaned as usual. A queue file loomd cannot read or parse may name any
// upload: then nothing is removed that pass (BG129-02).

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"loom/internal/agent/store"
)

// queuedUploadDirs are the <root>/<date>/<random> directories named by the
// queued and scheduled messages of every run. An error means some queue
// file could not be read (a missing one names nothing): the caller must not
// remove any upload.
func queuedUploadDirs(root string) (map[string]bool, error) {
	runs, err := store.Root()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(runs)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	named := regexp.MustCompile(regexp.QuoteMeta(filepath.Clean(root)+string(filepath.Separator)) + `(\d{4}-\d{2}-\d{2})` + regexp.QuoteMeta(string(filepath.Separator)) + `([0-9a-f]{16})`)
	pins := map[string]bool{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		for _, name := range []string{queueFileName, laterFileName} {
			path := filepath.Join(runs, e.Name(), name)
			b, err := os.ReadFile(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			var doc struct {
				Items []queueItem `json:"items"`
			}
			if err := json.Unmarshal(b, &doc); err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			for _, it := range doc.Items {
				for _, m := range named.FindAllStringSubmatch(it.Text, -1) {
					pins[filepath.Join(root, m[1], m[2])] = true
				}
			}
		}
	}
	return pins, nil
}
