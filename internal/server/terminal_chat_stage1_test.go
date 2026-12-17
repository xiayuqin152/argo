package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/artifact"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/sessions"
)

func serverTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func serverTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestTerminalChatImageModeAEmbedded(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	transcript := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)

	pngRaw := serverTestPNG(t, 4, 3)
	jpgRaw := serverTestJPEG(t, 5, 2)
	pngB64 := base64.StdEncoding.EncodeToString(pngRaw)
	jpgB64 := base64.StdEncoding.EncodeToString(jpgRaw)
	svgB64 := base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="4" height="4"/>`))

	var sb strings.Builder
	offUser := int64(sb.Len())
	uLine, _ := json.Marshal(map[string]any{
		"type": "user", "uuid": "u-emb", "cwd": root, "timestamp": "2026-11-30T10:00:00Z",
		"message": map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": pngB64}},
				map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/svg+xml", "data": svgB64}},
				map[string]any{"type": "text", "text": "check screenshot"},
			},
		},
	})
	sb.Write(uLine)
	sb.WriteByte('\n')

	offToolRes := int64(sb.Len())
	trLine, _ := json.Marshal(map[string]any{
		"type": "user", "uuid": "tr-emb", "cwd": root, "timestamp": "2026-11-30T10:00:05Z",
		"message": map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{
					"type": "tool_result", "tool_use_id": "call-1",
					"content": []any{
						map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngB64}},
						map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": jpgB64}},
					},
				},
			},
		},
	})
	sb.Write(trLine)
	sb.WriteByte('\n')
	write(t, transcript, sb.String())

	base := "/api/terminals/" + term.ID + "/chat/image"

	// Auth required.
	if w := e.do(http.MethodGet, fmt.Sprintf("%s?session=%s&offset=%d&item=u-emb:0&index=0", base, m.RootSessionID, offUser), nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", w.Code)
	}

	// Serve user image block (index 0) and verify strict headers + ETag 304.
	uURL := fmt.Sprintf("%s?session=%s&offset=%d&item=%s&index=0", base, url.QueryEscape(m.RootSessionID), offUser, url.QueryEscape("u-emb:0"))
	w := e.do(http.MethodGet, uURL, nil, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("Mode A user image status = %d %s", w.Code, w.Body)
	}
	if !bytes.Equal(w.Body.Bytes(), pngRaw) {
		t.Fatalf("Mode A PNG body mismatch (%d vs %d bytes)", w.Body.Len(), len(pngRaw))
	}
	if got := w.Header().Get("Content-Type"); got != "image/png" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q", got)
	}
	if got := w.Header().Get("Content-Disposition"); got != "inline" {
		t.Fatalf("Content-Disposition = %q", got)
	}
	if got := w.Header().Get("Content-Security-Policy"); got != "sandbox; default-src 'none'" {
		t.Fatalf("CSP = %q", got)
	}
	if got := w.Header().Get("Cache-Control"); got != "private, max-age=31536000, immutable" {
		t.Fatalf("Cache-Control = %q", got)
	}
	etag := w.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag on Mode A response")
	}
	// If-None-Match -> 304 Not Modified without decoding the image again.
	hitsBefore, putsBefore := chatImages.hits.Load(), chatImages.puts.Load()
	rec304 := e.do(http.MethodGet, uURL, nil, bearer, func(r *http.Request) {
		r.Header.Set("If-None-Match", etag)
	})
	if rec304.Code != http.StatusNotModified || rec304.Body.Len() != 0 ||
		chatImages.hits.Load() != hitsBefore+1 || chatImages.puts.Load() != putsBefore {
		t.Fatalf("expected cached 304 without decoding again: code=%d len=%d hits=%d->%d puts=%d->%d",
			rec304.Code, rec304.Body.Len(), hitsBefore, chatImages.hits.Load(), putsBefore, chatImages.puts.Load())
	}
	conflict := e.do(http.MethodGet, uURL, nil, bearer, func(r *http.Request) {
		r.Header.Set("If-Match", `"stale"`)
		r.Header.Set("If-None-Match", "W/"+etag)
	})
	if conflict.Code != http.StatusPreconditionFailed {
		t.Fatalf("If-Match must take precedence: %d", conflict.Code)
	}
	// Validators are bound to an exact block and file version, including
	// an immediate same-inode edit with the original mtime restored.
	conditional := func(r *http.Request) { r.Header.Set("If-None-Match", etag) }
	if wrong := e.do(http.MethodGet, strings.Replace(uURL, "index=0", "index=1", 1), nil, bearer, conditional); wrong.Code != http.StatusNotFound {
		t.Fatalf("validator matched a different image: %d", wrong.Code)
	}
	other := serverTestPNG(t, 3, 4)
	otherB64 := base64.StdEncoding.EncodeToString(other)
	if len(otherB64) != len(pngB64) {
		t.Fatal("same-size replacement fixture changed")
	}
	info, err := os.Stat(transcript)
	if err != nil {
		t.Fatal(err)
	}
	write(t, transcript, strings.Replace(sb.String(), pngB64, otherB64, 1))
	if err := os.Chtimes(transcript, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if changed := e.do(http.MethodGet, uURL, nil, bearer, conditional); changed.Code != http.StatusOK || !bytes.Equal(changed.Body.Bytes(), other) {
		t.Fatalf("stale image after edit: %d", changed.Code)
	}

	// Serve tool_result image index 1 (JPEG).
	trURL := fmt.Sprintf("%s?session=%s&offset=%d&item=%s&index=1", base, url.QueryEscape(m.RootSessionID), offToolRes, url.QueryEscape("tr-emb:0"))
	w = e.do(http.MethodGet, trURL, nil, bearer)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/jpeg" || !bytes.Equal(w.Body.Bytes(), jpgRaw) {
		t.Fatalf("Mode A tool_result JPEG failed: code=%d type=%q len=%d", w.Code, w.Header().Get("Content-Type"), w.Body.Len())
	}

	// SVG block (u-emb:1) was never projected -> 404.
	if w := e.do(http.MethodGet, fmt.Sprintf("%s?session=%s&offset=%d&item=%s&index=0", base, m.RootSessionID, offUser, url.QueryEscape("u-emb:1")), nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("SVG block status = %d, want 404", w.Code)
	}
	// Session mismatch -> 409 session_changed.
	w = e.do(http.MethodGet, fmt.Sprintf("%s?session=stale&offset=%d&item=u-emb:0&index=0", base, offUser), nil, bearer)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"session_changed"`) {
		t.Fatalf("session mismatch = %d %s", w.Code, w.Body)
	}
	// Bad cursor (mid-line or EOF) -> 409 bad_cursor.
	for _, badOff := range []int64{offUser + 1, int64(sb.Len())} {
		w = e.do(http.MethodGet, fmt.Sprintf("%s?session=%s&offset=%d&item=u-emb:0&index=0", base, m.RootSessionID, badOff), nil, bearer)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"bad_cursor"`) {
			t.Fatalf("bad cursor %d = %d %s", badOff, w.Code, w.Body)
		}
	}
	// Invalid query params -> 400.
	for _, badQ := range []string{
		"?item=u-emb:0&index=0",
		"?offset=-1&item=u-emb:0&index=0",
		fmt.Sprintf("?offset=%d", offUser),
		fmt.Sprintf("?offset=%d&item=u-emb:0", offUser),
		fmt.Sprintf("?offset=%d&item=u-emb:0&index=0&path=/tmp/a.png", offUser),
	} {
		if w := e.do(http.MethodGet, base+badQ, nil, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("bad query %s status = %d %s, want 400", badQ, w.Code, w.Body)
		}
	}
}

func TestTerminalChatImageModeBReferencedFilesAndSecurity(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	transcript := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)

	pngRaw := serverTestPNG(t, 3, 4)
	svgRaw := []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><rect width="10" height="10"/></svg>`)

	// 1. Uploaded image under <state>/uploads (NOT in PTY output -> /api/image rejects with 403, /chat/image serves 200!).
	uploadsDir, err := paths.UploadsDir()
	if err != nil {
		t.Fatal(err)
	}
	upDir := filepath.Join(uploadsDir, "2026-11-30", "abcdef01")
	if err := os.MkdirAll(upDir, 0700); err != nil {
		t.Fatal(err)
	}
	uploadedPNG := filepath.Join(upDir, "paste-1.png")
	if err := os.WriteFile(uploadedPNG, pngRaw, 0600); err != nil {
		t.Fatal(err)
	}
	unreferencedUpload := filepath.Join(upDir, "unreferenced.png")
	if err := os.WriteFile(unreferencedUpload, pngRaw, 0600); err != nil {
		t.Fatal(err)
	}
	// Hardlinked upload file (Nlink == 2) must STILL be rejected with 403.
	hardlinkSrc := filepath.Join(upDir, "hard-src.png")
	hardlinkUpload := filepath.Join(upDir, "hard-ref.png")
	if err := os.WriteFile(hardlinkSrc, pngRaw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(hardlinkSrc, hardlinkUpload); err != nil {
		t.Fatal(err)
	}
	// Symlink inside uploads pointing to another upload must be rejected with 403.
	symlinkUpload := filepath.Join(upDir, "sym-ref.png")
	if err := os.Symlink(unreferencedUpload, symlinkUpload); err != nil {
		t.Fatal(err)
	}

	// 2. Workspace images (relative Markdown SVG + Read tool PNG + unreferenced PNG + non-image text file).
	wsRelPNG := filepath.Join(root, "docs", "chart.png")
	wsSVG := filepath.Join(root, "docs", "diagram.svg")
	wsReadPNG := filepath.Join(root, "assets", "read-target.png")
	wsUnrefPNG := filepath.Join(root, "assets", "secret.png")
	wsTxt := filepath.Join(root, "notes.txt")
	for _, p := range []string{wsRelPNG, wsSVG, wsReadPNG, wsUnrefPNG, wsTxt} {
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(wsRelPNG, pngRaw, 0644)
	_ = os.WriteFile(wsSVG, svgRaw, 0644)
	_ = os.WriteFile(wsReadPNG, pngRaw, 0644)
	_ = os.WriteFile(wsUnrefPNG, pngRaw, 0644)
	_ = os.WriteFile(wsTxt, []byte("plain text not an image"), 0644)

	// 3. Outside-scope image (genuinely outside workspace, /tmp, $XDG_RUNTIME_DIR, and uploads).
	var outsidePNG string
	if outsideDir, oerr := os.MkdirTemp("/dev/shm", "argo-outside-"); oerr == nil {
		t.Cleanup(func() { _ = os.RemoveAll(outsideDir) })
		t.Setenv("XDG_RUNTIME_DIR", "")
		outsidePNG = filepath.Join(outsideDir, "outside.png")
		_ = os.WriteFile(outsidePNG, pngRaw, 0600)
	}

	var sb strings.Builder
	addRec := func(rec map[string]any) int64 {
		off := int64(sb.Len())
		b, _ := json.Marshal(rec)
		sb.Write(b)
		sb.WriteByte('\n')
		return off
	}

	// Record 0: Claude user message referencing uploaded PNG, <attached_images>, hardlink, symlink, outside file, and notes.txt.
	off0 := addRec(map[string]any{
		"type": "user", "uuid": "u-ref", "cwd": root, "timestamp": "2026-11-30T10:00:00Z",
		"message": map[string]any{
			"role": "user",
			"content": strings.Join([]string{
				"请用 Read查看图片：@" + uploadedPNG,
				"<attached_images>",
				"path:" + hardlinkUpload,
				symlinkUpload,
				outsidePNG,
				"</attached_images>",
				"文件引用：@" + wsTxt,
			}, "\n"),
		},
	})
	// Record 1: Assistant Markdown referencing relative PNG and SVG resolved against record cwd.
	off1 := addRec(map[string]any{
		"type": "assistant", "uuid": "a-md", "cwd": root, "timestamp": "2026-11-30T10:00:05Z",
		"message": map[string]any{
			"role":    "assistant",
			"content": []any{map[string]any{"type": "text", "text": "See ![chart](docs/chart.png) and ![diag](docs/diagram.svg)"}},
		},
	})
	// Record 2: Assistant Read tool call referencing assets/read-target.png.
	off2 := addRec(map[string]any{
		"type": "assistant", "uuid": "a-read", "cwd": root, "timestamp": "2026-11-30T10:00:10Z",
		"message": map[string]any{
			"role": "assistant",
			"content": []any{
				map[string]any{"type": "tool_use", "id": "call-r", "name": "Read", "input": map[string]any{"file_path": "assets/read-target.png"}},
			},
		},
	})
	write(t, transcript, sb.String())

	imgURL := func(off int64, p string) string {
		return fmt.Sprintf("/api/terminals/%s/chat/image?session=%s&offset=%d&path=%s",
			term.ID, url.QueryEscape(m.RootSessionID), off, url.QueryEscape(p))
	}

	// Verify referenced upload serves 200 through /chat/image...
	w := e.do(http.MethodGet, imgURL(off0, uploadedPNG), nil, bearer)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/png" || !bytes.Equal(w.Body.Bytes(), pngRaw) {
		t.Fatalf("Mode B uploaded PNG failed: code=%d type=%q body=%q", w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
	// ...while legacy /api/image scope STILL rejects the same upload without PTY output (TestUploadsDirectoryGrant invariant)!
	wsObj, err := e.s.WS.Get(ws)
	if err != nil {
		t.Fatal(err)
	}
	termInfo, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatal(err)
	}
	legacyScope, err := artifact.NewScope(wsObj, &termInfo, func(string) (bool, error) { return false, nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := artifact.Read(uploadedPNG, legacyScope, true); err != artifact.ErrForbidden {
		t.Fatalf("legacy artifact.Read unexpectedly allowed upload without recent PTY output: %v", err)
	}

	// Relative Markdown PNG and SVG resolved via record cwd.
	w = e.do(http.MethodGet, imgURL(off1, wsRelPNG), nil, bearer)
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), pngRaw) {
		t.Fatalf("Mode B relative Markdown PNG = %d %s", w.Code, w.Body)
	}
	w = e.do(http.MethodGet, imgURL(off1, wsSVG), nil, bearer)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/svg+xml" || w.Header().Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
		t.Fatalf("Mode B SVG = %d type=%q csp=%q", w.Code, w.Header().Get("Content-Type"), w.Header().Get("Content-Security-Policy"))
	}

	// Read tool input path resolved via record cwd.
	w = e.do(http.MethodGet, imgURL(off2, wsReadPNG), nil, bearer)
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), pngRaw) {
		t.Fatalf("Mode B Read tool PNG = %d %s", w.Code, w.Body)
	}

	// Referenced non-image file -> 415 Unsupported Media Type.
	if w := e.do(http.MethodGet, imgURL(off0, wsTxt), nil, bearer); w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-image file status = %d %s, want 415", w.Code, w.Body)
	}

	// Security rejections -> MUST all be 403 Forbidden:
	secCases := map[string]string{
		"unreferenced-workspace": imgURL(off0, wsUnrefPNG),
		"unreferenced-upload":    imgURL(off0, unreferencedUpload),
		"cross-record-path":      imgURL(off0, wsRelPNG), // wsRelPNG is on off1, NOT off0!
		"hardlinked-upload":      imgURL(off0, hardlinkUpload),
		"symlinked-upload":       imgURL(off0, symlinkUpload),
	}
	if outsidePNG != "" {
		secCases["outside-scope"] = imgURL(off0, outsidePNG)
	}
	for name, reqURL := range secCases {
		if w := e.do(http.MethodGet, reqURL, nil, bearer); w.Code != http.StatusForbidden {
			t.Fatalf("security case %s status = %d %s, want 403", name, w.Code, w.Body)
		}
	}
}

func TestTerminalUserTurnsEndpointAndAutoMarkAndETag(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	transcript := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)

	// Plain shell -> 200 { waiting, userTurns: [] }.
	var shell terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root, "command": []string{"/bin/sh", "-c", "sleep 60"}}, &shell)
	var waitingResp struct {
		Waiting   string                  `json:"waiting"`
		UserTurns []sessions.ChatUserTurn `json:"userTurns"`
	}
	e.api(http.MethodGet, "/api/terminals/"+shell.ID+"/user-turns", nil, &waitingResp)
	if waitingResp.Waiting == "" || waitingResp.UserTurns == nil || len(waitingResp.UserTurns) != 0 {
		t.Fatalf("plain shell user-turns = %+v", waitingResp)
	}

	// Brand-new managed session without transcript file -> 200 { waiting, userTurns: [] }.
	waitingResp = struct {
		Waiting   string                  `json:"waiting"`
		UserTurns []sessions.ChatUserTurn `json:"userTurns"`
	}{}
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/user-turns", nil, &waitingResp)
	if waitingResp.Waiting == "" || waitingResp.UserTurns == nil || len(waitingResp.UserTurns) != 0 {
		t.Fatalf("missing file user-turns = %+v", waitingResp)
	}

	pngB64 := base64.StdEncoding.EncodeToString(serverTestPNG(t, 2, 2))
	longText := strings.Repeat("详细问题描述", 40) // 240 runes (>160)
	autoAt := time.Date(2026, 11, 30, 12, 0, 10, 0, time.UTC)
	if err := store.AppendAutoInput(m.ID, model.AutoInput{
		At:     autoAt,
		Text:   "继续",
		Reason: model.AutoErrorResume,
		Error:  "upstream 503",
	}); err != nil {
		t.Fatal(err)
	}

	var sb strings.Builder
	addLine := func(v any) int64 {
		off := int64(sb.Len())
		b, _ := json.Marshal(v)
		sb.Write(b)
		sb.WriteByte('\n')
		return off
	}
	off0 := addLine(map[string]any{
		"type": "user", "uuid": "u1", "timestamp": "2026-11-30T12:00:00Z",
		"message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngB64}},
			map[string]any{"type": "text", "text": longText},
		}},
	})
	// Intermediate assistant chatter + tool_use followed by final Markdown answer for u1.
	addLine(map[string]any{
		"type": "assistant", "uuid": "a1-mid", "timestamp": "2026-11-30T12:00:01Z",
		"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "thinking", "thinking": "INTERNAL_THOUGHT_DO_NOT_LEAK"},
			map[string]any{"type": "text", "text": "Let me inspect the repo first."},
			map[string]any{"type": "tool_use", "id": "tu-1", "name": "Read", "input": map[string]any{"file_path": "main.go"}},
		}},
	})
	addLine(map[string]any{
		"type": "user", "uuid": "tr-1", "timestamp": "2026-11-30T12:00:02Z",
		"message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "tu-1", "content": "TOOL_RESULT_DO_NOT_LEAK"},
		}},
	})
	addLine(map[string]any{
		"type": "assistant", "uuid": "a1-final", "timestamp": "2026-11-30T12:00:03Z",
		"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "thinking", "thinking": "FINAL_THOUGHT_DO_NOT_LEAK"},
			map[string]any{"type": "text", "text": "<!-- note -->\n## 修复完成\n> 已更新 [`chat_navigation.go`](internal/sessions/chat_navigation.go) 中的 **NavRail** 摘要。\n- 跳过 `thinking` 与工具输出\n```go\nok := true\n```"},
		}},
	})
	off1 := addLine(map[string]any{
		"type": "user", "uuid": "u2", "timestamp": "2026-11-30T12:00:05Z",
		"message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "image", "source": map[string]any{"type": "base64", "data": pngB64}},
		}},
	})
	// u2 has NO assistant reply yet -> "answer" must be omitted in JSON.
	off2 := addLine(map[string]any{
		"type": "user", "uuid": "u3", "timestamp": "2026-11-30T12:00:11Z",
		"message": map[string]any{"role": "user", "content": "继续"},
	})
	addLine(map[string]any{
		"type": "assistant", "uuid": "a3-final", "timestamp": "2026-11-30T12:00:12Z",
		"message": map[string]any{"role": "assistant", "content": "已自动恢复并完成 *全部* 测试。"},
	})
	write(t, transcript, sb.String())

	urlStr := "/api/terminals/" + term.ID + "/user-turns?session=" + url.QueryEscape(m.RootSessionID)
	w := e.do(http.MethodGet, urlStr, nil, bearer)
	if w.Code != http.StatusOK {
		t.Fatalf("user-turns status = %d %s", w.Code, w.Body)
	}
	// Never leak e.home or raw transcript path!
	if strings.Contains(w.Body.String(), e.home) || strings.Contains(w.Body.String(), transcript) {
		t.Fatalf("user-turns leaked local path: %s", w.Body)
	}
	var resp struct {
		Identity  terminalAgentIdentity   `json:"identity"`
		Source    string                  `json:"source"`
		Size      int64                   `json:"size"`
		UserTurns []sessions.ChatUserTurn `json:"userTurns"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Identity.Session != m.RootSessionID || resp.Source == "" || resp.Size != int64(sb.Len()) || len(resp.UserTurns) != 3 {
		t.Fatalf("unexpected user-turns response: %+v", resp)
	}
	wantAns0 := "修复完成 已更新 chat_navigation.go 中的 NavRail 摘要。 跳过 thinking 与工具输出 ok := true"
	if resp.UserTurns[0].ID != "u1:1" || resp.UserTurns[0].NativeID != "u1" || resp.UserTurns[0].Offset != off0 || resp.UserTurns[0].Text != longText || resp.UserTurns[0].Answer != wantAns0 {
		t.Fatalf("turn 0 = %+v, want answer %q", resp.UserTurns[0], wantAns0)
	}
	if resp.UserTurns[1].ID != "u2:0" || resp.UserTurns[1].NativeID != "u2" || resp.UserTurns[1].Offset != off1 || resp.UserTurns[1].Text != "[图片]" || resp.UserTurns[1].Answer != "" {
		t.Fatalf("turn 1 = %+v", resp.UserTurns[1])
	}
	if resp.UserTurns[2].ID != "u3" || resp.UserTurns[2].Offset != off2 || resp.UserTurns[2].By != "argo" || resp.UserTurns[2].Reason != model.AutoErrorResume || resp.UserTurns[2].Error != "upstream 503" || resp.UserTurns[2].Answer != "已自动恢复并完成 全部 测试。" {
		t.Fatalf("turn 2 auto-mark = %+v", resp.UserTurns[2])
	}
	// Verify raw JSON omits "answer" on unanswered turn 1 (omitempty).
	var rawResp struct {
		UserTurns []map[string]any `json:"userTurns"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rawResp); err != nil {
		t.Fatal(err)
	}
	if _, present := rawResp.UserTurns[1]["answer"]; present {
		t.Fatalf("unanswered turn 1 unexpectedly serialized answer key: %+v", rawResp.UserTurns[1])
	}

	// ETag / If-None-Match -> 304 Not Modified.
	etag := w.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag header on /user-turns")
	}
	rec304 := e.do(http.MethodGet, urlStr, nil, bearer, func(r *http.Request) {
		r.Header.Set("If-None-Match", etag)
	})
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("user-turns If-None-Match status = %d, want 304", rec304.Code)
	}

	// Session mismatch -> 409 session_changed.
	wBad := e.do(http.MethodGet, "/api/terminals/"+term.ID+"/user-turns?session=other", nil, bearer)
	if wBad.Code != http.StatusConflict || !strings.Contains(wBad.Body.String(), `"session_changed"`) {
		t.Fatalf("session mismatch = %d %s", wBad.Code, wBad.Body)
	}
}

func TestUnmanagedFingerprintTracksUserTurnChanges(t *testing.T) {
	base := &terminalUnmanaged{
		Engine:   "claude",
		State:    "working",
		Title:    "fixed title",
		Session:  &unmanagedSession{Engine: "claude", ID: "sid-1"},
		ownerPID: 100, ownerStart: "start-1",
		userTurns:      1,
		lastUserTurnID: "u1",
	}
	fp0 := fingerprintUnmanaged("ws1", base)

	copyCount := *base
	copyCount.userTurns = 2
	if fingerprintUnmanaged("ws1", &copyCount) == fp0 {
		t.Fatal("fingerprintUnmanaged ignored userTurns count change")
	}

	copyLastID := *base
	copyLastID.lastUserTurnID = "u2"
	if fingerprintUnmanaged("ws1", &copyLastID) == fp0 {
		t.Fatal("fingerprintUnmanaged ignored lastUserTurnID change")
	}

	// Also verify unmanagedTracker emits TerminalState when a new prompt lands in
	// snap.Agents[0].UserTurns while State/Title stay unchanged.
	s := &Server{timing: Timing{PollEvery: 10 * time.Millisecond}}
	h := &agentHub{s: s, subs: map[*agentSub]struct{}{}}
	sub := &agentSub{C: make(chan agentEvent, 8), Resync: make(chan struct{}, 1)}
	h.subs[sub] = struct{}{}

	var tr unmanagedTracker
	t0 := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	info := ptyd.Info{ID: "term-u", WS: "ws1", Alive: true, PID: 1234, CwdNow: "/repo"}

	u1 := *base
	tr.observeWith(t.Context(), h, []ptyd.Info{info}, t0, map[string]*terminalUnmanaged{"term-u": &u1}, nil)
	select {
	case ev := <-sub.C:
		t.Fatalf("initial seed should not emit event: %+v", ev)
	default:
	}

	u2 := *base
	u2.userTurns = 2
	u2.lastUserTurnID = "u2"
	tr.observeWith(t.Context(), h, []ptyd.Info{info}, t0.Add(time.Second), map[string]*terminalUnmanaged{"term-u": &u2}, nil)
	select {
	case ev := <-sub.C:
		if ev.WS != "ws1" || ev.Terminal != "term-u" || !ev.TerminalState {
			t.Fatalf("unexpected unmanaged event: %+v", ev)
		}
	default:
		t.Fatal("expected TerminalState event on new unmanaged user turn")
	}
}

func TestTerminalChatIdentityReturnsPreSendEOFEnd(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	path := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)

	// Brand-new session before transcript file exists: returns {"identity": ...}, no "end" and no "items".
	var got map[string]any
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat?identity=1", nil, &got)
	if _, hasItems := got["items"]; hasItems {
		t.Fatalf("identity=1 returned items: %+v", got)
	}
	if _, hasEnd := got["end"]; hasEnd {
		t.Fatalf("brand-new missing file unexpectedly returned end: %+v", got)
	}

	// Once transcript exists on disk, ?identity=1 includes exact "end" = st.Size().
	line1 := `{"type":"user","uuid":"u1","message":{"content":"first"}}` + "\n"
	write(t, path, line1)
	got = map[string]any{}
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat?identity=1&session="+m.RootSessionID, nil, &got)
	if _, hasItems := got["items"]; hasItems {
		t.Fatalf("identity=1 returned items: %+v", got)
	}
	if end, ok := got["end"].(float64); !ok || int64(end) != int64(len(line1)) {
		t.Fatalf("identity=1 end = %#v, want %d", got["end"], len(line1))
	}

	// Appending more records updates "end".
	line2 := `{"type":"assistant","uuid":"a1","message":{"content":"reply"}}` + "\n"
	write(t, path, line1+line2)
	got = map[string]any{}
	e.api(http.MethodGet, "/api/terminals/"+term.ID+"/chat?identity=1&session="+m.RootSessionID, nil, &got)
	if end, ok := got["end"].(float64); !ok || int64(end) != int64(len(line1)+len(line2)) {
		t.Fatalf("updated identity=1 end = %#v, want %d", got["end"], len(line1)+len(line2))
	}
}

func TestQueueSentAndSentOffsetsBoundedAndCaptured(t *testing.T) {
	t.Run("markSentWithOffset ring cap and cloneQueueView isolation", func(t *testing.T) {
		q := &runQueue{loaded: true}
		for i := range sentKeep + 10 {
			q.markSentWithOffset(fmt.Sprintf("id-%d", i), int64(i*100), true)
		}
		if len(q.doc.Sent) != sentKeep {
			t.Fatalf("Sent len = %d, want %d", len(q.doc.Sent), sentKeep)
		}
		if len(q.doc.SentOffsets) != sentKeep {
			t.Fatalf("SentOffsets len = %d, want %d", len(q.doc.SentOffsets), sentKeep)
		}
		if _, evicted := q.doc.SentOffsets["id-0"]; evicted {
			t.Fatal("evicted id-0 still present in SentOffsets")
		}
		if got := q.doc.SentOffsets[fmt.Sprintf("id-%d", sentKeep+9)]; got != int64((sentKeep+9)*100) {
			t.Fatalf("newest offset = %d, want %d", got, (sentKeep+9)*100)
		}

		orig := queueView{
			Run:         "r1",
			Sent:        []string{"a", "b"},
			SentOffsets: map[string]int64{"a": 10, "b": 20},
		}
		cloned := cloneQueueView(orig)
		cloned.Sent[0] = "mutated"
		cloned.SentOffsets["a"] = 999
		cloned.SentOffsets["c"] = 30
		if !reflect.DeepEqual(orig.Sent, []string{"a", "b"}) || !reflect.DeepEqual(orig.SentOffsets, map[string]int64{"a": 10, "b": 20}) {
			t.Fatalf("cloneQueueView aliased Sent/SentOffsets: orig=%+v", orig)
		}
	})

	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: 20 * time.Millisecond, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	_, m := notificationAgent(t, e, ws, root)
	transcript := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)

	initial := `{"type":"user","uuid":"u0","message":{"content":"initial"}}` + "\n"
	write(t, transcript, initial)
	eof1 := int64(len(initial))

	// Put agent in working state so queued messages stay queued until we trigger sendQueue / deliverReady.
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "working" })

	// 1. Enqueue item 1 and send it via POST .../queue/{id}/send (sendQueueItem).
	var enq1 DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{"text": "queued-one", "submit": true, "when": "queue"}, &enq1)
	if enq1.Item == nil || enq1.Item.ID == "" {
		t.Fatalf("expected queued item 1: %+v", enq1)
	}
	var sendRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue/"+enq1.Item.ID+"/send", nil, &sendRes)
	if !sendRes.Delivered {
		t.Fatalf("sendQueueItem did not deliver: %+v", sendRes)
	}
	if !strings.Contains(strings.Join(sendRes.Queue.Sent, ","), enq1.Item.ID) {
		t.Fatalf("sendQueueItem queue.sent missing %s: %+v", enq1.Item.ID, sendRes.Queue.Sent)
	}
	if off, ok := sendRes.Queue.SentOffsets[enq1.Item.ID]; !ok || off != eof1 {
		t.Fatalf("sendQueueItem sentOffsets[%s] = (%d, %v), want (%d, true)", enq1.Item.ID, off, ok, eof1)
	}

	// Advance transcript EOF, enqueue item 2, transition agent to done, and let deliverReady() drain it.
	extra := `{"type":"assistant","uuid":"a0","message":{"content":"reply"}}` + "\n"
	write(t, transcript, initial+extra)
	eof2 := int64(len(initial) + len(extra))

	var enq2 DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{"text": "queued-two", "submit": true, "when": "queue"}, &enq2)
	if enq2.Item == nil || enq2.Item.ID == "" {
		t.Fatalf("expected queued item 2: %+v", enq2)
	}
	notificationHook(t, m, "Stop", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "done" })

	// Clear justSubmitted cooldown so deliverReady delivers immediately.
	q, err := e.s.queue.get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	q.doc.SubmittedAt = time.Time{}
	q.mu.Unlock()
	e.s.queue.release(m.ID, q)

	terms, err := e.s.agentTerminals()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := e.s.queue.deliverReady(m.ID, terms); err != nil || n != 1 {
		t.Fatalf("deliverReady = (%d, %v), want (1, nil)", n, err)
	}

	// Verify both GET /queue and GET /queue?bounded=1 expose Sent and SentOffsets!
	for _, pathSuffix := range []string{"", "?bounded=1"} {
		var view queueView
		e.api(http.MethodGet, "/api/agents/"+m.ID+"/queue"+pathSuffix, nil, &view)
		if off1, ok := view.SentOffsets[enq1.Item.ID]; !ok || off1 != eof1 {
			t.Fatalf("GET /queue%s sentOffsets[%s] = (%d, %v), want (%d, true)", pathSuffix, enq1.Item.ID, off1, ok, eof1)
		}
		if off2, ok := view.SentOffsets[enq2.Item.ID]; !ok || off2 != eof2 {
			t.Fatalf("GET /queue%s sentOffsets[%s] = (%d, %v), want (%d, true)", pathSuffix, enq2.Item.ID, off2, ok, eof2)
		}
	}

	// 3. Also test flushQueue (POST /api/agents/{run}/queue/flush) captures pre-write EOF.
	more := `{"type":"user","uuid":"u2","message":{"content":"third"}}` + "\n"
	write(t, transcript, initial+extra+more)
	eof3 := int64(len(initial) + len(extra) + len(more))
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == "working" })
	var enq3 DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue", map[string]any{"text": "queued-three", "submit": true, "when": "queue"}, &enq3)
	if enq3.Item == nil || enq3.Item.ID == "" {
		t.Fatalf("expected queued item 3: %+v", enq3)
	}
	var flushRes DeliverResult
	e.api(http.MethodPost, "/api/agents/"+m.ID+"/queue/flush", nil, &flushRes)
	if !flushRes.Delivered {
		t.Fatalf("flushQueue did not deliver: %+v", flushRes)
	}
	if off3, ok := flushRes.Queue.SentOffsets[enq3.Item.ID]; !ok || off3 != eof3 {
		t.Fatalf("flushQueue sentOffsets[%s] = (%d, %v), want (%d, true)", enq3.Item.ID, off3, ok, eof3)
	}
}

func TestTerminalChatImageCodexAndUnmanagedUserTurns(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	sid := "93111111-2222-4333-8444-888888888888"

	// Create Codex local_image and view_image target files inside root.
	pngRaw := serverTestPNG(t, 6, 4)
	pngB64 := base64.StdEncoding.EncodeToString(pngRaw)
	localImg := filepath.Join(root, "local-shot.png")
	viewImg := filepath.Join(root, "viewed-shot.png")
	unicodeImg := filepath.Join(root, "截图.png")
	_ = os.WriteFile(localImg, pngRaw, 0644)
	_ = os.WriteFile(viewImg, pngRaw, 0644)
	_ = os.WriteFile(unicodeImg, pngRaw, 0644)

	codexTranscript := filepath.Join(e.home, ".codex", "sessions", "2026", "11", "30", "rollout-2026-11-30T10-00-00-"+sid+".jsonl")
	var sb strings.Builder
	addLine := func(v any) int64 {
		off := int64(sb.Len())
		b, _ := json.Marshal(v)
		sb.Write(b)
		sb.WriteByte('\n')
		return off
	}
	offMsg := addLine(map[string]any{
		"type": "response_item", "timestamp": "2026-11-30T10:00:00Z",
		"payload": map[string]any{
			"type": "message", "id": "cx-u1", "role": "user", "cwd": root,
			"content": []any{
				map[string]any{"type": "local_image", "path": localImg},
				map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + pngB64},
				map[string]any{"type": "input_text", "text": "inspect codex images"},
			},
		},
	})
	addLine(map[string]any{
		"type": "response_item", "timestamp": "2026-11-30T10:00:00Z",
		"payload": map[string]any{
			"type": "message", "id": "cx-a-mid", "role": "assistant", "cwd": root,
			"content": []any{map[string]any{"type": "output_text", "text": "Checking images first..."}},
		},
	})
	offTool := addLine(map[string]any{
		"type": "response_item", "timestamp": "2026-11-30T10:00:01Z",
		"payload": map[string]any{
			"type": "function_call", "id": "cx-fc1", "call_id": "call-v1", "name": "view_image", "cwd": root,
			"arguments": `{"path":"viewed-shot.png"}`,
		},
	})
	offReadFile := addLine(map[string]any{
		"type": "response_item", "timestamp": "2026-11-30T10:00:02Z",
		"payload": map[string]any{
			"type": "function_call", "id": "cx-fc2", "call_id": "call-rf1", "name": "functions.read_file", "cwd": root,
			"arguments": `{"path":"` + "\\u" + `622a` + "\\u" + `56fe.png"}`,
		},
	})
	addLine(map[string]any{
		"type": "response_item", "timestamp": "2026-11-30T10:00:03Z",
		"payload": map[string]any{
			"type": "reasoning", "id": "cx-reason",
			"summary": []any{map[string]any{"type": "summary_text", "text": "CODEX_REASONING_HIDDEN"}},
		},
	})
	addLine(map[string]any{
		"type": "response_item", "timestamp": "2026-11-30T10:00:04Z",
		"payload": map[string]any{
			"type": "message", "id": "cx-a-final", "role": "assistant", "cwd": root,
			"content": []any{map[string]any{"type": "output_text", "text": "### Result\n- Inspected **all** [screenshots](viewed-shot.png) cleanly."}},
		},
	})
	write(t, codexTranscript, sb.String())

	var shell terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root, "command": []string{"/bin/sh", "-c", "sleep 60"}}, &shell)

	origLive := chatLiveUnmanagedIdentity
	t.Cleanup(func() { chatLiveUnmanagedIdentity = origLive })
	chatLiveUnmanagedIdentity = func(s *Server, info ptyd.Info) (string, string, string, terminalAgentIdentity, string) {
		if info.ID == shell.ID {
			return "codex", sid, "process", terminalAgentIdentity{Engine: "codex", Session: sid, PID: info.PID, Start: "s1", Started: time.Now().UTC()}, codexTranscript
		}
		return origLive(s, info)
	}

	// Unmanaged /user-turns returns Codex user turn without leaking e.home.
	wTurns := e.do(http.MethodGet, "/api/terminals/"+shell.ID+"/user-turns?session="+sid, nil, bearer)
	if wTurns.Code != http.StatusOK {
		t.Fatalf("unmanaged user-turns status = %d %s", wTurns.Code, wTurns.Body)
	}
	if strings.Contains(wTurns.Body.String(), e.home) {
		t.Fatalf("unmanaged user-turns leaked e.home: %s", wTurns.Body)
	}
	var ut struct {
		Identity  terminalAgentIdentity   `json:"identity"`
		Size      int64                   `json:"size"`
		UserTurns []sessions.ChatUserTurn `json:"userTurns"`
	}
	if err := json.Unmarshal(wTurns.Body.Bytes(), &ut); err != nil {
		t.Fatal(err)
	}
	if ut.Identity.Engine != "codex" || ut.Identity.Session != sid || len(ut.UserTurns) != 1 || ut.UserTurns[0].ID != "cx-u1" || ut.UserTurns[0].Text != "inspect codex images" || ut.UserTurns[0].Answer != "Result Inspected all screenshots cleanly." {
		t.Fatalf("unmanaged user-turns = %+v", ut)
	}

	// Unmanaged Mode A (input_image index 1) and Mode B (local_image + view_image).
	wA := e.do(http.MethodGet, fmt.Sprintf("/api/terminals/%s/chat/image?session=%s&offset=%d&item=cx-u1&index=1", shell.ID, sid, offMsg), nil, bearer)
	if wA.Code != http.StatusOK || !bytes.Equal(wA.Body.Bytes(), pngRaw) {
		t.Fatalf("codex Mode A = %d %s", wA.Code, wA.Body)
	}
	wB1 := e.do(http.MethodGet, fmt.Sprintf("/api/terminals/%s/chat/image?session=%s&offset=%d&path=%s", shell.ID, sid, offMsg, url.QueryEscape(localImg)), nil, bearer)
	if wB1.Code != http.StatusOK || !bytes.Equal(wB1.Body.Bytes(), pngRaw) {
		t.Fatalf("codex Mode B local_image = %d %s", wB1.Code, wB1.Body)
	}
	wB2 := e.do(http.MethodGet, fmt.Sprintf("/api/terminals/%s/chat/image?session=%s&offset=%d&path=%s", shell.ID, sid, offTool, url.QueryEscape(viewImg)), nil, bearer)
	if wB2.Code != http.StatusOK || !bytes.Equal(wB2.Body.Bytes(), pngRaw) {
		t.Fatalf("codex Mode B view_image = %d %s", wB2.Code, wB2.Body)
	}
	wB3 := e.do(http.MethodGet, fmt.Sprintf("/api/terminals/%s/chat/image?session=%s&offset=%d&path=%s", shell.ID, sid, offReadFile, url.QueryEscape(unicodeImg)), nil, bearer)
	if wB3.Code != http.StatusOK || !bytes.Equal(wB3.Body.Bytes(), pngRaw) {
		t.Fatalf("codex Mode B read_file JSON-escaped Unicode = %d %s", wB3.Code, wB3.Body)
	}
}

func TestTerminalChatImageModeBHardeningAndFrontendPathParity(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	transcript := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)

	pngRaw := serverTestPNG(t, 4, 4)

	// Workspace files: unreferenced secret, non-image file, symlinked parent dir,
	// plus valid frontend-parity paths (balanced parens, internal '@', unicode via read_file).
	wsSecret := filepath.Join(root, "assets", "unreferenced.png")
	wsNotes := filepath.Join(root, "notes.txt")
	wsParens := filepath.Join(root, "docs", "fig(1).png")
	wsAtPath := filepath.Join(root, "node_modules", "@scope", "pkg", "logo.png")
	wsUnicode := filepath.Join(root, "assets", "截图.png")
	for _, p := range []string{wsSecret, wsNotes, wsParens, wsAtPath, wsUnicode} {
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(wsSecret, pngRaw, 0644)
	_ = os.WriteFile(wsNotes, []byte("secret text"), 0644)
	_ = os.WriteFile(wsParens, pngRaw, 0644)
	_ = os.WriteFile(wsAtPath, pngRaw, 0644)
	_ = os.WriteFile(wsUnicode, pngRaw, 0644)

	wsDirLink := filepath.Join(root, "linkdir")
	if err := os.Symlink(filepath.Join(root, "assets"), wsDirLink); err != nil {
		t.Fatal(err)
	}

	// /tmp fixtures: clean file, hardlink (Nlink==2), leaf symlink -> /tmp,
	// parent directory symlink -> /tmp/other-dir, leaf symlink -> workspace unreferenced.
	tmpBase, err := os.MkdirTemp("/tmp", "argo-chat-img-sec-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpBase) })

	tmpClean := filepath.Join(tmpBase, "clean.png")
	tmpOtherDir := filepath.Join(tmpBase, "other-dir")
	if err := os.MkdirAll(tmpOtherDir, 0700); err != nil {
		t.Fatal(err)
	}
	tmpVictim := filepath.Join(tmpOtherDir, "shot.png")
	tmpDirLink := filepath.Join(tmpBase, "dirlink")
	tmpHardSrc := filepath.Join(tmpBase, "hard-src.png")
	tmpHardRef := filepath.Join(tmpBase, "hard-ref.png")
	tmpSymTmp := filepath.Join(tmpBase, "sym-tmp.png")
	tmpSymWS := filepath.Join(tmpBase, "link.png")
	tmpSymWSTxt := filepath.Join(tmpBase, "link-txt.png")

	_ = os.WriteFile(tmpClean, pngRaw, 0600)
	_ = os.WriteFile(tmpVictim, pngRaw, 0600)
	_ = os.WriteFile(tmpHardSrc, pngRaw, 0600)
	if err := os.Link(tmpHardSrc, tmpHardRef); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tmpOtherDir, tmpDirLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tmpVictim, tmpSymTmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(wsSecret, tmpSymWS); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(wsNotes, tmpSymWSTxt); err != nil {
		t.Fatal(err)
	}

	// Out-of-workspace directory (outside workspace, /tmp, $XDG_RUNTIME_DIR, uploads).
	var outsideDir, outsidePNG string
	if d, oerr := os.MkdirTemp("/dev/shm", "argo-cwd-outside-"); oerr == nil {
		t.Cleanup(func() { _ = os.RemoveAll(d) })
		t.Setenv("XDG_RUNTIME_DIR", "")
		outsideDir = d
		outsidePNG = filepath.Join(d, "outside.png")
		_ = os.WriteFile(outsidePNG, pngRaw, 0600)
	}

	var sb strings.Builder
	addRec := func(rec map[string]any) int64 {
		off := int64(sb.Len())
		b, _ := json.Marshal(rec)
		sb.Write(b)
		sb.WriteByte('\n')
		return off
	}

	// Record 0: mutable record cwd="/tmp" must NOT grant owned=true or bypass hardlink/symlink checks.
	offTmpCwd := addRec(map[string]any{
		"type": "user", "uuid": "u-tmp-cwd", "cwd": "/tmp", "timestamp": "2026-11-30T10:00:00Z",
		"message": map[string]any{
			"role": "user",
			"content": strings.Join([]string{
				filepath.Base(tmpBase) + "/clean.png",
				filepath.Base(tmpBase) + "/hard-ref.png",
				filepath.Base(tmpBase) + "/sym-tmp.png",
				filepath.Join(tmpDirLink, "shot.png"),
				tmpSymWS,
				tmpSymWSTxt,
				filepath.Join(wsDirLink, "unreferenced.png"),
				"/etc/missing.png",
			}, "\n"),
		},
	})
	// Record 1: mutable record cwd outside workspace must NOT allow outside-workspace images.
	var offOutsideCwd int64
	if outsideDir != "" {
		offOutsideCwd = addRec(map[string]any{
			"type": "user", "uuid": "u-outside-cwd", "cwd": outsideDir, "timestamp": "2026-11-30T10:00:02Z",
			"message": map[string]any{
				"role":    "user",
				"content": "See ![out](outside.png)",
			},
		})
	}
	// Record 2: frontend parity — relative Markdown with parens + plain path with internal '@'.
	offParityText := addRec(map[string]any{
		"type": "assistant", "uuid": "a-parity", "cwd": root, "timestamp": "2026-11-30T10:00:04Z",
		"message": map[string]any{
			"role": "assistant",
			"content": []any{map[string]any{
				"type": "text",
				"text": "Look at ![fig](docs/fig(1).png) and " + wsAtPath,
			}},
		},
	})
	// Record 3: read_file tool call with JSON-escaped Unicode path (截图 = 截图).
	offReadFile := int64(sb.Len())
	sb.WriteString(fmt.Sprintf(
		`{"type":"assistant","uuid":"a-readfile","cwd":%q,"timestamp":"2026-11-30T10:00:06Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call-rf","name":"read_file","input":{"path":"assets/`+`截图`+`.png"}}]}}`+"\n",
		root,
	))
	write(t, transcript, sb.String())

	imgURL := func(off int64, p string) string {
		return fmt.Sprintf("/api/terminals/%s/chat/image?session=%s&offset=%d&path=%s",
			term.ID, url.QueryEscape(m.RootSessionID), off, url.QueryEscape(p))
	}

	// Legitimate regular /tmp file with Nlink==1 referenced via recordCwd="/tmp" still succeeds.
	if w := e.do(http.MethodGet, imgURL(offTmpCwd, tmpClean), nil, bearer); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), pngRaw) {
		t.Fatalf("clean /tmp image via recordCwd=/tmp = %d %s, want 200", w.Code, w.Body)
	}

	// Every security attack MUST return 403 Forbidden (never 200, 404, or 415).
	forbiddenCases := []struct {
		name string
		url  string
	}{
		{"tmp-cwd-hardlink", imgURL(offTmpCwd, tmpHardRef)},
		{"tmp-cwd-leaf-symlink", imgURL(offTmpCwd, tmpSymTmp)},
		{"tmp-parent-dirlink-direct", imgURL(offTmpCwd, filepath.Join(tmpDirLink, "shot.png"))},
		{"tmp-parent-dirlink-victim-path", imgURL(offTmpCwd, tmpVictim)},
		{"tmp-symlink-to-workspace-unreferenced", imgURL(offTmpCwd, tmpSymWS)},
		{"tmp-symlink-to-workspace-text", imgURL(offTmpCwd, tmpSymWSTxt)},
		{"workspace-dirlink-to-unreferenced", imgURL(offTmpCwd, filepath.Join(wsDirLink, "unreferenced.png"))},
		{"nonexistent-outside-etc-missing", imgURL(offTmpCwd, "/etc/missing.png")},
	}
	if outsidePNG != "" {
		forbiddenCases = append(forbiddenCases, struct {
			name string
			url  string
		}{"outside-workspace-record-cwd", imgURL(offOutsideCwd, outsidePNG)})
	}
	for _, tc := range forbiddenCases {
		if w := e.do(http.MethodGet, tc.url, nil, bearer); w.Code != http.StatusForbidden {
			t.Fatalf("security case %s status = %d %s, want 403", tc.name, w.Code, w.Body)
		}
	}

	// Frontend parity valid cases MUST all return 200 OK.
	okCases := []struct {
		name string
		url  string
	}{
		{"markdown-balanced-parens", imgURL(offParityText, wsParens)},
		{"plain-path-internal-at", imgURL(offParityText, wsAtPath)},
		{"read_file-unicode-escaped", imgURL(offReadFile, wsUnicode)},
	}
	for _, tc := range okCases {
		if w := e.do(http.MethodGet, tc.url, nil, bearer); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), pngRaw) {
			t.Fatalf("parity case %s status = %d %s, want 200", tc.name, w.Code, w.Body)
		}
	}
}

func TestTerminalChatUserTurnsResponseCacheAndInvalidation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnvWith(t, Timing{LoadEvery: time.Millisecond, PollEvery: time.Hour, QueueEvery: time.Hour, EnterDelay: time.Millisecond})
	root, _ := e.repos()
	ws := e.workspace(root)
	term, m := notificationAgent(t, e, ws, root)
	transcript := providers.ClaudeTranscriptPath(providers.NativeHome(m), root, m.RootSessionID)

	origRead := chatReadUserTurns
	t.Cleanup(func() { chatReadUserTurns = origRead })
	var scans atomic.Int32
	chatReadUserTurns = func(ctx context.Context, engine, path string) ([]sessions.ChatUserTurn, int64, error) {
		scans.Add(1)
		return origRead(ctx, engine, path)
	}

	reqURL := "/api/terminals/" + term.ID + "/user-turns?session=" + url.QueryEscape(m.RootSessionID)

	// Missing transcript returns waiting response and is never cached.
	wMissing := e.do(http.MethodGet, reqURL, nil, bearer)
	if wMissing.Code != http.StatusOK || !strings.Contains(wMissing.Body.String(), `"waiting"`) {
		t.Fatalf("missing transcript response = %d %s", wMissing.Code, wMissing.Body)
	}
	if scans.Load() != 1 {
		t.Fatalf("missing transcript scans = %d, want 1", scans.Load())
	}

	line1 := `{"type":"user","uuid":"u1","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":"继续"}}` + "\n"
	write(t, transcript, line1)

	// First read scans disk once and populates cache.
	w1 := e.do(http.MethodGet, reqURL, nil, bearer)
	if w1.Code != http.StatusOK {
		t.Fatalf("first read = %d %s", w1.Code, w1.Body)
	}
	if scans.Load() != 2 {
		t.Fatalf("first present read scans = %d, want 2", scans.Load())
	}
	if strings.Contains(w1.Body.String(), e.home) || strings.Contains(w1.Body.String(), `"revision"`) {
		t.Fatalf("unexpected path or revision field in body: %s", w1.Body)
	}
	etag1 := w1.Header().Get("ETag")
	if etag1 == "" {
		t.Fatal("missing ETag")
	}

	// Repeated unchanged 304 and 200 polls serve from cache with ZERO disk rescans.
	for i := range 3 {
		w304 := e.do(http.MethodGet, reqURL, nil, bearer, func(r *http.Request) {
			r.Header.Set("If-None-Match", etag1)
		})
		if w304.Code != http.StatusNotModified {
			t.Fatalf("cached 304 poll %d = %d", i, w304.Code)
		}
		w200 := e.do(http.MethodGet, reqURL, nil, bearer)
		if w200.Code != http.StatusOK || w200.Header().Get("ETag") != etag1 || w200.Body.String() != w1.Body.String() {
			t.Fatalf("cached 200 poll %d mismatch: code=%d etag=%q", i, w200.Code, w200.Header().Get("ETag"))
		}
	}
	if scans.Load() != 2 {
		t.Fatalf("repeated unchanged polls rescanned disk: scans=%d, want 2", scans.Load())
	}

	// Transcript append invalidates cache immediately.
	line2 := `{"type":"user","uuid":"u2","timestamp":"2026-12-01T10:01:00Z","message":{"role":"user","content":"second"}}` + "\n"
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(line2)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	wAppend := e.do(http.MethodGet, reqURL, nil, bearer, func(r *http.Request) {
		r.Header.Set("If-None-Match", etag1)
	})
	if wAppend.Code != http.StatusOK || wAppend.Header().Get("ETag") == etag1 || scans.Load() != 3 {
		t.Fatalf("append did not invalidate cache: code=%d scans=%d", wAppend.Code, scans.Load())
	}
	etag2 := wAppend.Header().Get("ETag")

	// Atomic replace (new inode, same size) invalidates cache immediately.
	line2Alt := `{"type":"user","uuid":"u2","timestamp":"2026-12-01T10:01:00Z","message":{"role":"user","content":"SECOND"}}` + "\n"
	tmp := transcript + ".tmp"
	write(t, tmp, line1+line2Alt)
	if err := os.Rename(tmp, transcript); err != nil {
		t.Fatal(err)
	}
	wReplace := e.do(http.MethodGet, reqURL, nil, bearer, func(r *http.Request) {
		r.Header.Set("If-None-Match", etag2)
	})
	if wReplace.Code != http.StatusOK || !strings.Contains(wReplace.Body.String(), "SECOND") || scans.Load() != 4 {
		t.Fatalf("replace did not invalidate cache: code=%d scans=%d body=%s", wReplace.Code, scans.Load(), wReplace.Body)
	}
	etag3 := wReplace.Header().Get("ETag")

	// auto_inputs.jsonl mutation invalidates cache immediately and attaches auto mark.
	if err := store.AppendAutoInput(m.ID, model.AutoInput{
		At:     time.Date(2026, 12, 1, 9, 59, 59, 0, time.UTC),
		Text:   "继续",
		Reason: model.AutoErrorResume,
		Error:  "503",
	}); err != nil {
		t.Fatal(err)
	}
	wAuto := e.do(http.MethodGet, reqURL, nil, bearer, func(r *http.Request) {
		r.Header.Set("If-None-Match", etag3)
	})
	if wAuto.Code != http.StatusOK || !strings.Contains(wAuto.Body.String(), `"by":"argo"`) || scans.Load() != 5 {
		t.Fatalf("auto_inputs mutation did not invalidate cache: code=%d scans=%d body=%s", wAuto.Code, scans.Load(), wAuto.Body)
	}

	mtime := time.Unix(1700000000, 0)
	tag := wAuto.Header().Get("ETag")
	dir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	auto := filepath.Join(dir, store.AutoInputsFile)
	raw, err := os.ReadFile(auto)
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"504", "502"} {
		write(t, auto, strings.Replace(string(raw), "503", code, 1))
		if err := os.Chtimes(auto, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		w := e.do(http.MethodGet, reqURL, nil, bearer, func(r *http.Request) { r.Header.Set("If-None-Match", tag) })
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"error":"`+code+`"`) {
			t.Fatalf("stale auto-input: %d %s", w.Code, w.Body)
		}
		tag = w.Header().Get("ETag")
	}
	for _, text := range []string{"edit-1", "edit-2", "edit-3", "longer after truncate"} {
		write(t, transcript, line1+strings.Replace(line2, "second", text, 1))
		if err := os.Chtimes(transcript, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		w := e.do(http.MethodGet, reqURL, nil, bearer, func(r *http.Request) {
			r.Header.Set("If-None-Match", tag)
		})
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), text) {
			t.Fatalf("stale user turns after %s: %d %s", text, w.Code, w.Body)
		}
		tag = w.Header().Get("ETag")
	}
}

func TestTerminalChatUserTurnsCacheBounds(t *testing.T) {
	t.Parallel()
	var cache userTurnsCache
	st := fileStamp{ok: true, size: 100, mod: 1}
	auto := fileStamp{}

	// Respects 256-entry LRU cap and promotes MRU hits.
	oFirst := terminalAgentIdentity{Engine: "claude", Session: "s-0", Run: "r-0"}
	oSecond := terminalAgentIdentity{Engine: "claude", Session: "s-1", Run: "r-1"}
	for i := range userTurnsCacheMaxEntries + 1 {
		origin := terminalAgentIdentity{Engine: "claude", Session: fmt.Sprintf("s-%d", i), Run: fmt.Sprintf("r-%d", i)}
		cache.put(origin, fmt.Sprintf("/p/%d", i), st, auto, []byte(`{"ok":true}`), fmt.Sprintf(`"e-%d"`, i))
		if i == userTurnsCacheMaxEntries-1 {
			// Touch entry 0 right before eviction starts so entry 1 gets evicted first.
			if _, _, ok := cache.get(oFirst, "/p/0", st, auto); !ok {
				t.Fatal("expected hit for entry 0")
			}
		}
	}
	if len(cache.items) != userTurnsCacheMaxEntries {
		t.Fatalf("cache len = %d, want %d", len(cache.items), userTurnsCacheMaxEntries)
	}
	if _, _, ok := cache.get(oFirst, "/p/0", st, auto); !ok {
		t.Fatal("MRU-promoted entry 0 was unexpectedly evicted")
	}
	if _, _, ok := cache.get(oSecond, "/p/1", st, auto); ok {
		t.Fatal("LRU entry 1 should have been evicted")
	}

	// Normalizes monotonic clock readings on origin.Started so wall-equivalent keys hit.
	nowWithMono := time.Now()
	nowWallOnly := nowWithMono.UTC().Round(0)
	oMono := terminalAgentIdentity{Engine: "claude", PID: 42, Start: "tok", Started: nowWithMono, Session: "s-mono"}
	oWall := terminalAgentIdentity{Engine: "claude", PID: 42, Start: "tok", Started: nowWallOnly, Session: "s-mono"}
	cache.put(oMono, "/p/mono", st, auto, []byte(`{"mono":true}`), `"mono"`)
	if body, etag, ok := cache.get(oWall, "/p/mono", st, auto); !ok || string(body) != `{"mono":true}` || etag != `"mono"` {
		t.Fatalf("wall-only lookup missed monotonic-clock entry: ok=%v body=%q etag=%q", ok, body, etag)
	}

	// Respects 16 MiB per-entry cap and drops stale entry on oversize update.
	var byteCache userTurnsCache
	o0 := terminalAgentIdentity{Engine: "claude", Session: "s-big", Run: "r-big"}
	byteCache.put(o0, "/p/big", st, auto, bytes.Repeat([]byte("a"), 1024), `"small"`)
	if _, _, ok := byteCache.get(o0, "/p/big", st, auto); !ok {
		t.Fatal("expected small entry cached")
	}
	byteCache.put(o0, "/p/big", st, auto, make([]byte, userTurnsCacheMaxEntry+1), `"oversize"`)
	if _, _, ok := byteCache.get(o0, "/p/big", st, auto); ok || byteCache.total != 0 {
		t.Fatalf("oversize entry should not be cached and should evict prior entry: total=%d", byteCache.total)
	}

	// Respects 128 MiB total byte cap via LRU eviction.
	chunk := make([]byte, 15<<20) // 15 MiB each: max 8 fit in 128 MiB (120 MiB)
	for i := range 10 {
		origin := terminalAgentIdentity{Engine: "claude", Session: fmt.Sprintf("big-%d", i), Run: fmt.Sprintf("rb-%d", i)}
		byteCache.put(origin, fmt.Sprintf("/big/%d", i), st, auto, chunk, fmt.Sprintf(`"b-%d"`, i))
	}
	if byteCache.total > userTurnsCacheMaxTotal {
		t.Fatalf("total bytes %d exceeded cap %d", byteCache.total, userTurnsCacheMaxTotal)
	}
	if len(byteCache.items) != 8 {
		t.Fatalf("expected 8 entries of 15 MiB in 128 MiB cap, got %d", len(byteCache.items))
	}
}
