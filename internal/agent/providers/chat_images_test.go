package providers

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

func testPNGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func testJPEGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func testGIFBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	img := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func testWebPBytes(w, h int) []byte {
	b := make([]byte, 30)
	copy(b[0:4], "RIFF")
	binary.LittleEndian.PutUint32(b[4:8], 22)
	copy(b[8:16], "WEBPVP8X")
	binary.LittleEndian.PutUint32(b[16:20], 10)
	// 24-bit width-1 and height-1
	wm1, hm1 := w-1, h-1
	b[24], b[25], b[26] = byte(wm1), byte(wm1>>8), byte(wm1>>16)
	b[27], b[28], b[29] = byte(hm1), byte(hm1>>8), byte(hm1>>16)
	return b
}

func TestInspectRasterBase64Validation(t *testing.T) {
	pngRaw := testPNGBytes(t, 4, 3)
	jpgRaw := testJPEGBytes(t, 5, 6)
	gifRaw := testGIFBytes(t, 2, 7)
	webpRaw := testWebPBytes(8, 9)

	for _, tc := range []struct {
		name string
		raw  []byte
		mime string
		w, h int
	}{
		{"png", pngRaw, "image/png", 4, 3},
		{"jpeg", jpgRaw, "image/jpeg", 5, 6},
		{"gif", gifRaw, "image/gif", 2, 7},
		{"webp", webpRaw, "image/webp", 8, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enc := base64.StdEncoding.EncodeToString(tc.raw)
			kind, w, h, size, ok := inspectRasterBase64(enc)
			if !ok || kind != tc.mime || w != tc.w || h != tc.h || size != len(tc.raw) {
				t.Fatalf("inspectRasterBase64(%s) = (%q, %d, %d, %d, %v), want (%q, %d, %d, %d, true)",
					tc.name, kind, w, h, size, ok, tc.mime, tc.w, tc.h, len(tc.raw))
			}
			// Whitespace-wrapped base64 still validates.
			wrapped := enc[:4] + "\r\n" + enc[4:]
			if k2, w2, h2, s2, ok2 := inspectRasterBase64(wrapped); !ok2 || k2 != tc.mime || w2 != tc.w || h2 != tc.h || s2 != len(tc.raw) {
				t.Fatalf("wrapped inspectRasterBase64(%s) failed: %q %dx%d %d %v", tc.name, k2, w2, h2, s2, ok2)
			}
		})
	}

	// Reject SVG, HTML, invalid base64, corrupt header, pixel bomb (>32M pixels), empty.
	svgB64 := base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"></svg>`))
	htmlB64 := base64.StdEncoding.EncodeToString([]byte(`<html><body>hi</body></html>`))
	corruptPNG := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nnot-a-real-png"))
	// Craft a minimal PNG header with width=8000, height=5000 (40M pixels > 32M limit).
	bombPNG := append([]byte(nil), pngRaw...)
	binary.BigEndian.PutUint32(bombPNG[16:20], 8000)
	binary.BigEndian.PutUint32(bombPNG[20:24], 5000)
	bombB64 := base64.StdEncoding.EncodeToString(bombPNG)

	for name, bad := range map[string]string{
		"empty":         "",
		"not-base64":    "private-image-bytes",
		"svg":           svgB64,
		"html":          htmlB64,
		"corrupt-png":   corruptPNG,
		"pixel-bomb":    bombB64,
		"oversized-b64": strings.Repeat("A", base64.StdEncoding.EncodedLen(maxRetainedImageBytes)+4),
	} {
		if kind, _, _, _, ok := inspectRasterBase64(bad); ok {
			t.Fatalf("inspectRasterBase64(%s) unexpectedly accepted as %q", name, kind)
		}
	}
}

func TestChatRecordAndExtractImagesClaudeAndCodex(t *testing.T) {
	pngRaw := testPNGBytes(t, 3, 2)
	jpgRaw := testJPEGBytes(t, 4, 5)
	pngB64 := base64.StdEncoding.EncodeToString(pngRaw)
	jpgB64 := base64.StdEncoding.EncodeToString(jpgRaw)
	svgB64 := base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="4" height="4"/>`))

	t.Run("claude user image-only and mixed blocks", func(t *testing.T) {
		rec := map[string]any{
			"type": "user", "uuid": "u-img", "cwd": "/repo/app", "timestamp": "2026-11-30T01:00:00Z",
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": pngB64}},
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/svg+xml", "data": svgB64}},
					map[string]any{"type": "text", "text": "describe this"},
				},
			},
		}
		items := ChatRecord("claude", rec)
		if len(items) != 2 {
			t.Fatalf("items = %+v, want 2 (valid PNG + text, SVG dropped)", items)
		}
		if items[0].ID != "u-img:0" || items[0].Type != "message" || items[0].Role != "user" || items[0].Text != "" ||
			len(items[0].Images) != 1 || items[0].Images[0] != (ChatImage{Index: 0, Type: "image/png", Width: 3, Height: 2, Size: len(pngRaw)}) {
			t.Fatalf("image item = %+v", items[0])
		}
		if items[1].ID != "u-img:2" || items[1].Text != "describe this" || len(items[1].Images) != 0 {
			t.Fatalf("text item = %+v", items[1])
		}
		// Ensure text-only item JSON omits "images".
		rawText, _ := json.Marshal(items[1])
		if strings.Contains(string(rawText), `"images"`) {
			t.Fatalf("text-only item leaked images key: %s", rawText)
		}
		// Ensure image item JSON never embeds raw base64.
		rawImg, _ := json.Marshal(items[0])
		if strings.Contains(string(rawImg), pngB64) {
			t.Fatalf("image item embedded raw base64: %s", rawImg)
		}
		// ExtractChatImage returns exact bytes for u-img:0 index 0.
		mime, data, ok := ExtractChatImage("claude", rec, 128, "u-img:0", 0)
		if !ok || mime != "image/png" || !bytes.Equal(data, pngRaw) {
			t.Fatalf("ExtractChatImage = (%q, %d bytes, %v)", mime, len(data), ok)
		}
		if _, _, ok := ExtractChatImage("claude", rec, 128, "u-img:0", 1); ok {
			t.Fatal("out-of-range image index unexpectedly succeeded")
		}
	})

	t.Run("claude tool_result nested images", func(t *testing.T) {
		rec := map[string]any{
			"type": "user", "uuid": "tr-1", "timestamp": "2026-11-30T01:01:00Z",
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type": "tool_result", "tool_use_id": "call-read-1",
						"content": []any{
							map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": svgB64}},
							map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngB64}},
							map[string]any{"type": "text", "text": "read ok"},
							map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": jpgB64}},
						},
					},
				},
			},
		}
		items := ChatRecord("claude", rec)
		if len(items) != 1 || items[0].Type != "result" || items[0].Text != "read ok" || len(items[0].Images) != 2 {
			t.Fatalf("tool_result items = %+v", items)
		}
		if items[0].Images[0] != (ChatImage{Index: 0, Type: "image/png", Width: 3, Height: 2, Size: len(pngRaw)}) ||
			items[0].Images[1] != (ChatImage{Index: 1, Type: "image/jpeg", Width: 4, Height: 5, Size: len(jpgRaw)}) {
			t.Fatalf("tool_result images = %+v", items[0].Images)
		}
		m0, d0, ok0 := ExtractChatImage("claude", rec, 64, "tr-1:0", 0)
		m1, d1, ok1 := ExtractChatImage("claude", rec, 64, "tr-1:0", 1)
		if !ok0 || m0 != "image/png" || !bytes.Equal(d0, pngRaw) || !ok1 || m1 != "image/jpeg" || !bytes.Equal(d1, jpgRaw) {
			t.Fatalf("ExtractChatImage tool_result failed: (%q,%v) (%q,%v)", m0, ok0, m1, ok1)
		}
	})

	t.Run("codex message input_image and local_image with empty text and fallback id", func(t *testing.T) {
		rec := map[string]any{
			"type": "response_item", "timestamp": "2026-11-30T01:02:00Z",
			"payload": map[string]any{
				"type": "message", "role": "user", "cwd": "/repo/codex",
				"content": []any{
					map[string]any{"type": "local_image", "path": "/repo/codex/shot.png"},
					map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + pngB64},
					map[string]any{"type": "input_image", "image_url": map[string]any{"url": "data:image/jpeg;base64," + jpgB64}},
					map[string]any{"type": "input_image", "image_url": "data:image/svg+xml;base64," + svgB64},
				},
			},
		}
		items := ChatRecord("codex", rec)
		if len(items) != 1 || items[0].Text != "" || len(items[0].Images) != 3 {
			t.Fatalf("codex message items = %+v", items)
		}
		if items[0].Images[0] != (ChatImage{Index: 0, Path: "/repo/codex/shot.png"}) ||
			items[0].Images[1] != (ChatImage{Index: 1, Type: "image/png", Width: 3, Height: 2, Size: len(pngRaw)}) ||
			items[0].Images[2] != (ChatImage{Index: 2, Type: "image/jpeg", Width: 4, Height: 5, Size: len(jpgRaw)}) {
			t.Fatalf("codex images = %+v", items[0].Images)
		}
		// Fallback record:<offset>: ID when payload.id is empty.
		if _, _, ok := ExtractChatImage("codex", rec, 512, "record:512:", 0); ok {
			t.Fatal("local_image index 0 should not decode as embedded base64")
		}
		m1, d1, ok1 := ExtractChatImage("codex", rec, 512, "record:512:", 1)
		m2, d2, ok2 := ExtractChatImage("codex", rec, 512, "record:512:", 2)
		if !ok1 || m1 != "image/png" || !bytes.Equal(d1, pngRaw) || !ok2 || m2 != "image/jpeg" || !bytes.Equal(d2, jpgRaw) {
			t.Fatalf("ExtractChatImage codex fallback id failed: (%q,%v) (%q,%v)", m1, ok1, m2, ok2)
		}
	})

	t.Run("codex function_call_output structured object and array images", func(t *testing.T) {
		objRec := map[string]any{
			"type": "response_item",
			"payload": map[string]any{
				"type": "function_call_output", "id": "fco-1", "call_id": "call-1",
				"output": map[string]any{
					"isError": false,
					"content": []any{
						map[string]any{"type": "text", "text": "screenshot captured"},
						map[string]any{"type": "image", "data": "private-image-bytes"},
						map[string]any{"type": "image", "data": pngB64, "mimeType": "image/png"},
					},
				},
			},
		}
		items := ChatRecord("codex", objRec)
		if len(items) != 1 || items[0].Output != "screenshot captured" || len(items[0].Images) != 1 ||
			items[0].Images[0] != (ChatImage{Index: 0, Type: "image/png", Width: 3, Height: 2, Size: len(pngRaw)}) {
			t.Fatalf("codex object output = %+v", items)
		}
		m0, d0, ok0 := ExtractChatImage("codex", objRec, 0, "fco-1", 0)
		if !ok0 || m0 != "image/png" || !bytes.Equal(d0, pngRaw) {
			t.Fatalf("ExtractChatImage codex object output failed: %q %v", m0, ok0)
		}

		arrRec := map[string]any{
			"type": "response_item",
			"payload": map[string]any{
				"type": "custom_tool_call_output", "id": "ctco-1", "call_id": "call-2",
				"output": []any{
					map[string]any{"type": "input_image", "image_url": "data:image/jpeg;base64," + jpgB64},
				},
			},
		}
		items = ChatRecord("codex", arrRec)
		if len(items) != 1 || len(items[0].Images) != 1 || items[0].Images[0].Type != "image/jpeg" {
			t.Fatalf("codex array output = %+v", items)
		}
		m1, d1, ok1 := ExtractChatImage("codex", arrRec, 0, "ctco-1", 0)
		if !ok1 || m1 != "image/jpeg" || !bytes.Equal(d1, jpgRaw) {
			t.Fatalf("ExtractChatImage codex array output failed: %q %v", m1, ok1)
		}
	})
}

// testJPEGWithLargeEXIF inserts an APP1 EXIF segment >4 KiB immediately after
// JPEG SOI (\xff\xd8) so SOF0 sits past the 4 KiB fast-path stack prefix.
func testJPEGWithLargeEXIF(t *testing.T, w, h, exifBodyLen int) []byte {
	t.Helper()
	base := testJPEGBytes(t, w, h)
	if len(base) < 4 || base[0] != 0xff || base[1] != 0xd8 {
		t.Fatalf("unexpected JPEG header: %x", base[:min(4, len(base))])
	}
	segLen := exifBodyLen + 2 // length field includes its own 2 bytes
	var out bytes.Buffer
	out.Write(base[:2]) // SOI
	out.Write([]byte{0xff, 0xe1, byte(segLen >> 8), byte(segLen)})
	out.Write(bytes.Repeat([]byte("E"), exifBodyLen))
	out.Write(base[2:])
	return out.Bytes()
}

func testPNGChunk(chunkType string, payload []byte) []byte {
	var buf bytes.Buffer
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	buf.Write(hdr[:])
	buf.WriteString(chunkType)
	buf.Write(payload)
	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte(chunkType))
	_, _ = crc.Write(payload)
	binary.BigEndian.PutUint32(hdr[:], crc.Sum32())
	buf.Write(hdr[:])
	return buf.Bytes()
}

// testPalettedPNGWithLargeAncillary builds a valid colorType=3 paletted PNG
// with a >4 KiB tEXt chunk inserted before PLTE or between PLTE and IDAT so
// image/png.DecodeConfig must read past the 4 KiB fast-path stack prefix.
func testPalettedPNGWithLargeAncillary(t *testing.T, w, h, textLen int, afterPLTE bool) []byte {
	t.Helper()
	var base bytes.Buffer
	img := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.Black, color.White})
	if err := png.Encode(&base, img); err != nil {
		t.Fatal(err)
	}
	raw := base.Bytes()
	insertAt := 33 // 8-byte PNG signature + 25-byte IHDR chunk
	if afterPLTE {
		off := 8
		found := false
		for off+12 <= len(raw) {
			clen := int(binary.BigEndian.Uint32(raw[off : off+4]))
			ctype := string(raw[off+4 : off+8])
			next := off + 12 + clen
			if ctype == "PLTE" {
				insertAt = next
				found = true
				break
			}
			off = next
		}
		if !found {
			t.Fatal("paletted PNG fixture missing PLTE chunk")
		}
	}
	payload := append([]byte("Comment\x00"), bytes.Repeat([]byte("P"), textLen)...)
	chunk := testPNGChunk("tEXt", payload)
	var out bytes.Buffer
	out.Write(raw[:insertAt])
	out.Write(chunk)
	out.Write(raw[insertAt:])
	return out.Bytes()
}

func TestBase64ScanPrefixChunkPaddingEXIFAndCRLF(t *testing.T) {
	pngRaw := testPNGBytes(t, 6, 4)
	pngB64 := base64.StdEncoding.EncodeToString(pngRaw)

	t.Run("chunk boundary padding rejected identically by inspect and decode", func(t *testing.T) {
		// Construct a payload >1 MiB + 32 KiB where an '=' padding quantum sits
		// right at a 32 KiB chunk boundary followed by another valid quantum.
		// Previously inspectRasterBase64 decoded chunks independently and accepted
		// this while decodeRasterBase64 rejected it.
		bigRaw := append([]byte(nil), pngRaw...)
		// Pad raw bytes to (1<<20) + (24<<10) (mod 3 == 1 -> encoded length is
		// EncodedLen(1<<20) + 32<<10, ending with "==" right on the 32 KiB chunk boundary).
		targetRaw := (1 << 20) + (24 << 10)
		if len(bigRaw) < targetRaw {
			bigRaw = append(bigRaw, bytes.Repeat([]byte{0}, targetRaw-len(bigRaw))...)
		}
		chunkedBad := base64.StdEncoding.EncodeToString(bigRaw) + "AAAA"
		if !strings.HasSuffix(chunkedBad[:len(chunkedBad)-4], "==") {
			t.Fatal("fixture did not place == padding before trailing chunk")
		}
		if kind, _, _, _, ok := inspectRasterBase64(chunkedBad); ok {
			t.Fatalf("inspectRasterBase64 accepted mid-stream chunk-boundary '=' as %q", kind)
		}
		if kind, _, ok := decodeRasterBase64(chunkedBad); ok {
			t.Fatalf("decodeRasterBase64 accepted mid-stream chunk-boundary '=' as %q", kind)
		}

		// Also reject mid-stream '=' inside small payloads and invalid padding counts.
		for name, bad := range map[string]string{
			"mid-stream-eq": pngB64[:8] + "AA==" + pngB64[12:],
			"three-eq":      pngB64[:len(pngB64)-4] + "A===",
			"four-eq":       pngB64[:len(pngB64)-4] + "====",
			"eq-then-char":  pngB64[:len(pngB64)-4] + "AA=A",
			"space-char":    pngB64[:4] + " " + pngB64[4:],
			"tab-char":      pngB64[:4] + "\t" + pngB64[4:],
		} {
			if _, _, _, _, ok := inspectRasterBase64(bad); ok {
				t.Fatalf("inspectRasterBase64(%s) unexpectedly accepted", name)
			}
			if _, _, ok := decodeRasterBase64(bad); ok {
				t.Fatalf("decodeRasterBase64(%s) unexpectedly accepted", name)
			}
		}
	})

	t.Run("exact 20 MiB boundary rejects 20 MiB + 1 with same EncodedLen", func(t *testing.T) {
		// 20 MiB = 20,971,520 = 6,990,506*3 + 2 -> EncodedLen is 27,962,028 with 1 '='.
		// Same length 27,962,028 with 0 '=' decodes to 20,971,521 (> maxRetainedImageBytes).
		overByOne := strings.Repeat("A", maxImageBase64Len)
		if _, ok := scanStdBase64(overByOne); ok {
			t.Fatal("scanStdBase64 accepted 20 MiB + 1 decoded bytes")
		}
		exact := strings.Repeat("A", maxImageBase64Len-1) + "="
		if n, ok := scanStdBase64(exact); !ok || n != maxRetainedImageBytes {
			t.Fatalf("scanStdBase64(exact 20 MiB) = (%d, %v), want (%d, true)", n, ok, maxRetainedImageBytes)
		}
		if allocs := testing.AllocsPerRun(50, func() {
			_, _ = scanStdBase64(pngB64)
		}); allocs != 0 {
			t.Fatalf("scanStdBase64 allocated %.1f times, want 0", allocs)
		}
	})

	t.Run("JPEG with >4 KiB EXIF header", func(t *testing.T) {
		exifJPG := testJPEGWithLargeEXIF(t, 13, 17, 6<<10)
		b64 := base64.StdEncoding.EncodeToString(exifJPG)
		kind, w, h, size, ok := inspectRasterBase64(b64)
		if !ok || kind != "image/jpeg" || w != 13 || h != 17 || size != len(exifJPG) {
			t.Fatalf("inspectRasterBase64(EXIF JPEG) = (%q, %dx%d, %d, %v), want (image/jpeg, 13x17, %d, true)", kind, w, h, size, ok, len(exifJPG))
		}
		dk, dec, dok := decodeRasterBase64(b64)
		if !dok || dk != "image/jpeg" || !bytes.Equal(dec, exifJPG) {
			t.Fatalf("decodeRasterBase64(EXIF JPEG) = (%q, %d bytes, %v)", dk, len(dec), dok)
		}
	})

	t.Run("paletted PNG with >4 KiB pre-PLTE and pre-IDAT ancillary chunks", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			afterPLTE bool
		}{
			{"pre-PLTE", false},
			{"post-PLTE-pre-IDAT", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw := testPalettedPNGWithLargeAncillary(t, 11, 19, 6<<10, tc.afterPLTE)
				b64 := base64.StdEncoding.EncodeToString(raw)
				kind, w, h, size, ok := inspectRasterBase64(b64)
				if !ok || kind != "image/png" || w != 11 || h != 19 || size != len(raw) {
					t.Fatalf("inspectRasterBase64(%s) = (%q, %dx%d, %d, %v), want (image/png, 11x19, %d, true)",
						tc.name, kind, w, h, size, ok, len(raw))
				}
				dk, dec, dok := decodeRasterBase64(b64)
				if !dok || dk != "image/png" || !bytes.Equal(dec, raw) {
					t.Fatalf("decodeRasterBase64(%s) = (%q, %d bytes, %v)", tc.name, dk, len(dec), dok)
				}
				// Verify ChatRecord + ExtractChatImage round-trip end-to-end.
				rec := map[string]any{
					"type": "user", "uuid": "u-pal-" + tc.name, "timestamp": "2026-12-08T00:00:00Z",
					"message": map[string]any{
						"role": "user",
						"content": []any{
							map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": b64}},
						},
					},
				}
				items := ChatRecord("claude", rec)
				if len(items) != 1 || len(items[0].Images) != 1 || items[0].Images[0].Type != "image/png" ||
					items[0].Images[0].Width != 11 || items[0].Images[0].Height != 19 || items[0].Images[0].Size != len(raw) {
					t.Fatalf("ChatRecord(%s) = %+v", tc.name, items)
				}
				em, eb, eok := ExtractChatImage("claude", rec, 0, "u-pal-"+tc.name+":0", 0)
				if !eok || em != "image/png" || !bytes.Equal(eb, raw) {
					t.Fatalf("ExtractChatImage(%s) = (%q, %d bytes, %v)", tc.name, em, len(eb), eok)
				}
			})
		}

		// Large (>4 KiB) PNG whose IHDR already violates the 32M pixel limit
		// must still be rejected immediately without retrying.
		bomb := testPNGBytes(t, 4, 3)
		binary.BigEndian.PutUint32(bomb[16:20], 8000)
		binary.BigEndian.PutUint32(bomb[20:24], 5000)
		// Recompute IHDR CRC so image/png parses dimensions cleanly and hits HTTP 413.
		ihdrCRC := crc32.ChecksumIEEE(bomb[12:29])
		binary.BigEndian.PutUint32(bomb[29:33], ihdrCRC)
		bomb = append(bomb, bytes.Repeat([]byte{0}, 6<<10)...)
		bombB64 := base64.StdEncoding.EncodeToString(bomb)
		if kind, _, _, _, ok := inspectRasterBase64(bombB64); ok {
			t.Fatalf("inspectRasterBase64 accepted >4 KiB pixel-bomb PNG as %q", kind)
		}
		if kind, _, ok := decodeRasterBase64(bombB64); ok {
			t.Fatalf("decodeRasterBase64 accepted >4 KiB pixel-bomb PNG as %q", kind)
		}
	})

	t.Run("mid-quantum CR/LF including chunk boundary and padding", func(t *testing.T) {
		// Force a payload >32 KiB encoded AND ending with "==" padding so CR/LF
		// hits mid-quantum, across the 32 KiB decode chunk boundary, AND inside "==".
		raw := append([]byte(nil), pngRaw...)
		for len(raw) < (25<<10) || len(raw)%3 != 1 {
			raw = append(raw, 0)
		}
		plain := base64.StdEncoding.EncodeToString(raw)
		if !strings.HasSuffix(plain, "==") {
			t.Fatalf("expected == padding, got tail %q", plain[len(plain)-4:])
		}
		// Inject CR/LF mid-first-quantum (offsets 1,2,3), right at byte 32767
		// straddling the 32 KiB chunk boundary, and between the two '=' padding bytes.
		var sb strings.Builder
		sb.WriteString(plain[:1])
		sb.WriteString("\r")
		sb.WriteString(plain[1:2])
		sb.WriteString("\n")
		sb.WriteString(plain[2:3])
		sb.WriteString("\r\n")
		sb.WriteString(plain[3:32767])
		sb.WriteString("\r\n")
		sb.WriteString(plain[32767 : len(plain)-1])
		sb.WriteString("\r\n=\r\n")
		wrapped := sb.String()

		kind, w, h, size, ok := inspectRasterBase64(wrapped)
		if !ok || kind != "image/png" || w != 6 || h != 4 || size != len(raw) {
			t.Fatalf("inspectRasterBase64(mid-quantum CRLF) = (%q, %dx%d, %d, %v)", kind, w, h, size, ok)
		}
		dk, dec, dok := decodeRasterBase64(wrapped)
		if !dok || dk != "image/png" || !bytes.Equal(dec, raw) {
			t.Fatalf("decodeRasterBase64(mid-quantum CRLF) = (%q, %d bytes, %v), want %d exact bytes", dk, len(dec), dok, len(raw))
		}
	})
}

func TestExtractChatImageMixedIndicesAndCodexHarnessFilter(t *testing.T) {
	pngRaw := testPNGBytes(t, 3, 2)
	jpgRaw := testJPEGBytes(t, 4, 5)
	gifRaw := testGIFBytes(t, 2, 3)
	pngB64 := base64.StdEncoding.EncodeToString(pngRaw)
	jpgB64 := base64.StdEncoding.EncodeToString(jpgRaw)
	gifB64 := base64.StdEncoding.EncodeToString(gifRaw)
	svgB64 := base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="4" height="4"/>`))
	badB64 := "not-valid-base64!!!"

	t.Run("claude tool_result mixed invalid and valid images", func(t *testing.T) {
		rec := map[string]any{
			"type": "user", "uuid": "u-mix", "timestamp": "2026-12-01T00:00:00Z",
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngB64}},
					map[string]any{
						"type": "tool_result", "tool_use_id": "call-1",
						"content": []any{
							map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": badB64}},
							map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngB64}},
							map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": svgB64}},
							map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": jpgB64}},
							map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": gifB64}},
						},
					},
				},
			},
		}
		// Match item u-mix:1 (tool_result) skipping u-mix:0; indices 0=png, 1=jpg, 2=gif.
		for idx, want := range []struct {
			mime string
			raw  []byte
		}{
			{"image/png", pngRaw},
			{"image/jpeg", jpgRaw},
			{"image/gif", gifRaw},
		} {
			m, d, ok := ExtractChatImage("claude", rec, 100, "u-mix:1", idx)
			if !ok || m != want.mime || !bytes.Equal(d, want.raw) {
				t.Fatalf("tool_result idx %d = (%q, %d bytes, %v), want %q", idx, m, len(d), ok, want.mime)
			}
		}
		if _, _, ok := ExtractChatImage("claude", rec, 100, "u-mix:1", 3); ok {
			t.Fatal("out-of-range tool_result idx 3 succeeded")
		}
	})

	t.Run("claude queued_command attachment image extraction", func(t *testing.T) {
		rec := map[string]any{
			"type": "attachment", "uuid": "att-1",
			"attachment": map[string]any{
				"type": "queued_command", "commandMode": "prompt",
				"origin": map[string]any{"kind": "human"}, "source_uuid": "src-1",
				"prompt": []any{
					map[string]any{"type": "text", "text": "hello"},
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": jpgB64}},
				},
			},
		}
		m, d, ok := ExtractChatImage("claude", rec, 0, "src-1:1", 0)
		if !ok || m != "image/jpeg" || !bytes.Equal(d, jpgRaw) {
			t.Fatalf("queued_command image = (%q, %d bytes, %v)", m, len(d), ok)
		}
		if _, _, ok := ExtractChatImage("claude", rec, 0, "src-1:1", 1); ok {
			t.Fatal("queued_command index 1 succeeded")
		}
	})

	t.Run("codex mixed invalid, local_image, valid indexing", func(t *testing.T) {
		rec := map[string]any{
			"type": "response_item",
			"payload": map[string]any{
				"type": "message", "id": "cx-mix", "role": "user",
				"content": []any{
					map[string]any{"type": "local_image", "path": "bad\x00path"}, // invalid -> skipped
					map[string]any{"type": "local_image", "path": "/repo/a.png"}, // idx 0
					map[string]any{"type": "input_image", "image_url": "data:image/svg+xml;base64," + svgB64}, // invalid -> skipped
					map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + pngB64},    // idx 1
					map[string]any{"type": "local_image", "path": "/repo/b.png"},                              // idx 2
					map[string]any{"type": "input_image", "image_url": "data:image/jpeg;base64," + jpgB64},   // idx 3
				},
			},
		}
		items := ChatRecord("codex", rec)
		if len(items) != 1 || len(items[0].Images) != 4 {
			t.Fatalf("codex mixed ChatRecord = %+v", items)
		}
		if _, _, ok := ExtractChatImage("codex", rec, 0, "cx-mix", 0); ok {
			t.Fatal("local_image idx 0 decoded as embedded image")
		}
		if m, d, ok := ExtractChatImage("codex", rec, 0, "cx-mix", 1); !ok || m != "image/png" || !bytes.Equal(d, pngRaw) {
			t.Fatalf("codex idx 1 = (%q, %d bytes, %v)", m, len(d), ok)
		}
		if _, _, ok := ExtractChatImage("codex", rec, 0, "cx-mix", 2); ok {
			t.Fatal("local_image idx 2 decoded as embedded image")
		}
		if m, d, ok := ExtractChatImage("codex", rec, 0, "cx-mix", 3); !ok || m != "image/jpeg" || !bytes.Equal(d, jpgRaw) {
			t.Fatalf("codex idx 3 = (%q, %d bytes, %v)", m, len(d), ok)
		}
	})

	t.Run("codex harness-filtered user message blocks ExtractChatImage", func(t *testing.T) {
		for name, text := range map[string]string{
			"system-reminder": "<system-reminder>injected context</system-reminder>",
			"agents-md":       "# AGENTS.md instructions for /repo",
		} {
			rec := map[string]any{
				"type": "response_item",
				"payload": map[string]any{
					"type": "message", "id": "cx-harness", "role": "user",
					"content": []any{
						map[string]any{"type": "input_text", "text": text},
						map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + pngB64},
					},
				},
			}
			if items := ChatRecord("codex", rec); len(items) != 0 {
				t.Fatalf("%s: ChatRecord unexpectedly emitted %+v", name, items)
			}
			if _, _, ok := ExtractChatImage("codex", rec, 0, "cx-harness", 0); ok {
				t.Fatalf("%s: ExtractChatImage unexpectedly decoded harness-filtered message image", name)
			}
		}
	})
}
