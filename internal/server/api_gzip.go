package server

import (
	"bufio"
	"compress/gzip"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
)

// apiGzipMinBytes is the smallest response body compressed by
// apiGzipMiddleware. Smaller API payloads are sent as plaintext so tiny
// responses never pay the CPU and framing cost of gzip.
const apiGzipMinBytes = 1024

// apiGzipMiddleware compresses eligible /api/ responses for clients that accept
// gzip. Responses below apiGzipMinBytes, non-200 responses, streams flushed
// before the threshold, and non-compressible content types pass through as
// plaintext. Compressible responses keep Vary: Accept-Encoding even when sent
// uncompressed so caches key the representation correctly. A gzip-encoded
// response's strong ETag gains a ":gz" suffix; matching If-None-Match tags are
// mapped back to the uncompressed validator before reaching the handler so
// conditional requests still return 304 without compressing the body.
func apiGzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api/events" || r.Header.Get("Upgrade") != "" {
			next.ServeHTTP(w, r)
			return
		}
		acceptsGz := acceptsGzip(strings.Join(r.Header.Values("Accept-Encoding"), ", "))
		gzipOK := r.Method != http.MethodHead && r.Header.Get("Range") == "" && acceptsGz
		var gzCached map[string]struct{}
		if acceptsGz && r.Header.Get("Range") == "" && len(r.Header.Values("If-None-Match")) > 0 {
			if rewritten, cached, changed := rewriteGzipIfNoneMatch(r.Header.Values("If-None-Match")); changed {
				gzCached = cached
				r2 := *r
				r2.Header = make(http.Header, len(r.Header))
				for k, v := range r.Header {
					r2.Header[k] = v
				}
				r2.Header["If-None-Match"] = rewritten
				r = &r2
			}
		}
		gw := &apiGzipResponseWriter{w: w, gzip: gzipOK, gzCached: gzCached}
		completed := false
		defer func() { gw.finish(completed) }()
		next.ServeHTTP(gw, r)
		completed = true
	})
}

// apiGzipResponseWriter buffers a small compressible body until it either
// reaches apiGzipMinBytes or ends, and otherwise forwards the response with a
// handful of cache-coherent header adjustments (Vary and ETag). It preserves
// Unwrap, Flush and Hijack for handlers and wrappers below it.
type apiGzipResponseWriter struct {
	w        http.ResponseWriter
	gzip     bool
	gzCached map[string]struct{}

	wroteHeader bool // WriteHeader or an implicit 200 has been recorded
	status      int
	buffering   bool // body is held until apiGzipMinBytes or handler end
	deferPlain  bool // plain 200 header deferred to sniff an empty Content-Type
	gzActive    bool
	zw          *gzip.Writer
	buf         []byte
}

func (rw *apiGzipResponseWriter) Header() http.Header { return rw.w.Header() }

func (rw *apiGzipResponseWriter) Unwrap() http.ResponseWriter { return rw.w }

func (rw *apiGzipResponseWriter) WriteHeader(code int) {
	if code >= 100 && code < 200 {
		rw.w.WriteHeader(code)
		if code == http.StatusSwitchingProtocols {
			rw.wroteHeader = true
			rw.status = code
		}
		return
	}
	if rw.wroteHeader {
		return
	}
	rw.wroteHeader = true
	rw.status = code
	h := rw.Header()
	if code == http.StatusNotModified {
		rw.prepare304(h)
		rw.w.WriteHeader(code)
		return
	}
	if code != http.StatusOK {
		rw.w.WriteHeader(code)
		return
	}
	if h.Get("Content-Encoding") != "" {
		rw.w.WriteHeader(code)
		return
	}
	ct := h.Get("Content-Type")
	if ct != "" && !apiCompressibleContentType(ct) {
		rw.w.WriteHeader(code)
		return
	}
	if rw.gzip && !smallContentLength(h) {
		rw.buffering = true
		return
	}
	if ct != "" {
		ensureVaryAcceptEncoding(h)
		rw.w.WriteHeader(code)
		return
	}
	// Content-Type is unset: defer the header until the first write can
	// determine whether the response is compressible (for Vary).
	rw.deferPlain = true
}

func (rw *apiGzipResponseWriter) Write(p []byte) (int, error) {
	if !rw.wroteHeader {
		rw.WriteHeader(http.StatusOK)
	}
	if rw.deferPlain {
		rw.deferPlain = false
		ct := rw.Header().Get("Content-Type")
		if ct != "" {
			if apiCompressibleContentType(ct) {
				ensureVaryAcceptEncoding(rw.Header())
			}
		} else if len(p) > 0 {
			sample := p
			if len(sample) > 512 {
				sample = sample[:512]
			}
			if apiCompressibleContentType(http.DetectContentType(sample)) {
				ensureVaryAcceptEncoding(rw.Header())
			}
		}
		rw.w.WriteHeader(rw.status)
	}
	if rw.gzActive {
		return rw.zw.Write(p)
	}
	if !rw.buffering {
		return rw.w.Write(p)
	}
	if len(rw.buf)+len(p) < apiGzipMinBytes {
		rw.buf = append(rw.buf, p...)
		return len(p), nil
	}
	if rw.Header().Get("Content-Encoding") != "" {
		return rw.emitPlainAndWrite(p)
	}
	if rw.Header().Get("Content-Type") == "" {
		sniffed := http.DetectContentType(combinedSample(rw.buf, p))
		if !apiCompressibleContentType(sniffed) {
			rw.Header().Set("Content-Type", sniffed)
			return rw.emitPlainAndWrite(p)
		}
		rw.Header().Set("Content-Type", sniffed)
	} else if ct := rw.Header().Get("Content-Type"); !apiCompressibleContentType(ct) {
		return rw.emitPlainAndWrite(p)
	}
	return rw.startGzipAndWrite(p)
}

func (rw *apiGzipResponseWriter) emitPlainAndWrite(p []byte) (int, error) {
	rw.buffering = false
	rw.w.WriteHeader(rw.status)
	if len(rw.buf) > 0 {
		buf := rw.buf
		rw.buf = nil
		if _, err := rw.w.Write(buf); err != nil {
			return 0, err
		}
	}
	return rw.w.Write(p)
}

func (rw *apiGzipResponseWriter) startGzipAndWrite(p []byte) (int, error) {
	rw.buffering = false
	h := rw.Header()
	ensureVaryAcceptEncoding(h)
	h.Del("Content-Length")
	if h.Get("Content-Encoding") == "" {
		h.Set("Content-Encoding", "gzip")
	}
	if etag := h.Get("ETag"); etag != "" {
		if gzTag, ok := gzipETag(etag); ok {
			h.Set("ETag", gzTag)
		}
	}
	rw.w.WriteHeader(rw.status)
	zw := gzipWriterPool.Get().(*gzip.Writer)
	zw.Reset(rw.w)
	rw.zw = zw
	rw.gzActive = true
	if len(rw.buf) > 0 {
		buf := rw.buf
		rw.buf = nil
		if _, err := zw.Write(buf); err != nil {
			return 0, err
		}
	}
	return zw.Write(p)
}

// FlushError flushes buffered or gzip-encoded bytes and reports the first
// error from the gzip writer, buffered plain write, or underlying flusher.
// http.NewResponseController prefers this method so streaming handlers can
// detect a disconnected client.
func (rw *apiGzipResponseWriter) FlushError() error {
	if !rw.wroteHeader {
		rw.WriteHeader(http.StatusOK)
	}
	switch {
	case rw.gzActive:
		if err := rw.zw.Flush(); err != nil {
			return err
		}
	case rw.buffering:
		// The handler flushed before the body reached the compression
		// threshold, so this is a live small-frame stream: stay plaintext.
		rw.buffering = false
		if err := rw.emitBufferedPlain(); err != nil {
			return err
		}
	case rw.deferPlain:
		rw.deferPlain = false
		if apiCompressibleContentType(rw.Header().Get("Content-Type")) {
			ensureVaryAcceptEncoding(rw.Header())
		}
		rw.w.WriteHeader(rw.status)
	}
	return http.NewResponseController(rw.w).Flush()
}

func (rw *apiGzipResponseWriter) Flush() { _ = rw.FlushError() }

// ReadFrom keeps the underlying writer's fast path (for example sendfile for
// downloads) when the response passes through uncompressed, and otherwise
// feeds the body through Write so buffering and gzip still apply.
func (rw *apiGzipResponseWriter) ReadFrom(r io.Reader) (int64, error) {
	if !rw.wroteHeader {
		rw.WriteHeader(http.StatusOK)
	}
	if !rw.buffering && !rw.deferPlain && !rw.gzActive {
		if rf, ok := rw.w.(io.ReaderFrom); ok {
			return rf.ReadFrom(r)
		}
	}
	return io.Copy(apiGzipWriterOnly{rw}, r)
}

type apiGzipWriterOnly struct{ w io.Writer }

func (w apiGzipWriterOnly) Write(p []byte) (int, error) { return w.w.Write(p) }

func (rw *apiGzipResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(rw.w).Hijack()
	if err == nil {
		rw.buffering = false
		rw.buf = nil
		rw.deferPlain = false
	}
	return conn, brw, err
}

func (rw *apiGzipResponseWriter) finish(completed bool) {
	if rw.gzActive {
		zw := rw.zw
		rw.zw = nil
		rw.gzActive = false
		if completed {
			_ = zw.Close()
		}
		zw.Reset(io.Discard)
		gzipWriterPool.Put(zw)
	}
	if !completed {
		rw.buffering = false
		rw.deferPlain = false
		return
	}
	switch {
	case rw.buffering:
		rw.buffering = false
		_ = rw.emitBufferedPlain()
	case rw.deferPlain:
		rw.deferPlain = false
		if apiCompressibleContentType(rw.Header().Get("Content-Type")) {
			ensureVaryAcceptEncoding(rw.Header())
		}
		rw.w.WriteHeader(rw.status)
	}
}

func (rw *apiGzipResponseWriter) emitBufferedPlain() error {
	h := rw.Header()
	ct := h.Get("Content-Type")
	if ct == "" {
		if len(rw.buf) > 0 {
			sample := rw.buf
			if len(sample) > 512 {
				sample = sample[:512]
			}
			if apiCompressibleContentType(http.DetectContentType(sample)) {
				ensureVaryAcceptEncoding(h)
			}
		}
	} else if apiCompressibleContentType(ct) {
		ensureVaryAcceptEncoding(h)
	}
	rw.w.WriteHeader(rw.status)
	if len(rw.buf) > 0 {
		buf := rw.buf
		rw.buf = nil
		if _, err := rw.w.Write(buf); err != nil {
			return err
		}
	}
	return nil
}

// prepare304 keeps a Not Modified response free of body framing headers, makes
// caches key the representation, and restores the client's ":gz" ETag when
// that was the validator that matched the uncompressed strong tag.
func (rw *apiGzipResponseWriter) prepare304(h http.Header) {
	h.Del("Content-Encoding")
	h.Del("Content-Length")
	ensureVaryAcceptEncoding(h)
	etag := h.Get("ETag")
	if etag == "" {
		return
	}
	if _, ok := rw.gzCached[etag]; ok {
		if gzTag, ok := gzipETag(etag); ok {
			h.Set("ETag", gzTag)
		}
	}
}

func smallContentLength(h http.Header) bool {
	cl := h.Get("Content-Length")
	if cl == "" {
		return false
	}
	n, err := strconv.ParseInt(cl, 10, 64)
	return err == nil && n >= 0 && n < apiGzipMinBytes
}

func combinedSample(buf, p []byte) []byte {
	var sample [512]byte
	n := copy(sample[:], buf)
	if n < len(sample) {
		n += copy(sample[n:], p)
	}
	return sample[:n]
}

// gzipETag returns the gzip representation tag for a strong ETag. Weak tags
// and tags already marked ":gz" are returned unchanged and reported false.
func gzipETag(etag string) (string, bool) {
	if len(etag) < 3 || etag[0] != '"' || etag[len(etag)-1] != '"' || strings.HasSuffix(etag, `:gz"`) {
		return "", false
	}
	return etag[:len(etag)-1] + `:gz"`, true
}

// rewriteGzipIfNoneMatch maps ":gz" representation tags in If-None-Match back
// to the uncompressed strong validators generated by downstream handlers. It
// preserves the tag list and any W/ prefix, and returns the set of downstream
// validators that matched a client ":gz" tag.
func rewriteGzipIfNoneMatch(values []string) ([]string, map[string]struct{}, bool) {
	out := make([]string, len(values))
	cached := make(map[string]struct{})
	changed := false
	for i, value := range values {
		rewritten, bases, ok := rewriteGzipIfNoneMatchValue(value)
		out[i] = rewritten
		if !ok {
			continue
		}
		changed = true
		for _, base := range bases {
			cached[base] = struct{}{}
		}
	}
	if !changed {
		return values, nil, false
	}
	return out, cached, true
}

func rewriteGzipIfNoneMatchValue(value string) (string, []string, bool) {
	var b strings.Builder
	var bases []string
	changed := false
	for i := 0; i < len(value); {
		rel := strings.IndexByte(value[i:], '"')
		if rel < 0 {
			b.WriteString(value[i:])
			break
		}
		q := i + rel
		start := q
		weak := false
		if q >= i+2 && value[q-2] == 'W' && value[q-1] == '/' {
			start = q - 2
			weak = true
		}
		if start != 0 && value[start-1] != ',' && value[start-1] != ' ' && value[start-1] != '\t' {
			b.WriteString(value[i : q+1])
			i = q + 1
			continue
		}
		endRel := strings.IndexByte(value[q+1:], '"')
		if endRel < 0 {
			b.WriteString(value[i:])
			break
		}
		end := q + 1 + endRel
		opaque := value[q+1 : end]
		base := strings.TrimSuffix(opaque, ":gz")
		if base == opaque || base == "" {
			b.WriteString(value[i : end+1])
			i = end + 1
			continue
		}
		b.WriteString(value[i:start])
		if weak {
			b.WriteString("W/")
		}
		b.WriteByte('"')
		b.WriteString(base)
		b.WriteByte('"')
		b.WriteString(", ")
		b.WriteString(value[start : end+1])
		bases = append(bases, `"`+base+`"`)
		changed = true
		i = end + 1
	}
	if !changed {
		return value, nil, false
	}
	return b.String(), bases, true
}

func ensureVaryAcceptEncoding(h http.Header) {
	values := h.Values("Vary")
	if len(values) == 0 {
		h.Set("Vary", "Accept-Encoding")
		return
	}
	var tokens []string
	seen := false
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if part == "*" {
				return
			}
			if strings.EqualFold(part, "Accept-Encoding") {
				seen = true
			}
			tokens = append(tokens, part)
		}
	}
	if seen {
		return
	}
	tokens = append(tokens, "Accept-Encoding")
	h.Set("Vary", strings.Join(tokens, ", "))
}

func apiCompressibleContentType(contentType string) bool {
	if contentType == "" {
		return false
	}
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mt = contentType
		if i := strings.IndexByte(mt, ';'); i >= 0 {
			mt = mt[:i]
		}
	}
	mt = strings.ToLower(strings.TrimSpace(mt))
	if mt == "" || mt == "text/event-stream" {
		return false
	}
	switch {
	case strings.HasPrefix(mt, "image/"),
		strings.HasPrefix(mt, "audio/"),
		strings.HasPrefix(mt, "video/"),
		strings.HasPrefix(mt, "font/"):
		return false
	}
	switch mt {
	case "application/octet-stream", "application/zip", "application/gzip", "application/x-gzip":
		return false
	case "application/json", "application/javascript", "application/xml", "application/wasm":
		return true
	}
	return strings.HasPrefix(mt, "text/") || strings.HasSuffix(mt, "+json") || strings.HasSuffix(mt, "+xml")
}
