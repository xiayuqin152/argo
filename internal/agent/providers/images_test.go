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
	"time"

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

func TestClaudeMixedPastedTextAndImagesPreserveNativeOrder(t *testing.T) {
	var firstPNG, secondPNG bytes.Buffer
	if err := png.Encode(&firstPNG, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(&secondPNG, image.NewRGBA(image.Rect(0, 0, 4, 5))); err != nil {
		t.Fatal(err)
	}
	firstData := base64.StdEncoding.EncodeToString(firstPNG.Bytes())
	secondData := base64.StdEncoding.EncodeToString(secondPNG.Bytes())
	imageBlock := func(data string) map[string]any {
		return map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": data}}
	}
	content := []any{
		map[string]any{"type": "text", "text": "<pasted_content id=\"p1\">\n<diagnostic code=\"E1\">前半</diagnostic>\n</pasted_content id=\"p1\">"},
		imageBlock(firstData),
		map[string]any{"type": "text", "text": "<pasted_content id=\"p2\">\n后半 <value>2</value>\n</pasted_content id=\"p2\">"},
		imageBlock(secondData),
	}
	raw, err := json.Marshal(map[string]any{
		"type": "user", "uuid": "u-mixed-order", "timestamp": "2026-12-12T01:00:00Z",
		"message": map[string]any{"role": "user", "content": content},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "mixed.jsonl")
	if err := os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	assertOrder := func(t *testing.T, a *model.Agent) {
		t.Helper()
		if len(a.Entries) != 4 {
			t.Fatalf("Entries count = %d, want native text/image/text/image sequence", len(a.Entries))
		}
		if got, want := a.Entries[0].Text, `<diagnostic code="E1">前半</diagnostic>`; got != want || len(a.Entries[0].Images) != 0 {
			t.Fatalf("Entries[0] = %+v, want first pasted text %q", a.Entries[0], want)
		}
		if len(a.Entries[1].Images) != 1 || a.Entries[1].Images[0].Data != firstData || a.Entries[1].Text != "" {
			t.Fatalf("Entries[1] does not hold the first native image in place")
		}
		if got, want := a.Entries[2].Text, `后半 <value>2</value>`; got != want || len(a.Entries[2].Images) != 0 {
			t.Fatalf("Entries[2] = %+v, want second pasted text %q", a.Entries[2], want)
		}
		if len(a.Entries[3].Images) != 1 || a.Entries[3].Images[0].Data != secondData || a.Entries[3].Text != "" {
			t.Fatalf("Entries[3] does not hold the second native image in place")
		}
		if len(a.UserTurns) != 1 || a.UserTurns[0].Text != "<diagnostic code=\"E1\">前半</diagnostic>\n后半 <value>2</value>" || len(a.UserTurns[0].Images) != 2 {
			t.Fatalf("UserTurns lost or duplicated mixed content: %+v", a.UserTurns)
		}
	}
	t.Run("wire", func(t *testing.T) {
		a := model.Agent{}
		if err := parseClaude(path, &a, nil, map[string]string{}); err != nil {
			t.Fatal(err)
		}
		assertOrder(t, &a)
	})
	t.Run("generic fallback", func(t *testing.T) {
		var record object
		if err := json.Unmarshal(raw, &record); err != nil {
			t.Fatal(err)
		}
		a := model.Agent{}
		newClaudeFile(path).applyRecord(record, &a, nil, map[string]string{}, time.Time{})
		assertOrder(t, &a)
	})
}

func TestClaudeImageBudgetAcrossTopLevelBlocks(t *testing.T) {
	paddedPNG := func(size int, marker byte) string {
		t.Helper()
		var buf bytes.Buffer
		if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
			t.Fatal(err)
		}
		raw := append(buf.Bytes(), make([]byte, size)...)
		raw[len(raw)-1] = marker
		return base64.StdEncoding.EncodeToString(raw)
	}
	first := paddedPNG(11<<20, 1)
	second := paddedPNG(11<<20, 2)
	imageBlock := func(data string) map[string]any {
		return map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": data}}
	}
	toolResult := func(id string, blocks ...any) map[string]any {
		return map[string]any{"type": "tool_result", "tool_use_id": id, "content": blocks}
	}
	for _, tc := range []struct {
		name    string
		content []any
		direct  bool
	}{
		{
			name: "direct with invalid fragments",
			content: []any{
				imageBlock("bad!"), map[string]any{"type": "text", "text": "before"},
				imageBlock(first), map[string]any{"type": "text", "text": "between"},
				imageBlock(second), imageBlock("also-bad!"),
			},
			direct: true,
		},
		{
			name: "nested tool results with invalid fragments",
			content: []any{
				toolResult("bad", imageBlock("bad!")),
				toolResult("one", imageBlock(first)),
				toolResult("two", imageBlock(second)),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{
				"type": "user", "uuid": "u-budget-" + tc.name,
				"message": map[string]any{"role": "user", "content": tc.content},
			})
			if err != nil {
				t.Fatal(err)
			}
			var record object
			if err := json.Unmarshal(raw, &record); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "budget.jsonl")
			if err := os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			assertFirstOnly := func(t *testing.T, a *model.Agent) {
				t.Helper()
				var entries []model.Image
				for _, entry := range a.Entries {
					entries = append(entries, entry.Images...)
				}
				if len(entries) != 1 || entries[0].Data != first {
					t.Fatalf("Entries retained %d images, first=%v; want only the first within the record budget", len(entries), len(entries) == 1 && entries[0].Data == first)
				}
				if tc.direct {
					if len(a.UserTurns) != 1 || len(a.UserTurns[0].Images) != 1 || a.UserTurns[0].Images[0].Data != first {
						t.Fatalf("UserTurns did not retain exactly the first direct image")
					}
				} else if len(a.UserTurns) != 0 {
					t.Fatalf("nested tool images leaked into UserTurns")
				}
			}
			t.Run("wire", func(t *testing.T) {
				a := model.Agent{}
				if err := parseClaude(path, &a, nil, map[string]string{}); err != nil {
					t.Fatal(err)
				}
				assertFirstOnly(t, &a)
			})
			t.Run("generic fallback", func(t *testing.T) {
				a := model.Agent{}
				newClaudeFile(path).applyRecord(record, &a, nil, map[string]string{}, time.Time{})
				assertFirstOnly(t, &a)
			})
		})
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

func TestClaudeUserTurnImageRetentionAcrossApplyRecordAndQueuedCommands(t *testing.T) {
	t.Parallel()
	paddedPNG := func(size int, marker byte) string {
		t.Helper()
		var buf bytes.Buffer
		if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
			t.Fatal(err)
		}
		raw := append(buf.Bytes(), make([]byte, size)...)
		raw[len(raw)-1] = marker
		return base64.StdEncoding.EncodeToString(raw)
	}
	imageBlock := func(data string) map[string]any {
		return map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": data}}
	}
	retainedBytes := func(a model.Agent) int {
		total := 0
		for _, turn := range a.UserTurns {
			for _, img := range turn.Images {
				total += len(img.Data)
			}
		}
		return total
	}
	maxEnc := base64.StdEncoding.EncodedLen(maxRetainedImageBytes)
	largeFirst := paddedPNG(12<<20, 1)
	largeSecond := paddedPNG(12<<20, 2)

	t.Run("large user records (>8 MiB applyRecord path)", func(t *testing.T) {
		rec1, err := json.Marshal(map[string]any{
			"type": "user", "uuid": "u-large-1", "timestamp": "2026-12-12T01:00:00Z",
			"message": map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "first large screenshot"},
				imageBlock(largeFirst),
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		rec2, err := json.Marshal(map[string]any{
			"type": "user", "uuid": "u-large-2", "timestamp": "2026-12-12T01:01:00Z",
			"message": map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "second large screenshot"},
				imageBlock(largeSecond),
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if int64(len(rec1)) <= maxRecord || int64(len(rec2)) <= maxRecord {
			t.Fatalf("expected records > %d bytes, got %d and %d", maxRecord, len(rec1), len(rec2))
		}
		path := filepath.Join(t.TempDir(), "large-user-turns.jsonl")
		if err := os.WriteFile(path, append(append(rec1, '\n'), append(rec2, '\n')...), 0o600); err != nil {
			t.Fatal(err)
		}
		var a model.Agent
		if err := newClaudeFile(path).parse(&a, nil, map[string]string{}, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if len(a.UserTurns) != 2 {
			t.Fatalf("UserTurns = %d, want 2", len(a.UserTurns))
		}
		if got := retainedBytes(a); got > maxEnc {
			t.Fatalf("retained UserTurns image bytes = %d > budget %d", got, maxEnc)
		}
		if len(a.UserTurns[0].Images) != 0 {
			t.Fatalf("oldest turn images were not trimmed: %d", len(a.UserTurns[0].Images))
		}
		if len(a.UserTurns[1].Images) != 1 || a.UserTurns[1].Images[0].Data != largeSecond {
			t.Fatalf("latest turn did not retain its image")
		}
	})

	t.Run("queued_command attachments (<8 MiB applyWire fallback)", func(t *testing.T) {
		var buf bytes.Buffer
		var lastData string
		for i := 0; i < 4; i++ {
			data := paddedPNG(5500<<10, byte(i+1))
			lastData = data
			rec, err := json.Marshal(map[string]any{
				"type": "attachment", "uuid": "att-small-" + string(rune('1'+i)),
				"timestamp": time.Date(2026, 12, 12, 2, i, 0, 0, time.UTC).Format(time.RFC3339),
				"attachment": map[string]any{
					"type":        "queued_command",
					"commandMode": "prompt",
					"source_uuid": "q-small-" + string(rune('1'+i)),
					"origin":      map[string]any{"kind": "human"},
					"prompt": []any{
						map[string]any{"type": "text", "text": "queued prompt"},
						imageBlock(data),
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if int64(len(rec)) > maxRecord {
				t.Fatalf("expected queued record %d <= %d bytes to hit applyWire fallback, got %d", i, maxRecord, len(rec))
			}
			buf.Write(rec)
			buf.WriteByte('\n')
		}
		// Replay of the last queued prompt as a user record must remain bounded.
		replay, err := json.Marshal(map[string]any{
			"type": "user", "uuid": "q-small-4", "timestamp": "2026-12-12T02:05:00Z",
			"message": map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "queued prompt"},
				imageBlock(lastData),
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(replay)
		buf.WriteByte('\n')

		path := filepath.Join(t.TempDir(), "queued-small.jsonl")
		if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		var a model.Agent
		if err := newClaudeFile(path).parse(&a, nil, map[string]string{}, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if len(a.UserTurns) != 4 {
			t.Fatalf("UserTurns = %d, want 4", len(a.UserTurns))
		}
		if got := retainedBytes(a); got > maxEnc {
			t.Fatalf("retained UserTurns image bytes = %d > budget %d", got, maxEnc)
		}
		if len(a.UserTurns[0].Images) != 0 {
			t.Fatalf("oldest queued turn images were not trimmed: %d", len(a.UserTurns[0].Images))
		}
		if len(a.UserTurns[3].Images) != 1 || a.UserTurns[3].Images[0].Data != lastData {
			t.Fatalf("latest queued turn did not retain its image")
		}
	})

	t.Run("queued_command attachments (>8 MiB acceptLarge path)", func(t *testing.T) {
		makeQueued := func(id, ts, data string) []byte {
			raw, err := json.Marshal(map[string]any{
				"type": "attachment", "uuid": "att-" + id, "timestamp": ts,
				"attachment": map[string]any{
					"type":        "queued_command",
					"commandMode": "prompt",
					"source_uuid": id,
					"origin":      map[string]any{"kind": "human"},
					"prompt":      []any{imageBlock(data)},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
		rec1 := makeQueued("q-large-1", "2026-12-12T03:00:00Z", largeFirst)
		rec2 := makeQueued("q-large-2", "2026-12-12T03:01:00Z", largeSecond)
		path := filepath.Join(t.TempDir(), "queued-large.jsonl")
		if err := os.WriteFile(path, append(append(rec1, '\n'), append(rec2, '\n')...), 0o600); err != nil {
			t.Fatal(err)
		}
		var a model.Agent
		if err := newClaudeFile(path).parse(&a, nil, map[string]string{}, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if len(a.UserTurns) != 2 {
			t.Fatalf("UserTurns = %d, want 2", len(a.UserTurns))
		}
		if got := retainedBytes(a); got > maxEnc {
			t.Fatalf("retained UserTurns image bytes = %d > budget %d", got, maxEnc)
		}
		if len(a.UserTurns[0].Images) != 0 {
			t.Fatalf("oldest large queued turn images were not trimmed: %d", len(a.UserTurns[0].Images))
		}
		if len(a.UserTurns[1].Images) != 1 || a.UserTurns[1].Images[0].Data != largeSecond {
			t.Fatalf("latest large queued turn did not retain its image")
		}
	})

	t.Run("addUserTurnRecord path", func(t *testing.T) {
		f := newClaudeFile(filepath.Join(t.TempDir(), "peer.jsonl"))
		var a model.Agent
		t0 := time.Date(2026, 12, 12, 4, 0, 0, 0, time.UTC)
		rec1 := object{
			"type": "user", "uuid": "p-1",
			"message": object{"role": "user", "content": []any{imageBlock(largeFirst)}},
		}
		rec2 := object{
			"type": "user", "uuid": "p-2",
			"message": object{"role": "user", "content": []any{imageBlock(largeSecond)}},
		}
		if !f.addUserTurnRecord(&a, rec1, t0) || !f.addUserTurnRecord(&a, rec2, t0.Add(time.Minute)) {
			t.Fatal("addUserTurnRecord rejected valid image turns")
		}
		if got := retainedBytes(a); got > maxEnc {
			t.Fatalf("retained UserTurns image bytes = %d > budget %d", got, maxEnc)
		}
		if len(a.UserTurns) != 2 || len(a.UserTurns[0].Images) != 0 || len(a.UserTurns[1].Images) != 1 || a.UserTurns[1].Images[0].Data != largeSecond {
			t.Fatalf("addUserTurnRecord retention mismatch: turns=%d firstImgs=%d secondImgs=%d", len(a.UserTurns), len(a.UserTurns[0].Images), len(a.UserTurns[1].Images))
		}
	})
}
