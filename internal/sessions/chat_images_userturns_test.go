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
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/agent/providers"
)

func makeSessionsTestPNG(t testing.TB, w, h int, noise bool) []byte {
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
			_, nav, err := ReadChatNavigation(context.Background(), "claude", path, 0, forward, "", "user")
			if err != nil || !reflect.DeepEqual(nav, want[:3]) {
				t.Errorf("Claude image navigation forward=%v: got %+v, want %+v, err=%v", forward, nav, want[:3], err)
			}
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
			_, nav, err := ReadChatNavigation(context.Background(), "codex", path, 0, forward, "", "user")
			if err != nil || !reflect.DeepEqual(nav, want[:1]) {
				t.Errorf("Codex image navigation forward=%v: got %+v, want %+v, err=%v", forward, nav, want[:1], err)
			}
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
	// The marker in the oversized plain-text record is not an actual image.
	textLine := claudeJSONL(t, claudeBlocks("assistant", "2026-11-30T00:00:01Z",
		map[string]any{"type": "text", "text": `prose mentioning data:image/ ` + strings.Repeat("x", maxRecord+1024)},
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
	for _, forward := range []bool{false, true} {
		page, items, err := ReadChatNavigation(ctx, "claude", file, 0, forward, "", "")
		if err != nil || page.Skipped != 1 || len(items) != 1 || items[0].Role != "user" || items[0].Offset != 0 || len(items[0].Images) != 1 {
			t.Errorf("Claude navigation forward=%v: skipped=%d items=%+v err=%v", forward, page.Skipped, items, err)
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
	cursor := fmt.Sprintf("%d:0", len(imgLine))
	first := boundedPage(t, "claude", file, cursor, "before")
	again := boundedPage(t, "claude", file, cursor, "before")
	cached := boundedChatCache.Load()
	if len(first.Items) != 1 || !reflect.DeepEqual(first.Items, again.Items) || cached == nil ||
		cached.end != int64(len(imgLine)) || cached.projection.raw != nil ||
		len(cached.projection.blocks) != 1 || cached.projection.blocks[0].image == nil {
		t.Fatal("large image did not retain a reusable metadata-only projection")
	}

	t.Run("Codex caption search", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "large-codex.jsonl")
		writeFile(t, path, claudeJSONL(t, map[string]any{
			"type": "response_item",
			"payload": map[string]any{
				"type": "message", "id": "large-image", "role": "user",
				"content": []any{
					map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + bigB64},
					map[string]any{"type": "input_text", "text": "large image caption"},
				},
			},
		}))
		p, err := ReadChatPage(ctx, "codex", path, 0)
		if err != nil || len(p.Records) != 1 || len(p.Records[0].Chat) != 1 || len(p.Records[0].Chat[0].Images) != 1 {
			t.Fatalf("Codex Chat: records=%+v err=%v", p.Records, err)
		}
		for _, forward := range []bool{false, true} {
			_, items, err := ReadChatNavigation(ctx, "codex", path, 0, forward, "CAPTION", "user")
			if err != nil || !reflect.DeepEqual(items, p.Records[0].Chat) {
				t.Errorf("Codex navigation forward=%v: items=%+v err=%v", forward, items, err)
			}
		}
	})
}

func TestOversizedChatRequiresEmbeddedRaster(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "oversized.jsonl")
	// A local path, invalid image data, and a marker in prose must not
	// exempt a large text message from the normal record limit.
	bad := `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"local_image","path":"/fixture.png"},{"type":"input_image","image_url":"data:image/png;base64,invalid"},{"type":"input_text","text":"data:image/` +
		strings.Repeat("x", maxRecord) + `"}]}}` + "\n"
	writeFile(t, path, bad)
	for _, forward := range []bool{false, true} {
		p, items, err := ReadChatNavigation(ctx, "codex", path, 0, forward, "", "user")
		if err != nil || p.Skipped != 1 || p.SkippedEnd != int64(len(bad)) || len(items) != 0 {
			t.Errorf("forward=%v: skipped=%d end=%d items=%d err=%v", forward, p.Skipped, p.SkippedEnd, len(items), err)
		}
	}
	if p, err := ReadChatPage(ctx, "codex", path, 0); err != nil || p.Skipped != 1 || len(p.Records) != 0 {
		t.Errorf("chat: skipped=%d records=%d err=%v", p.Skipped, len(p.Records), err)
	}
	if turns, _, err := ReadChatUserTurns(ctx, "codex", path); err != nil || len(turns) != 0 {
		t.Errorf("user-turns: count=%d err=%v", len(turns), err)
	}
}

func TestDecodeChatRecordLargeString(t *testing.T) {
	large := strings.Repeat("A", 2*pageChunk)
	for _, input := range []string{
		"{\"type\":\"user\",\"message\":{\"content\":[null,{\"source\":{\"data\":\"\",\"d\\u0061ta\":\"%s\"}}]}}",
		`{"type":"response_item","payload":{"content":[{"image_url":"data:image/png;base64,%s"}]}}`,
		`{"message":{"content":[{"source":{"data":"%s","data":""}}]}}`,
		`{"message":{"content":[{"source":{"data":"%s\n"}}]}}`,
		`{"message":{"content":[{"source":{"data":"%s"}}],"content":[]}}`,
		`{"message":{"content":[{"source":{"data":"%s"}}]}`,
		"{\"message\":{\"content\":[{\"source\":{\"data\":\"%s\x01\"}}]}}",
	} {
		line := []byte(fmt.Sprintf(input, large))
		var want map[string]any
		wantErr := json.Unmarshal(line, &want)
		got, err := DecodeChatRecord(line)
		if (err == nil) != (wantErr == nil) || !reflect.DeepEqual(got, want) {
			t.Fatalf("unexpected decode for %s: got %v, want %v", input, err, wantErr)
		}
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
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	got1, stamp, err := ReadRecordAt(ctx, file, 0, 1024)
	if err != nil || string(got1) != l1 || stamp != providers.StampTranscript(info) {
		t.Fatalf("ReadRecordAt(0) = %q, %+v, %v", got1, stamp, err)
	}
	got2, _, err := ReadRecordAt(ctx, file, int64(len(l1)), 1024)
	if err != nil || string(got2) != l2 {
		t.Fatalf("ReadRecordAt(l1) = %q, %v", got2, err)
	}
	if _, _, err := ReadRecordAt(ctx, file, int64(len(l1)+len(l2)), 1024); !errors.Is(err, ErrBadCursor) {
		t.Fatalf("ReadRecordAt(EOF) = %v, want ErrBadCursor", err)
	}
	if _, _, err := ReadRecordAt(ctx, file, 0, 10); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("ReadRecordAt(small maxBytes) = %v, want ErrRecordTooLarge", err)
	}
	large := strings.Repeat("x", pageChunk) + "\n"
	writeFile(t, file, l1+large+l2)
	at, size := int64(len(l1)), int64(len(large))
	if got, _, err := ReadRecordAt(ctx, file, at, size); err != nil || string(got) != large {
		t.Fatalf("large record at limit: len=%d err=%v", len(got), err)
	}
	if _, _, err := ReadRecordAt(ctx, file, at, size-1); !errors.Is(err, ErrRecordTooLarge) {
		t.Fatalf("newline over limit: %v", err)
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
		if turns[0].ID != "dup-1" || turns[0].NativeID != "dup-1" || turns[0].Offset != off0 || turns[0].Text != "early queued prompt" || turns[0].Answer != "assistant reply" {
			t.Fatalf("turn 0 = %+v, want offset %d answer=%q", turns[0], off0, "assistant reply")
		}
		if turns[1].ID != "u-multi:1" || turns[1].NativeID != "u-multi" || turns[1].Offset != offMulti || turns[1].Text != longPrompt+"\nsecond block" || turns[1].Answer != "" {
			t.Fatalf("turn 1 = %+v", turns[1])
		}
		if turns[2].ID != "u-img1:0" || turns[2].NativeID != "u-img1" || turns[2].Offset != offImg1 || turns[2].Text != "[图片]" || turns[2].Answer != "" {
			t.Fatalf("turn 2 = %+v", turns[2])
		}
		if turns[3].ID != "u-img2:0" || turns[3].NativeID != "u-img2" || turns[3].Offset != offImg2 || turns[3].Text != "[2 张图片]" || turns[3].Answer != "" {
			t.Fatalf("turn 3 = %+v", turns[3])
		}
		if turns[4].ID != "u-long" || turns[4].Offset != offVeryLong || len([]rune(turns[4].Text)) != maxChatUserTurnRunes || turns[4].Answer != "" {
			t.Fatalf("turn 4 rune len = %d, id=%q answer=%q", len([]rune(turns[4].Text)), turns[4].ID, turns[4].Answer)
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

func TestReadChatUserTurnsQueuedAnswerOwnership(t *testing.T) {
	const promptA = `{"type":"user","uuid":"a","message":{"content":"Prompt A"}}` + "\n"
	const queuedB = `{"type":"attachment","uuid":"attachment-b","attachment":{"type":"queued_command","commandMode":"prompt","origin":{"kind":"human"},"source_uuid":"b","prompt":"Prompt B"}}` + "\n"
	const queuedUserB = `{"type":"user","uuid":"b","queueTranscriptOnly":true,"message":{"content":"Prompt B"}}` + "\n"
	const visibleUserB = `{"type":"user","uuid":"b","isVisibleInTranscriptOnly":true,"message":{"content":"Prompt B"}}` + "\n"
	const replyA = `{"type":"assistant","uuid":"reply-a","message":{"content":"Answer to A"}}` + "\n"
	const promptB = `{"type":"user","uuid":"b","message":{"content":"Prompt B"}}` + "\n"
	const replyB = `{"type":"assistant","uuid":"reply-b","message":{"content":"Answer to B"}}` + "\n"
	const toolChain = `{"type":"assistant","uuid":"call","parentUuid":"b","message":{"content":[{"type":"tool_use","id":"t"}]}}` + "\n" +
		`{"type":"user","uuid":"result","parentUuid":"call","message":{"content":[{"type":"tool_result","tool_use_id":"t","content":"ok"}]}}` + "\n"
	const linkedReplyB = `{"type":"assistant","uuid":"reply-b","parentUuid":"result","message":{"content":"Answer to B"}}` + "\n"
	const stepB = `{"type":"assistant","parentUuid":"b","message":{"content":"Working on B"}}` + "\n"
	const wrapperReplyB = `{"type":"assistant","parentUuid":"attachment-b","message":{"content":"Answer to B"}}` + "\n"
	const lateReplyA = `{"type":"assistant","parentUuid":"a","message":{"content":"Answer to A"}}` + "\n"
	bridge := `{"type":"system","message":"` + strings.Repeat("x", pageChunk) + `","uuid":"result","parentUuid":"attachment-b"}` + "\n"
	stop := personaUserLine(t, "stop", "s", "/w", "2026-11-29T10:00:03Z", "", testPersonaStop, false)
	queuedStop := personaQueuedNativeLine(t, "stop", "s", "/w", "2026-11-29T10:00:03Z", testPersonaZhHead, testPersonaStop)
	queuedStop = strings.Replace(queuedStop, `"attachment":{`, `"attachment":{"source_uuid":"stop-source",`, 1)
	stopChain := strings.Replace(toolChain, `"parentUuid":"b"`, `"parentUuid":"stop"`, 1)
	const ack = `{"type":"assistant","parentUuid":"stop-source","message":{"content":"Stopped"}}` + "\n"
	relay := personaUserLine(t, "relay", "s", "/w", "2026-11-29T10:00:03Z", testRelayHead, "forwarded", false)
	call, result, _ := strings.Cut(toolChain, "\n")
	interleaved := call + "\n" + relay + strings.Replace(ack, "stop-source", "relay", 1) + strings.Replace(result, `"parentUuid":"call",`, "", 1)
	t.Run("unlinked reply follows the nearest queue marker", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "queued.jsonl")
		const queuedC = `{"type":"user","uuid":"c","queueTranscriptOnly":true,"message":{"content":"Prompt C"}}` + "\n"
		writeFile(t, path, queuedB+queuedC+queuedUserB+replyB)
		turns, _, err := ReadChatUserTurns(t.Context(), "claude", path)
		if err != nil || len(turns) != 2 || turns[0].NativeID != "b" || turns[0].Offset != 0 || turns[0].Answer != "Answer to B" || turns[1].Answer != "" {
			t.Fatalf("turns=%+v err=%v", turns, err)
		}
	})
	for _, tc := range []struct {
		name, queued, suffix, answerB string
	}{
		{name: "still queued", queued: queuedB},
		{name: "dequeued without answer", queued: queuedB, suffix: promptB},
		{name: "dequeued with answer", queued: queuedB, suffix: promptB + replyB, answerB: "Answer to B"},
		{name: "transcript-only queued user", queued: queuedUserB},
		{name: "visible in transcript only", queued: visibleUserB},
		{name: "multiple queue markers before dequeue", queued: queuedB + queuedUserB, suffix: promptB + replyB, answerB: "Answer to B"},
		{name: "reply linked to queue source through tools", queued: queuedB, suffix: toolChain + linkedReplyB, answerB: "Answer to B"},
		{name: "tool result after relay without parent", queued: queuedB, suffix: interleaved + linkedReplyB, answerB: "Answer to B"},
		{name: "reply linked to delivery", queued: strings.Replace(queuedB, `"source_uuid"`, `"delivery_id":"d","source_uuid"`, 1), suffix: strings.Replace(wrapperReplyB, "attachment-b", "d", 1), answerB: "Answer to B"},
		{name: "reply linked to transcript-only prompt", queued: visibleUserB, suffix: toolChain + linkedReplyB, answerB: "Answer to B"},
		{name: "linked reply before in-flight final across chunks", queued: queuedB + bridge + linkedReplyB, answerB: "Answer to B"},
		{name: "latest reply across duplicate queue IDs", queued: queuedB + queuedUserB, suffix: stepB + wrapperReplyB, answerB: "Answer to B"},
		{name: "in-flight reply after dequeue", queued: queuedB, suffix: promptB + lateReplyA},
		{name: "duplicate ordinary prompt", queued: promptB, suffix: promptB + replyB, answerB: "Answer to B"},
		{name: "stop owns acknowledgement through tools", queued: queuedB, suffix: stop + stopChain + linkedReplyB},
		{name: "queued stop owns source acknowledgement", queued: queuedB, suffix: queuedStop + ack},
		{name: "stop leaves an unrelated branch intact", queued: queuedB, suffix: queuedStop + wrapperReplyB + ack, answerB: "Answer to B"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "queued.jsonl")
			body := promptA + tc.queued + replyA + tc.suffix
			writeFile(t, path, body)
			turns, size, err := ReadChatUserTurns(context.Background(), "claude", path)
			want := []ChatUserTurn{
				{ID: "a", NativeID: "a", Offset: 0, Text: "Prompt A", Answer: "Answer to A"},
				{ID: "b", NativeID: "b", Offset: int64(len(promptA)), Text: "Prompt B", Answer: tc.answerB},
			}
			if err != nil || size != int64(len(body)) || !reflect.DeepEqual(turns, want) {
				t.Fatalf("turns=%+v size=%d err=%v, want %+v size=%d", turns, size, err, want, len(body))
			}
		})
	}
}

func TestReadChatUserTurnsQueuedAnswerAtScanLimit(t *testing.T) {
	const prompt = "\n" + `{"type":"attachment","uuid":"q","attachment":{"type":"queued_command","commandMode":"prompt","origin":{"kind":"human"},"source_uuid":"b","prompt":"B"}}` + "\n" +
		`{"type":"user","uuid":"b","queueTranscriptOnly":true,"message":{"content":"B"}}` + "\n"
	for _, tc := range []struct{ name, reply, after string }{
		{"linked", `{"type":"assistant","parentUuid":"q","message":{"content":"Answer B"}}`, "Answer B"},
		{"unlinked", `{"type":"assistant","message":{"content":"Answer B"}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "queue.jsonl")
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			tail := prompt + tc.reply + "\n"
			start := int64(userTurnsScanBudget - len(tail))
			if _, err := f.WriteAt([]byte(tail), start); err != nil {
				t.Fatal(err)
			}
			check := func(size int64, answer string) {
				t.Helper()
				turns, end, err := ReadChatUserTurns(t.Context(), "claude", path)
				want := ChatUserTurn{ID: "b", NativeID: "b", Offset: start + 1, Text: "B", Answer: answer}
				if err != nil || end != size || len(turns) != 1 || turns[0] != want {
					t.Fatalf("size=%d got %+v end=%d err=%v, want %+v", size, turns, end, err, want)
				}
			}
			check(userTurnsScanBudget, "Answer B")
			appendFile(t, path, "\n")
			check(userTurnsScanBudget+1, tc.after)
		})
	}
}

func TestReadChatUserTurnsScanBudget(t *testing.T) {
	const older = `{"type":"user","uuid":"older","message":{"content":"Outside the scan window"}}` + "\n"
	const edge = `{"type":"user","uuid":"edge","message":{"content":"At the scan boundary"}}` + "\n"
	const latest = `{"type":"user","uuid":"latest","message":{"content":"Most recent prompt"}}` + "\n"
	path := filepath.Join(t.TempDir(), "scan-budget.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if _, err := f.WriteString(older + edge); err != nil {
		t.Fatal(err)
	}
	// A sparse, newline-free record consumes almost the entire reverse scan window.
	const size = int64(len(older)) + userTurnsScanBudget
	if _, err := f.WriteAt([]byte("\n"+latest), size-int64(len(latest))-1); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	turns, end, err := ReadChatUserTurns(ctx, "claude", path)
	if err != nil || end != size || len(turns) != 2 || turns[0].ID != "edge" || turns[1].ID != "latest" {
		t.Fatalf("aligned budget: turns=%+v end=%d err=%v", turns, end, err)
	}
	if _, err := f.WriteAt([]byte("\n"), size); err != nil {
		t.Fatal(err)
	}
	turns, end, err = ReadChatUserTurns(ctx, "claude", path)
	if err != nil || end != size+1 || len(turns) != 1 || turns[0].ID != "latest" {
		t.Fatalf("crossed budget: turns=%+v end=%d err=%v", turns, end, err)
	}
}

func TestReadChatUserTurnsAnswerExcerpt(t *testing.T) {
	ctx := context.Background()

	t.Run("chatAnswerExcerpt markdown stripping and rune limit", func(t *testing.T) {
		md := strings.Join([]string{
			"<!-- hidden",
			"multiline comment -->",
			"## Summary of Changes",
			"",
			"> Fixed the **nav rail** in [`chat_navigation.go`](internal/sessions/chat_navigation.go) for issue #42.",
			"> > Nested quote with [Go docs](https://en.wikipedia.org/wiki/Go_(programming_language)).",
			"",
			"- Added `Answer` field and --verbose flag",
			"* Stripped *Markdown* and [![badge](badge.svg)](https://example.com) cleanly",
			"- [x] Verified with `go test`",
			"---",
			"| File | Status |",
			"| --- | --- |",
			"| a.go | OK |",
			"```go",
			"fmt.Println(\"ok\")",
			"```",
			"~~~sh",
			"echo done",
			"~~~",
		}, "\n")
		want := `Summary of Changes Fixed the nav rail in chat_navigation.go for issue #42. Nested quote with Go docs. Added Answer field and --verbose flag Stripped Markdown and badge cleanly Verified with go test | File | Status | | a.go | OK | fmt.Println("ok") echo done`
		if gotFull := chatAnswerExcerpt(md, 400); gotFull != want {
			t.Fatalf("chatAnswerExcerpt(400) =\n%q\nwant:\n%q", gotFull, want)
		}
		got220 := chatAnswerExcerpt(md, maxChatAnswerRunes)
		if len([]rune(got220)) > maxChatAnswerRunes || !strings.HasSuffix(got220, "…") {
			t.Fatalf("chatAnswerExcerpt(220) = %q (runes=%d), want <= %d runes ending in …", got220, len([]rune(got220)), maxChatAnswerRunes)
		}
		if !strings.HasPrefix(want, strings.TrimSuffix(got220, "…")) {
			t.Fatalf("chatAnswerExcerpt(220) prefix mismatch:\ngot  %q\nwant %q", got220, want)
		}

		// Empty, comment-only, or fence-only inputs collapse to empty string.
		for _, empty := range []string{"", "   \n\t ", "<!-- only comment -->", "```go\n```", "###   \n---"} {
			if out := chatAnswerExcerpt(empty, maxChatAnswerRunes); out != "" {
				t.Fatalf("chatAnswerExcerpt(%q) = %q, want empty", empty, out)
			}
		}

		// Exact 220-rune CJK string stays intact; 250-rune string is clipped to 220 runes with ellipsis.
		exact := strings.Repeat("答", maxChatAnswerRunes)
		if out := chatAnswerExcerpt(exact, maxChatAnswerRunes); out != exact {
			t.Fatalf("exact 220 runes modified: len=%d", len([]rune(out)))
		}
		longCJK := strings.Repeat("答", maxChatAnswerRunes+30)
		clipped := chatAnswerExcerpt(longCJK, maxChatAnswerRunes)
		if len([]rune(clipped)) != maxChatAnswerRunes || !strings.HasSuffix(clipped, "…") {
			t.Fatalf("clipped CJK = %q (runes=%d), want %d runes ending in …", clipped, len([]rune(clipped)), maxChatAnswerRunes)
		}

		// Trailing space right before ellipsis is trimmed cleanly.
		if out := chatAnswerExcerpt("hello world extra text", 13); out != "hello world…" {
			t.Fatalf("space-before-ellipsis = %q, want %q", out, "hello world…")
		}

		// Secret crossing clip boundary is redacted to *** and NOT stripped by '*' removal.
		secretReply := "**Configured** token: `sk-ant-api03-AbCdEfGhIjKlMnOpQrStUvWxYz0123456789` " + strings.Repeat("详情说明", 60)
		redacted := chatAnswerExcerpt(secretReply, maxChatAnswerRunes)
		if strings.Contains(redacted, "AbCdEfGhIjKl") {
			t.Fatalf("secret leaked in clipped excerpt: %q", redacted)
		}
		if !strings.Contains(redacted, "***") {
			t.Fatalf("expected redaction mask *** preserved in excerpt: %q", redacted)
		}
		if len([]rune(redacted)) > maxChatAnswerRunes {
			t.Fatalf("redacted excerpt exceeded %d runes: %d", maxChatAnswerRunes, len([]rune(redacted)))
		}
	})

	t.Run("claude final answer preferred over intermediate chatter and ignores thinking/tools/sidechain", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "claude-answers.jsonl")
		var sb strings.Builder
		writeRec := func(v any) {
			sb.WriteString(claudeJSONL(t, v))
		}
		// Assistant text before first user turn must not panic or attach.
		writeRec(claudeRecord("assistant", "orphan preamble", "2026-12-06T10:00:00Z"))

		// Turn 1: intermediate commentary -> tool_use -> tool_result -> sidechain/compact/meta noise -> final Markdown answer.
		writeRec(map[string]any{
			"type": "user", "uuid": "u1", "timestamp": "2026-12-06T10:01:00Z",
			"message": map[string]any{"role": "user", "content": "Fix the SSH config"},
		})
		writeRec(map[string]any{
			"type": "assistant", "uuid": "a1-early", "timestamp": "2026-12-06T10:01:01Z",
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "SECRET_THINKING_STEP_1"},
					map[string]any{"type": "text", "text": "Let me inspect your SSH config first."},
					map[string]any{"type": "tool_use", "id": "tu-1", "name": "Read", "input": map[string]any{"file_path": "/etc/ssh/config"}},
				},
			},
		})
		writeRec(map[string]any{
			"type": "user", "uuid": "tr-1", "timestamp": "2026-12-06T10:01:02Z",
			"message": map[string]any{
				"role":    "user",
				"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tu-1", "content": "TOOL_OUTPUT_PAYLOAD"}},
			},
		})
		writeRec(map[string]any{
			"type": "assistant", "uuid": "a1-final", "timestamp": "2026-12-06T10:01:05Z",
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "SECRET_THINKING_FINAL"},
					map[string]any{"type": "text", "text": "### Done\n- Updated **SSH** via [`spc server open`](https://example.com) and returned `ok`."},
				},
			},
		})
		// Noise after final answer that must be ignored: sidechain, compact summary, isMeta, tool-only assistant, whitespace-only text.
		writeRec(map[string]any{
			"type": "assistant", "uuid": "a1-side", "isSidechain": true, "timestamp": "2026-12-06T10:01:06Z",
			"message": map[string]any{"role": "assistant", "content": "SIDECHAIN_NOISE"},
		})
		writeRec(map[string]any{
			"type": "assistant", "uuid": "a1-compact", "isCompactSummary": true, "timestamp": "2026-12-06T10:01:07Z",
			"message": map[string]any{"role": "assistant", "content": "COMPACT_NOISE"},
		})
		writeRec(map[string]any{
			"type": "assistant", "uuid": "a1-meta", "isMeta": true, "timestamp": "2026-12-06T10:01:08Z",
			"message": map[string]any{"role": "assistant", "content": "META_NOISE"},
		})
		writeRec(map[string]any{
			"type": "assistant", "uuid": "a1-blank", "timestamp": "2026-12-06T10:01:09Z",
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "text", "text": "  \n<!-- comment only -->\n "},
					map[string]any{"type": "tool_use", "id": "tu-2", "name": "Bash", "input": map[string]any{"command": "echo hi"}},
				},
			},
		})

		// Turn 2: earlier assistant text step followed only by tool_use/thinking (falls back to earlier text).
		writeRec(map[string]any{
			"type": "user", "uuid": "u2", "timestamp": "2026-12-06T10:02:00Z",
			"message": map[string]any{"role": "user", "content": "Investigate logs"},
		})
		writeRec(map[string]any{
			"type": "assistant", "uuid": "a2-step1", "timestamp": "2026-12-06T10:02:01Z",
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "text", "text": "Checking the **error logs** now."},
					map[string]any{"type": "tool_use", "id": "tu-3", "name": "Bash", "input": map[string]any{"command": "tail -n 20 app.log"}},
				},
			},
		})
		writeRec(map[string]any{
			"type": "assistant", "uuid": "a2-tools-only", "timestamp": "2026-12-06T10:02:02Z",
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "MORE_THINKING"},
					map[string]any{"type": "tool_use", "id": "tu-4", "name": "Read", "input": map[string]any{"file_path": "app.log"}},
				},
			},
		})

		// Turn 3 queued while Turn 2 is finishing: Turn 2's final answer lands after queued_command but before dequeued user u3.
		writeRec(map[string]any{
			"type": "user", "uuid": "u3-prev", "timestamp": "2026-12-06T10:03:00Z",
			"message": map[string]any{"role": "user", "content": "Implement feature A"},
		})
		writeRec(map[string]any{
			"type": "attachment", "uuid": "att-u4", "timestamp": "2026-12-06T10:03:01Z",
			"attachment": map[string]any{
				"type": "queued_command", "commandMode": "prompt",
				"origin": map[string]any{"kind": "human"}, "source_uuid": "u4", "prompt": "Also add tests",
			},
		})
		writeRec(map[string]any{
			"type": "assistant", "uuid": "a3-final", "timestamp": "2026-12-06T10:03:02Z",
			"message": map[string]any{"role": "assistant", "content": "Feature A is implemented."},
		})
		writeRec(map[string]any{
			"type": "user", "uuid": "u4", "timestamp": "2026-12-06T10:03:03Z",
			"message": map[string]any{"role": "user", "content": "Also add tests"},
		})
		writeRec(map[string]any{
			"type": "assistant", "uuid": "a4-final", "timestamp": "2026-12-06T10:03:04Z",
			"message": map[string]any{"role": "assistant", "content": "Tests added and passing."},
		})

		// Turn 5: user turn with ONLY thinking/tool calls (no assistant text) -> Answer omitted.
		writeRec(map[string]any{
			"type": "user", "uuid": "u5", "timestamp": "2026-12-06T10:04:00Z",
			"message": map[string]any{"role": "user", "content": "Run linter"},
		})
		writeRec(map[string]any{
			"type": "assistant", "uuid": "a5-tool", "timestamp": "2026-12-06T10:04:01Z",
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "SHOULD_NOT_APPEAR"},
					map[string]any{"type": "tool_use", "id": "tu-5", "name": "Bash", "input": map[string]any{"command": "golangci-lint run"}},
				},
			},
		})

		// Turn 6: brand-new user turn with no assistant reply yet -> Answer omitted.
		writeRec(map[string]any{
			"type": "user", "uuid": "u6", "timestamp": "2026-12-06T10:05:00Z",
			"message": map[string]any{"role": "user", "content": "Still waiting"},
		})

		writeFile(t, file, sb.String())
		turns, _, err := ReadChatUserTurns(ctx, "claude", file)
		if err != nil {
			t.Fatal(err)
		}
		if len(turns) != 6 {
			t.Fatalf("turns len = %d, want 6: %+v", len(turns), turns)
		}
		wantAnswers := []string{
			"Done Updated SSH via spc server open and returned ok.",
			"Checking the error logs now.",
			"Feature A is implemented.",
			"Tests added and passing.",
			"",
			"",
		}
		for i, want := range wantAnswers {
			if turns[i].Answer != want {
				t.Fatalf("turn %d (%s) answer = %q, want %q", i, turns[i].NativeID, turns[i].Answer, want)
			}
		}
		// Verify JSON omits "answer" when empty.
		rawJSON, err := json.Marshal(turns[5])
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(rawJSON), `"answer"`) {
			t.Fatalf("empty answer not omitted in JSON: %s", rawJSON)
		}
	})

	t.Run("codex final answer preferred and ignores reasoning/tools/developer", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "codex-answers.jsonl")
		var sb strings.Builder
		add := func(rec map[string]any) {
			b, _ := json.Marshal(rec)
			sb.Write(b)
			sb.WriteByte('\n')
		}
		add(map[string]any{
			"type": "response_item", "timestamp": "2026-12-06T11:00:00Z",
			"payload": map[string]any{
				"type": "message", "id": "cx-u1", "role": "user",
				"content": []any{map[string]any{"type": "input_text", "text": "Build release"}},
			},
		})
		add(map[string]any{
			"type": "response_item", "timestamp": "2026-12-06T11:00:01Z",
			"payload": map[string]any{
				"type": "message", "id": "cx-a1-mid", "role": "assistant",
				"content": []any{map[string]any{"type": "output_text", "text": "Running build first..."}},
			},
		})
		add(map[string]any{
			"type": "response_item", "timestamp": "2026-12-06T11:00:02Z",
			"payload": map[string]any{
				"type": "reasoning", "id": "cx-r1",
				"summary": []any{map[string]any{"type": "summary_text", "text": "REASONING_SECRET"}},
			},
		})
		add(map[string]any{
			"type": "response_item", "timestamp": "2026-12-06T11:00:03Z",
			"payload": map[string]any{
				"type": "function_call", "id": "cx-fc1", "call_id": "call-1", "name": "exec_command", "arguments": `{"cmd":"make build"}`,
			},
		})
		add(map[string]any{
			"type": "response_item", "timestamp": "2026-12-06T11:00:04Z",
			"payload": map[string]any{
				"type": "function_call_output", "id": "cx-fo1", "call_id": "call-1", "output": "TOOL_OUTPUT_SECRET",
			},
		})
		add(map[string]any{
			"type": "response_item", "timestamp": "2026-12-06T11:00:05Z",
			"payload": map[string]any{
				"type": "message", "id": "cx-a1-final", "role": "assistant",
				"content": []any{map[string]any{"type": "output_text", "text": "## Release Ready\n> Built [binary](dist/argo) with `make build`."}},
			},
		})
		add(map[string]any{
			"type": "response_item", "timestamp": "2026-12-06T11:00:06Z",
			"payload": map[string]any{
				"type": "message", "id": "cx-dev", "role": "developer",
				"content": []any{map[string]any{"type": "output_text", "text": "DEVELOPER_SYSTEM_NOISE"}},
			},
		})

		// Turn 2: early assistant text followed by reasoning/tool calls only.
		add(map[string]any{
			"type": "response_item", "timestamp": "2026-12-06T11:01:00Z",
			"payload": map[string]any{
				"type": "message", "id": "cx-u2", "role": "user",
				"content": []any{map[string]any{"type": "input_text", "text": "Check status"}},
			},
		})
		add(map[string]any{
			"type": "response_item", "timestamp": "2026-12-06T11:01:01Z",
			"payload": map[string]any{
				"type": "message", "id": "cx-a2-mid", "role": "assistant",
				"content": []any{map[string]any{"type": "output_text", "text": "Inspecting **git status** now."}},
			},
		})
		add(map[string]any{
			"type": "response_item", "timestamp": "2026-12-06T11:01:02Z",
			"payload": map[string]any{
				"type": "reasoning", "id": "cx-r2",
				"summary": []any{map[string]any{"type": "summary_text", "text": "SHOULD_NOT_OVERRIDE"}},
			},
		})

		// Turn 3: unanswered turn.
		add(map[string]any{
			"type": "response_item", "timestamp": "2026-12-06T11:02:00Z",
			"payload": map[string]any{
				"type": "message", "id": "cx-u3", "role": "user",
				"content": []any{map[string]any{"type": "input_text", "text": "Pending prompt"}},
			},
		})

		writeFile(t, file, sb.String())
		turns, _, err := ReadChatUserTurns(ctx, "codex", file)
		if err != nil {
			t.Fatal(err)
		}
		if len(turns) != 3 {
			t.Fatalf("codex turns len = %d, want 3: %+v", len(turns), turns)
		}
		if turns[0].Answer != "Release Ready Built binary with make build." {
			t.Fatalf("codex turn 0 answer = %q", turns[0].Answer)
		}
		if turns[1].Answer != "Inspecting git status now." {
			t.Fatalf("codex turn 1 answer = %q", turns[1].Answer)
		}
		if turns[2].Answer != "" {
			t.Fatalf("codex turn 2 answer = %q, want empty", turns[2].Answer)
		}
	})
}

func TestDecodeUserTurnClaudeTwoPassTextAndImageGate(t *testing.T) {
	t.Parallel()
	pngRaw := makeSessionsTestPNG(t, 2, 2, false)
	pngB64 := base64.StdEncoding.EncodeToString(pngRaw)
	svgB64 := base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="2" height="2"/>`))
	ctx := context.Background()

	t.Run("image plus harness text falls back to image-only turn", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "img-harness.jsonl")
		line := claudeJSONL(t, map[string]any{
			"type": "user", "uuid": "u-ih", "timestamp": "2026-12-01T10:00:00Z",
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngB64}},
					map[string]any{"type": "text", "text": "<system-reminder>harness only</system-reminder>"},
				},
			},
		})
		writeFile(t, file, line)
		turns, _, err := ReadChatUserTurns(ctx, "claude", file)
		if err != nil {
			t.Fatal(err)
		}
		if len(turns) != 1 || turns[0].ID != "u-ih:0" || turns[0].NativeID != "u-ih" || turns[0].Text != "[图片]" {
			t.Fatalf("turns = %+v, want [图片] with ID u-ih:0", turns)
		}
	})

	t.Run("le maxRecord image plus valid text preserves text block index and skips image inspection", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "img-text-small.jsonl")
		// Even with an invalid/non-base64 image source at index 0, a <=maxRecord
		// turn with valid text at index 1 must return immediately on pass 1 without
		// touching image blocks and keep primary ID u-it:1.
		line := claudeJSONL(t, map[string]any{
			"type": "user", "uuid": "u-it", "timestamp": "2026-12-01T10:01:00Z",
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": "not-base64"}},
					map[string]any{"type": "text", "text": "describe screenshot"},
				},
			},
		})
		if int64(len(line)) > maxRecord {
			t.Fatalf("expected line <= maxRecord, got %d", len(line))
		}
		writeFile(t, file, line)
		turns, _, err := ReadChatUserTurns(ctx, "claude", file)
		if err != nil {
			t.Fatal(err)
		}
		if len(turns) != 1 || turns[0].ID != "u-it:1" || turns[0].NativeID != "u-it" || turns[0].Text != "describe screenshot" {
			t.Fatalf("turns = %+v, want describe screenshot with ID u-it:1", turns)
		}
	})

	t.Run("gt maxRecord invalid image plus valid text is rejected, valid image plus valid text is admitted", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "img-text-large.jsonl")
		// Record 1: > maxRecord with ONLY an invalid (SVG) image + huge text -> MUST be rejected.
		badLarge := claudeJSONL(t, map[string]any{
			"type": "user", "uuid": "u-bad-big", "timestamp": "2026-12-01T10:02:00Z",
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": svgB64}},
					map[string]any{"type": "text", "text": "oversized text " + strings.Repeat("pad ", (maxRecord/4)+512)},
				},
			},
		})
		if int64(len(badLarge)) <= maxRecord {
			t.Fatalf("badLarge len %d <= maxRecord %d", len(badLarge), maxRecord)
		}

		// Record 2: > maxRecord with invalid image + valid PNG + huge text -> MUST be admitted
		// with text block ID u-ok-big:2.
		bigPNG := makeSessionsTestPNG(t, 1600, 1100, true)
		bigB64 := base64.StdEncoding.EncodeToString(bigPNG)
		if int64(len(bigB64)) <= maxRecord {
			t.Fatalf("bigB64 len %d <= maxRecord %d", len(bigB64), maxRecord)
		}
		goodLarge := claudeJSONL(t, map[string]any{
			"type": "user", "uuid": "u-ok-big", "timestamp": "2026-12-01T10:03:00Z",
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": svgB64}},
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": bigB64}},
					map[string]any{"type": "text", "text": "caption for large image"},
				},
			},
		})

		writeFile(t, file, badLarge+goodLarge)
		turns, _, err := ReadChatUserTurns(ctx, "claude", file)
		if err != nil {
			t.Fatal(err)
		}
		if len(turns) != 1 || turns[0].ID != "u-ok-big:2" || turns[0].NativeID != "u-ok-big" || turns[0].Text != "caption for large image" || turns[0].Offset != int64(len(badLarge)) {
			t.Fatalf("turns = %+v, want only u-ok-big:2 at offset %d", turns, len(badLarge))
		}
	})
}
