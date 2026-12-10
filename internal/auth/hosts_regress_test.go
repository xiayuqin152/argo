package auth

import (
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
)

// OR-12 (docs/api.md v1.15): Orca keyed per-host state without the host and
// two hosts overwrote each other. In the browser/WKWebView every dev machine
// is a different local port on 127.0.0.1, and cookies do not separate ports:
// logging in to host B must not log out host A. The cookie jar below, like
// a browser, keeps one cookie per name for 127.0.0.1 whatever the port.
//
// Mutation: CookieName returns a fixed "loom" → red.
func TestRegressOR12TwoHostsKeepTheirOwnSession(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	tokenA, tokenB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	a := httptest.NewServer(New(tokenA, MemorySessions(tokenA)).Wrap(ok))
	defer a.Close()
	b := httptest.NewServer(New(tokenB, MemorySessions(tokenB)).Wrap(ok))
	defer b.Close()
	jar, _ := cookiejar.New(nil) // ignores ports, like browsers
	lastKey := ""
	client := &http.Client{
		Jar:       jar,
		Transport: browserTransport{},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Fragment != "" {
				_, k, _ := strings.Cut(req.URL.Fragment, "loom-key=")
				k, _, _ = strings.Cut(k, "&")
				lastKey = k
			}
			return nil
		},
	}
	get := func(base, path, key string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if key != "" {
			req.Header.Set(PageKeyHeader, key)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := get(a.URL, "/?t="+tokenA, ""); c != http.StatusOK || len(lastKey) != 64 {
		t.Fatalf("login A: %d keyLen=%d", c, len(lastKey))
	}
	keyA := lastKey
	lastKey = ""
	if c := get(b.URL, "/?t="+tokenB, ""); c != http.StatusOK || len(lastKey) != 64 {
		t.Fatalf("login B: %d keyLen=%d", c, len(lastKey))
	}
	keyB := lastKey
	if c := get(a.URL, "/api/health", keyA); c != http.StatusOK {
		t.Fatalf("host A after logging in to host B: %d", c)
	}
	if c := get(b.URL, "/api/health", keyB); c != http.StatusOK {
		t.Fatalf("host B: %d", c)
	}
	if CookieName(strings.TrimPrefix(a.URL, "http://")) == CookieName(strings.TrimPrefix(b.URL, "http://")) {
		t.Fatal("two ports share a cookie name")
	}
}
