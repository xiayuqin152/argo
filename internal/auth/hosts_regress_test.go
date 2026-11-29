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
	client := &http.Client{Jar: jar, Transport: browserTransport{}}
	get := func(base, path string) int {
		t.Helper()
		resp, err := client.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := get(a.URL, "/?t="+tokenA); c != http.StatusOK {
		t.Fatalf("login A: %d", c)
	}
	if c := get(b.URL, "/?t="+tokenB); c != http.StatusOK {
		t.Fatalf("login B: %d", c)
	}
	if c := get(a.URL, "/api/health"); c != http.StatusOK {
		t.Fatalf("host A after logging in to host B: %d", c)
	}
	if c := get(b.URL, "/api/health"); c != http.StatusOK {
		t.Fatalf("host B: %d", c)
	}
	if CookieName(strings.TrimPrefix(a.URL, "http://")) == CookieName(strings.TrimPrefix(b.URL, "http://")) {
		t.Fatal("two ports share a cookie name")
	}
}
