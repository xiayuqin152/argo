package providers

import (
	"encoding/base64"

	"loom/internal/agent/model"
	"loom/internal/imageinfo"
)

func claudeImageRecord(record object) bool {
	return len(claudeImages(nested(record, "message", "content"))) > 0
}

// Images from native Claude records are data, never HTML. Retain validated
// raster blocks only, including blocks nested in tool_result content.
func claudeImages(content any) []model.Image {
	var out []model.Image
	budget := base64.StdEncoding.EncodedLen(20 << 20)
	var visit func(any)
	visit = func(content any) {
		for _, block := range arr(content) {
			c := obj(block)
			if str(c["type"]) == "tool_result" {
				visit(c["content"])
				continue
			}
			if str(c["type"]) != "image" {
				continue
			}
			source := obj(c["source"])
			data := str(source["data"])
			if str(source["type"]) != "base64" || len(data) > budget {
				continue
			}
			b, err := base64.StdEncoding.DecodeString(data)
			if err != nil || len(b) > 20<<20 {
				continue
			}
			kind, err := imageinfo.Header(b)
			if err != nil || kind == "" || kind == "image/svg+xml" {
				continue
			}
			out = append(out, model.Image{Type: kind, Data: data})
			budget -= len(data)
		}
	}
	visit(content)
	return out
}

func addClaudeImages(a *model.Agent, content any, e model.Entry) {
	for _, image := range claudeImages(content) {
		// Bound retained native image payload per member, including old turns.
		size := len(image.Data)
		for _, entry := range a.Entries {
			for _, old := range entry.Images {
				size += len(old.Data)
			}
		}
		kept := a.Entries[:0]
		for _, old := range a.Entries {
			if size > base64.StdEncoding.EncodedLen(20<<20) {
				for _, image := range old.Images {
					size -= len(image.Data)
				}
				old.Images = nil
			}
			if old.Text != "" || len(old.Images) > 0 {
				kept = append(kept, old)
			}
		}
		a.Entries = kept
		e.Images = []model.Image{image}
		a.Entries = model.AddEntry(a.Entries, e)
	}
}
