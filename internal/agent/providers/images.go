package providers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/imageinfo"
)

const maxRetainedImageBytes = 20 << 20

// validateRasterBase64 validates base64 syntax, decoded size <= 20 MiB, and the
// raster image header without allocating a full 20 MiB buffer for large images
// (imageinfo.Header inspects at most the first 1 MiB).
func validateRasterBase64(data string) (string, bool) {
	kind, _, _, _, ok := inspectRasterBase64(data)
	return kind, ok
}

// inspectRasterBase64 validates base64 syntax, decoded size <= 20 MiB, and
// raster image header/dimensions (PNG, JPEG, GIF, WebP; rejecting SVG/invalid/
// corrupt/>32M pixels) without allocating a full 20 MiB buffer.
func inspectRasterBase64(data string) (kind string, width, height, decodedBytes int, ok bool) {
	const headerCap = 1 << 20
	if len(data) == 0 || len(data) > base64.StdEncoding.EncodedLen(maxRetainedImageBytes) {
		return "", 0, 0, 0, false
	}
	clean := data
	if strings.IndexAny(data, "\r\n") >= 0 {
		clean = strings.NewReplacer("\r", "", "\n", "").Replace(data)
	}
	if len(clean) == 0 || len(clean)%4 != 0 {
		return "", 0, 0, 0, false
	}
	headEncLen := min(len(clean), base64.StdEncoding.EncodedLen(headerCap))
	headBuf := make([]byte, base64.StdEncoding.DecodedLen(headEncLen))
	nHead, err := base64.StdEncoding.Decode(headBuf, []byte(clean[:headEncLen]))
	if err != nil {
		return "", 0, 0, 0, false
	}
	totalDecoded := nHead
	if headEncLen < len(clean) {
		const chunkEnc = 32 << 10 // multiple of 4
		var scratch [24 << 10]byte
		for pos := headEncLen; pos < len(clean); pos += chunkEnc {
			end := min(pos+chunkEnc, len(clean))
			n, err := base64.StdEncoding.Decode(scratch[:], []byte(clean[pos:end]))
			if err != nil {
				return "", 0, 0, 0, false
			}
			totalDecoded += n
			if totalDecoded > maxRetainedImageBytes {
				return "", 0, 0, 0, false
			}
		}
	}
	if totalDecoded > maxRetainedImageBytes {
		return "", 0, 0, 0, false
	}
	kind, w, h, err := imageinfo.HeaderConfig(headBuf[:nHead])
	if err != nil || kind == "" || kind == "image/svg+xml" {
		return "", 0, 0, 0, false
	}
	return kind, w, h, totalDecoded, true
}

// decodeRasterBase64 decodes and re-validates a raster base64 payload (up to
// 20 MiB) for on-demand serving.
func decodeRasterBase64(data string) (string, []byte, bool) {
	if len(data) == 0 || len(data) > base64.StdEncoding.EncodedLen(maxRetainedImageBytes) {
		return "", nil, false
	}
	clean := data
	if strings.IndexAny(data, "\r\n") >= 0 {
		clean = strings.NewReplacer("\r", "", "\n", "").Replace(data)
	}
	if len(clean) == 0 || len(clean)%4 != 0 {
		return "", nil, false
	}
	decoded := make([]byte, base64.StdEncoding.DecodedLen(len(clean)))
	n, err := base64.StdEncoding.Decode(decoded, []byte(clean))
	if err != nil || n == 0 || n > maxRetainedImageBytes {
		return "", nil, false
	}
	decoded = decoded[:n]
	head := decoded[:min(len(decoded), 1<<20)]
	kind, err := imageinfo.Header(head)
	if err != nil || kind == "" || kind == "image/svg+xml" {
		return "", nil, false
	}
	return kind, decoded, true
}

// parseDataImageURI extracts the base64 payload from a data:image/...;base64,... URI.
func parseDataImageURI(raw string) (string, bool) {
	if len(raw) < len("data:image/;base64,") || !strings.EqualFold(raw[:5], "data:") {
		return "", false
	}
	comma := strings.IndexByte(raw, ',')
	if comma < 0 {
		return "", false
	}
	meta := strings.ToLower(strings.TrimSpace(raw[5:comma]))
	if !strings.HasPrefix(meta, "image/") || !strings.HasSuffix(meta, ";base64") {
		return "", false
	}
	payload := strings.TrimSpace(raw[comma+1:])
	if payload == "" {
		return "", false
	}
	return payload, true
}

func claudeImageRecord(record object) bool {
	return len(claudeImages(nested(record, "message", "content"))) > 0
}

// Images from native Claude records are data, never HTML. Retain validated
// raster blocks only, including blocks nested in tool_result content.
func claudeImages(content any) []model.Image {
	var out []model.Image
	budget := base64.StdEncoding.EncodedLen(maxRetainedImageBytes)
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
			kind, ok := validateRasterBase64(data)
			if !ok {
				continue
			}
			out = append(out, model.Image{Type: kind, Data: data})
			budget -= len(data)
		}
	}
	visit(content)
	return out
}

func claudeImagesWire(blocks []claudeContentBlockWire, includeToolResult bool) []model.Image {
	return claudeImagesWireMode(blocks, true, includeToolResult)
}

func claudeImagesWireMode(blocks []claudeContentBlockWire, includeDirect, includeToolResult bool) []model.Image {
	var out []model.Image
	budget := base64.StdEncoding.EncodedLen(maxRetainedImageBytes)
	var visit func([]claudeContentBlockWire, bool, bool)
	visit = func(list []claudeContentBlockWire, directOK, toolOK bool) {
		for i := range list {
			blk := &list[i]
			if blk.Type == "tool_result" {
				if !toolOK || len(blk.Content) == 0 || !bytes.Contains(blk.Content, claudeImageNeedle) {
					continue
				}
				b := bytes.TrimSpace(blk.Content)
				if len(b) > 0 && b[0] == '[' {
					var nested []claudeContentBlockWire
					if json.Unmarshal(b, &nested) == nil {
						visit(nested, true, true)
					} else {
						var raw any
						if json.Unmarshal(b, &raw) == nil {
							for _, img := range claudeImages(raw) {
								if len(img.Data) <= budget {
									out = append(out, img)
									budget -= len(img.Data)
								}
							}
						}
					}
				}
				continue
			}
			if !directOK || blk.Type != "image" || len(blk.Source) == 0 {
				continue
			}
			var src struct {
				Type string `json:"type"`
				Data string `json:"data"`
			}
			if json.Unmarshal(blk.Source, &src) != nil {
				continue
			}
			if src.Type != "base64" || len(src.Data) > budget {
				continue
			}
			kind, ok := validateRasterBase64(src.Data)
			if !ok {
				continue
			}
			out = append(out, model.Image{Type: kind, Data: src.Data})
			budget -= len(src.Data)
		}
	}
	visit(blocks, includeDirect, includeToolResult)
	return out
}

func addClaudeImages(a *model.Agent, content any, e model.Entry) {
	addClaudeImagesList(a, claudeImages(content), e)
}

func addClaudeImagesList(a *model.Agent, imgs []model.Image, e model.Entry) {
	maxEnc := base64.StdEncoding.EncodedLen(maxRetainedImageBytes)
	for _, image := range imgs {
		// Bound retained native image payload per member, including old turns.
		size := len(image.Data)
		for _, entry := range a.Entries {
			for _, old := range entry.Images {
				size += len(old.Data)
			}
		}
		origLen := len(a.Entries)
		kept := a.Entries[:0]
		for _, old := range a.Entries {
			if size > maxEnc {
				for _, image := range old.Images {
					size -= len(image.Data)
				}
				old.Images = nil
			}
			if old.Text != "" || len(old.Images) > 0 {
				kept = append(kept, old)
			}
		}
		clear(a.Entries[len(kept):origLen])
		a.Entries = kept
		e.Images = []model.Image{image}
		a.Entries = model.AddEntry(a.Entries, e)
	}
}

func trimUserTurnImages(a *model.Agent) {
	maxEnc := base64.StdEncoding.EncodedLen(maxRetainedImageBytes)
	size := 0
	for i := range a.UserTurns {
		for _, img := range a.UserTurns[i].Images {
			size += len(img.Data)
		}
	}
	if size <= maxEnc {
		return
	}
	for i := range a.UserTurns {
		if size <= maxEnc {
			break
		}
		if len(a.UserTurns[i].Images) == 0 {
			continue
		}
		for _, img := range a.UserTurns[i].Images {
			size -= len(img.Data)
		}
		a.UserTurns[i].Images = nil
	}
}
