package sessions

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/agent/providers"
)

func makeSessionsTestPNG(t *testing.T, w, h int, noise bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	if noise {
		// Deterministic pseudo-random pixels so PNG encoding produces a large payload.
		var x uint32 = 0x12345678
		for i := range img.Pix {
			x ^= x << 13
			x ^= x >> 17
			x ^= x << 5
			img.Pix[i] = byte(x)
		}
	} else {
		img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	}
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestBoundedChatMatchesLegacyWithNativeImages(t *testing.T) {
	pngRaw := makeSessionsTestPNG(t, 2, 3, false)
	pngB64 := base64.StdEncoding.EncodeToString(pngRaw)
	svgB64 := base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="2" height="2"/>`))

	t.Run("claude", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "claude-img.jsonl")
		writeFile(t, path, claudeJSONL(t,
			claudeBlocks("user", "2026-11-30T00:00:00Z",
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngB64}},
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": svgB64}},
				map[string]any{"type": "text", "text": "caption"},
			),
			claudeBlocks("user", "2026-11-30T00:00:01Z",
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngB64}},
			),
			claudeBlocks("user", "2026-11-30T00:00:02Z",
				map[string]any{"type": "tool_result", "tool_use_id": "c1", "content": []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngB64}},
				}},
			),
			claudeBlocks("assistant", "2026-11-30T00:00:03Z",
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngB64}},
				map[string]any{"type": "text", "text": "done"},
			),
		))
		legacy, err := ReadChatPageAfter(context.Background(), "claude", path, 0)
		if err != nil {
			t.Fatal(err)
		}
		var want []providers.ChatItem
		for _, rec := range legacy.Records {
			want = append(want, rec.Chat...)
		}
		if len(want) != 5 {
			t.Fatalf("legacy count = %d, want 5: %+v", len(want), want)
		}
		wireWant, _ := json.Marshal(want)
		for _, forward := range []bool{false, true} {
			bounded, _ := walkBounded(t, "claude", path, forward)
			got := make([]providers.ChatItem, len(bounded))
			for i, it := range bounded {
				got[i] = it.ChatItem
			}
			wireGot, _ := json.Marshal(got)
			if !bytes.Equal(wireGot, wireWant) {
				t.Fatalf("forward=%v mismatch:\ngot  %s\nwant %s", forward, wireGot, wireWant)
			}
		}
	})

	t.Run("codex", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "codex-img.jsonl")
		lines := []map[string]any{
			{
				"type": "response_item", "timestamp": "2026-11-30T00:00:00Z",
				"payload": map[string]any{
					"type": "message", "id": "m1", "role": "user", "cwd": "/repo",
					"content": []any{
						map[string]any{"type": "local_image", "path": "/repo/a.png"},
						map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + pngB64},
					},
				},
			},
			{
				"type": "response_item", "timestamp": "2026-11-30T00:00:01Z",
				"payload": map[string]any{
					"type": "function_call_output", "id": "r1", "call_id": "call1",
					"output": []any{map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + pngB64}},
				},
			},
		}
		var sb strings.Builder
		for _, rec := range lines {
			b, _ := json.Marshal(rec)
			sb.Write(b)
			sb.WriteByte('\n')
		}
		writeFile(t, path, sb.String())
		legacy, err := ReadChatPageAfter(context.Background(), "codex", path, 0)
		if err != nil {
			t.Fatal(err)
		}
		var want []providers.ChatItem
		for _, rec := range legacy.Records {
			want = append(want, rec.Chat...)
		}
		if len(want) != 2 || len(want[0].Images) != 2 || len(want[1].Images) != 1 {
			t.Fatalf("codex legacy items = %+v", want)
		}
		for _, forward := range []bool{false, true} {
			bounded, _ := walkBounded(t, "codex", path, forward)
			got := make([]providers.ChatItem, len(bounded))
			for i, it := range bounded {
				got[i] = it.ChatItem
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("codex forward=%v mismatch:\ngot  %+v\nwant %+v", forward, got, want)
			}
		}
	})
}

func TestReadChatPageAllowsLargeEmbeddedImageButSkipsLargePlainText(t *testing.T) {
	// 1600x1100 uncompressed RGBA PNG ≈ 7.04 MiB raw -> ~9.4 MiB base64 (> 8 MiB maxRecord, <= 28 MiB).
	bigPNG := makeSessionsTestPNG(t, 1600, 1100, true)
	bigB64 := base64.StdEncoding.EncodeToString(bigPNG)
	if len(bigB64) <= maxRecord {
		t.Fatalf("fixture base64 size %d did not exceed maxRecord %d", len(bigB64), maxRecord)
	}

	imgLine := claudeJSONL(t, claudeBlocks("user", "2026-11-30T00:00:00Z",
		map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": bigB64}},
	))
	// Oversized plain-text record that even mentions the literal `"image"` inside prose.
	textLine := claudeJSONL(t, claudeBlocks("assistant", "2026-11-30T00:00:01Z",
		map[string]any{"type": "text", "text": `prose mentioning "image" ` + strings.Repeat("x", maxRecord+1024)},
	))

	file := filepath.Join(t.TempDir(), "large.jsonl")
	writeFile(t, file, imgLine+textLine)
	ctx := context.Background()

	// Chat pages admit the >8 MiB image record and still skip the >8 MiB plain-text record.
	for name, read := range map[string]func(context.Context, string, string, int64) (Page, error){
		"backward": ReadChatPage,
		"forward":  ReadChatPageAfter,
	} {
		p, err := read(ctx, "claude", file, 0)
		if err != nil {
			t.Fatalf("%s err: %v", name, err)
		}
		if p.Skipped != 1 || len(p.Records) != 1 || len(p.Records[0].Chat) != 1 || len(p.Records[0].Chat[0].Images) != 1 {
			t.Fatalf("%s: skipped=%d records=%+v", name, p.Skipped, p.Records)
		}
		got := p.Records[0].Chat[0].Images[0]
		if got.Type != "image/png" || got.Width != 1600 || got.Height != 1100 || got.Size != len(bigPNG) {
			t.Fatalf("%s image meta = %+v", name, got)
		}
	}

	// Non-chat ReadPage retains its strict 8 MiB ceiling on both records.
	plain, err := ReadPage(ctx, "claude", file, 0, PageMessages)
	if err != nil || plain.Skipped != 2 || len(plain.Records) != 0 {
		t.Fatalf("ReadPage should still skip >8 MiB records: skipped=%d records=%d err=%v", plain.Skipped, len(plain.Records), err)
	}

	// ReadChatUserTurns also includes the >8 MiB image-only user record.
	turns, _, err := ReadChatUserTurns(ctx, "claude", file)
	if err != nil || len(turns) != 1 || turns[0].Text != "[图片]" || turns[0].Offset != 0 {
		t.Fatalf("ReadChatUserTurns large image = %+v err=%v", turns, err)
	}
}

func TestCheckCursorAndReadRecordAt(t *testing.T) {
	file := filepath.Join(t.TempDir(), "records.jsonl")
	l1 := `{"type":"user","uuid":"u1","message":{"content":"first"}}` + "\n"
	l2 := `{"type":"assistant","uuid":"a1","message":{"content":"second"}}` + "\n"
	writeFile(t, file, l1+l2)

	ctx := context.Background()
	if err := CheckCursor(file, 0); err != nil {
		t.Fatalf("CheckCursor(0): %v", err)
	}
	if err := CheckCursor(file, int64(len(l1))); err != nil {
		t.Fatalf("CheckCursor(len(l1)): %v", err)
	}
	if err := CheckCursor(file, int64(len(l1)+len(l2))); err != nil {
		t.Fatalf("CheckCursor(EOF): %v", err)
	}
	for _, bad := range []int64{-1, 1, int64(len(l1)) - 1, int64(len(l1)) + 1, int64(len(l1)+len(l2)) + 1} {
		if err := CheckCursor(file, bad); !errors.Is(err, ErrBadCursor) {
			t.Fatalf("CheckCursor(%d) = %v, want ErrBadCursor", bad, err)
		}
	}
	got1, err := ReadRecordAt(ctx, file, 0, 1024)
	if err != nil || string(got1) != l1 {
		t.Fatalf("ReadRecordAt(0) = %q, %v", got1, err)
	}
	got2, err := ReadRecordAt(ctx, file, int64(len(l1)), 1024)
	if err != nil || string(got2) != l2 {
		t.Fatalf("ReadRecordAt(l1) = %q, %v", got2, err)
	}
	if _, err := ReadRecordAt(ctx, file, int64(len(l1)+len(l2)), 1024); !errors.Is(err, ErrBadCursor) {
		t.Fatalf("ReadRecordAt(EOF) = %v, want ErrBadCursor", err)
	}
	if _, err := ReadRecordAt(ctx, file, 0, 10); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("ReadRecordAt(small maxBytes) = %v, want ErrRecordTooLarge", err)
	}
}

func TestReadChatUserTurnsMergeDedupImageOnlyAndCap(t *testing.T) {
	pngB64 := base64.StdEncoding.EncodeToString(makeSessionsTestPNG(t, 2, 2, false))
	ctx := context.Background()

	t.Run("claude merge image-only long-text dedup and harness filter", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "claude-turns.jsonl")
		longPrompt := strings.Repeat("长提示词", 80) // 320 runes (>160, must NOT be truncated)
		veryLongPrompt := strings.Repeat("超", 13000)

		var sb strings.Builder
		off0 := int64(sb.Len())
		// Duplicate queued_command followed by user turn sharing native ID "dup-1".
		sb.WriteString(`{"type":"attachment","uuid":"att-1","timestamp":"2026-11-30T10:00:00Z","attachment":{"type":"queued_command","commandMode":"prompt","origin":{"kind":"human"},"source_uuid":"dup-1","prompt":"early queued prompt"}}` + "\n")
		// Harness injections and tool_result-only user record must be ignored.
		sb.WriteString(`{"type":"user","uuid":"h1","message":{"role":"user","content":"<system-reminder>skip</system-reminder>"}}` + "\n")
		sb.WriteString(`{"type":"user","uuid":"h2","message":{"role":"user","content":"# AGENTS.md\nrules"}}` + "\n")
		sb.WriteString(`{"type":"user","uuid":"tr","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"ok"}]}}` + "\n")
		sb.WriteString(`{"type":"assistant","uuid":"a1","message":{"role":"assistant","content":"assistant reply"}}` + "\n")
		// Duplicate user record with same uuid "dup-1" should be deduplicated in favor of off0.
		sb.WriteString(`{"type":"user","uuid":"dup-1","timestamp":"2026-11-30T10:00:01Z","message":{"role":"user","content":"early queued prompt"}}` + "\n")

		// Multi-block record: [image, text1, text2] -> primary ID is first text block (u-multi:1).
		offMulti := int64(sb.Len())
		sb.WriteString(claudeJSONL(t, map[string]any{
			"type": "user", "uuid": "u-multi", "timestamp": "2026-11-30T10:01:00Z",
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngB64}},
					map[string]any{"type": "text", "text": longPrompt},
					map[string]any{"type": "text", "text": "second block"},
				},
			},
		}))

		// Image-only record with 1 image -> "[图片]", primary ID u-img1:0.
		offImg1 := int64(sb.Len())
		sb.WriteString(claudeJSONL(t, map[string]any{
			"type": "user", "uuid": "u-img1", "timestamp": "2026-11-30T10:02:00Z",
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngB64}},
				},
			},
		}))

		// Image-only record with 2 images -> "[2 张图片]", primary ID u-img2:0.
		offImg2 := int64(sb.Len())
		sb.WriteString(claudeJSONL(t, map[string]any{
			"type": "user", "uuid": "u-img2", "timestamp": "2026-11-30T10:03:00Z",
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngB64}},
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngB64}},
				},
			},
		}))

		// Very long prompt (> 12000 runes) clipped at 12000 runes.
		offVeryLong := int64(sb.Len())
		sb.WriteString(claudeJSONL(t, map[string]any{
			"type": "user", "uuid": "u-long", "timestamp": "2026-11-30T10:04:00Z",
			"message": map[string]any{"role": "user", "content": veryLongPrompt},
		}))

		writeFile(t, file, sb.String())
		turns, size, err := ReadChatUserTurns(ctx, "claude", file)
		if err != nil {
			t.Fatal(err)
		}
		if size != int64(sb.Len()) {
			t.Fatalf("size = %d, want %d", size, sb.Len())
		}
		if len(turns) != 5 {
			t.Fatalf("turns len = %d, want 5: %+v", len(turns), turns)
		}
		if turns[0].ID != "dup-1" || turns[0].NativeID != "dup-1" || turns[0].Offset != off0 || turns[0].Text != "early queued prompt" {
			t.Fatalf("turn 0 = %+v, want offset %d", turns[0], off0)
		}
		if turns[1].ID != "u-multi:1" || turns[1].NativeID != "u-multi" || turns[1].Offset != offMulti || turns[1].Text != longPrompt+"\nsecond block" {
			t.Fatalf("turn 1 = %+v", turns[1])
		}
		if turns[2].ID != "u-img1:0" || turns[2].NativeID != "u-img1" || turns[2].Offset != offImg1 || turns[2].Text != "[图片]" {
			t.Fatalf("turn 2 = %+v", turns[2])
		}
		if turns[3].ID != "u-img2:0" || turns[3].NativeID != "u-img2" || turns[3].Offset != offImg2 || turns[3].Text != "[2 张图片]" {
			t.Fatalf("turn 3 = %+v", turns[3])
		}
		if turns[4].ID != "u-long" || turns[4].Offset != offVeryLong || len([]rune(turns[4].Text)) != maxChatUserTurnRunes {
			t.Fatalf("turn 4 rune len = %d, id=%q", len([]rune(turns[4].Text)), turns[4].ID)
		}
	})

	t.Run("codex image-only fallback id and 200 turn cap", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "codex-turns.jsonl")
		var sb strings.Builder
		for i := range 215 {
			rec := map[string]any{
				"type": "response_item", "timestamp": fmt.Sprintf("2026-11-30T11:%02d:%02dZ", i/60, i%60),
				"payload": map[string]any{
					"type": "message", "id": fmt.Sprintf("cx-%d", i), "role": "user",
					"content": []any{map[string]any{"type": "input_text", "text": fmt.Sprintf("prompt-%d", i)}},
				},
			}
			b, _ := json.Marshal(rec)
			sb.Write(b)
			sb.WriteByte('\n')
		}
		// Add one image-only Codex user turn with empty ID -> fallback record:<offset>:.
		imgOff := int64(sb.Len())
		recImg := map[string]any{
			"type": "response_item", "timestamp": "2026-11-30T12:00:00Z",
			"payload": map[string]any{
				"type": "message", "role": "user",
				"content": []any{map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + pngB64}},
			},
		}
		b, _ := json.Marshal(recImg)
		sb.Write(b)
		sb.WriteByte('\n')
		writeFile(t, file, sb.String())

		turns, _, err := ReadChatUserTurns(ctx, "codex", file)
		if err != nil {
			t.Fatal(err)
		}
		if len(turns) != maxChatUserTurns {
			t.Fatalf("turns len = %d, want %d", len(turns), maxChatUserTurns)
		}
		// Latest 200 out of 216 turns -> starts at prompt-16 and ends at image-only record.
		if turns[0].Text != "prompt-16" {
			t.Fatalf("oldest kept turn = %+v, want prompt-16", turns[0])
		}
		last := turns[len(turns)-1]
		wantID := fmt.Sprintf("record:%d:", imgOff)
		if last.ID != wantID || last.NativeID != wantID || last.Offset != imgOff || last.Text != "[图片]" {
			t.Fatalf("last codex image-only turn = %+v, want id=%q", last, wantID)
		}
	})
}
