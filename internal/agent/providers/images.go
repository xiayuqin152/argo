package providers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/imageinfo"
)

const (
	maxRetainedImageBytes = 20 << 20
	maxImageBase64Len     = ((maxRetainedImageBytes + 2) / 3) * 4
)

var stdBase64Alpha [256]bool

func init() {
	for c := byte('A'); c <= 'Z'; c++ {
		stdBase64Alpha[c] = true
	}
	for c := byte('a'); c <= 'z'; c++ {
		stdBase64Alpha[c] = true
	}
	for c := byte('0'); c <= '9'; c++ {
		stdBase64Alpha[c] = true
	}
	stdBase64Alpha['+'] = true
	stdBase64Alpha['/'] = true
}

// scanStdBase64 validates standard base64 syntax (alphabet, optional CR/LF,
// '=' padding only in the final 2 non-CR/LF bytes, non-empty multiple of 4)
// and exact decoded byte length <= maxRetainedImageBytes with zero allocations.
func scanStdBase64(data string) (decodedBytes int, ok bool) {
	if len(data) == 0 {
		return 0, false
	}
	nonWS := 0
	pad := 0
	for i := 0; i < len(data); i++ {
		c := data[i]
		if c == '\r' || c == '\n' {
			continue
		}
		if c == '=' {
			pad++
			nonWS++
			if pad > 2 || nonWS > maxImageBase64Len {
				return 0, false
			}
			continue
		}
		if pad > 0 || !stdBase64Alpha[c] {
			return 0, false
		}
		nonWS++
		if nonWS > maxImageBase64Len {
			return 0, false
		}
	}
	if nonWS == 0 || nonWS%4 != 0 {
		return 0, false
	}
	decoded := (nonWS/4)*3 - pad
	if decoded <= 0 || decoded > maxRetainedImageBytes {
		return 0, false
	}
	return decoded, true
}

// copyBase64Chunk copies up to maxEnc (a multiple of 4) non-CR/LF bytes from
// data starting at *pos into dst without allocating.
func copyBase64Chunk(dst []byte, data string, pos *int, maxEnc int) int {
	i := *pos
	rem := len(data) - i
	if rem <= 0 {
		return 0
	}
	take := min(maxEnc, rem)
	chunk := data[i : i+take]
	if strings.IndexAny(chunk, "\r\n") < 0 {
		copy(dst[:take], chunk)
		*pos = i + take
		return take
	}
	n := 0
	for i < len(data) && n < maxEnc {
		c := data[i]
		i++
		if c == '\r' || c == '\n' {
			continue
		}
		dst[n] = c
		n++
	}
	*pos = i
	return n
}

// decodeBase64Prefix decodes up to len(dst) bytes from a scanStdBase64-validated
// base64 string into dst using a small stack copy buffer (zero heap allocations).
func decodeBase64Prefix(dst []byte, data string) (int, bool) {
	var encBuf [4096]byte
	pos, written := 0, 0
	for written < len(dst) && pos < len(data) {
		rem := len(dst) - written
		if rem >= 3 {
			wantEnc := min(rem/3, len(encBuf)/4) * 4
			encLen := copyBase64Chunk(encBuf[:], data, &pos, wantEnc)
			if encLen == 0 {
				break
			}
			n, err := base64.StdEncoding.Decode(dst[written:], encBuf[:encLen])
			if err != nil {
				return 0, false
			}
			written += n
			continue
		}
		encLen := copyBase64Chunk(encBuf[:], data, &pos, 4)
		if encLen == 0 {
			break
		}
		var tail [3]byte
		n, err := base64.StdEncoding.Decode(tail[:], encBuf[:encLen])
		if err != nil {
			return 0, false
		}
		written += copy(dst[written:], tail[:min(n, rem)])
		break
	}
	return written, true
}

// validateRasterBase64 validates base64 syntax, decoded size <= 20 MiB, and the
// raster image header without allocating a full 20 MiB buffer for large images.
func validateRasterBase64(data string) (string, bool) {
	kind, _, _, _, ok := inspectRasterBase64(data)
	return kind, ok
}

// mayNeedExtendedHeader reports whether a 4 KiB header decode failure can be
// resolved by retrying with up to 1 MiB of decoded prefix. JPEG (large
// EXIF/ICC/XMP APP segments before SOF) and paletted PNG (large pre-PLTE or
// pre-IDAT ancillary chunks such as iCCP/eXIf/tEXt before image/png finishes
// DecodeConfig) can validly push config metadata past 4 KiB. Dimension limit
// errors (HTTP 413) already decoded the header and must not retry.
func mayNeedExtendedHeader(prefix []byte, decodedBytes, prefixCap int, err error) bool {
	if err == nil || decodedBytes <= prefixCap {
		return false
	}
	var imgErr *imageinfo.Error
	if errors.As(err, &imgErr) && imgErr.Status == 413 {
		return false
	}
	return bytes.HasPrefix(prefix, []byte("\xff\xd8\xff")) ||
		bytes.HasPrefix(prefix, []byte("\x89PNG\r\n\x1a\n"))
}

// inspectRasterBase64 validates base64 syntax, decoded size <= 20 MiB, and
// raster image header/dimensions (PNG, JPEG, GIF, WebP; rejecting SVG/invalid/
// corrupt/>32M pixels) without allocating a full 20 MiB buffer.
func inspectRasterBase64(data string) (kind string, width, height, decodedBytes int, ok bool) {
	decodedBytes, ok = scanStdBase64(data)
	if !ok {
		return "", 0, 0, 0, false
	}
	var prefix [4 << 10]byte
	nHead, ok := decodeBase64Prefix(prefix[:], data)
	if !ok || nHead == 0 {
		return "", 0, 0, 0, false
	}
	kind, w, h, err := imageinfo.HeaderConfig(prefix[:nHead])
	if mayNeedExtendedHeader(prefix[:nHead], decodedBytes, len(prefix), err) {
		headBuf := make([]byte, min(decodedBytes, 1<<20))
		nFull, ok := decodeBase64Prefix(headBuf, data)
		if !ok || nFull == 0 {
			return "", 0, 0, 0, false
		}
		kind, w, h, err = imageinfo.HeaderConfig(headBuf[:nFull])
	}
	if err != nil || kind == "" || kind == "image/svg+xml" {
		return "", 0, 0, 0, false
	}
	return kind, w, h, decodedBytes, true
}

// decodeRasterBase64 decodes and re-validates a raster base64 payload (up to
// 20 MiB) for on-demand serving.
func decodeRasterBase64(data string) (string, []byte, bool) {
	decodedBytes, ok := scanStdBase64(data)
	if !ok {
		return "", nil, false
	}
	var prefix [4 << 10]byte
	nHead, ok := decodeBase64Prefix(prefix[:], data)
	if !ok || nHead == 0 {
		return "", nil, false
	}
	kind, _, _, err := imageinfo.HeaderConfig(prefix[:nHead])
	needFullHeader := false
	if err != nil {
		if mayNeedExtendedHeader(prefix[:nHead], decodedBytes, len(prefix), err) {
			needFullHeader = true
		} else {
			return "", nil, false
		}
	} else if kind == "" || kind == "image/svg+xml" {
		return "", nil, false
	}

	decoded := make([]byte, decodedBytes)
	const chunkEnc = 32 << 10 // multiple of 4
	var encBuf [chunkEnc]byte
	pos, written := 0, 0
	for pos < len(data) {
		encLen := copyBase64Chunk(encBuf[:], data, &pos, chunkEnc)
		if encLen == 0 {
			break
		}
		n, decErr := base64.StdEncoding.Decode(decoded[written:], encBuf[:encLen])
		if decErr != nil {
			return "", nil, false
		}
		written += n
	}
	if written != decodedBytes {
		return "", nil, false
	}
	if needFullHeader {
		head := decoded[:min(len(decoded), 1<<20)]
		kind, err = imageinfo.Header(head)
		if err != nil || kind == "" || kind == "image/svg+xml" {
			return "", nil, false
		}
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
