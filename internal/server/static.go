package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"path"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// staticFiles serves the embedded web UI with explicit content types,
// strong ETags, and a CSP that keeps every resource on this origin.
//
// Scripts, styles, vendor files and the favicon are served only at the URL the
// page is given for them, "<path>?v=<hash of the content>", and cached for good
// (immutable): a reload, or a relaunch of the Mac app, asks the network for
// nothing but index.html, and an upgrade refetches just the files that changed.
// index.html is the one page that stays no-cache; its import map and its own
// links carry the hashes (see bindPage).
// ExtWebStyle is one extension stylesheet injected into index.html.
type ExtWebStyle struct {
	Href string `json:"href"`
	Cap  string `json:"cap,omitempty"`
}

// ExtBootEntry is one extension JS module entrypoint passed via #loom-boot.
type ExtBootEntry struct {
	ID    string `json:"id"`
	Entry string `json:"entry"`
}

type staticFiles struct {
	mu             sync.RWMutex
	files          map[string]*staticFile
	rawIndex       []byte
	cssBound       bool
	bootCSSLinks   []string
	hasBootCSS     bool
	preloadsBound  bool
	modulePreloads []string
	extImports     map[string]string
	extStyles      []ExtWebStyle
	extBoot        []ExtBootEntry
	// boot is what index.html carries for the first paint (see pageFile); nil
	// writes an empty object.
	boot func() map[string]any

	pageMu   sync.Mutex
	pageKey  string
	pageTmpl string
	page     *staticFile
}

type staticFile struct {
	data []byte
	etag string
	// gz is the lazily computed gzip of data for compressible kinds; nil until
	// a client asks for gzip, or when the kind does not compress (images, fonts)
	// or gzip did not make it smaller.
	gzOnce sync.Once
	gz     []byte
	gzEtag string
	kind   string
	// hash names the content in the URL of a hashed file; empty for the rest.
	hash string
	// scriptSrc is the CSP source list allowing the page's inline scripts.
	scriptSrc string
}

var gzipWriterPool = sync.Pool{
	New: func() any {
		zw, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return zw
	},
}

// compressible reports whether a kind is worth gzipping once at startup. The
// bytes are embedded, so this trades a little process memory for a much
// smaller first load (and a much smaller upgrade refetch); it never costs CPU
// per request.
func compressible(kind string) bool {
	switch kind {
	case "text/html; charset=utf-8", "text/javascript; charset=utf-8", "text/css; charset=utf-8",
		"application/json; charset=utf-8", "image/svg+xml", "text/plain; charset=utf-8", "application/wasm":
		return true
	}
	return false
}

// acceptsGzip parses Accept-Encoding. An explicit "gzip;q=0" wins over "*".
func acceptsGzip(header string) bool {
	gzipQ, starQ := -1.0, -1.0
	for _, part := range strings.Split(header, ",") {
		fields := strings.Split(part, ";")
		name := strings.ToLower(strings.TrimSpace(fields[0]))
		q := 1.0
		for _, opt := range fields[1:] {
			opt = strings.TrimSpace(opt)
			if strings.HasPrefix(opt, "q=") {
				if v, err := strconv.ParseFloat(strings.TrimPrefix(opt, "q="), 64); err == nil {
					q = v
				}
			}
		}
		switch name {
		case "gzip":
			gzipQ = q
		case "*":
			starQ = q
		}
	}
	return gzipQ > 0 || (gzipQ < 0 && starQ > 0)
}

// hashedPath reports whether p is served only at its content-hashed URL.
func hashedPath(p string) bool {
	return strings.HasPrefix(p, "/js/") || strings.HasPrefix(p, "/css/") || strings.HasPrefix(p, "/vendor/") || p == "/favicon.svg"
}

var contentTypes = map[string]string{
	".html":  "text/html; charset=utf-8",
	".js":    "text/javascript; charset=utf-8",
	".mjs":   "text/javascript; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".json":  "application/json; charset=utf-8",
	".map":   "application/json; charset=utf-8",
	".svg":   "image/svg+xml",
	".png":   "image/png",
	".jpg":   "image/jpeg",
	".jpeg":  "image/jpeg",
	".gif":   "image/gif",
	".webp":  "image/webp",
	".ico":   "image/x-icon",
	".woff":  "font/woff",
	".woff2": "font/woff2",
	".ttf":   "font/ttf",
	".otf":   "font/otf",
	".wasm":  "application/wasm",
	".txt":   "text/plain; charset=utf-8",
	".md":    "text/plain; charset=utf-8",
}

// setRawData installs the bytes of one file and its strong ETag. Compression
// is deferred to the first client that requests gzip (see gzipped).
func (f *staticFile) setRawData(data []byte) {
	f.data = data
	f.etag = etagOf(data)
}

func (f *staticFile) canGzip() bool {
	return compressible(f.kind) && len(f.data) >= 512
}

// gzipped lazily compresses f.data once using a pooled BestSpeed writer.
// Published *staticFile entries are immutable outside gzOnce.Do.
func (f *staticFile) gzipped() ([]byte, string) {
	if !f.canGzip() {
		return nil, ""
	}
	f.gzOnce.Do(func() {
		var buf bytes.Buffer
		zw := gzipWriterPool.Get().(*gzip.Writer)
		zw.Reset(&buf)
		if _, err := zw.Write(f.data); err != nil {
			return
		}
		if err := zw.Close(); err != nil {
			return
		}
		zw.Reset(io.Discard)
		gzipWriterPool.Put(zw)
		if buf.Len() < len(f.data) {
			f.gz = bytes.Clone(buf.Bytes())
			f.gzEtag = etagOf(f.gz)
		}
	})
	return f.gz, f.gzEtag
}

// loadStatic reads the embedded release tree once. What ships is fixed by the
// go:embed list in assets.go, so there is nothing to filter here.
func loadStatic(web fs.FS) (*staticFiles, error) {
	s := &staticFiles{files: map[string]*staticFile{}}
	if web == nil {
		return s, nil
	}
	type rawStaticFile struct {
		path string
		kind string
		data []byte
	}
	var raws []rawStaticFile
	indexIdx := -1
	err := fs.WalkDir(web, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(web, p)
		if err != nil {
			return err
		}
		kind := contentTypes[strings.ToLower(path.Ext(p))]
		if kind == "" {
			kind = "application/octet-stream"
		}
		full := "/" + p
		if full == "/index.html" {
			indexIdx = len(raws)
		}
		raws = append(raws, rawStaticFile{path: full, kind: kind, data: data})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if indexIdx >= 0 {
		rawByPath := make(map[string]int, len(raws))
		hashByPath := make(map[string]string, len(raws))
		for i, raw := range raws {
			rawByPath[raw.path] = i
		}
		// Single-pass CSS url(...) binding before parallel worker hashing.
		// Fonts and images named by CSS need the same content URLs as script
		// imports; otherwise the asset guard rejects an unversioned font request.
		for i := range raws {
			if !strings.HasSuffix(raws[i].path, ".css") {
				continue
			}
			var missing string
			orig := string(raws[i].data)
			css := cssRef.ReplaceAllStringFunc(orig, func(ref string) string {
				asset := cssRef.FindStringSubmatch(ref)[1]
				if !hashedPath(asset) {
					return ref
				}
				depIdx, ok := rawByPath[asset]
				if !ok {
					missing = asset
					return ref
				}
				h, ok := hashByPath[asset]
				if !ok {
					h = strings.Trim(etagOf(raws[depIdx].data), `"`)
					hashByPath[asset] = h
				}
				return `url("` + asset + `?v=` + h + `")`
			})
			if missing != "" {
				return nil, fmt.Errorf("%s names a missing asset: %s", raws[i].path, missing)
			}
			if css != orig {
				raws[i].data = []byte(css)
			}
		}
		s.cssBound = true

		// Synthesize /css/boot.css from unconditional <link rel="stylesheet"> tags
		// in /index.html while keeping all individual CSS files in s.files and importmap.
		if _, hasExistingBoot := rawByPath["/css/boot.css"]; !hasExistingBoot {
			matches := headStyleLink.FindAllStringSubmatch(string(raws[indexIdx].data), -1)
			if len(matches) >= 2 {
				allFound := true
				for _, m := range matches {
					if _, ok := rawByPath[m[1]]; !ok {
						allFound = false
						break
					}
				}
				if allFound {
					var bootBuf bytes.Buffer
					matched := make([]string, len(matches))
					for i, m := range matches {
						matched[i] = m[0]
						if i > 0 {
							bootBuf.WriteByte('\n')
						}
						bootBuf.Write(raws[rawByPath[m[1]]].data)
					}
					raws = append(raws, rawStaticFile{
						path: "/css/boot.css",
						kind: "text/css; charset=utf-8",
						data: bootBuf.Bytes(),
					})
					s.hasBootCSS = true
					s.bootCSSLinks = matched
				}
			}
		}
	}
	if len(raws) > 0 {
		built := make([]*staticFile, len(raws))
		workers := min(runtime.GOMAXPROCS(0), 8)
		if workers < 1 {
			workers = 1
		}
		if workers > len(raws) {
			workers = len(raws)
		}
		var next atomic.Int64
		runWorker := func() {
			for {
				idx := int(next.Add(1) - 1)
				if idx >= len(raws) {
					return
				}
				raw := raws[idx]
				f := &staticFile{kind: raw.kind}
				f.setRawData(raw.data)
				if hashedPath(raw.path) {
					f.hash = strings.Trim(f.etag, `"`)
				}
				built[idx] = f
			}
		}
		if workers == 1 {
			runWorker()
		} else {
			var wg sync.WaitGroup
			wg.Add(workers)
			for i := 0; i < workers; i++ {
				go func() {
					defer wg.Done()
					runWorker()
				}()
			}
			wg.Wait()
		}
		s.files = make(map[string]*staticFile, len(raws))
		for i, raw := range raws {
			s.files[raw.path] = built[i]
		}
	}
	return s, s.bindPageLocked(s.extImports, s.extStyles)
}

func etagOf(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:12]) + `"`
}

// importMapMarker is where index.html says the import map goes.
const importMapMarker = "<!--loom:importmap-->"

// bootMarker is where index.html says the boot data goes (see pageFile).
const bootMarker = "<!--loom:boot-->"

// capLink is a stylesheet the page needs only while a capability is on
// (`<link … data-cap="example">`). pageFile keeps it only then, so the browser
// loads it with the page's other stylesheets instead of after a script finds
// the capability.
var capLink = regexp.MustCompile(`<link [^>]*\bdata-cap="([^"]+)"[^>]*>\n?`)

var pageRef = regexp.MustCompile(`\b(href|src)="(/[^"?#]*)"`)
var cssRef = regexp.MustCompile(`url\(\s*["']?(/[^\s"')?#]+)["']?\s*\)`)

// headStyleLink matches plain unconditional <link rel="stylesheet" href="/...">
// tags (excluding links with data-cap, data-loom, media, etc.) that loadStatic
// bundles into /css/boot.css.
var headStyleLink = regexp.MustCompile("<link rel=\"stylesheet\" href=\"(/[^\"]+)\">\n?")

const appearanceBootTag = `<script src="/js/appearance-boot.js"></script>`

var (
	moduleScriptTag = regexp.MustCompile(`<script\b[^>]*>`)
	moduleTypeAttr  = regexp.MustCompile(`\btype\s*=\s*(?:"module"|'module')`)
	scriptSrcAttr   = regexp.MustCompile(`\bsrc\s*=\s*(?:"(/[^"?#]*)"|'(/[^'?#]*)')`)
)

type jsTokKind uint8

const (
	tokEOF jsTokKind = iota
	tokIdent
	tokString
	tokPunct
	tokNumber
	tokTemplateEnd
	tokRegex
)

type jsToken struct {
	kind     jsTokKind
	raw      []byte
	topLevel bool
}

func isJSIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '$' || b >= 0x80
}

func isJSIdentPart(b byte) bool {
	return isJSIdentStart(b) || (b >= '0' && b <= '9')
}

func bytesEqStr(b []byte, s string) bool {
	if len(b) != len(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if b[i] != s[i] {
			return false
		}
	}
	return true
}

func isSingleByte(b []byte, c byte) bool {
	return len(b) == 1 && b[0] == c
}

func canStartJSRegex(prevKind jsTokKind, prevRaw []byte) bool {
	switch prevKind {
	case tokEOF:
		return true
	case tokNumber, tokString, tokTemplateEnd, tokRegex:
		return false
	case tokPunct:
		return !isSingleByte(prevRaw, ')') && !isSingleByte(prevRaw, ']') &&
			!bytesEqStr(prevRaw, "++") && !bytesEqStr(prevRaw, "--")
	case tokIdent:
		switch string(prevRaw) {
		case "return", "case", "throw", "in", "instanceof", "typeof", "void",
			"delete", "new", "else", "do", "yield", "await", "of", "export", "default":
			return true
		}
		return false
	}
	return false
}

// parseStaticJSImports scans a JS/ESM source file with comment-, string-,
// regex-, and template-literal-aware lexing and returns static import and
// re-export module specifiers in source order. Dynamic import(...) and
// import.meta are ignored.
func parseStaticJSImports(src []byte) []string {
	n := len(src)
	i := 0
	braceDepth := 0
	parenDepth := 0
	bracketDepth := 0
	var tplBraces []int
	prevKind := tokEOF
	var prevRaw []byte

	scanTemplate := func() jsToken {
		for i < n {
			c := src[i]
			if c == '\\' {
				i += 2
				continue
			}
			if c == '`' {
				raw := src[i : i+1]
				i++
				prevKind, prevRaw = tokTemplateEnd, raw
				return jsToken{kind: tokTemplateEnd, raw: raw}
			}
			if c == '$' && i+1 < n && src[i+1] == '{' {
				raw := src[i : i+2]
				i += 2
				tplBraces = append(tplBraces, 0)
				prevKind, prevRaw = tokPunct, raw
				return jsToken{kind: tokPunct, raw: raw}
			}
			i++
		}
		prevKind, prevRaw = tokEOF, nil
		return jsToken{kind: tokEOF}
	}

	nextToken := func() jsToken {
		for i < n {
			c := src[i]
			// Whitespace (including UTF-8 BOM at start).
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v' {
				i++
				continue
			}
			if i == 0 && n >= 3 && src[0] == 0xEF && src[1] == 0xBB && src[2] == 0xBF {
				i += 3
				continue
			}
			// Line comment.
			if c == '/' && i+1 < n && src[i+1] == '/' {
				i += 2
				for i < n && src[i] != '\n' && src[i] != '\r' {
					i++
				}
				continue
			}
			// Block comment.
			if c == '/' && i+1 < n && src[i+1] == '*' {
				i += 2
				for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
					i++
				}
				if i+1 < n {
					i += 2
				} else {
					i = n
				}
				continue
			}

			top := braceDepth == 0 && parenDepth == 0 && bracketDepth == 0 && len(tplBraces) == 0

			// Regex literal vs division.
			if c == '/' && canStartJSRegex(prevKind, prevRaw) {
				j := i + 1
				inClass := false
				closed := false
				for j < n {
					rc := src[j]
					if rc == '\n' || rc == '\r' {
						break
					}
					if rc == '\\' {
						j += 2
						continue
					}
					if rc == '[' {
						inClass = true
					} else if rc == ']' {
						inClass = false
					} else if rc == '/' && !inClass {
						j++
						for j < n && isJSIdentPart(src[j]) {
							j++
						}
						closed = true
						break
					}
					j++
				}
				if closed {
					raw := src[i : i+1]
					i = j
					prevKind, prevRaw = tokRegex, raw
					return jsToken{kind: tokRegex, raw: raw, topLevel: top}
				}
			}

			// String literal.
			if c == '\'' || c == '"' {
				quote := c
				i++
				start := i
				for i < n {
					sc := src[i]
					if sc == '\\' {
						i += 2
						continue
					}
					if sc == quote {
						val := src[start:i]
						i++
						prevKind, prevRaw = tokString, val
						return jsToken{kind: tokString, raw: val, topLevel: top}
					}
					if sc == '\n' || sc == '\r' {
						break
					}
					i++
				}
				val := src[start:min(i, n)]
				prevKind, prevRaw = tokString, val
				return jsToken{kind: tokString, raw: val, topLevel: top}
			}

			// Template literal.
			if c == '`' {
				i++
				return scanTemplate()
			}

			// Identifier / keyword.
			if isJSIdentStart(c) {
				start := i
				i++
				for i < n && isJSIdentPart(src[i]) {
					i++
				}
				val := src[start:i]
				prevKind, prevRaw = tokIdent, val
				return jsToken{kind: tokIdent, raw: val, topLevel: top}
			}

			// Number literal.
			if (c >= '0' && c <= '9') || (c == '.' && i+1 < n && src[i+1] >= '0' && src[i+1] <= '9') {
				start := i
				i++
				for i < n && (isJSIdentPart(src[i]) || src[i] == '.') {
					i++
				}
				val := src[start:i]
				prevKind, prevRaw = tokNumber, val
				return jsToken{kind: tokNumber, raw: val, topLevel: top}
			}

			// Punctuation & nesting depth.
			switch c {
			case '{':
				val := src[i : i+1]
				i++
				if len(tplBraces) > 0 {
					tplBraces[len(tplBraces)-1]++
				} else {
					braceDepth++
				}
				prevKind, prevRaw = tokPunct, val
				return jsToken{kind: tokPunct, raw: val, topLevel: top}
			case '}':
				val := src[i : i+1]
				i++
				if len(tplBraces) > 0 {
					if tplBraces[len(tplBraces)-1] == 0 {
						tplBraces = tplBraces[:len(tplBraces)-1]
						return scanTemplate()
					}
					tplBraces[len(tplBraces)-1]--
				} else if braceDepth > 0 {
					braceDepth--
				}
				prevKind, prevRaw = tokPunct, val
				return jsToken{kind: tokPunct, raw: val, topLevel: top}
			case '(':
				val := src[i : i+1]
				i++
				parenDepth++
				prevKind, prevRaw = tokPunct, val
				return jsToken{kind: tokPunct, raw: val, topLevel: top}
			case ')':
				val := src[i : i+1]
				i++
				if parenDepth > 0 {
					parenDepth--
				}
				prevKind, prevRaw = tokPunct, val
				return jsToken{kind: tokPunct, raw: val, topLevel: top}
			case '[':
				val := src[i : i+1]
				i++
				bracketDepth++
				prevKind, prevRaw = tokPunct, val
				return jsToken{kind: tokPunct, raw: val, topLevel: top}
			case ']':
				val := src[i : i+1]
				i++
				if bracketDepth > 0 {
					bracketDepth--
				}
				prevKind, prevRaw = tokPunct, val
				return jsToken{kind: tokPunct, raw: val, topLevel: top}
			case '+', '-':
				if i+1 < n && src[i+1] == c {
					val := src[i : i+2]
					i += 2
					prevKind, prevRaw = tokPunct, val
					return jsToken{kind: tokPunct, raw: val, topLevel: top}
				}
			}
			val := src[i : i+1]
			i++
			prevKind, prevRaw = tokPunct, val
			return jsToken{kind: tokPunct, raw: val, topLevel: top}
		}
		prevKind, prevRaw = tokEOF, nil
		return jsToken{kind: tokEOF}
	}

	var out []string
	var hasPending bool
	var pendingTok jsToken
	pull := func() jsToken {
		if hasPending {
			hasPending = false
			return pendingTok
		}
		return nextToken()
	}
	pushBack := func(t jsToken) {
		pendingTok = t
		hasPending = true
	}

	var lastRaw []byte
	for {
		tok := pull()
		if tok.kind == tokEOF {
			break
		}
		if tok.topLevel && tok.kind == tokIdent && !isSingleByte(lastRaw, '.') {
			if bytesEqStr(tok.raw, "import") {
				t := pull()
				if t.kind == tokString {
					out = append(out, string(t.raw))
					lastRaw = t.raw
					continue
				}
				if t.kind == tokPunct && (isSingleByte(t.raw, '(') || isSingleByte(t.raw, '.') || isSingleByte(t.raw, ':') || isSingleByte(t.raw, '=')) {
					pushBack(t)
					lastRaw = tok.raw
					continue
				}
				if t.kind == tokIdent || (t.kind == tokPunct && (isSingleByte(t.raw, '*') || isSingleByte(t.raw, '{'))) {
					// Scan static import clause until top-level `from '<spec>'` or `;`.
					for t.kind != tokEOF {
						if braceDepth == 0 && parenDepth == 0 && bracketDepth == 0 {
							if t.kind == tokPunct && isSingleByte(t.raw, ';') {
								break
							}
							if t.kind == tokIdent && bytesEqStr(t.raw, "from") {
								s := pull()
								if s.kind == tokString {
									out = append(out, string(s.raw))
								} else if s.kind != tokEOF {
									pushBack(s)
								}
								break
							}
						}
						t = pull()
					}
					lastRaw = nil
					continue
				}
				pushBack(t)
				lastRaw = tok.raw
				continue
			}
			if bytesEqStr(tok.raw, "export") {
				t := pull()
				if t.kind == tokPunct && isSingleByte(t.raw, '*') {
					t2 := pull()
					if t2.kind == tokIdent && bytesEqStr(t2.raw, "as") {
						_ = pull()
						t2 = pull()
					}
					if t2.kind == tokIdent && bytesEqStr(t2.raw, "from") {
						s := pull()
						if s.kind == tokString {
							out = append(out, string(s.raw))
						} else if s.kind != tokEOF {
							pushBack(s)
						}
						lastRaw = nil
						continue
					}
					if t2.kind != tokEOF {
						pushBack(t2)
					}
					lastRaw = nil
					continue
				}
				if t.kind == tokPunct && isSingleByte(t.raw, '{') {
					for braceDepth > 0 {
						cur := pull()
						if cur.kind == tokEOF {
							break
						}
					}
					t2 := pull()
					if t2.kind == tokIdent && bytesEqStr(t2.raw, "from") {
						s := pull()
						if s.kind == tokString {
							out = append(out, string(s.raw))
						} else if s.kind != tokEOF {
							pushBack(s)
						}
						lastRaw = nil
						continue
					}
					if t2.kind != tokEOF {
						pushBack(t2)
					}
					lastRaw = nil
					continue
				}
				pushBack(t)
				lastRaw = tok.raw
				continue
			}
		}
		lastRaw = tok.raw
	}
	return out
}

// traceModuleGraph performs deterministic BFS from <script type="module" src="...">
// tags in rawIndex, resolving relative and root-relative static ES module imports
// into hashed files. Entry modules appear first; dynamic imports and classic
// scripts (e.g. appearance-boot.js) are excluded.
func traceModuleGraph(files map[string]*staticFile, rawIndex []byte) []string {
	var queue []string
	visited := map[string]bool{}
	for _, tag := range moduleScriptTag.FindAll(rawIndex, -1) {
		if !moduleTypeAttr.Match(tag) {
			continue
		}
		m := scriptSrcAttr.FindSubmatch(tag)
		if m == nil {
			continue
		}
		p := string(m[1])
		if p == "" {
			p = string(m[2])
		}
		p = path.Clean(p)
		if f, ok := files[p]; ok && f.hash != "" && !visited[p] {
			visited[p] = true
			queue = append(queue, p)
		}
	}
	var order []string
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		order = append(order, cur)
		f := files[cur]
		if f == nil {
			continue
		}
		dir := path.Dir(cur)
		for _, spec := range parseStaticJSImports(f.data) {
			if idx := strings.IndexAny(spec, "?#"); idx >= 0 {
				spec = spec[:idx]
			}
			var resolved string
			if strings.HasPrefix(spec, "/") {
				resolved = path.Clean(spec)
			} else if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") {
				resolved = path.Clean(dir + "/" + spec)
			} else {
				continue
			}
			dep, ok := files[resolved]
			if !ok || dep.hash == "" || visited[resolved] {
				continue
			}
			visited[resolved] = true
			queue = append(queue, resolved)
		}
	}
	return order
}

// bindPageLocked turns index.html, once at startup (and on extension updates),
// into the page the browser gets:
//
//   - unconditional boot stylesheets are bundled into /css/boot.css;
//   - /js/appearance-boot.js is inlined with its exact CSP sha256 hash;
//   - every href/src that names a hashed file gets its "?v=<hash>" URL;
//   - static ES modules reachable from entry module scripts get modulepreload links;
//   - an inline import map lists every hashed file, so `import './x.js'`,
//     `import('/js/x.js')` and `import '/vendor/…'` in the modules (which keep
//     plain paths) resolve to the hashed URLs; the page's own asset() helper
//     reads the same map for the stylesheets and icons scripts add;
//   - the CSP gets the hashes of the inline scripts.
//
// The ETag of the page follows its bytes, so it changes when any hashed file
// does. A page that names a file that is not embedded, or has no place for the
// import map, is an error here, not a blank page later.
func (s *staticFiles) bindPageLocked(extImports map[string]string, extStyles []ExtWebStyle) error {
	page, ok := s.files["/index.html"]
	if !ok {
		return nil
	}
	if s.rawIndex == nil {
		s.rawIndex = append([]byte(nil), page.data...)
	}
	if !s.preloadsBound {
		s.modulePreloads = traceModuleGraph(s.files, s.rawIndex)
		s.preloadsBound = true
	}
	urls := map[string]string{}
	for p, f := range s.files {
		if f.hash != "" {
			urls[p] = p + "?v=" + f.hash
		}
	}
	for k, v := range extImports {
		urls[k] = v
	}
	html := string(s.rawIndex)
	// 1. Replace unconditional boot stylesheet tags with bundled /css/boot.css.
	if s.hasBootCSS && len(s.bootCSSLinks) > 0 {
		html = strings.Replace(html, s.bootCSSLinks[0], "<link rel=\"stylesheet\" href=\"/css/boot.css\">\n", 1)
		for _, lnk := range s.bootCSSLinks[1:] {
			html = strings.Replace(html, lnk, "", 1)
		}
	}
	// 2. Replace appearance-boot.js tag with a collision-free placeholder before
	// HTML-wide pageRef and </head> rewrites so inline script bytes cannot be
	// mutated after hashing.
	var bootFile *staticFile
	var bootPlaceholder string
	if strings.Contains(html, appearanceBootTag) {
		if f, ok := s.files["/js/appearance-boot.js"]; ok {
			bootFile = f
			bootPlaceholder = "\x00loom:appearance-boot\x00"
			for strings.Contains(html, bootPlaceholder) {
				bootPlaceholder += "_"
			}
			html = strings.Replace(html, appearanceBootTag, bootPlaceholder, 1)
		}
	}
	// 3. Rewrite hashed href/src references to ?v=<hash>.
	var missing []string
	html = pageRef.ReplaceAllStringFunc(html, func(m string) string {
		sub := pageRef.FindStringSubmatch(m)
		if !hashedPath(sub[2]) {
			return m
		}
		u, ok := urls[sub[2]]
		if !ok {
			missing = append(missing, sub[2])
			return m
		}
		return sub[1] + `="` + u + `"`
	})
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("index.html names files that are not embedded: %s", strings.Join(missing, ", "))
	}
	// 4. Inject extension stylesheets before </head>.
	if len(extStyles) > 0 {
		var links strings.Builder
		for _, st := range extStyles {
			if st.Href == "" {
				continue
			}
			links.WriteString(`<link rel="stylesheet" href="`)
			links.WriteString(st.Href)
			links.WriteByte('"')
			if st.Cap != "" {
				links.WriteString(` data-cap="`)
				links.WriteString(st.Cap)
				links.WriteByte('"')
			}
			links.WriteString(">\n")
		}
		html = strings.Replace(html, "</head>", links.String()+"</head>", 1)
	}
	// 5. Emit modulepreload links before </head> (after stylesheets and importmap,
	// without crossorigin so credentials remain same-origin).
	if len(s.modulePreloads) > 0 && strings.Contains(html, "</head>") {
		var preloads strings.Builder
		for _, p := range s.modulePreloads {
			if u := urls[p]; u != "" {
				preloads.WriteString(`<link rel="modulepreload" href="`)
				preloads.WriteString(u)
				preloads.WriteString("\">\n")
			}
		}
		if preloads.Len() > 0 {
			html = strings.Replace(html, "</head>", preloads.String()+"</head>", 1)
		}
	}
	// 6. Replace importMapMarker, inline appearance-boot.js, compute CSP hashes,
	// and publish a new *staticFile.
	if strings.Count(html, importMapMarker) != 1 {
		return fmt.Errorf("index.html must contain %s exactly once", importMapMarker)
	}
	if strings.Count(html, bootMarker) != 1 {
		return fmt.Errorf("index.html must contain %s exactly once", bootMarker)
	}
	imports, err := json.Marshal(struct {
		Imports map[string]string `json:"imports"`
	}{urls})
	if err != nil {
		return err
	}
	html = strings.Replace(html, importMapMarker, `<script type="importmap">`+string(imports)+`</script>`, 1)
	var bootScriptSrc string
	if bootFile != nil {
		bootSrc := strings.ReplaceAll(strings.ReplaceAll(string(bootFile.data), "\r\n", "\n"), "\r", "\n")
		if strings.Contains(strings.ToLower(bootSrc), "</script") {
			return errors.New("/js/appearance-boot.js must not contain </script")
		}
		if strings.Contains(bootSrc, bootMarker) || capLink.MatchString(bootSrc) {
			return errors.New("/js/appearance-boot.js must not contain page template markers")
		}
		html = strings.Replace(html, bootPlaceholder, "<script>"+bootSrc+"</script>", 1)
		bootDigest := sha256.Sum256([]byte(bootSrc))
		bootScriptSrc = "'sha256-" + base64.StdEncoding.EncodeToString(bootDigest[:]) + "'"
	}
	digest := sha256.Sum256(imports)
	importMapSrc := "'sha256-" + base64.StdEncoding.EncodeToString(digest[:]) + "'"
	scriptSrc := importMapSrc
	if bootScriptSrc != "" {
		scriptSrc = bootScriptSrc + " " + importMapSrc
	}
	newPage := &staticFile{
		kind:      page.kind,
		hash:      page.hash,
		scriptSrc: scriptSrc,
	}
	newPage.setRawData([]byte(html))
	s.files["/index.html"] = newPage
	s.pageMu.Lock()
	s.pageKey, s.pageTmpl, s.page = "", "", nil
	s.pageMu.Unlock()
	return nil
}

// setExtensions installs extension importmap entries, stylesheets, and boot
// entries and rebinds index.html atomically under s.mu. On error, prior
// extension state and index.html remain intact.
func (s *staticFiles) setExtensions(imports map[string]string, styles []ExtWebStyle, bootEntries []ExtBootEntry) error {
	var clonedImports map[string]string
	if len(imports) > 0 {
		clonedImports = maps.Clone(imports)
	}
	var clonedStyles []ExtWebStyle
	if len(styles) > 0 {
		clonedStyles = slices.Clone(styles)
	}
	var clonedBoot []ExtBootEntry
	if len(bootEntries) > 0 {
		clonedBoot = slices.Clone(bootEntries)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if maps.Equal(s.extImports, clonedImports) && slices.Equal(s.extStyles, clonedStyles) && slices.Equal(s.extBoot, clonedBoot) {
		return nil
	}
	if err := s.bindPageLocked(clonedImports, clonedStyles); err != nil {
		return err
	}
	s.extImports = clonedImports
	s.extStyles = clonedStyles
	s.extBoot = clonedBoot
	return nil
}

// extensionBoot returns a snapshot of the committed extension boot entries.
func (s *staticFiles) extensionBoot() []ExtBootEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.extBoot)
}

// page is index.html with this moment's boot data in place of bootMarker: a
// non-executing JSON block (`<script type="application/json" id="loom-boot">`)
// the page reads before it draws anything, so the first paint does not wait
// for GET /api/health. The data changes rarely (an extension switch, an editor
// install), so the rendered page (and its lazy gzip) are kept until it does;
// the ETag follows the bytes as for every other file.
func (s *staticFiles) pageFile(tmpl *staticFile, extBoot []ExtBootEntry) (*staticFile, error) {
	data := map[string]any{}
	if s.boot != nil {
		if base := s.boot(); base != nil {
			data = maps.Clone(base)
		}
	}
	if len(extBoot) > 0 {
		data["extensions"] = extBoot
	}
	caps, _ := data["capabilities"].([]string)
	// json.Marshal escapes <, > and &, so the data cannot end the script block.
	b, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	s.pageMu.Lock()
	defer s.pageMu.Unlock()
	if s.page != nil && s.pageKey == string(b) && s.pageTmpl == tmpl.etag {
		return s.page, nil
	}
	html := strings.Replace(string(tmpl.data), bootMarker, `<script type="application/json" id="loom-boot">`+string(b)+`</script>`, 1)
	html = capLink.ReplaceAllStringFunc(html, func(m string) string {
		if slices.Contains(caps, capLink.FindStringSubmatch(m)[1]) {
			return m
		}
		return ""
	})
	f := &staticFile{
		kind:      tmpl.kind,
		hash:      tmpl.hash,
		scriptSrc: tmpl.scriptSrc,
	}
	f.setRawData([]byte(html))
	s.pageKey, s.pageTmpl, s.page = string(b), tmpl.etag, f
	return f, nil
}

func csp(host string) string {
	return "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; " +
		"worker-src 'self' blob:; connect-src 'self' ws://" + host + "; frame-src 'self' blob:; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
}

func (s *staticFiles) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, errors.New("不支持的方法"))
		return
	}
	p := path.Clean("/" + r.URL.Path)
	if strings.HasSuffix(p, "/") || p == "/" {
		p = strings.TrimSuffix(p, "/") + "/index.html"
	}
	s.mu.RLock()
	f, ok := s.files[p]
	var extBoot []ExtBootEntry
	if p == "/index.html" {
		extBoot = s.extBoot
	}
	s.mu.RUnlock()
	if !ok {
		writeError(w, http.StatusNotFound, errNotFoundPage)
		return
	}
	if p == "/index.html" {
		var err error
		if f, err = s.pageFile(f, extBoot); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	// One URL per content: no hash, or the hash of other content (a page
	// loaded before an upgrade), is not this file. Answering it with the
	// current bytes would let the browser keep new code under an old URL
	// forever, or run new modules against an old page.
	if f.hash != "" && r.URL.RawQuery != "v="+f.hash {
		writeError(w, http.StatusNotFound, errStaleAsset)
		return
	}
	h := w.Header()
	// The guard has set the security headers; r.Host is already a checked
	// loopback name.
	policy := csp(r.Host)
	if f.scriptSrc != "" {
		policy = strings.Replace(policy, "script-src 'self';", "script-src 'self' "+f.scriptSrc+";", 1)
	}
	h.Set("Content-Security-Policy", policy)
	h.Set("Content-Type", f.kind)
	body, etag := f.data, f.etag
	gzipLen := ""
	if f.canGzip() {
		// The bytes depend on Accept-Encoding, so every cache must key on it.
		h.Set("Vary", "Accept-Encoding")
		if acceptsGzip(r.Header.Get("Accept-Encoding")) {
			if gz, gzEtag := f.gzipped(); gz != nil {
				body, etag = gz, gzEtag
				h.Set("Content-Encoding", "gzip")
				gzipLen = strconv.Itoa(len(body))
			}
		}
	}
	h.Set("ETag", etag)
	if f.hash != "" {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "no-cache")
	}
	cw := &staticContentWriter{ResponseWriter: w, gzipLen: gzipLen}
	http.ServeContent(cw, r, "", time.Time{}, bytes.NewReader(body))
}

// staticContentWriter adjusts representation headers once http.ServeContent
// selects the final status: restoring Content-Length on 200 gzip responses
// (which ServeContent omits when Content-Encoding is set) and stripping
// representation headers on 304/412 empty-body responses so HTTP framing and
// keep-alive stay valid.
type staticContentWriter struct {
	http.ResponseWriter
	gzipLen     string
	wroteHeader bool
}

func (w *staticContentWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *staticContentWriter) WriteHeader(code int) {
	if w.wroteHeader {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.wroteHeader = true
	h := w.Header()
	switch code {
	case http.StatusOK:
		if w.gzipLen != "" && h.Get("Content-Length") == "" {
			h.Set("Content-Length", w.gzipLen)
		}
	case http.StatusNotModified:
		h.Del("Content-Encoding")
		h.Del("Content-Length")
	case http.StatusPreconditionFailed:
		h.Del("Content-Length")
		h.Del("Content-Encoding")
		h.Del("Content-Type")
		h.Del("Cache-Control")
		h.Del("ETag")
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *staticContentWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

var (
	errNotFoundPage = errors.New("页面不存在")
	errStaleAsset   = errors.New("资源地址已过期（页面是升级前加载的），请重新加载页面")
)
