package server

// BG104-03: a pasted screenshot goes out as its upload path in the message
// text (FT22-01). A message waiting for launch, queued or scheduled up to
// laterMax ahead could name a file the seven-day sweep or the size trim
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
	"strings"

	"loom/internal/agent/store"
	"loom/internal/statefile"
)

func isUploadDateSegment(s string) bool {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return false
	}
	for i := 0; i < 10; i++ {
		if i == 4 || i == 7 {
			continue
		}
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isUploadRandSegment(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < 16; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// queuedUploadDirs are the <root>/<date>/<random> directories named by the
// pending launches, queued and scheduled messages of every run. If a record
// cannot be read the caller must keep all uploads. A missing record pins none.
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
	sep := string(filepath.Separator)
	prefix := filepath.Clean(root) + sep
	const segLen = 10 + 1 + 16
	pins := map[string]bool{}
	scanText := func(text string) {
		for {
			idx := strings.Index(text, prefix)
			if idx < 0 {
				break
			}
			rest := text[idx+len(prefix):]
			if len(rest) >= segLen && rest[10] == filepath.Separator &&
				isUploadDateSegment(rest[:10]) && isUploadRandSegment(rest[11:27]) {
				pins[filepath.Join(root, rest[:10], rest[11:27])] = true
				text = rest[segLen:]
			} else {
				text = rest
			}
		}
	}
	scanItem := func(it queueItem) {
		scanText(it.Text)
		for _, img := range it.Images {
			scanText(img)
		}
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		// Read the pending record first. A launch saves its opening message
		// in the queue before removing the record.
		for _, name := range []string{pendingLaunchFile, queueFileName, laterFileName} {
			path := filepath.Join(runs, e.Name(), name)
			b, err := os.ReadFile(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			var doc struct {
				Request *agentRequest `json:"request"`
				Items   []queueItem   `json:"items"`
			}
			if err := json.Unmarshal(b, &doc); err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			if doc.Request != nil {
				scanItem(doc.Request.openingMessage())
			}
			for _, it := range doc.Items {
				if it.nativeAccepted() && it.DeliveryUnknown == "" {
					continue
				}
				scanItem(it)
			}
		}
		sessionPath := filepath.Join(runs, e.Name(), sessionQueueFile)
		d, err := sessionQueueState.LoadReadOnly(sessionPath)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", sessionPath, err)
		}
		if d.ReadOnly {
			return nil, &statefile.ReadOnlyError{Kind: sessionQueueState, Path: sessionPath, Version: d.From}
		}
		if d.Data != nil {
			var doc sessionQueueDoc
			if err := json.Unmarshal(d.Data, &doc); err != nil {
				return nil, fmt.Errorf("%s: %w", sessionPath, err)
			}
			for _, row := range doc.Items {
				if row.Item.nativeAccepted() && row.Item.DeliveryUnknown == "" {
					continue
				}
				scanItem(row.Item)
			}
			for _, row := range doc.Later {
				scanItem(row.Item)
			}
		}
	}
	return pins, nil
}
