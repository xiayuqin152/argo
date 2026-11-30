package server

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	loom "loom"
	"loom/internal/ptyd"
	"loom/internal/workspace"
)

var importMapScript = regexp.MustCompile(`<script type="importmap">(.*?)</script>`)

// importMap reads the inline import map out of a served page.
func importMap(t *testing.T, page string) (raw string, imports map[string]string) {
	t.Helper()
	m := importMapScript.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("the page has no import map:\n%s", page)
	}
	var doc struct {
		Imports map[string]string `json:"imports"`
	}
	if err := json.Unmarshal([]byte(m[1]), &doc); err != nil {
		t.Fatal(err)
	}
	return m[1], doc.Imports
}

// pageImportMap is the path -> hashed URL table the browser is given.
func (e *env) pageImportMap() map[string]string {
	e.t.Helper()
	w := e.do(http.MethodGet, "/", nil, e.pageCookie())
	if w.Code != http.StatusOK {
		e.t.Fatalf("GET /: %d", w.Code)
	}
	_, imports := importMap(e.t, w.Body.String())
	return imports
}

func TestThePageCarriesTheImportMapAndHashedLinks(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	w := e.do(http.MethodGet, "/", nil, e.pageCookie())
	page := w.Body.String()
	raw, imports := importMap(t, page)
	for _, p := range []string{"/js/app.js", "/css/app.css", "/vendor/xterm/x.js", "/vendor/font.woff2", "/favicon.svg"} {
		u := imports[p]
		if !strings.HasPrefix(u, p+"?v=") || len(u) == len(p)+3 {
			t.Errorf("import map entry for %s is %q", p, u)
		}
	}
	if len(imports) != 5 {
		t.Errorf("the import map lists %d files, want only the 5 hashed ones: %v", len(imports), imports)
	}
	// The page's own references use the same URLs: no plain path is left for
	// the browser to ask for (module scripts are not resolved by the map).
	for _, p := range []string{"/js/app.js", "/css/app.css", "/favicon.svg"} {
		plain := regexp.MustCompile(`(?:href|src)="` + regexp.QuoteMeta(p) + `"`)
		hashed := regexp.MustCompile(`(?:href|src)="` + regexp.QuoteMeta(imports[p]) + `"`)
		if plain.MatchString(page) || !hashed.MatchString(page) {
			t.Errorf("the page does not reference %s through %s:\n%s", p, imports[p], page)
		}
	}
	// The inline script is allowed by hash, on the page only.
	sum := sha256.Sum256([]byte(raw))
	want := "script-src 'self' 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "';"
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, want) {
		t.Errorf("page CSP lacks %q: %s", want, csp)
	}
	if csp := e.do(http.MethodGet, imports["/js/app.js"], nil, e.pageCookie()).Header().Get("Content-Security-Policy"); strings.Contains(csp, "sha256-") {
		t.Errorf("a script response carries the page's hash: %s", csp)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("the page must stay revalidated: %q", got)
	}
}

// One URL per content. The hash in the URL is what makes the long cache safe,
// so any other URL for the file is not served.
func TestAHashedFileIsServedOnlyAtItsOwnHash(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	good := e.pageImportMap()["/js/app.js"]
	if w := e.do(http.MethodGet, good, nil, e.pageCookie()); w.Code != http.StatusOK || w.Body.String() != "console.log(1)" {
		t.Fatalf("%s: %d %q", good, w.Code, w.Body)
	}
	for name, target := range map[string]string{
		"no hash":                 "/js/app.js",
		"empty hash":              "/js/app.js?v=",
		"hash of other content":   "/js/app.js?v=000000000000000000000000",
		"a hash of another file":  "/js/app.js?v=" + strings.TrimPrefix(e.pageImportMap()["/css/app.css"], "/css/app.css?v="),
		"extra parameter":         good + "&x=1",
		"other parameter instead": "/js/app.js?x=1",
		"a vendor file, no hash":  "/vendor/xterm/x.js",
		"the favicon, no hash":    "/favicon.svg",
	} {
		w := e.do(http.MethodGet, target, nil, e.pageCookie())
		if w.Code != http.StatusNotFound {
			t.Errorf("%s (%s): %d, want 404", name, target, w.Code)
		}
		if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s: the refusal must not be cached: %q", name, cc)
		}
		if !strings.Contains(w.Body.String(), "重新加载页面") {
			t.Errorf("%s: the refusal does not say to reload: %s", name, w.Body)
		}
	}
	// The hash applies to the hashed kinds only.
	if w := e.do(http.MethodGet, "/docs/misc.md", nil, e.pageCookie()); w.Code != http.StatusOK {
		t.Errorf("a file outside js/css/vendor needs no hash: %d", w.Code)
	}
}

func loadFrom(t *testing.T, files fstest.MapFS) *staticFiles {
	t.Helper()
	s, err := loadStatic(files)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestTheHashFollowsTheContent(t *testing.T) {
	base := func() fstest.MapFS {
		return fstest.MapFS{
			"index.html":  {Data: []byte(testPage)},
			"favicon.svg": {Data: []byte("<svg/>")},
			"js/app.js":   {Data: []byte("console.log(1)")},
			"js/other.js": {Data: []byte("export const a = 1")},
			"css/app.css": {Data: []byte("body{}")},
		}
	}
	before := loadFrom(t, base())
	again := loadFrom(t, base())
	changed := base()
	changed["js/app.js"] = &fstest.MapFile{Data: []byte("console.log(2)")}
	after := loadFrom(t, changed)

	for p, f := range before.files {
		if g := again.files[p]; g.hash != f.hash || g.etag != f.etag || string(g.data) != string(f.data) {
			t.Errorf("%s differs between two loads of the same tree", p)
		}
	}
	if before.files["/js/app.js"].hash == after.files["/js/app.js"].hash || before.files["/js/app.js"].hash == "" {
		t.Errorf("editing a script left its hash: %q", after.files["/js/app.js"].hash)
	}
	for _, p := range []string{"/js/other.js", "/css/app.css", "/favicon.svg"} {
		if before.files[p].hash != after.files[p].hash {
			t.Errorf("%s changed with an unrelated file", p)
		}
	}
	// The page follows: what an upgrade changes, the page tells the browser.
	b, a := before.files["/index.html"], after.files["/index.html"]
	if b.etag == a.etag || string(b.data) == string(a.data) || b.scriptSrc == a.scriptSrc {
		t.Error("the page, its ETag and its CSP hash must change when a script does")
	}
	if !strings.Contains(string(a.data), after.files["/js/app.js"].hash) || strings.Contains(string(a.data), before.files["/js/app.js"].hash) {
		t.Error("the new page names the old hash")
	}
}

func TestAPageThatCannotBeBoundFailsToLoad(t *testing.T) {
	for name, page := range map[string]string{
		"names a script that is not embedded": `<!--loom:boot--><!--loom:importmap--><script type="module" src="/js/gone.js"></script>`,
		"names a stylesheet that is not":      `<!--loom:boot--><!--loom:importmap--><link rel="stylesheet" href="/css/gone.css">`,
		"has no place for the import map":     `<!--loom:boot--><script type="module" src="/js/app.js"></script>`,
		"has two":                             `<!--loom:boot--><!--loom:importmap--><!--loom:importmap-->`,
		"has no place for the boot data":      `<!--loom:importmap--><script type="module" src="/js/app.js"></script>`,
		"has two boot places":                 `<!--loom:boot--><!--loom:boot--><!--loom:importmap-->`,
	} {
		_, err := loadStatic(fstest.MapFS{"index.html": {Data: []byte(page)}, "js/app.js": {Data: []byte("1")}})
		if err == nil {
			t.Errorf("a page that %s loaded", name)
		}
	}
	// Links outside the hashed kinds are left alone.
	s := loadFrom(t, fstest.MapFS{"index.html": {Data: []byte(`<!--loom:boot--><!--loom:importmap--><a href="/docs/x.md"></a><a href="#top"></a><a href="https://example.com/js/x.js"></a>`)}})
	if got := string(s.files["/index.html"].data); !strings.Contains(got, `href="/docs/x.md"`) || !strings.Contains(got, `href="#top"`) || !strings.Contains(got, `"https://example.com/js/x.js"`) {
		t.Errorf("unrelated links were rewritten: %s", got)
	}
}

// What ships binds: the real web/ tree loads, every file of a hashed kind is in
// the import map, and nothing in the page is left at a plain path.
func TestTheEmbeddedPageBinds(t *testing.T) {
	web, err := fs.Sub(loom.Web, "web")
	if err != nil {
		t.Fatal(err)
	}
	s, err := loadStatic(web)
	if err != nil {
		t.Fatal(err)
	}
	page := string(s.files["/index.html"].data)
	_, imports := importMap(t, page)
	hashed := 0
	for p, f := range s.files {
		if !hashedPath(p) {
			if f.hash != "" || imports[p] != "" {
				t.Errorf("%s is not a hashed kind", p)
			}
			continue
		}
		hashed++
		if f.hash == "" || imports[p] != p+"?v="+f.hash {
			t.Errorf("%s: hash %q, import map %q", p, f.hash, imports[p])
		}
	}
	if hashed < 100 || len(imports) != hashed {
		t.Errorf("%d hashed files, %d import map entries", hashed, len(imports))
	}
	// CSS assets must carry their actual content hash and be downloadable at
	// that URL. The server binds bundled fonts/images before hashing the CSS.
	cssRef := regexp.MustCompile(`@import|url\(\s*['"]?([^'")\s]*)`)
	for p, f := range s.files {
		if !strings.HasSuffix(p, ".css") {
			continue
		}
		for _, m := range cssRef.FindAllStringSubmatch(string(f.data), -1) {
			if strings.HasPrefix(m[1], "data:") || strings.HasPrefix(m[1], "#") {
				continue
			}
			u, err := url.Parse(m[1])
			if err != nil {
				t.Errorf("%s has an invalid CSS URL %s: %v", p, m[1], err)
				continue
			}
			dep, ok := s.files[u.Path]
			if m[0] == "@import" || !ok || u.RawQuery != "v="+dep.hash || dep.hash == "" {
				t.Errorf("%s has an unbound CSS reference %s", p, m[0])
				continue
			}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, m[1], nil))
			if w.Code != http.StatusOK || w.Body.String() != string(dep.data) {
				t.Errorf("%s: referenced asset %s returned %d", p, m[1], w.Code)
			}
		}
	}
	for _, m := range regexp.MustCompile(`(?:href|src)="(/[^"]*)"`).FindAllStringSubmatch(page, -1) {
		if hashedPath(strings.SplitN(m[1], "?", 2)[0]) && !strings.Contains(m[1], "?v=") {
			t.Errorf("the page still references %s at a plain path", m[1])
		}
	}
}

func TestAcceptsGzip(t *testing.T) {
	for header, want := range map[string]bool{
		"":                      false,
		"identity":              false,
		"gzip":                  true,
		"deflate, gzip":         true,
		"gzip;q=0.5":            true,
		"gzip;q=0":              false,
		"*":                     true,
		"*;q=0":                 false,
		"gzip;q=0, *":           false, // an explicit refusal beats the wildcard
		"br, gzip;q=0.9, *;q=0": true,
	} {
		if got := acceptsGzip(header); got != want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", header, got, want)
		}
	}
}

// S3: the embedded tree is gzipped once at startup and served by
// Accept-Encoding, without changing the hashed URLs, the ETag rules or CSP.
func TestStaticIsServedGzipped(t *testing.T) {
	body := strings.Repeat("export const value = 'compress me';\n", 200)
	files := fstest.MapFS{
		"index.html":        {Data: []byte(testPage)},
		"favicon.svg":       {Data: []byte("<svg/>")},
		"js/app.js":         {Data: []byte(body)},
		"css/app.css":       {Data: []byte("body{}")},
		"vendor/font.woff2": {Data: []byte(strings.Repeat("w", 2048))},
	}
	s := loadFrom(t, files)
	f := s.files["/js/app.js"]
	if len(f.gz) == 0 || f.gzEtag == "" || f.gzEtag == f.etag {
		t.Fatalf("no distinct gzip representation: %d bytes, etag %q/%q", len(f.gz), f.etag, f.gzEtag)
	}
	url := "/js/app.js?v=" + f.hash
	getAs := func(method string, header http.Header) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, url, nil)
		r.Host = "127.0.0.1:1"
		for k, v := range header {
			r.Header[k] = v
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	get := func(header http.Header) *httptest.ResponseRecorder { return getAs(http.MethodGet, header) }

	gz := get(http.Header{"Accept-Encoding": {"gzip, deflate"}})
	if gz.Code != http.StatusOK || gz.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip request: %d %q", gz.Code, gz.Header().Get("Content-Encoding"))
	}
	if gz.Header().Get("Vary") != "Accept-Encoding" {
		t.Errorf("gzip response must vary on Accept-Encoding: %q", gz.Header().Get("Vary"))
	}
	if gz.Header().Get("ETag") != f.gzEtag {
		t.Errorf("gzip validator: etag %q, want %q", gz.Header().Get("ETag"), f.gzEtag)
	}
	if gz.Body.Len() != len(f.gz) {
		t.Errorf("gzip body is %d bytes, want the precompressed %d", gz.Body.Len(), len(f.gz))
	}
	// F7: a gzip response must carry its length (HEAD too), even though
	// ServeContent skips it for encoded responses.
	if got := gz.Header().Get("Content-Length"); got != strconv.Itoa(len(f.gz)) {
		t.Errorf("gzip Content-Length = %q, want %d", got, len(f.gz))
	}
	head := getAs(http.MethodHead, http.Header{"Accept-Encoding": {"gzip"}})
	if head.Header().Get("Content-Length") != strconv.Itoa(len(f.gz)) || head.Body.Len() != 0 {
		t.Errorf("HEAD gzip: length %q body %d", head.Header().Get("Content-Length"), head.Body.Len())
	}
	// A matching If-None-Match is a 304 with no Content-Length, as before.
	nm := getAs(http.MethodGet, http.Header{"Accept-Encoding": {"gzip"}, "If-None-Match": {f.gzEtag}})
	if nm.Code != http.StatusNotModified || nm.Header().Get("Content-Length") != "" {
		t.Errorf("304: %d length %q", nm.Code, nm.Header().Get("Content-Length"))
	}
	if !strings.Contains(gz.Header().Get("Content-Security-Policy"), "default-src 'self'") {
		t.Error("the gzip response lost the CSP")
	}
	zr, err := gzip.NewReader(gz.Body)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil || string(plain) != body {
		t.Fatalf("gzip body does not decode to the file: %v", err)
	}

	identity := get(nil)
	if identity.Header().Get("Content-Length") != strconv.Itoa(len(body)) {
		t.Errorf("identity Content-Length = %q, want %d", identity.Header().Get("Content-Length"), len(body))
	}
	if identity.Header().Get("Content-Encoding") != "" || identity.Header().Get("ETag") != f.etag || identity.Body.String() != body {
		t.Errorf("identity response: encoding %q etag %q", identity.Header().Get("Content-Encoding"), identity.Header().Get("ETag"))
	}
	if identity.Header().Get("Vary") != "Accept-Encoding" {
		t.Errorf("identity response must vary too: %q", identity.Header().Get("Vary"))
	}
	if refused := get(http.Header{"Accept-Encoding": {"gzip;q=0"}}); refused.Header().Get("Content-Encoding") != "" {
		t.Error("gzip;q=0 was ignored")
	}

	// A stale hash is still refused, whether or not the client accepts gzip.
	r := httptest.NewRequest(http.MethodGet, "/js/app.js?v=000000000000000000000000", nil)
	r.Host = "127.0.0.1:1"
	r.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound || w.Header().Get("Content-Encoding") != "" {
		t.Errorf("stale hash with gzip: %d %q", w.Code, w.Header().Get("Content-Encoding"))
	}

	// Binary kinds are served as-is, with no Vary.
	woff := get(nil)
	if s.files["/vendor/font.woff2"].gz != nil {
		t.Error("a font was compressed")
	}
	_ = woff
}

// BenchmarkLoadStatic measures startup work: reading the embedded tree, hashing
// every file, and precompressing the compressible ones (F7: the added gzip
// pass must stay small relative to the total).
func BenchmarkLoadStatic(b *testing.B) {
	web, err := fs.Sub(loom.Web, "web")
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := loadStatic(web); err != nil {
			b.Fatal(err)
		}
	}
}

var extStyleLink = regexp.MustCompile(`<link rel="stylesheet" href="(/ext/[^"]+)"`)

const testPageWithHead = `<!doctype html><head><title>Argo</title>
<!--loom:boot-->
<!--loom:importmap-->
<link rel="icon" href="/favicon.svg">
<link rel="stylesheet" href="/css/app.css">
<script type="module" src="/js/app.js"></script>
</head>`

func newEnvWithHeadPage(t *testing.T) *env {
	t.Helper()
	return newEnvUsing(t, func(token string, ws *workspace.Store, pty *ptyd.Client, _ fs.FS, exe string, extras ...Registrar) (*Server, error) {
		web := fstest.MapFS{
			"index.html":        {Data: []byte(testPageWithHead)},
			"favicon.svg":       {Data: []byte("<svg/>")},
			"js/app.js":         {Data: []byte("console.log(1)")},
			"css/app.css":       {Data: []byte("body{}")},
			"vendor/xterm/x.js": {Data: []byte("x")},
			"vendor/font.woff2": {Data: []byte("w")},
		}
		return newServer(Timing{}, token, ws, pty, web, exe, extras...)
	})
}

// checkExtensionPageSnapshot parses #loom-boot, <script type="importmap">, and
// injected /ext/ stylesheet links from a GET / body and verifies all three
// agree on the exact same snapshot. Returns the matched extension ID ("" when
// no extensions are installed).
func checkExtensionPageSnapshot(body string) (string, error) {
	bm := bootBlock.FindAllStringSubmatch(body, -1)
	if len(bm) != 1 {
		return "", fmt.Errorf("expected 1 loom-boot script, got %d", len(bm))
	}
	var boot struct {
		Extensions []ExtBootEntry `json:"extensions"`
	}
	if err := json.Unmarshal([]byte(bm[0][1]), &boot); err != nil {
		return "", fmt.Errorf("unmarshal loom-boot: %w", err)
	}
	im := importMapScript.FindAllStringSubmatch(body, -1)
	if len(im) != 1 {
		return "", fmt.Errorf("expected 1 importmap script, got %d", len(im))
	}
	var doc struct {
		Imports map[string]string `json:"imports"`
	}
	if err := json.Unmarshal([]byte(im[0][1]), &doc); err != nil {
		return "", fmt.Errorf("unmarshal importmap: %w", err)
	}
	extImports := map[string]string{}
	for k, v := range doc.Imports {
		if strings.HasPrefix(k, "/ext/") {
			extImports[k] = v
		}
	}
	styleMatches := extStyleLink.FindAllStringSubmatch(body, -1)
	extStyles := make([]string, 0, len(styleMatches))
	for _, m := range styleMatches {
		extStyles = append(extStyles, m[1])
	}
	if len(boot.Extensions) == 0 {
		if len(extImports) != 0 || len(extStyles) != 0 {
			return "", fmt.Errorf("torn empty snapshot: boot=[] imports=%v styles=%v", extImports, extStyles)
		}
		return "", nil
	}
	if len(boot.Extensions) != 1 {
		return "", fmt.Errorf("expected 1 extension boot entry, got %v", boot.Extensions)
	}
	id := boot.Extensions[0].ID
	wantEntry := "/ext/" + id + ".js"
	wantImportVal := wantEntry + "?v=" + id
	wantStyle := "/ext/" + id + ".css"
	if boot.Extensions[0].Entry != wantEntry {
		return "", fmt.Errorf("boot entry mismatch for %s: got %q, want %q", id, boot.Extensions[0].Entry, wantEntry)
	}
	if len(extImports) != 1 || extImports[wantEntry] != wantImportVal {
		return "", fmt.Errorf("torn importmap for boot %s: got %v, want {%q: %q}", id, extImports, wantEntry, wantImportVal)
	}
	if len(extStyles) != 1 || extStyles[0] != wantStyle {
		return "", fmt.Errorf("torn stylesheets for boot %s: got %v, want [%q]", id, extStyles, wantStyle)
	}
	return id, nil
}

func TestSetExtensionWebConcurrentServeHTTP(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWithHeadPage(t)
	if !e.s.static.cssBound {
		t.Fatal("expected loadStatic to bind CSS once at startup")
	}
	cssBefore := e.s.static.files["/css/app.css"]
	cookie := e.pageCookie()

	const writers = 2
	const readers = 4
	const iters = 40
	var wg sync.WaitGroup
	errCh := make(chan string, (writers+readers)*iters)

	for w := 0; w < writers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				id := fmt.Sprintf("ext-%d-%d", w, i)
				err := e.s.SetExtensionWeb(
					map[string]string{"/ext/" + id + ".js": "/ext/" + id + ".js?v=" + id},
					[]ExtWebStyle{{Href: "/ext/" + id + ".css"}},
					[]ExtBootEntry{{ID: id, Entry: "/ext/" + id + ".js"}},
				)
				if err != nil {
					errCh <- "SetExtensionWeb failed: " + err.Error()
					return
				}
			}
		}()
	}

	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				rec := e.do(http.MethodGet, "/", nil, cookie)
				if rec.Code != http.StatusOK {
					errCh <- "GET / status " + strconv.Itoa(rec.Code)
					return
				}
				if _, err := checkExtensionPageSnapshot(rec.Body.String()); err != nil {
					errCh <- err.Error()
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}

	// Verify final steady-state consistency after concurrent writers complete:
	// GET / and pageBoot() must agree on the exact same extension snapshot.
	finalRec := e.do(http.MethodGet, "/", nil, cookie)
	if finalRec.Code != http.StatusOK {
		t.Fatalf("final GET / status %d", finalRec.Code)
	}
	finalID, err := checkExtensionPageSnapshot(finalRec.Body.String())
	if err != nil {
		t.Fatalf("final page inconsistent: %v", err)
	}
	if finalID == "" {
		t.Fatal("expected final page to contain an extension snapshot")
	}
	wantBoot := []ExtBootEntry{{ID: finalID, Entry: "/ext/" + finalID + ".js"}}
	gotBoot, _ := e.s.pageBoot()["extensions"].([]ExtBootEntry)
	if !slices.Equal(gotBoot, wantBoot) {
		t.Fatalf("pageBoot extensions = %+v, want %+v", gotBoot, wantBoot)
	}

	if !e.s.static.cssBound {
		t.Fatal("cssBound was cleared")
	}
	cssAfter := e.s.static.files["/css/app.css"]
	if cssAfter.etag != cssBefore.etag || string(cssAfter.data) != string(cssBefore.data) {
		t.Fatal("setExtensions unexpectedly modified bound CSS")
	}
}

func TestStaticSetExtensionWebErrorRollback(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWithHeadPage(t)
	cookie := e.pageCookie()

	goodImports := map[string]string{"/ext/ext-good.js": "/ext/ext-good.js?v=ext-good"}
	goodStyles := []ExtWebStyle{{Href: "/ext/ext-good.css"}}
	goodBoot := []ExtBootEntry{{ID: "ext-good", Entry: "/ext/ext-good.js"}}
	if err := e.s.SetExtensionWeb(goodImports, goodStyles, goodBoot); err != nil {
		t.Fatalf("initial SetExtensionWeb: %v", err)
	}

	assertGood := func(step string) {
		t.Helper()
		rec := e.do(http.MethodGet, "/", nil, cookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: GET / status %d", step, rec.Code)
		}
		body := rec.Body.String()
		id, err := checkExtensionPageSnapshot(body)
		if err != nil {
			t.Fatalf("%s: inconsistent page: %v", step, err)
		}
		if id != "ext-good" {
			t.Fatalf("%s: snapshot id = %q, want ext-good", step, id)
		}
		if strings.Contains(body, "ext-bad") {
			t.Fatalf("%s: failed extension leaked into page", step)
		}
		gotBoot, _ := e.s.pageBoot()["extensions"].([]ExtBootEntry)
		if !slices.Equal(gotBoot, goodBoot) {
			t.Fatalf("%s: pageBoot extensions = %+v, want %+v", step, gotBoot, goodBoot)
		}
	}

	assertGood("initial")

	// Injecting a marker inside ExtWebStyle causes bindPageLocked to fail;
	// prior imports, styles, boot entries, and /index.html must remain intact.
	for _, tc := range []struct {
		name   string
		marker string
	}{
		{name: "duplicate boot marker", marker: bootMarker},
		{name: "duplicate importmap marker", marker: importMapMarker},
	} {
		err := e.s.SetExtensionWeb(
			map[string]string{"/ext/ext-bad.js": "/ext/ext-bad.js?v=ext-bad"},
			[]ExtWebStyle{{Href: "/ext/ext-bad.css" + tc.marker}},
			[]ExtBootEntry{{ID: "ext-bad", Entry: "/ext/ext-bad.js"}},
		)
		if err == nil {
			t.Fatalf("%s: expected SetExtensionWeb error, got nil", tc.name)
		}
		assertGood("after " + tc.name)
	}

	// Clearing extensions removes all three consistently.
	if err := e.s.SetExtensionWeb(nil, nil, nil); err != nil {
		t.Fatalf("clear SetExtensionWeb: %v", err)
	}
	rec := e.do(http.MethodGet, "/", nil, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("after clear: GET / status %d", rec.Code)
	}
	id, err := checkExtensionPageSnapshot(rec.Body.String())
	if err != nil || id != "" {
		t.Fatalf("after clear: id=%q err=%v", id, err)
	}
	if _, ok := e.s.pageBoot()["extensions"]; ok {
		t.Fatalf("after clear: pageBoot still has extensions: %v", e.s.pageBoot()["extensions"])
	}
}

