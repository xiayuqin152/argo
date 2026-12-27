package server

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"loom/internal/statefile"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

var bootBlock = regexp.MustCompile(`<script type="application/json" id="loom-boot">(.*?)</script>`)

// bootOf returns the JSON of the page's boot block; exactly one must exist.
func bootOf(t *testing.T, page string) string {
	t.Helper()
	m := bootBlock.FindAllStringSubmatch(page, -1)
	if len(m) != 1 {
		t.Fatalf("page has %d boot blocks: %s", len(m), page)
	}
	return m[0][1]
}

func getPage(t *testing.T, s *staticFiles, gz bool) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Host = "127.0.0.1:3430"
	if gz {
		r.Header.Set("Accept-Encoding", "gzip")
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /: %d %s", w.Code, w.Body)
	}
	return w
}

// B2: the page carries this moment's boot data, escaped so it cannot end its
// script block, and its ETag follows the data.
func TestThePageCarriesItsBootData(t *testing.T) {
	page := testPage + "\n" + `<link rel="stylesheet" href="/css/ext.css" data-loom="ext" data-cap="ext">`
	s := loadFrom(t, fstest.MapFS{"index.html": {Data: []byte(page)}, "favicon.svg": {Data: []byte("<svg/>")},
		"js/app.js": {Data: []byte("1")}, "css/app.css": {Data: []byte("b{}")}, "css/ext.css": {Data: []byte(".bd{}")}})
	data := map[string]any{"capabilities": []string{"terminal.display"}, "host": "</script><b>x"}
	s.boot = func() map[string]any { return data }

	first := getPage(t, s, false)
	raw := bootOf(t, first.Body.String())
	if strings.Contains(raw, "<") || strings.Contains(raw, ">") {
		t.Fatalf("boot data is not escaped: %s", raw)
	}
	var got struct {
		Capabilities []string `json:"capabilities"`
		Host         string   `json:"host"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil || got.Host != "</script><b>x" || !slices.Equal(got.Capabilities, []string{"terminal.display"}) {
		t.Fatalf("boot data %s: %+v %v", raw, got, err)
	}
	if strings.Contains(first.Body.String(), "<!--loom:boot-->") {
		t.Fatal("the marker is still in the page")
	}
	// A stylesheet for a capability that is off is not linked (the import map
	// still lists every file).
	if strings.Contains(first.Body.String(), `data-cap="ext"`) {
		t.Fatalf("the ext stylesheet is in a page without the capability: %s", first.Body)
	}

	// Same data: same bytes and ETag. The gzip representation decodes to them.
	again := getPage(t, s, false)
	if again.Header().Get("ETag") != first.Header().Get("ETag") || again.Body.String() != first.Body.String() {
		t.Fatal("unchanged boot data changed the page")
	}
	zipped := getPage(t, s, true)
	if zipped.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("no gzip: %v", zipped.Header())
	}
	zr, err := gzip.NewReader(bytes.NewReader(zipped.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := io.ReadAll(zr)
	if string(plain) != first.Body.String() {
		t.Fatal("the gzip page is not the plain page")
	}

	// A switch flips: the page and its ETag follow.
	data = map[string]any{"capabilities": []string{"terminal.display", "ext"}, "host": "h"}
	after := getPage(t, s, false)
	if after.Header().Get("ETag") == first.Header().Get("ETag") || !strings.Contains(bootOf(t, after.Body.String()), `"ext"`) {
		t.Fatalf("the page did not follow its boot data: %s", after.Body)
	}
	// With the capability on, the stylesheet is there at its hashed URL.
	if want := `href="/css/ext.css?v=` + s.files["/css/ext.css"].hash + `" data-loom="ext"`; !strings.Contains(after.Body.String(), want) {
		t.Fatalf("the ext stylesheet is missing or not hashed (%s): %s", want, after.Body)
	}
}

// What the page gets for its first paint is what GET /api/health reports for
// the same fields at that moment.
func TestThePageBootMatchesHealth(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newHandlerEnv(t, New)
	// A state-file recovery and a live warning reach the page's copy as
	// they reach health's (merge with FT16-01/BG60-05).
	statefile.Report(statefile.Warning{Component: "test-kind", Message: "已恢复"})
	e.s.LiveWarnings = func() []statefile.Warning {
		return []statefile.Warning{{Component: "restart-stack", Message: "没有完成"}}
	}
	w := e.do(http.MethodGet, "/", nil, e.pageCookie())
	if w.Code != http.StatusOK {
		t.Fatalf("GET /: %d", w.Code)
	}
	var boot, health map[string]json.RawMessage
	if err := json.Unmarshal([]byte(bootOf(t, w.Body.String())), &boot); err != nil {
		t.Fatal(err)
	}
	e.api(http.MethodGet, "/api/health", nil, &health)
	keys := []string{"version", "commit", "build", "capabilities", "host", "installations", "warnings"}
	for _, k := range keys {
		if boot[k] == nil || string(boot[k]) != string(health[k]) {
			t.Errorf("%s: page %s, health %s", k, boot[k], health[k])
		}
	}
	if len(boot) != len(keys) {
		t.Errorf("boot carries more than the first paint needs: %v", boot)
	}
	if _, ok := health["vscode"]; ok {
		t.Error("health still reports vscode")
	}
}
