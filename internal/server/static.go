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
	mu         sync.RWMutex
	files      map[string]staticFile
	rawIndex   []byte
	cssBound   bool
	extImports map[string]string
	extStyles  []ExtWebStyle
	extBoot    []ExtBootEntry
	desktop    bool
	// boot is what index.html carries for the first paint (see pageFile); nil
	// writes an empty object.
	boot func() map[string]any

	pageMu   sync.Mutex
	pageKey  string
	pageTmpl string
	page     staticFile
	pageZW   *gzip.Writer
}

type staticFile struct {
	data []byte
	etag string
	// gz is the startup-time gzip of data for compressible kinds; nil when the
	// kind does not compress (images, fonts) or gzip did not make it smaller.
	gz     []byte
	gzEtag string
	kind   string
	// hash names the content in the URL of a hashed file; empty for the rest.
	hash string
	// scriptSrc is the CSP source that allows the page's inline import map.
	scriptSrc string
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

// setData installs the bytes of one file, its strong ETag and, for a
// compressible kind, the startup-time gzip representation. bindPage rewrites
// index.html after loading, so the page uses this too: a gzip of the
// pre-import-map HTML would be a different representation under the same URL.
// zw is created once per loadStatic and Reset for every file: a fresh
// gzip.Writer per file allocates a new deflate state for each of the ~200
// embedded files.
func (f *staticFile) setData(data []byte, zw *gzip.Writer) error {
	f.data = data
	f.etag = etagOf(data)
	f.gz, f.gzEtag = nil, ""
	if !compressible(f.kind) || len(data) < 512 {
		return nil
	}
	var buf bytes.Buffer
	zw.Reset(&buf)
	if _, err := zw.Write(data); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if buf.Len() < len(data) {
		f.gz = buf.Bytes()
		f.gzEtag = etagOf(f.gz)
	}
	return nil
}

// loadStatic reads the embedded release tree once. What ships is fixed by the
// go:embed list in assets.go, so there is nothing to filter here.
func loadStatic(web fs.FS) (*staticFiles, error) {
	s := &staticFiles{files: map[string]staticFile{}}
	if web == nil {
		return s, nil
	}
	type rawStaticFile struct {
		path string
		kind string
		data []byte
	}
	var raws []rawStaticFile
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
		raws = append(raws, rawStaticFile{path: "/" + p, kind: kind, data: data})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(raws) > 0 {
		built := make([]staticFile, len(raws))
		errs := make([]error, len(raws))
		workers := min(runtime.NumCPU(), 8)
		if workers < 1 {
			workers = 1
		}
		if workers > len(raws) {
			workers = len(raws)
		}
		var next atomic.Int64
		runWorker := func() {
			zw := gzip.NewWriter(io.Discard)
			defer zw.Close()
			for {
				idx := int(next.Add(1) - 1)
				if idx >= len(raws) {
					return
				}
				raw := raws[idx]
				f := staticFile{kind: raw.kind}
				if err := f.setData(raw.data, zw); err != nil {
					errs[idx] = err
					continue
				}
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
		s.files = make(map[string]staticFile, len(raws))
		for i, raw := range raws {
			if errs[i] != nil {
				return nil, errs[i]
			}
			s.files[raw.path] = built[i]
		}
	}
	zw := gzip.NewWriter(io.Discard)
	defer zw.Close()
	return s, s.bindPageLocked(zw, s.extImports, s.extStyles)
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

// bindPage turns index.html, once at startup, into the page the browser gets:
//
//   - every href/src that names a hashed file gets its "?v=<hash>" URL;
//   - an inline import map lists every hashed file, so `import './x.js'`,
//     `import('/js/x.js')` and `import '/vendor/…'` in the modules (which keep
//     plain paths) resolve to the hashed URLs; the page's own asset() helper
//     reads the same map for the stylesheets and icons scripts add;
//   - the CSP gets the hash of that inline script.
//
// The ETag of the page follows its bytes, so it changes when any hashed file
// does. A page that names a file that is not embedded, or has no place for the
// import map, is an error here, not a blank page later.
func (s *staticFiles) bindPageLocked(zw *gzip.Writer, extImports map[string]string, extStyles []ExtWebStyle) error {
	page, ok := s.files["/index.html"]
	if !ok {
		return nil
	}
	if s.rawIndex == nil {
		s.rawIndex = append([]byte(nil), page.data...)
	}
	// Fonts and images named by CSS need the same content URLs as script
	// imports; otherwise the asset guard rejects an unversioned font request.
	// Bind CSS once at startup so setExtensions does not rescan every file.
	if !s.cssBound {
		for p, f := range s.files {
			if !strings.HasSuffix(p, ".css") {
				continue
			}
			var missing string
			css := cssRef.ReplaceAllStringFunc(string(f.data), func(ref string) string {
				asset := cssRef.FindStringSubmatch(ref)[1]
				if !hashedPath(asset) {
					return ref
				}
				dep, ok := s.files[asset]
				if !ok {
					missing = asset
					return ref
				}
				return `url("` + asset + `?v=` + dep.hash + `")`
			})
			if missing != "" {
				return fmt.Errorf("%s names a missing asset: %s", p, missing)
			}
			if css != string(f.data) {
				if err := f.setData([]byte(css), zw); err != nil {
					return err
				}
				f.hash = strings.Trim(f.etag, `"`)
				s.files[p] = f
			}
		}
		s.cssBound = true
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
	var missing []string
	html := pageRef.ReplaceAllStringFunc(string(s.rawIndex), func(m string) string {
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
	digest := sha256.Sum256(imports)
	if err := page.setData([]byte(html), zw); err != nil {
		return err
	}
	page.scriptSrc = "'sha256-" + base64.StdEncoding.EncodeToString(digest[:]) + "'"
	s.files["/index.html"] = page
	s.pageMu.Lock()
	s.pageKey, s.pageTmpl = "", ""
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
	zw := gzip.NewWriter(io.Discard)
	defer zw.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.bindPageLocked(zw, clonedImports, clonedStyles); err != nil {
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
// install), so the rendered page and its gzip are kept until it does; the
// ETag follows the bytes as for every other file.
func (s *staticFiles) pageFile(tmpl staticFile, extBoot []ExtBootEntry) (staticFile, error) {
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
		return staticFile{}, err
	}
	s.pageMu.Lock()
	defer s.pageMu.Unlock()
	if s.pageKey == string(b) && s.pageTmpl == tmpl.etag {
		return s.page, nil
	}
	if s.pageZW == nil {
		s.pageZW = gzip.NewWriter(io.Discard)
	}
	f := tmpl
	html := strings.Replace(string(tmpl.data), bootMarker, `<script type="application/json" id="loom-boot">`+string(b)+`</script>`, 1)
	html = capLink.ReplaceAllStringFunc(html, func(m string) string {
		if slices.Contains(caps, capLink.FindStringSubmatch(m)[1]) {
			return m
		}
		return ""
	})
	if err := f.setData([]byte(html), s.pageZW); err != nil {
		return staticFile{}, err
	}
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
	if strings.HasPrefix(p+"/", Embedded) {
		// The embedded VS Code's own handler is not mounted: no page, and
		// none of loomd's CSP either (Embedded responses never carry it).
		writeError(w, http.StatusNotFound, errors.New("VS Code 未启用"))
		return
	}
	if strings.HasSuffix(p, "/") || p == "/" {
		p = strings.TrimSuffix(p, "/") + "/index.html"
	}
	s.mu.RLock()
	f, ok := s.files[p]
	desktop := s.desktop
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
	if desktop {
		// Editor listeners have dynamic loopback ports. Only the local UI
		// may frame them; network connections still use the same-origin API.
		policy = strings.Replace(policy, "frame-src 'self'", "frame-src 'self' http://127.0.0.1:*", 1)
	}
	if f.scriptSrc != "" {
		policy = strings.Replace(policy, "script-src 'self';", "script-src 'self' "+f.scriptSrc+";", 1)
	}
	h.Set("Content-Security-Policy", policy)
	h.Set("Content-Type", f.kind)
	body, etag := f.data, f.etag
	if f.gz != nil {
		// The bytes depend on Accept-Encoding, so every cache must key on it.
		h.Set("Vary", "Accept-Encoding")
		if acceptsGzip(r.Header.Get("Accept-Encoding")) {
			body, etag = f.gz, f.gzEtag
			h.Set("Content-Encoding", "gzip")
		}
	}
	h.Set("ETag", etag)
	// ServeContent leaves Content-Length out when Content-Encoding is set
	// (net/http/fs.go); set it here for GET and HEAD. Range handling and 304
	// override or delete it as usual.
	h.Set("Content-Length", strconv.Itoa(len(body)))
	if f.hash != "" {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "no-cache")
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
}

var (
	errNotFoundPage = errors.New("页面不存在")
	errStaleAsset   = errors.New("资源地址已过期（页面是升级前加载的），请重新加载页面")
)
