package server

import (
	"net/http"

	"loom/internal/agent/model"
)

// omitProcessImages reports whether this request asks for the compact process
// representation used by the Web UI: image entries keep their type, count and
// position (so image-only messages and ordering stay intact) but omit the
// embedded base64 data. Requests without images=0 keep the full JSON, which
// remains the compatible default for existing CLI and other consumers.
func omitProcessImages(r *http.Request) bool {
	return r.URL.Query().Get("images") == "0"
}

// liteProcess returns a copy of items without embedded image payloads. It
// never edits shared slices: team detail and answer snapshots are cached and
// may be served concurrently to full and compact readers.
func liteProcess(items []processItem) []processItem {
	if len(items) == 0 {
		return items
	}
	out := make([]processItem, len(items))
	for i, it := range items {
		out[i] = it
		if len(it.Images) > 0 {
			out[i].Images = metadataOnlyImages(it.Images)
		}
		if hasEntryImages(it.Steps) {
			steps := make([]model.Entry, len(it.Steps))
			copy(steps, it.Steps)
			for j := range steps {
				if len(steps[j].Images) > 0 {
					steps[j].Images = metadataOnlyImages(steps[j].Images)
				}
			}
			out[i].Steps = steps
		}
	}
	return out
}

func metadataOnlyImages(images []model.Image) []model.Image {
	out := make([]model.Image, len(images))
	for i, img := range images {
		out[i] = model.Image{Type: img.Type}
	}
	return out
}

func hasEntryImages(entries []model.Entry) bool {
	for i := range entries {
		if len(entries[i].Images) > 0 {
			return true
		}
	}
	return false
}
