package providers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

func TestClaudeNativeImages(t *testing.T) {
	t.Parallel()
	var pngData bytes.Buffer
	png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 2, 3)))
	data := base64.StdEncoding.EncodeToString(pngData.Bytes())
	block := func(encoded string) map[string]any {
		return map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/jpeg", "data": encoded}}
	}
	content := []any{block(data), map[string]any{"type": "tool_result", "content": []any{block(data), block(base64.StdEncoding.EncodeToString([]byte("<svg/>"))), block("bad!")}}}
	path := filepath.Join(t.TempDir(), "session.jsonl")
	raw, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"content": content}})
	if err := os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	a := model.Agent{}
	if err := parseClaude(path, &a, nil, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if len(a.Entries) != 2 {
		t.Fatalf("image-only entries lost: %+v", a.Entries)
	}
	for _, e := range a.Entries {
		if len(e.Images) != 1 || e.Images[0].Type != "image/png" || e.Images[0].Data != data {
			t.Fatal("native image changed or MIME trusted")
		}
	}
	clone := a.Clone()
	a.Entries[0].Images[0].Data = "changed"
	if clone.Entries[0].Images[0].Data != data {
		t.Fatal("image snapshots share mutable slices")
	}
}

func TestClaudeImageRecordAndRetention(t *testing.T) {
	t.Parallel()
	var pngData bytes.Buffer
	png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 2, 3)))
	// A valid PNG with trailing padding makes a native image record larger
	// than the generic 8 MiB JSONL cap, while staying below the image limit.
	data := base64.StdEncoding.EncodeToString(append(pngData.Bytes(), make([]byte, 7<<20)...))
	content := []any{map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": data}}}
	path := filepath.Join(t.TempDir(), "images.jsonl")
	raw, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"content": content}})
	if err := os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	a := model.Agent{}
	if err := parseClaude(path, &a, nil, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if len(a.Entries) != 1 || a.Entries[0].Images[0].Data != data {
		t.Fatal("large native image lost")
	}
	a.Entries = []model.Entry{{Role: "user", Images: []model.Image{{Type: "image/png", Data: strings.Repeat("x", base64.StdEncoding.EncodedLen(20<<20))}}}}
	addClaudeImages(&a, content, model.Entry{Role: "user"})
	if len(a.Entries) != 1 || a.Entries[0].Images[0].Data != data {
		t.Fatal("image budget retained old screenshots and dropped the latest")
	}
}
