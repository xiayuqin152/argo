package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestConditionalJSONFormatStrongETagParity(t *testing.T) {
	t.Parallel()
	samples := [][]byte{
		{},
		[]byte("{}\n"),
		[]byte(`{"hello":"world","n":123}` + "\n"),
		bytes.Repeat([]byte("argo-etag-test-"), 2000),
	}
	for i, sample := range samples {
		sum := sha256.Sum256(sample)
		got := formatStrongETag(sum)
		want := fmt.Sprintf(`"%x"`, sum)
		if got != want {
			t.Fatalf("sample %d: formatStrongETag = %q, want %q", i, got, want)
		}
	}
}

func TestConditionalJSONConcurrentPaths(t *testing.T) {
	t.Parallel()
	type payload struct {
		Worker int    `json:"worker"`
		Iter   int    `json:"iter"`
		Text   string `json:"text"`
	}

	// Precompute one known ETag for 304 Not Modified checks.
	fixed := payload{Worker: 0, Iter: 0, Text: strings.Repeat("fixed-", 100)}
	var fixedBuf bytes.Buffer
	if err := json.NewEncoder(&fixedBuf).Encode(fixed); err != nil {
		t.Fatal(err)
	}
	fixedETag := fmt.Sprintf(`"%x"`, sha256.Sum256(fixedBuf.Bytes()))

	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for iter := range 40 {
				switch iter % 4 {
				case 0: // 200 OK
					p := payload{Worker: w, Iter: iter, Text: strings.Repeat("ok-", 64)}
					req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
					rec := httptest.NewRecorder()
					writeConditionalJSON(rec, req, p)
					if rec.Code != http.StatusOK {
						t.Errorf("200 path: status = %d", rec.Code)
						return
					}
					var decoded payload
					if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil || decoded != p {
						t.Errorf("200 path: decoded = %+v (err=%v), want %+v", decoded, err, p)
						return
					}
					wantETag := fmt.Sprintf(`"%x"`, sha256.Sum256(rec.Body.Bytes()))
					if got := rec.Header().Get("ETag"); got != wantETag {
						t.Errorf("200 path: ETag = %q, want %q", got, wantETag)
						return
					}
				case 1: // 304 Not Modified
					req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
					req.Header.Set("If-None-Match", fixedETag)
					rec := httptest.NewRecorder()
					writeConditionalJSON(rec, req, fixed)
					if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
						t.Errorf("304 path: status = %d body = %d", rec.Code, rec.Body.Len())
						return
					}
				case 2: // encode error
					req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
					rec := httptest.NewRecorder()
					writeConditionalJSON(rec, req, map[string]any{"bad": make(chan int)})
					if rec.Code != http.StatusInternalServerError {
						t.Errorf("encode error: status = %d, want 500", rec.Code)
						return
					}
					if etag := rec.Header().Get("ETag"); etag != "" {
						t.Errorf("encode error unexpectedly set ETag %q", etag)
						return
					}
				case 3: // canceled context
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					req := httptest.NewRequest(http.MethodGet, "/api/test", nil).WithContext(ctx)
					rec := httptest.NewRecorder()
					writeConditionalJSON(rec, req, fixed)
					if rec.Code != http.StatusInternalServerError {
						t.Errorf("canceled context: status = %d, want 500", rec.Code)
						return
					}
					if etag := rec.Header().Get("ETag"); etag != "" {
						t.Errorf("canceled context unexpectedly set ETag %q", etag)
						return
					}
				}
			}
		}(worker)
	}
	wg.Wait()
}

type failingWriter struct {
	header http.Header
	code   int
	writes int
}

func (f *failingWriter) Header() http.Header {
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}

func (f *failingWriter) WriteHeader(code int) {
	f.code = code
}

func (f *failingWriter) Write(p []byte) (int, error) {
	f.writes++
	if f.writes == 1 {
		n := min(len(p), 16)
		return n, errors.New("simulated early write failure")
	}
	return 0, errors.New("writer closed")
}

func TestConditionalJSONMultiRangeEarlyWriterFailure(t *testing.T) {
	t.Parallel()
	body := map[string]string{"data": strings.Repeat("0123456789abcdef", 200)}
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for iter := range 30 {
				if iter%2 == 0 {
					req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
					req.Header.Set("Range", "bytes=0-100,200-900")
					fw := &failingWriter{}
					writeConditionalJSON(fw, req, body)
					if fw.code != http.StatusPartialContent {
						t.Errorf("multi-range status = %d, want 206", fw.code)
						return
					}
				} else {
					// Concurrent normal requests reuse pooled buffers aggressively.
					req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
					rec := httptest.NewRecorder()
					writeConditionalJSON(rec, req, map[string]any{"w": w, "i": iter, "fill": strings.Repeat("x", 256)})
					if rec.Code != http.StatusOK {
						t.Errorf("normal status = %d, want 200", rec.Code)
						return
					}
				}
			}
		}(worker)
	}
	wg.Wait()
}

func TestConditionalJSONLargePayload(t *testing.T) {
	const size = 1 << 20
	oversized := map[string]string{"blob": strings.Repeat("a", size+4096)}
	req := httptest.NewRequest(http.MethodGet, "/api/test", nil)
	rec := httptest.NewRecorder()
	writeConditionalJSON(rec, req, oversized)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Body.Len() <= size {
		t.Fatalf("body len = %d, want > %d", rec.Body.Len(), size)
	}
	wantETag := fmt.Sprintf(`"%x"`, sha256.Sum256(rec.Body.Bytes()))
	if got := rec.Header().Get("ETag"); got != wantETag {
		t.Fatalf("ETag = %q, want %q", got, wantETag)
	}
}

func TestConditionalJSONChunks(t *testing.T) {
	const body = "[{\"title\":\"a\\nb\"}]\n"
	w := httptest.NewRecorder()
	dst := conditionalJSONResponse{w: w, r: httptest.NewRequest(http.MethodGet, "/api/agents", nil)}
	for chunk := range slices.Chunk([]byte(body), 3) {
		if n, err := dst.Write(chunk); err != nil || n != len(chunk) {
			t.Fatalf("wrote %d of %d bytes: %v", n, len(chunk), err)
		}
		clear(chunk) // the encoder may reuse its buffer after each Write
	}
	if w.Body.String() != body || w.Header().Get("ETag") != fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(body))) {
		t.Fatal("split writes must validate the complete JSON including the final newline")
	}
}
