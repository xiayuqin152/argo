package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/auth"
	"loom/internal/ptyd"
)

func chatImageLine(data []byte) string {
	return `{"type":"user","uuid":"shot","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","data":"` +
		base64.StdEncoding.EncodeToString(data) + `"}}]}}` + "\n"
}

func stableImageTranscript(t testing.TB, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := providers.StampTranscript(info).WaitStable(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func chatImagePNG(t testing.TB, side int, generation byte) []byte {
	t.Helper()
	// Uncompressed PNGs stay the same length across pixel changes.
	img := image.NewNRGBA(image.Rect(0, 0, side, side))
	img.Pix[3] = generation
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestTerminalChatImageRevalidation(t *testing.T) {
	chatImages.clear()
	t.Cleanup(chatImages.clear)
	s := &Server{}
	origin := terminalAgentIdentity{Run: "run", Engine: "claude", Session: "s"}
	dir := t.TempDir()
	a, b := chatImagePNG(t, 8, 1), chatImagePNG(t, 8, 2)
	path := filepath.Join(dir, "a.jsonl")
	write(t, path, chatImageLine(a))
	stableImageTranscript(t, path)
	const target = "/api/terminals/t/chat/image?session=s&offset=0&item=shot:0&index=0"
	handler := auth.New(testToken, auth.MemorySessions(testToken)).Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveChatImage(w, r, r.URL.Query(), origin, path)
	}))
	get := func(match string, want int, opts ...reqOpt) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", target, nil)
		r.Host = "127.0.0.1"
		r.SetPathValue("id", "t")
		bearer(r)
		r.Header.Set("If-None-Match", match)
		for _, opt := range opts {
			opt(r)
		}
		w := &httptest.ResponseRecorder{Body: new(bytes.Buffer)}
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("got %d, want %d (%d bytes)", w.Code, want, w.Body.Len())
		}
		return w
	}
	display := func(match string, data []byte) string {
		t.Helper()
		w := get(match, 200)
		tag := w.Header().Get("ETag")
		if !bytes.Equal(w.Body.Bytes(), data) || tag != fmt.Sprintf(`"%x"`, sha256.Sum256(data)) {
			t.Fatalf("wrong image or validator %q", tag)
		}
		return tag
	}
	tag := display("", a)
	if chatImages.size() != 1 {
		t.Fatal("did not retain the stable validator")
	}
	for _, match := range []string{tag, "W/" + tag, `"other", ` + tag, "*"} {
		w := get(match, 304)
		if w.Body.Len() != 0 || w.Header().Get("ETag") != tag || w.Header().Get("Content-Type") != "" ||
			w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Content-Security-Policy") != "sandbox; default-src 'none'" {
			t.Fatalf("invalid 304 for %s: %+v", match, w.Header())
		}
	}
	get(tag, 401, func(r *http.Request) { r.Header.Del("Authorization") })
	get(tag, 412, func(r *http.Request) { r.Header.Set("If-Match", `"other"`) })
	get(tag, 404, func(r *http.Request) { r.URL.RawQuery = "offset=0&item=shot:0&index=1" })
	get(tag, 404, func(r *http.Request) { r.URL.RawQuery = "offset=0&item=other:0&index=0" })
	get(tag, 409, func(r *http.Request) { r.URL.RawQuery = "offset=1&item=shot:0&index=0" })
	origin.Session = "other"
	get(tag, 409)
	origin.Session = "s"
	origin.Engine = "codex"
	get(tag, 404)
	origin.Engine = "claude"
	origin.Run = "other"
	get(tag, 304)
	get(tag, 304, func(r *http.Request) { r.SetPathValue("id", "other") })
	if chatImages.size() != 3 {
		t.Fatal("different runs or terminals shared a validator")
	}
	for i := range maxChatImageTags {
		origin.Run = fmt.Sprintf("run-%d", i)
		get(tag, 304)
	}
	if n := chatImages.size(); n > maxChatImageTags {
		t.Fatalf("retained %d image validators", n)
	}

	// Mix canceled validators with live reads and cache updates.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch i % 3 {
			case 0:
				get("", 200)
			case 1:
				get(tag, 304)
			case 2:
				get(tag, 0, withSourceContext(ctx))
			}
		}()
	}
	wg.Wait()

	// Change the bound source without changing the session, item or offset.
	previous := chatImageStamp(path)
	path = filepath.Join(dir, "b.jsonl")
	write(t, path, chatImageLine(b))
	stableImageTranscript(t, path)
	stamp := chatImageStamp(path)
	// Simulate a path that pointed back to the previous file only at open.
	key := chatImageKey{terminal: "t", origin: origin, transcript: path, item: "shot:0", stamp: stamp}
	chatImages.put(key, previous, chatImageTag{"image/png", tag})
	tag = display(tag, b)
	write(t, path, chatImageLine(a))
	if err := os.Chtimes(path, stamp.ModTime, stamp.ModTime); err != nil {
		t.Fatal(err)
	}
	stableImageTranscript(t, path)
	tag = display(tag, a)
	if err := os.Truncate(path, stamp.Size-1); err != nil {
		t.Fatal(err)
	}
	get(tag, 409)
}

func TestTerminalChatImageScreenshotGeneration(t *testing.T) {
	s := &Server{}
	p := filepath.Join(t.TempDir(), "shot.png")
	t.Setenv("XDG_RUNTIME_DIR", filepath.Dir(p))
	record := map[string]any{"type": "user", "uuid": "u", "message": map[string]any{"role": "user", "content": "@" + p}}
	read := func(tag string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		s.serveReferencedChatImage(w, r, ptyd.Info{}, "claude", record, p)
		if w.Code != want {
			t.Fatalf("got %d, want %d", w.Code, want)
		}
		return w
	}
	write(t, p, string(chatImagePNG(t, 8, 1)))
	tag := read("", 200).Header().Get("ETag")
	read(tag, 304)
	next := chatImagePNG(t, 8, 2)
	write(t, p+".new", string(next))
	if err := os.Rename(p+".new", p); err != nil {
		t.Fatal(err)
	}
	w := read(tag, 200)
	if !bytes.Equal(w.Body.Bytes(), next) || w.Header().Get("ETag") == tag {
		t.Fatal("screenshot replacement kept the old content or ETag")
	}
	record["message"] = map[string]any{"role": "user", "content": "no screenshot"}
	read(w.Header().Get("ETag"), 403)
}

// Exercise the handler after terminal binding. A nil recorder body avoids
// charging an extra copy of the response to the server.
func BenchmarkTerminalChatImage(b *testing.B) {
	chatImages.clear()
	b.Cleanup(chatImages.clear)
	path := filepath.Join(b.TempDir(), "chat.jsonl")
	origin := terminalAgentIdentity{Run: "run", Engine: "claude", Session: "s"}
	var requests [3]*http.Request
	var tags [3]string
	transcript, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	var offset int
	for i := range requests {
		data := chatImagePNG(b, 1024, byte(i))
		tags[i] = formatStrongETag(sha256.Sum256(data))
		requests[i] = httptest.NewRequest("GET", fmt.Sprintf("/?session=s&offset=%d&item=shot:0&index=0", offset), nil)
		n, err := transcript.WriteString(chatImageLine(data))
		if err != nil {
			b.Fatal(err)
		}
		offset += n
	}
	if err := transcript.Close(); err != nil {
		b.Fatal(err)
	}
	stableImageTranscript(b, path)
	s := &Server{}
	serve := func(b *testing.B, i, status int) {
		r := requests[i]
		w := &httptest.ResponseRecorder{}
		s.serveChatImage(w, r, r.URL.Query(), origin, path)
		if w.Code != status || w.Header().Get("ETag") != tags[i] {
			b.Errorf("image %d: code=%d tag=%q", i, w.Code, w.Header().Get("ETag"))
		}
	}
	b.Run("Display", func(b *testing.B) {
		for i := 0; b.Loop(); i++ {
			serve(b, i%len(requests), http.StatusOK)
		}
	})
	for i, r := range requests {
		serve(b, i, http.StatusOK)
		r.Header.Set("If-None-Match", tags[i])
	}
	b.Run("Revalidate", func(b *testing.B) {
		for b.Loop() {
			serve(b, 0, http.StatusNotModified)
		}
	})
	b.Run("Sequence", func(b *testing.B) {
		for i := 0; b.Loop(); i++ {
			serve(b, i%len(requests), http.StatusNotModified)
		}
	})
	b.Run("Parallel", func(b *testing.B) {
		b.SetParallelism(2)
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				serve(b, 0, http.StatusNotModified)
			}
		})
	})
	b.Run("Uncached", func(b *testing.B) {
		for b.Loop() {
			chatImages.clear()
			serve(b, 0, http.StatusNotModified)
		}
	})
}

func TestTerminalChatImageCacheNormalizesOriginStarted(t *testing.T) {
	chatImages.clear()
	t.Cleanup(chatImages.clear)

	s := &Server{}
	dir := t.TempDir()
	img := chatImagePNG(t, 8, 7)
	path := filepath.Join(dir, "norm.jsonl")
	write(t, path, chatImageLine(img))
	stableImageTranscript(t, path)

	utcTime := time.Date(2026, 12, 24, 10, 0, 0, 250000000, time.UTC)
	plus8 := utcTime.In(time.FixedZone("UTC+8", 8*3600))
	originPlus8 := terminalAgentIdentity{
		Engine:  "claude",
		PID:     777,
		Start:   "987654",
		Started: plus8,
		Session: "s-norm",
	}
	originUTC := originPlus8
	originUTC.Started = utcTime

	if !originPlus8.Matches(originUTC) {
		t.Fatalf("expected +08:00 and UTC terminalAgentIdentity to match")
	}

	const target = "/api/terminals/t-norm/chat/image?session=s-norm&offset=0&item=shot:0&index=0"
	call := func(origin terminalAgentIdentity, ifNoneMatch string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.SetPathValue("id", "t-norm")
		if ifNoneMatch != "" {
			r.Header.Set("If-None-Match", ifNoneMatch)
		}
		w := httptest.NewRecorder()
		s.serveChatImage(w, r, r.URL.Query(), origin, path)
		return w
	}

	w1 := call(originPlus8, "")
	if w1.Code != http.StatusOK {
		t.Fatalf("first image fetch = %d, want 200", w1.Code)
	}
	tag := w1.Header().Get("ETag")
	if tag == "" || chatImages.size() != 1 {
		t.Fatalf("expected 1 cached validator with ETag, got tag=%q size=%d", tag, chatImages.size())
	}

	hitsBefore, putsBefore := chatImages.hits.Load(), chatImages.puts.Load()
	w2 := call(originUTC, tag)
	if w2.Code != http.StatusNotModified {
		t.Fatalf("UTC revalidation = %d, want 304", w2.Code)
	}
	if chatImages.hits.Load() != hitsBefore+1 || chatImages.puts.Load() != putsBefore || chatImages.size() != 1 {
		t.Fatalf("expected chatImages cache hit across timezone representations: hits %d->%d puts %d->%d size=%d",
			hitsBefore, chatImages.hits.Load(), putsBefore, chatImages.puts.Load(), chatImages.size())
	}

	// Monotonic-bearing time.Now() stored via put must match stripped UTC/offset lookup.
	chatImages.clear()
	monoNow := time.Now()
	stamp := chatImageStamp(path)
	monoOrigin := originUTC
	monoOrigin.Started = monoNow
	offsetNoMonoOrigin := originUTC
	offsetNoMonoOrigin.Started = monoNow.In(time.FixedZone("UTC+8", 8*3600)).Round(0)
	if !monoOrigin.Matches(offsetNoMonoOrigin) {
		t.Fatal("expected monotonic-bearing origin to match stripped offset origin")
	}
	putKey := chatImageKey{origin: monoOrigin, terminal: "t-mono", transcript: path, item: "shot:0", offset: 0, index: 0, stamp: stamp}
	chatImages.put(putKey, stamp, chatImageTag{mime: "image/png", etag: tag})
	lookupKey := putKey
	lookupKey.origin = offsetNoMonoOrigin
	if got, ok := chatImages.match(lookupKey, tag); !ok || got.etag != tag {
		t.Fatalf("chatImages.match across monotonic vs offset = (%+v, %v), want hit", got, ok)
	}
}
