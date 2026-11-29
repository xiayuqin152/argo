package browser

import (
	"strings"
	"testing"
)

func TestNavigationOfTellsLoadedFromNeverStarted(t *testing.T) {
	cases := []struct {
		name      string
		requested string
		page      map[string]any
		state     string
		reason    string
		contains  string
	}{
		{"loaded", "https://a.test/x", map[string]any{"url": "https://a.test/x", "title": "X", "committed": true, "status": float64(200)}, "loaded", "", ""},
		// The real log: goto returned `navigated, loading` with the requested
		// URL and the previous page's title while the tab never left about:blank.
		{"never started", "https://cloud.test/mq", map[string]any{"url": "https://cloud.test/mq", "title": "任务开发 - Dorado", "navigated": true, "loading": true}, "timeout", "no_response", "cloud.test"},
		{"slow", "https://a.test/x", map[string]any{"url": "https://a.test/x", "title": "X", "loading": true, "committed": true}, "timeout", "slow", "wait --load"},
		{"stuck on blank", "https://a.test/x", map[string]any{"url": "about:blank", "title": "", "committed": true}, "failed", "blank", "about:blank"},
		{"http error", "https://a.test/x", map[string]any{"url": "https://a.test/x", "title": "404", "committed": true, "status": float64(404)}, "failed", "http", "HTTP 404"},
		{"server error", "https://a.test/x", map[string]any{"url": "https://a.test/x", "title": "", "committed": true, "status": float64(503)}, "failed", "http", "HTTP 503"},
		{"login redirect", "https://cloud.test/mq", map[string]any{"url": "https://sso.test/user/login?next=%2Fmq", "title": "SSO", "committed": true, "status": float64(200)}, "failed", "login", "登录"},
		{"redirect to another page is not a login", "https://a.test/old", map[string]any{"url": "https://a.test/new", "title": "N", "committed": true, "status": float64(200)}, "loaded", "", ""},
		{"asked for the login page itself", "https://a.test/login", map[string]any{"url": "https://a.test/login", "title": "L", "committed": true, "status": float64(200)}, "loaded", "", ""},
		{"reload has no requested address", "", map[string]any{"url": "about:blank", "title": "", "committed": true}, "loaded", "", ""},
	}
	for _, tc := range cases {
		nav := navigationOf(tc.requested, tc.page)
		if nav["state"] != tc.state || (tc.reason != "" && nav["reason"] != tc.reason) || (tc.reason == "" && nav["reason"] != nil) {
			t.Errorf("%s: %+v", tc.name, nav)
			continue
		}
		if m, _ := nav["message"].(string); tc.contains != "" && !strings.Contains(m, tc.contains) {
			t.Errorf("%s: message %q lacks %q", tc.name, m, tc.contains)
		}
	}
	// A document that never committed has not earned its title.
	if nav := navigationOf("https://a.test/x", map[string]any{"url": "https://a.test/x", "title": "旧标题", "loading": true}); nav["title"] != nil {
		t.Errorf("stale title reported: %+v", nav)
	}
	if nav := navigationOf("https://a.test/x", map[string]any{"url": "https://b.test/x", "title": "B", "committed": true}); nav["redirected"] != true || nav["requested"] != "https://a.test/x" {
		t.Errorf("host change not reported as a redirect: %+v", nav)
	}
}

func TestLooksLikeLogin(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://sso.example.com/user/login?x=1": true,
		"https://a.test/signin":                    true,
		"https://passport.a.test/":                 true,
		"https://a.test/oauth2/authorize":          true,
		"https://a.test/login.html":                true,
		"https://a.test/author/list":               false,
		"https://a.test/authoring":                 false,
		"https://a.test/dashboard":                 false,
		"https://cassandra.test/":                  false,
	} {
		if got := looksLikeLogin(raw); got != want {
			t.Errorf("looksLikeLogin(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestOnlyNavigatingOpsGetANavigationObject(t *testing.T) {
	for _, op := range []string{"click", "fill", "snapshot", "eval", "tabs"} {
		out := map[string]any{"page": map[string]any{"url": "u", "committed": true}}
		addNavigation(op, "", out)
		if out["navigation"] != nil {
			t.Errorf("%s got a navigation object", op)
		}
	}
	for _, op := range []string{"goto", "back", "forward", "reload"} {
		out := map[string]any{"page": map[string]any{"url": "u", "committed": true}}
		addNavigation(op, "", out)
		if out["navigation"] == nil {
			t.Errorf("%s got no navigation object", op)
		}
	}
	// A reply without the page (older Mac) is left alone.
	out := map[string]any{"tab": map[string]any{}}
	addNavigation("goto", "https://a.test/", out)
	if out["navigation"] != nil {
		t.Errorf("navigation invented without page facts: %+v", out)
	}
}

func TestFormatSaysHowTheNavigationEnded(t *testing.T) {
	stuck := map[string]any{"page": map[string]any{"url": "https://c.test/mq", "title": "旧", "navigated": true, "loading": true}}
	addNavigation("goto", "https://c.test/mq", stuck)
	got := Format("goto", stuck)
	if !strings.HasPrefix(got, "已完成\n导航超时（no_response）：导航没有完成：") || !strings.Contains(got, "页面（已导航，仍在加载）：旧  https://c.test/mq") {
		t.Fatalf("text:\n%s", got)
	}
	ok := map[string]any{"page": map[string]any{"url": "https://b.test/x", "title": "B", "navigated": true, "committed": true, "status": float64(200)}}
	addNavigation("goto", "https://a.test/x", ok)
	if got := Format("goto", ok); !strings.Contains(got, "导航完成（HTTP 200；重定向自 https://a.test/x）\n") {
		t.Fatalf("text:\n%s", got)
	}
	plain := map[string]any{"page": map[string]any{"url": "u", "title": "t", "committed": true}}
	addNavigation("reload", "", plain)
	if got := Format("reload", plain); !strings.Contains(got, "导航完成\n") {
		t.Fatalf("text:\n%s", got)
	}
	// open: a clean open prints only the tab; a reused page says so.
	if got := Format("open", map[string]any{"tab": map[string]any{"id": "t3", "url": "https://a.test/"}, "navigation": map[string]any{"state": "loaded"}}); got != "t3\thttps://a.test/\n" {
		t.Fatalf("open: %q", got)
	}
	if got := Format("open", map[string]any{"tab": map[string]any{"id": "t3", "url": "https://a.test/"}, "reused": true}); !strings.HasPrefix(got, "t3\thttps://a.test/\n已有同一页面：复用并切到前台") {
		t.Fatalf("reused open: %q", got)
	}
}
