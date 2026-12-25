package server

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/sessions"
)

func apiGzipConditionalFixture() ([]byte, string) {
	body := []byte(`{"items":"` + strings.Repeat("abcdefgh", 400) + `"}` + "\n")
	return body, formatStrongETag(sha256.Sum256(body))
}

func apiGzipTestRows(n, pad int) []sessionView {
	rows := make([]sessionView, n)
	for i := range rows {
		rows[i] = sessionView{
			Session: sessions.Session{
				Engine: "claude",
				ID:     fmt.Sprintf("session-%04d", i),
				Title:  fmt.Sprintf("%s-%d", strings.Repeat("title-", pad), i),
				Kind:   "headless",
			},
			Source: "fixture",
		}
	}
	return rows
}

func apiGzipRun(next http.Handler, method, target string, headers http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for k, values := range headers {
		for _, v := range values {
			req.Header.Add(k, v)
		}
	}
	rec := httptest.NewRecorder()
	apiGzipMiddleware(next).ServeHTTP(rec, req)
	return rec
}

func apiGzipDecode(t *testing.T, body []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer zr.Close()
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("reading gzip body: %v", err)
	}
	return out
}

func apiGzipVaryTokens(h http.Header) []string {
	var out []string
	for _, value := range h.Values("Vary") {
		for _, part := range strings.Split(value, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func apiGzipVaryHas(h http.Header, token string) bool {
	for _, part := range apiGzipVaryTokens(h) {
		if strings.EqualFold(part, token) {
			return true
		}
	}
	return false
}

func apiGzipVaryCount(h http.Header, token string) int {
	n := 0
	for _, part := range apiGzipVaryTokens(h) {
		if strings.EqualFold(part, token) {
			n++
		}
	}
	return n
}

func gzipRequestHeader() http.Header {
	return http.Header{"Accept-Encoding": {"gzip"}}
}

func TestAPIGzipSmallAndThreshold(t *testing.T) {
	t.Parallel()

	t.Run("writeJSON small stays plain", func(t *testing.T) {
		rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]string{"ok": "yes"})
		}), http.MethodGet, "/api/small", gzipRequestHeader())
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("small response: status=%d ce=%q", rec.Code, rec.Header().Get("Content-Encoding"))
		}
		if !strings.Contains(rec.Body.String(), `"ok":"yes"`) {
			t.Fatalf("small body = %q", rec.Body.String())
		}
		if !apiGzipVaryHas(rec.Header(), "Accept-Encoding") {
			t.Fatalf("small compressible response must vary: %v", rec.Header())
		}
	})

	t.Run("buffer threshold", func(t *testing.T) {
		handlerFor := func(size int) http.Handler {
			payload := bytes.Repeat([]byte("a"), size)
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("ETag", `"strong-tag"`)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(payload)
			})
		}
		small := apiGzipRun(handlerFor(apiGzipMinBytes-1), http.MethodGet, "/api/threshold", gzipRequestHeader())
		if small.Header().Get("Content-Encoding") != "" || small.Body.Len() != apiGzipMinBytes-1 ||
			small.Header().Get("ETag") != `"strong-tag"` {
			t.Fatalf("below threshold: ce=%q len=%d etag=%q", small.Header().Get("Content-Encoding"), small.Body.Len(), small.Header().Get("ETag"))
		}
		if !apiGzipVaryHas(small.Header(), "Accept-Encoding") {
			t.Fatalf("below threshold response must vary: %v", small.Header())
		}

		exact := apiGzipRun(handlerFor(apiGzipMinBytes), http.MethodGet, "/api/threshold", gzipRequestHeader())
		if exact.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("at threshold: ce=%q", exact.Header().Get("Content-Encoding"))
		}
		if exact.Header().Get("Content-Length") != "" {
			t.Fatalf("compressed response kept Content-Length: %q", exact.Header().Get("Content-Length"))
		}
		if exact.Header().Get("ETag") != `"strong-tag:gz"` {
			t.Fatalf("at threshold ETag = %q", exact.Header().Get("ETag"))
		}
		if decoded := apiGzipDecode(t, exact.Body.Bytes()); !bytes.Equal(decoded, bytes.Repeat([]byte("a"), apiGzipMinBytes)) {
			t.Fatalf("at threshold decoded len = %d", len(decoded))
		}
	})

	t.Run("multi write threshold", func(t *testing.T) {
		run := func(parts ...int) *httptest.ResponseRecorder {
			return apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				for _, size := range parts {
					_, _ = w.Write(bytes.Repeat([]byte("b"), size))
				}
			}), http.MethodGet, "/api/threshold", gzipRequestHeader())
		}
		plain := run(500, 523)
		if plain.Header().Get("Content-Encoding") != "" || plain.Body.Len() != 1023 {
			t.Fatalf("1023 across writes: ce=%q len=%d", plain.Header().Get("Content-Encoding"), plain.Body.Len())
		}
		zipped := run(500, 524)
		if zipped.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("1024 across writes: ce=%q", zipped.Header().Get("Content-Encoding"))
		}
		if decoded := apiGzipDecode(t, zipped.Body.Bytes()); len(decoded) != 1024 {
			t.Fatalf("decoded len = %d, want 1024", len(decoded))
		}
	})

	t.Run("small conditional body", func(t *testing.T) {
		body := []byte(`{"a":"b"}` + "\n")
		etag := formatStrongETag(sha256.Sum256(body))
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeConditionalJSONBytes(w, r, body, etag)
		})
		first := apiGzipRun(handler, http.MethodGet, "/api/cond-small", gzipRequestHeader())
		if first.Code != http.StatusOK || first.Header().Get("Content-Encoding") != "" ||
			first.Header().Get("ETag") != etag || first.Body.String() != string(body) {
			t.Fatalf("small conditional: code=%d ce=%q etag=%q body=%q", first.Code, first.Header().Get("Content-Encoding"), first.Header().Get("ETag"), first.Body.String())
		}
		for _, token := range []string{"Authorization", "Cookie", "Accept-Encoding"} {
			if !apiGzipVaryHas(first.Header(), token) {
				t.Fatalf("small conditional Vary missing %s: %v", token, first.Header())
			}
		}
		second := apiGzipRun(handler, http.MethodGet, "/api/cond-small", http.Header{
			"Accept-Encoding": {"gzip"},
			"If-None-Match":   {etag},
		})
		if second.Code != http.StatusNotModified || second.Body.Len() != 0 ||
			second.Header().Get("Content-Encoding") != "" || second.Header().Get("Content-Length") != "" ||
			second.Header().Get("ETag") != etag {
			t.Fatalf("small conditional 304: code=%d len=%d ce=%q cl=%q etag=%q",
				second.Code, second.Body.Len(), second.Header().Get("Content-Encoding"), second.Header().Get("Content-Length"), second.Header().Get("ETag"))
		}
	})
}

func TestAPIGzipLargeJSONAndStreaming(t *testing.T) {
	t.Parallel()

	t.Run("writeJSON large", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]string{"data": strings.Repeat("0123456789abcdef", 200)})
		})
		plain := apiGzipRun(handler, http.MethodGet, "/api/large", nil)
		zipped := apiGzipRun(handler, http.MethodGet, "/api/large", gzipRequestHeader())
		if plain.Header().Get("Content-Encoding") != "" || !apiGzipVaryHas(plain.Header(), "Accept-Encoding") {
			t.Fatalf("plain response: ce=%q headers=%v", plain.Header().Get("Content-Encoding"), plain.Header())
		}
		if zipped.Code != http.StatusOK || zipped.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("gzip response: code=%d ce=%q", zipped.Code, zipped.Header().Get("Content-Encoding"))
		}
		if zipped.Header().Get("Content-Length") != "" {
			t.Fatalf("gzip response kept Content-Length: %q", zipped.Header().Get("Content-Length"))
		}
		if !apiGzipVaryHas(zipped.Header(), "Accept-Encoding") {
			t.Fatalf("gzip response must vary: %v", zipped.Header())
		}
		decoded := apiGzipDecode(t, zipped.Body.Bytes())
		if !bytes.Equal(decoded, plain.Body.Bytes()) {
			t.Fatal("gzip body does not decode to the plain body")
		}
		if zipped.Body.Len() >= plain.Body.Len()/2 {
			t.Fatalf("compressed size %d is not much smaller than plain %d", zipped.Body.Len(), plain.Body.Len())
		}
	})

	t.Run("weak ETag unchanged", func(t *testing.T) {
		rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("ETag", `W/"weak-tag"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bytes.Repeat([]byte("x"), 2048))
		}), http.MethodGet, "/api/weak", gzipRequestHeader())
		if rec.Header().Get("Content-Encoding") != "gzip" || rec.Header().Get("ETag") != `W/"weak-tag"` {
			t.Fatalf("weak ETag: ce=%q etag=%q", rec.Header().Get("Content-Encoding"), rec.Header().Get("ETag"))
		}
	})

	t.Run("chunked writes and Flush", func(t *testing.T) {
		parts := [][]byte{
			bytes.Repeat([]byte("1"), 500),
			bytes.Repeat([]byte("2"), 600),
			bytes.Repeat([]byte("3"), 800),
		}
		rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(parts[0])
			_, _ = w.Write(parts[1])
			flusher, ok := w.(http.Flusher)
			if !ok {
				t.Error("wrapped writer does not implement http.Flusher")
				return
			}
			flusher.Flush()
			_, _ = w.Write(parts[2])
		}), http.MethodGet, "/api/stream-chunks", gzipRequestHeader())
		if rec.Header().Get("Content-Encoding") != "gzip" || !rec.Flushed {
			t.Fatalf("streaming gzip: ce=%q flushed=%v", rec.Header().Get("Content-Encoding"), rec.Flushed)
		}
		want := bytes.Join(parts, nil)
		if decoded := apiGzipDecode(t, rec.Body.Bytes()); !bytes.Equal(decoded, want) {
			t.Fatalf("decoded stream len = %d, want %d", len(decoded), len(want))
		}
	})

	t.Run("session list streaming", func(t *testing.T) {
		rows := apiGzipTestRows(400, 8)
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if err := writeSessionViews(w, slices.Values(rows)); err != nil {
				t.Errorf("writeSessionViews: %v", err)
			}
		})
		plain := apiGzipRun(handler, http.MethodGet, "/api/sessions", nil)
		zipped := apiGzipRun(handler, http.MethodGet, "/api/sessions", gzipRequestHeader())
		if zipped.Header().Get("Content-Encoding") != "gzip" || !apiGzipVaryHas(zipped.Header(), "Accept-Encoding") {
			t.Fatalf("session stream: ce=%q vary=%v", zipped.Header().Get("Content-Encoding"), zipped.Header())
		}
		decoded := apiGzipDecode(t, zipped.Body.Bytes())
		if !bytes.Equal(decoded, plain.Body.Bytes()) {
			t.Fatal("session stream gzip body does not match plain body")
		}
		if !bytes.HasPrefix(decoded, []byte("[")) || !bytes.HasSuffix(decoded, []byte("]\n")) {
			t.Fatal("session stream body is not a JSON array")
		}
		if zipped.Body.Len() >= plain.Body.Len()/2 {
			t.Fatalf("compressed session list %d not much smaller than plain %d", zipped.Body.Len(), plain.Body.Len())
		}
	})

	t.Run("early Flush stays plaintext", func(t *testing.T) {
		first := []byte(`{"type":"progress","message":"preparing"}` + "\n")
		rest := bytes.Repeat([]byte("z"), 2048)
		rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(first)
			_ = http.NewResponseController(w).Flush()
			_, _ = w.Write(rest)
		}), http.MethodGet, "/api/stream-small", gzipRequestHeader())
		if rec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("early flush must stay plaintext: ce=%q", rec.Header().Get("Content-Encoding"))
		}
		if got := append(append([]byte{}, first...), rest...); !bytes.Equal(rec.Body.Bytes(), got) {
			t.Fatalf("early flush body len = %d, want %d", rec.Body.Len(), len(got))
		}
		if !rec.Flushed {
			t.Fatal("early flush did not reach the underlying writer")
		}
		if !apiGzipVaryHas(rec.Header(), "Accept-Encoding") {
			t.Fatalf("early plain compressible response must vary: %v", rec.Header())
		}
	})
}

func TestAPIGzipConditional304(t *testing.T) {
	t.Parallel()
	body, etag := apiGzipConditionalFixture()
	gzTag, ok := gzipETag(etag)
	if !ok {
		t.Fatalf("gzipETag(%q) failed", etag)
	}

	var seenINM string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenINM = r.Header.Get("If-None-Match")
		writeConditionalJSONBytes(w, r, body, etag)
	})

	plain := apiGzipRun(handler, http.MethodGet, "/api/conditional", nil)
	if plain.Code != http.StatusOK || plain.Header().Get("Content-Encoding") != "" ||
		plain.Header().Get("ETag") != etag || !bytes.Equal(plain.Body.Bytes(), body) {
		t.Fatalf("plain first: code=%d ce=%q etag=%q", plain.Code, plain.Header().Get("Content-Encoding"), plain.Header().Get("ETag"))
	}
	for _, token := range []string{"Authorization", "Cookie", "Accept-Encoding"} {
		if !apiGzipVaryHas(plain.Header(), token) {
			t.Fatalf("plain Vary missing %s: %v", token, plain.Header())
		}
	}

	gz := apiGzipRun(handler, http.MethodGet, "/api/conditional", gzipRequestHeader())
	if gz.Code != http.StatusOK || gz.Header().Get("Content-Encoding") != "gzip" || gz.Header().Get("ETag") != gzTag {
		t.Fatalf("gzip first: code=%d ce=%q etag=%q", gz.Code, gz.Header().Get("Content-Encoding"), gz.Header().Get("ETag"))
	}
	if gz.Header().Get("Content-Length") != "" {
		t.Fatalf("gzip first kept Content-Length: %q", gz.Header().Get("Content-Length"))
	}
	for _, token := range []string{"Authorization", "Cookie", "Accept-Encoding"} {
		if !apiGzipVaryHas(gz.Header(), token) {
			t.Fatalf("gzip Vary missing %s: %v", token, gz.Header())
		}
	}
	if apiGzipVaryCount(gz.Header(), "Accept-Encoding") != 1 {
		t.Fatalf("Vary duplicates Accept-Encoding: %v", gz.Header())
	}
	if decoded := apiGzipDecode(t, gz.Body.Bytes()); !bytes.Equal(decoded, body) {
		t.Fatal("gzip conditional body mismatch")
	}

	cases := []struct {
		name    string
		hdr     http.Header
		wantINM string
		wantET  string
	}{
		{
			name:    "strong gz tag",
			hdr:     http.Header{"Accept-Encoding": {"gzip"}, "If-None-Match": {gzTag}},
			wantINM: etag + ", " + gzTag,
			wantET:  gzTag,
		},
		{
			name:    "multi tag with weak gz",
			hdr:     http.Header{"Accept-Encoding": {"gzip"}, "If-None-Match": {`"other:gz", W/` + gzTag}},
			wantINM: `"other", "other:gz", W/` + etag + `, W/` + gzTag,
			wantET:  gzTag,
		},
		{
			name:    "single weak gz tag",
			hdr:     http.Header{"Accept-Encoding": {"gzip"}, "If-None-Match": {`W/` + gzTag}},
			wantINM: `W/` + etag + `, W/` + gzTag,
			wantET:  gzTag,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seenINM = ""
			rec := apiGzipRun(handler, http.MethodGet, "/api/conditional", tc.hdr)
			if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
				t.Fatalf("status=%d body=%d", rec.Code, rec.Body.Len())
			}
			if rec.Header().Get("Content-Encoding") != "" || rec.Header().Get("Content-Length") != "" {
				t.Fatalf("304 kept framing headers: ce=%q cl=%q", rec.Header().Get("Content-Encoding"), rec.Header().Get("Content-Length"))
			}
			if rec.Header().Get("ETag") != tc.wantET {
				t.Fatalf("304 ETag = %q, want %q", rec.Header().Get("ETag"), tc.wantET)
			}
			if seenINM != tc.wantINM {
				t.Fatalf("handler saw If-None-Match %q, want %q", seenINM, tc.wantINM)
			}
			if !apiGzipVaryHas(rec.Header(), "Accept-Encoding") || !apiGzipVaryHas(rec.Header(), "Authorization") || !apiGzipVaryHas(rec.Header(), "Cookie") {
				t.Fatalf("304 Vary incomplete: %v", rec.Header())
			}
		})
	}

	t.Run("mismatched gz tag refetches compressed", func(t *testing.T) {
		seenINM = ""
		rec := apiGzipRun(handler, http.MethodGet, "/api/conditional", http.Header{
			"Accept-Encoding": {"gzip"},
			"If-None-Match":   {`"deadbeef:gz"`},
		})
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" || rec.Header().Get("ETag") != gzTag {
			t.Fatalf("mismatched tag: code=%d ce=%q etag=%q", rec.Code, rec.Header().Get("Content-Encoding"), rec.Header().Get("ETag"))
		}
		if seenINM != `"deadbeef", "deadbeef:gz"` {
			t.Fatalf("handler saw If-None-Match %q", seenINM)
		}
		if decoded := apiGzipDecode(t, rec.Body.Bytes()); !bytes.Equal(decoded, body) {
			t.Fatal("mismatched gz tag body mismatch")
		}
	})

	t.Run("identity conditional 304", func(t *testing.T) {
		seenINM = ""
		rec := apiGzipRun(handler, http.MethodGet, "/api/conditional", http.Header{"If-None-Match": {etag}})
		if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 || rec.Header().Get("ETag") != etag ||
			rec.Header().Get("Content-Encoding") != "" || rec.Header().Get("Content-Length") != "" {
			t.Fatalf("identity 304: code=%d len=%d etag=%q ce=%q cl=%q",
				rec.Code, rec.Body.Len(), rec.Header().Get("ETag"), rec.Header().Get("Content-Encoding"), rec.Header().Get("Content-Length"))
		}
		if seenINM != etag {
			t.Fatalf("handler saw If-None-Match %q, want %q", seenINM, etag)
		}
		if !apiGzipVaryHas(rec.Header(), "Accept-Encoding") || !apiGzipVaryHas(rec.Header(), "Authorization") || !apiGzipVaryHas(rec.Header(), "Cookie") {
			t.Fatalf("identity 304 Vary incomplete: %v", rec.Header())
		}
	})

	t.Run("q=0 does not rewrite", func(t *testing.T) {
		seenINM = ""
		rec := apiGzipRun(handler, http.MethodGet, "/api/conditional", http.Header{
			"Accept-Encoding": {"gzip;q=0"},
			"If-None-Match":   {gzTag},
		})
		if seenINM != gzTag {
			t.Fatalf("q=0 rewrote If-None-Match to %q", seenINM)
		}
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" ||
			rec.Header().Get("ETag") != etag || !bytes.Equal(rec.Body.Bytes(), body) {
			t.Fatalf("q=0 conditional: code=%d ce=%q etag=%q", rec.Code, rec.Header().Get("Content-Encoding"), rec.Header().Get("ETag"))
		}
	})

	t.Run("request header copy preserved", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/conditional", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		req.Header.Set("If-None-Match", gzTag)
		rec := httptest.NewRecorder()
		apiGzipMiddleware(handler).ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified || rec.Header().Get("ETag") != gzTag {
			t.Fatalf("direct request: code=%d etag=%q", rec.Code, rec.Header().Get("ETag"))
		}
		if got := req.Header.Get("If-None-Match"); got != gzTag {
			t.Fatalf("middleware mutated original request header to %q", got)
		}
	})
}

func TestRewriteGzipIfNoneMatch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		in     []string
		out    []string
		cached []string
		change bool
	}{
		{
			name:   "strong",
			in:     []string{`"abc:gz"`},
			out:    []string{`"abc", "abc:gz"`},
			cached: []string{`"abc"`},
			change: true,
		},
		{
			name:   "weak and list",
			in:     []string{`W/"abc:gz", "other", "def:gz"`},
			out:    []string{`W/"abc", W/"abc:gz", "other", "def", "def:gz"`},
			cached: []string{`"abc"`, `"def"`},
			change: true,
		},
		{
			name:   "comma inside tag",
			in:     []string{`"a,b:gz"`},
			out:    []string{`"a,b", "a,b:gz"`},
			cached: []string{`"a,b"`},
			change: true,
		},
		{
			name:   "unmodified",
			in:     []string{`"abc", *`},
			out:    []string{`"abc", *`},
			cached: nil,
			change: false,
		},
		{
			name:   "multiple header lines",
			in:     []string{`"abc:gz"`, `"def", W/"ghi:gz"`},
			out:    []string{`"abc", "abc:gz"`, `"def", W/"ghi", W/"ghi:gz"`},
			cached: []string{`"abc"`, `"ghi"`},
			change: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, cached, changed := rewriteGzipIfNoneMatch(tc.in)
			if changed != tc.change || !slices.Equal(out, tc.out) {
				t.Fatalf("got out=%q changed=%v, want out=%q changed=%v", out, changed, tc.out, tc.change)
			}
			if len(cached) != len(tc.cached) {
				t.Fatalf("cached = %v, want bases %v", cached, tc.cached)
			}
			for _, base := range tc.cached {
				if _, ok := cached[base]; !ok {
					t.Fatalf("cached = %v missing %q", cached, base)
				}
			}
		})
	}
}

func TestAPIGzipSkipAndPassthrough(t *testing.T) {
	t.Parallel()

	t.Run("q=0 stays plain", func(t *testing.T) {
		rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]string{"data": strings.Repeat("xyz", 1000)})
		}), http.MethodGet, "/api/q0", http.Header{"Accept-Encoding": {"gzip;q=0"}})
		if rec.Header().Get("Content-Encoding") != "" || !strings.Contains(rec.Body.String(), strings.Repeat("xyz", 1000)) {
			t.Fatalf("q=0: ce=%q len=%d", rec.Header().Get("Content-Encoding"), rec.Body.Len())
		}
		if !apiGzipVaryHas(rec.Header(), "Accept-Encoding") {
			t.Fatalf("q=0 compressible response must vary: %v", rec.Header())
		}
	})

	t.Run("HEAD stays plain", func(t *testing.T) {
		body, etag := apiGzipConditionalFixture()
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeConditionalJSONBytes(w, r, body, etag)
		})
		rec := apiGzipRun(handler, http.MethodHead, "/api/head", gzipRequestHeader())
		if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("Content-Encoding") != "" ||
			rec.Header().Get("ETag") != etag || rec.Header().Get("Content-Length") != fmt.Sprint(len(body)) {
			t.Fatalf("HEAD: code=%d len=%d ce=%q etag=%q cl=%q", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Encoding"), rec.Header().Get("ETag"), rec.Header().Get("Content-Length"))
		}
		if !apiGzipVaryHas(rec.Header(), "Accept-Encoding") {
			t.Fatalf("HEAD compressible response must vary: %v", rec.Header())
		}
	})

	t.Run("Range stays plain", func(t *testing.T) {
		body, etag := apiGzipConditionalFixture()
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeConditionalJSONBytes(w, r, body, etag)
		})
		rec := apiGzipRun(handler, http.MethodGet, "/api/range", http.Header{
			"Accept-Encoding": {"gzip"},
			"Range":           {"bytes=0-9"},
		})
		if rec.Code != http.StatusPartialContent || rec.Header().Get("Content-Encoding") != "" ||
			rec.Header().Get("Content-Length") != "10" || !bytes.Equal(rec.Body.Bytes(), body[:10]) ||
			rec.Header().Get("ETag") != etag {
			t.Fatalf("Range: code=%d ce=%q cl=%q len=%d etag=%q", rec.Code, rec.Header().Get("Content-Encoding"), rec.Header().Get("Content-Length"), rec.Body.Len(), rec.Header().Get("ETag"))
		}
	})

	t.Run("binary and stream types stay plain", func(t *testing.T) {
		payload := bytes.Repeat([]byte("abcdefgh"), 256)
		for _, ct := range []string{
			"text/event-stream",
			"text/event-stream; charset=utf-8",
			"image/png",
			"image/svg+xml",
			"audio/mpeg",
			"video/mp4",
			"application/octet-stream",
			"application/zip",
			"application/gzip",
		} {
			t.Run(ct, func(t *testing.T) {
				rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", ct)
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(payload)
				}), http.MethodGet, "/api/type", gzipRequestHeader())
				if rec.Header().Get("Content-Encoding") != "" || !bytes.Equal(rec.Body.Bytes(), payload) {
					t.Fatalf("%s: ce=%q len=%d", ct, rec.Header().Get("Content-Encoding"), rec.Body.Len())
				}
				if apiGzipVaryHas(rec.Header(), "Accept-Encoding") {
					t.Fatalf("%s must not vary on Accept-Encoding: %v", ct, rec.Header())
				}
			})
		}
	})

	t.Run("SSE flush passthrough", func(t *testing.T) {
		payload := []byte("data: " + strings.Repeat("x", 2048) + "\n\n")
		rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}), http.MethodGet, "/api/events-sse", gzipRequestHeader())
		if rec.Header().Get("Content-Encoding") != "" || !bytes.Equal(rec.Body.Bytes(), payload) || !rec.Flushed {
			t.Fatalf("SSE: ce=%q flushed=%v len=%d", rec.Header().Get("Content-Encoding"), rec.Flushed, rec.Body.Len())
		}
	})

	t.Run("non-200 stays plain", func(t *testing.T) {
		payload := bytes.Repeat([]byte("e"), 4096)
		rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write(payload)
		}), http.MethodGet, "/api/error", gzipRequestHeader())
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Content-Encoding") != "" || !bytes.Equal(rec.Body.Bytes(), payload) {
			t.Fatalf("400: code=%d ce=%q len=%d", rec.Code, rec.Header().Get("Content-Encoding"), rec.Body.Len())
		}
		if apiGzipVaryHas(rec.Header(), "Accept-Encoding") {
			t.Fatalf("non-200 must not add Accept-Encoding Vary: %v", rec.Header())
		}
	})

	t.Run("preset Content-Encoding stays", func(t *testing.T) {
		payload := bytes.Repeat([]byte("p"), 2048)
		rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Content-Encoding", "br")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}), http.MethodGet, "/api/preencoded", gzipRequestHeader())
		if rec.Header().Get("Content-Encoding") != "br" || !bytes.Equal(rec.Body.Bytes(), payload) {
			t.Fatalf("preset CE: ce=%q len=%d", rec.Header().Get("Content-Encoding"), rec.Body.Len())
		}
	})

	t.Run("skipped paths and upgrades", func(t *testing.T) {
		payload := bytes.Repeat([]byte("s"), 2048)
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		})
		for _, tc := range []struct {
			name string
			path string
			hdr  http.Header
		}{
			{name: "events", path: "/api/events", hdr: gzipRequestHeader()},
			{name: "non-api", path: "/other", hdr: gzipRequestHeader()},
			{name: "upgrade", path: "/api/ws", hdr: http.Header{"Accept-Encoding": {"gzip"}, "Upgrade": {"websocket"}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := apiGzipRun(handler, http.MethodGet, tc.path, tc.hdr)
				if rec.Header().Get("Content-Encoding") != "" || !bytes.Equal(rec.Body.Bytes(), payload) {
					t.Fatalf("%s: ce=%q len=%d", tc.name, rec.Header().Get("Content-Encoding"), rec.Body.Len())
				}
				if apiGzipVaryHas(rec.Header(), "Accept-Encoding") {
					t.Fatalf("%s must not be wrapped: %v", tc.name, rec.Header())
				}
			})
		}
	})

	t.Run("Vary merged and deduplicated", func(t *testing.T) {
		payload := bytes.Repeat([]byte("v"), 2048)
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Vary", "Authorization, Cookie")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		})
		rec := apiGzipRun(handler, http.MethodGet, "/api/vary", gzipRequestHeader())
		for _, token := range []string{"Authorization", "Cookie", "Accept-Encoding"} {
			if !apiGzipVaryHas(rec.Header(), token) {
				t.Fatalf("Vary missing %s: %v", token, rec.Header())
			}
		}
		if apiGzipVaryCount(rec.Header(), "Accept-Encoding") != 1 {
			t.Fatalf("duplicate Accept-Encoding: %v", rec.Header())
		}

		existing := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Vary", "Accept-Encoding")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}), http.MethodGet, "/api/vary", gzipRequestHeader())
		if apiGzipVaryCount(existing.Header(), "Accept-Encoding") != 1 {
			t.Fatalf("existing Accept-Encoding duplicated: %v", existing.Header())
		}
	})

	t.Run("sniffed compressible body", func(t *testing.T) {
		payload := []byte(`{"data":"` + strings.Repeat("q", 1500) + `"}` + "\n")
		rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}), http.MethodGet, "/api/nosniff", gzipRequestHeader())
		if rec.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("sniffed compressible: ce=%q", rec.Header().Get("Content-Encoding"))
		}
		if decoded := apiGzipDecode(t, rec.Body.Bytes()); !bytes.Equal(decoded, payload) {
			t.Fatal("sniffed compressible body mismatch")
		}
	})

	t.Run("sniffed binary body stays plain", func(t *testing.T) {
		payload := bytes.Repeat([]byte{0x00, 0x01, 0x02, 0x03}, 600)
		rec := apiGzipRun(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}), http.MethodGet, "/api/binary", gzipRequestHeader())
		if rec.Header().Get("Content-Encoding") != "" || !bytes.Equal(rec.Body.Bytes(), payload) {
			t.Fatalf("sniffed binary: ce=%q len=%d", rec.Header().Get("Content-Encoding"), rec.Body.Len())
		}
	})
}

type apiGzipHijackRecorder struct {
	*httptest.ResponseRecorder
	conn     net.Conn
	rw       *bufio.ReadWriter
	hijacked bool
}

func (w *apiGzipHijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.hijacked = true
	return w.conn, w.rw, nil
}

func TestAPIGzipHijackAndUnwrap(t *testing.T) {
	t.Parallel()
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()
	buffered := bufio.NewReadWriter(bufio.NewReader(serverConn), bufio.NewWriter(serverConn))
	underlying := &apiGzipHijackRecorder{ResponseRecorder: httptest.NewRecorder(), conn: serverConn, rw: buffered}

	var gotConn net.Conn
	var gotRW *bufio.ReadWriter
	var gotErr error
	var unwrapped http.ResponseWriter
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("wrapped writer does not implement http.Hijacker")
			return
		}
		if u, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok {
			unwrapped = u.Unwrap()
		} else {
			t.Error("wrapped writer does not implement Unwrap")
		}
		gotConn, gotRW, gotErr = hj.Hijack()
	})

	req := httptest.NewRequest(http.MethodGet, "/api/hijack", nil)
	apiGzipMiddleware(handler).ServeHTTP(underlying, req)
	if gotErr != nil || gotConn != serverConn || gotRW != buffered {
		t.Fatalf("Hijack passthrough: conn=%v rw=%v err=%v", gotConn == serverConn, gotRW == buffered, gotErr)
	}
	if !underlying.hijacked {
		t.Fatal("underlying writer Hijack was not called")
	}
	if unwrapped != underlying {
		t.Fatal("Unwrap did not return the underlying writer")
	}
}

type apiGzipReaderFromRecorder struct {
	*httptest.ResponseRecorder
	readFromCalls int
}

func (w *apiGzipReaderFromRecorder) ReadFrom(r io.Reader) (int64, error) {
	w.readFromCalls++
	return io.Copy(w.ResponseRecorder, r)
}

type apiGzipReaderOnly struct{ io.Reader }

func TestAPIGzipReadFrom(t *testing.T) {
	t.Parallel()
	payload := bytes.Repeat([]byte("0123456789abcdef"), 200)
	run := func(contentType string, gzipHeader http.Header) *apiGzipReaderFromRecorder {
		underlying := &apiGzipReaderFromRecorder{ResponseRecorder: httptest.NewRecorder()}
		req := httptest.NewRequest(http.MethodGet, "/api/download", nil)
		for k, values := range gzipHeader {
			for _, v := range values {
				req.Header.Add(k, v)
			}
		}
		apiGzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(http.StatusOK)
			if _, err := io.Copy(w, apiGzipReaderOnly{bytes.NewReader(payload)}); err != nil {
				t.Errorf("io.Copy: %v", err)
			}
		})).ServeHTTP(underlying, req)
		return underlying
	}

	plain := run("application/octet-stream", gzipRequestHeader())
	if plain.readFromCalls != 1 || plain.Header().Get("Content-Encoding") != "" || !bytes.Equal(plain.Body.Bytes(), payload) {
		t.Fatalf("octet-stream passthrough: readFrom=%d ce=%q len=%d", plain.readFromCalls, plain.Header().Get("Content-Encoding"), plain.Body.Len())
	}

	identity := run("application/json; charset=utf-8", nil)
	if identity.readFromCalls != 1 || identity.Header().Get("Content-Encoding") != "" || !bytes.Equal(identity.Body.Bytes(), payload) {
		t.Fatalf("identity json: readFrom=%d ce=%q len=%d", identity.readFromCalls, identity.Header().Get("Content-Encoding"), identity.Body.Len())
	}

	zipped := run("application/json; charset=utf-8", gzipRequestHeader())
	if zipped.readFromCalls != 0 || zipped.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip json: readFrom=%d ce=%q", zipped.readFromCalls, zipped.Header().Get("Content-Encoding"))
	}
	if decoded := apiGzipDecode(t, zipped.Body.Bytes()); !bytes.Equal(decoded, payload) {
		t.Fatal("gzip ReadFrom body mismatch")
	}
}

type apiGzipErrorWriter struct {
	*httptest.ResponseRecorder
	writeErr error
	flushErr error
	writes   int
	flushes  int
}

func (w *apiGzipErrorWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return w.ResponseRecorder.Write(p)
}

func (w *apiGzipErrorWriter) FlushError() error {
	w.flushes++
	return w.flushErr
}

func TestAPIGzipFlushErrorPropagation(t *testing.T) {
	t.Parallel()
	writeErr := errors.New("underlying write failed")
	flushErr := errors.New("underlying flush failed")
	run := func(payload []byte, writer *apiGzipErrorWriter) error {
		var flushGot error
		req := httptest.NewRequest(http.MethodGet, "/api/flush-error", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		apiGzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if len(payload) > 0 {
				if _, err := w.Write(payload); err != nil {
					t.Errorf("handler Write: %v", err)
				}
			}
			flushGot = http.NewResponseController(w).Flush()
		})).ServeHTTP(writer, req)
		return flushGot
	}

	small := []byte(`{"ok":true}` + "\n")
	large := bytes.Repeat([]byte("z"), 2048)

	t.Run("buffered write error", func(t *testing.T) {
		writer := &apiGzipErrorWriter{ResponseRecorder: httptest.NewRecorder(), writeErr: writeErr}
		if err := run(small, writer); !errors.Is(err, writeErr) {
			t.Fatalf("FlushError = %v, want %v", err, writeErr)
		}
		if writer.flushes != 0 {
			t.Fatalf("underlying flush called %d times after write failure", writer.flushes)
		}
	})

	t.Run("buffered flush error", func(t *testing.T) {
		writer := &apiGzipErrorWriter{ResponseRecorder: httptest.NewRecorder(), flushErr: flushErr}
		if err := run(small, writer); !errors.Is(err, flushErr) {
			t.Fatalf("FlushError = %v, want %v", err, flushErr)
		}
		if writer.flushes != 1 || writer.writes == 0 {
			t.Fatalf("underlying writes=%d flushes=%d", writer.writes, writer.flushes)
		}
		if !bytes.Equal(writer.Body.Bytes(), small) {
			t.Fatalf("flushed plaintext body = %q, want %q", writer.Body.Bytes(), small)
		}
	})

	t.Run("gzip flush error", func(t *testing.T) {
		writer := &apiGzipErrorWriter{ResponseRecorder: httptest.NewRecorder(), flushErr: flushErr}
		if err := run(large, writer); !errors.Is(err, flushErr) {
			t.Fatalf("FlushError = %v, want %v", err, flushErr)
		}
		if writer.flushes != 1 || writer.writes == 0 {
			t.Fatalf("underlying writes=%d flushes=%d", writer.writes, writer.flushes)
		}
		if writer.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("Content-Encoding = %q", writer.Header().Get("Content-Encoding"))
		}
	})

	t.Run("success", func(t *testing.T) {
		writer := &apiGzipErrorWriter{ResponseRecorder: httptest.NewRecorder()}
		if err := run(small, writer); err != nil {
			t.Fatalf("FlushError = %v, want nil", err)
		}
		if writer.flushes != 1 || !bytes.Equal(writer.Body.Bytes(), small) {
			t.Fatalf("writes=%d flushes=%d body=%q", writer.writes, writer.flushes, writer.Body.Bytes())
		}
	})
}

func TestAPIGzipHeadConditional304(t *testing.T) {
	t.Parallel()
	body, etag := apiGzipConditionalFixture()
	gzTag, ok := gzipETag(etag)
	if !ok {
		t.Fatalf("gzipETag(%q) failed", etag)
	}
	var seenINM string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenINM = r.Header.Get("If-None-Match")
		writeConditionalJSONBytes(w, r, body, etag)
	})

	rec := apiGzipRun(handler, http.MethodHead, "/api/head-conditional", http.Header{
		"Accept-Encoding": {"gzip"},
		"If-None-Match":   {gzTag},
	})
	if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 ||
		rec.Header().Get("Content-Encoding") != "" || rec.Header().Get("Content-Length") != "" ||
		rec.Header().Get("ETag") != gzTag {
		t.Fatalf("HEAD 304: code=%d len=%d ce=%q cl=%q etag=%q",
			rec.Code, rec.Body.Len(), rec.Header().Get("Content-Encoding"), rec.Header().Get("Content-Length"), rec.Header().Get("ETag"))
	}
	if seenINM != etag+", "+gzTag {
		t.Fatalf("HEAD handler saw If-None-Match %q, want %q", seenINM, etag+", "+gzTag)
	}
	if !apiGzipVaryHas(rec.Header(), "Accept-Encoding") {
		t.Fatalf("HEAD 304 Vary missing Accept-Encoding: %v", rec.Header())
	}

	weak := apiGzipRun(handler, http.MethodHead, "/api/head-conditional", http.Header{
		"Accept-Encoding": {"gzip"},
		"If-None-Match":   {`W/` + gzTag},
	})
	if weak.Code != http.StatusNotModified || weak.Body.Len() != 0 || weak.Header().Get("ETag") != gzTag ||
		seenINM != `W/`+etag+`, W/`+gzTag {
		t.Fatalf("HEAD weak 304: code=%d len=%d etag=%q seenINM=%q", weak.Code, weak.Body.Len(), weak.Header().Get("ETag"), seenINM)
	}

	plain := apiGzipRun(handler, http.MethodHead, "/api/head-conditional", gzipRequestHeader())
	if plain.Code != http.StatusOK || plain.Body.Len() != 0 || plain.Header().Get("Content-Encoding") != "" ||
		plain.Header().Get("ETag") != etag || plain.Header().Get("Content-Length") != fmt.Sprint(len(body)) {
		t.Fatalf("HEAD 200: code=%d len=%d ce=%q etag=%q cl=%q",
			plain.Code, plain.Body.Len(), plain.Header().Get("Content-Encoding"), plain.Header().Get("ETag"), plain.Header().Get("Content-Length"))
	}
}

func TestAPIGzipNativeGzETagConditional304(t *testing.T) {
	t.Parallel()
	body := []byte(`{"native":"` + strings.Repeat("z", 1500) + `"}` + "\n")
	const nativeTag = `"custom:gz"`
	var seenINM string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenINM = r.Header.Get("If-None-Match")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "private, no-cache")
		w.Header().Set("ETag", nativeTag)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	})

	first := apiGzipRun(handler, http.MethodGet, "/api/ext/native", gzipRequestHeader())
	if first.Code != http.StatusOK || first.Header().Get("Content-Encoding") != "gzip" ||
		first.Header().Get("ETag") != nativeTag {
		t.Fatalf("first: code=%d ce=%q etag=%q", first.Code, first.Header().Get("Content-Encoding"), first.Header().Get("ETag"))
	}
	if decoded := apiGzipDecode(t, first.Body.Bytes()); !bytes.Equal(decoded, body) {
		t.Fatal("first body mismatch")
	}

	second := apiGzipRun(handler, http.MethodGet, "/api/ext/native", http.Header{
		"Accept-Encoding": {"gzip"},
		"If-None-Match":   {nativeTag},
	})
	if second.Code != http.StatusNotModified || second.Body.Len() != 0 ||
		second.Header().Get("Content-Encoding") != "" || second.Header().Get("Content-Length") != "" ||
		second.Header().Get("ETag") != nativeTag {
		t.Fatalf("second: code=%d len=%d ce=%q cl=%q etag=%q",
			second.Code, second.Body.Len(), second.Header().Get("Content-Encoding"), second.Header().Get("Content-Length"), second.Header().Get("ETag"))
	}
	if seenINM != `"custom", "custom:gz"` {
		t.Fatalf("native handler saw If-None-Match %q", seenINM)
	}
}

type apiGzipTestRegistrar struct{}

func (apiGzipTestRegistrar) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/gzip-test/small", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"ok": "yes"})
	})
	mux.HandleFunc("GET /api/gzip-test/large", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"data": strings.Repeat("0123456789abcdef", 200)})
	})
	mux.HandleFunc("GET /api/gzip-test/conditional", func(w http.ResponseWriter, r *http.Request) {
		body, etag := apiGzipConditionalFixture()
		writeConditionalJSONBytes(w, r, body, etag)
	})
	mux.HandleFunc("GET /api/gzip-test/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_ = writeSessionViews(w, slices.Values(apiGzipTestRows(400, 8)))
	})
}

func TestAPIGzipServerWiring(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newHandlerEnv(t, New, apiGzipTestRegistrar{})
	gzipOpt := func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip") }

	small := e.do(http.MethodGet, "/api/gzip-test/small", nil, bearer, gzipOpt)
	if small.Code != http.StatusOK || small.Header().Get("Content-Encoding") != "" ||
		!strings.Contains(small.Body.String(), `"ok":"yes"`) || !apiGzipVaryHas(small.Header(), "Accept-Encoding") {
		t.Fatalf("small: code=%d ce=%q vary=%v body=%q", small.Code, small.Header().Get("Content-Encoding"), small.Header(), small.Body.String())
	}

	plain := e.do(http.MethodGet, "/api/gzip-test/large", nil, bearer)
	large := e.do(http.MethodGet, "/api/gzip-test/large", nil, bearer, gzipOpt)
	if large.Code != http.StatusOK || large.Header().Get("Content-Encoding") != "gzip" ||
		!apiGzipVaryHas(large.Header(), "Accept-Encoding") || large.Header().Get("Content-Length") != "" {
		t.Fatalf("large: code=%d ce=%q cl=%q vary=%v", large.Code, large.Header().Get("Content-Encoding"), large.Header().Get("Content-Length"), large.Header())
	}
	if decoded := apiGzipDecode(t, large.Body.Bytes()); !bytes.Equal(decoded, plain.Body.Bytes()) {
		t.Fatal("large body mismatch")
	}

	body, etag := apiGzipConditionalFixture()
	gzTag, _ := gzipETag(etag)
	condPlain := e.do(http.MethodGet, "/api/gzip-test/conditional", nil, bearer)
	if condPlain.Header().Get("ETag") != etag || !bytes.Equal(condPlain.Body.Bytes(), body) {
		t.Fatalf("conditional plain: etag=%q len=%d", condPlain.Header().Get("ETag"), condPlain.Body.Len())
	}
	for _, token := range []string{"Authorization", "Cookie", "Accept-Encoding"} {
		if !apiGzipVaryHas(condPlain.Header(), token) {
			t.Fatalf("conditional plain Vary missing %s: %v", token, condPlain.Header())
		}
	}
	condGz := e.do(http.MethodGet, "/api/gzip-test/conditional", nil, bearer, gzipOpt)
	if condGz.Header().Get("Content-Encoding") != "gzip" || condGz.Header().Get("ETag") != gzTag {
		t.Fatalf("conditional gzip: ce=%q etag=%q", condGz.Header().Get("Content-Encoding"), condGz.Header().Get("ETag"))
	}
	if decoded := apiGzipDecode(t, condGz.Body.Bytes()); !bytes.Equal(decoded, body) {
		t.Fatal("conditional gzip body mismatch")
	}
	notModified := e.do(http.MethodGet, "/api/gzip-test/conditional", nil, bearer, gzipOpt, func(r *http.Request) {
		r.Header.Set("If-None-Match", gzTag)
	})
	if notModified.Code != http.StatusNotModified || notModified.Body.Len() != 0 ||
		notModified.Header().Get("Content-Encoding") != "" || notModified.Header().Get("Content-Length") != "" ||
		notModified.Header().Get("ETag") != gzTag {
		t.Fatalf("conditional 304: code=%d len=%d ce=%q cl=%q etag=%q",
			notModified.Code, notModified.Body.Len(), notModified.Header().Get("Content-Encoding"), notModified.Header().Get("Content-Length"), notModified.Header().Get("ETag"))
	}

	streamPlain := e.do(http.MethodGet, "/api/gzip-test/stream", nil, bearer)
	streamGz := e.do(http.MethodGet, "/api/gzip-test/stream", nil, bearer, gzipOpt)
	if streamGz.Code != http.StatusOK || streamGz.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("stream: code=%d ce=%q", streamGz.Code, streamGz.Header().Get("Content-Encoding"))
	}
	if decoded := apiGzipDecode(t, streamGz.Body.Bytes()); !bytes.Equal(decoded, streamPlain.Body.Bytes()) {
		t.Fatal("stream body mismatch")
	}

	// Multi-line Accept-Encoding headers: explicit gzip;q=0 on line 2 overrides * on line 1,
	// and gzip on line 2 after br on line 1 enables compression + 304 :gz revalidation.
	refusedMulti := e.do(http.MethodGet, "/api/gzip-test/large", nil, bearer, func(r *http.Request) {
		r.Header.Add("Accept-Encoding", "*")
		r.Header.Add("Accept-Encoding", "gzip;q=0")
	})
	if refusedMulti.Code != http.StatusOK || refusedMulti.Header().Get("Content-Encoding") != "" {
		t.Fatalf("multi-line gzip;q=0: code=%d ce=%q", refusedMulti.Code, refusedMulti.Header().Get("Content-Encoding"))
	}
	acceptedMulti304 := e.do(http.MethodGet, "/api/gzip-test/conditional", nil, bearer, func(r *http.Request) {
		r.Header.Add("Accept-Encoding", "br")
		r.Header.Add("Accept-Encoding", "gzip")
		r.Header.Set("If-None-Match", gzTag)
	})
	if acceptedMulti304.Code != http.StatusNotModified || acceptedMulti304.Header().Get("ETag") != gzTag {
		t.Fatalf("multi-line br+gzip 304: code=%d etag=%q", acceptedMulti304.Code, acceptedMulti304.Header().Get("ETag"))
	}
}
