package browser

import (
	"strings"
	"testing"
)

func netEntry(seq float64, method, url string, status float64, extra map[string]any) map[string]any {
	m := map[string]any{"seq": seq, "at": "bad", "method": method, "url": url, "status": status}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestNetworkSummaryNamesWhyRequestsFailed(t *testing.T) {
	entries := []any{
		netEntry(1, "GET", "https://api.corp/a", 200, map[string]any{"ok": true, "duration": 30.0}),
		netEntry(2, "POST", "https://api.corp/save", 503, nil),
		netEntry(3, "POST", "https://api.corp/save2", 500, nil),
		netEntry(4, "GET", "https://api.corp/me", 401, nil),
		netEntry(5, "GET", "https://api.corp/x", 403, nil),
		netEntry(6, "GET", "https://api.corp/missing", 404, nil),
		netEntry(7, "GET", "https://api.corp/data", 200, map[string]any{"ok": true, "redirect": "https://sso.corp/login?next=%2Fdata"}),
		netEntry(8, "GET", "https://cdn.corp/a.js", 0, map[string]any{"error": "TypeError", "duration": 12.0}),
		netEntry(9, "GET", "https://cdn.corp/b.js", 0, map[string]any{"error": "TypeError", "duration": 15000.0}),
		netEntry(10, "GET", "https://cdn.corp/c.js", 0, map[string]any{"error": "TypeError", "duration": 2500.0}),
		netEntry(11, "POST", "https://api.corp/slow", 0, map[string]any{"error": "timeout", "duration": 30000.0}),
		netEntry(12, "GET", "https://api.corp/poll", 0, map[string]any{"error": "AbortError", "duration": 40.0}),
	}
	got := strings.Join(networkSummary(entries), "\n")
	for _, want := range []string{
		"HTTP 5xx ×2（api.corp）",
		"HTTP 401/403 ×2（api.corp）",
		"被重定向到登录页 ×1（api.corp）",
		"HTTP 4xx ×1（api.corp）",
		"请求超时 ×1（api.corp）",
		"网络错误 ×1（cdn.corp），耗时 ≤300ms：页面层看不到具体原因",
		"（推测）",
		"网络错误 ×1（cdn.corp），耗时 ≥10s：通常是连接或响应超时",
		"网络错误 ×1（cdn.corp）：请求没有拿到响应",
		"被页面取消 ×1（api.corp）：通常是页面切换或自己中止了请求，不是故障",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
	if lines := networkSummary(entries[:1]); len(lines) != 0 {
		t.Errorf("a successful request got a failure summary: %v", lines)
	}
	if lines := networkSummary([]any{netEntry(1, "GET", "https://sso.corp/login", 200, map[string]any{"ok": true, "redirect": "https://sso.corp/login?next=1"})}); len(lines) != 0 {
		t.Errorf("a sign-in page redirecting to itself is not a login redirect: %v", lines)
	}
}

func TestFormatNetworkPrintsSummaryAndRedirects(t *testing.T) {
	got := Format("network", map[string]any{"last": 3.0, "entries": []any{
		netEntry(2, "GET", "https://api.corp/data", 200, map[string]any{"ok": true, "redirect": "https://sso.corp/login?next=1"}),
		netEntry(3, "POST", "https://api.corp/save", 500, nil),
	}})
	for _, want := range []string{"GET 200", " → https://sso.corp/login?next=1", "失败汇总：被重定向到登录页 ×1", "失败汇总：HTTP 5xx ×1"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	if !strings.Contains(got, "\n[最新序号 3；") || strings.Index(got, "失败汇总") > strings.Index(got, "[最新序号") {
		t.Errorf("summary belongs before the footer:\n%s", got)
	}
	ok := Format("network", map[string]any{"last": 1.0, "entries": []any{netEntry(1, "GET", "https://a/", 200, map[string]any{"ok": true})}})
	if strings.Contains(ok, "失败汇总") {
		t.Errorf("no failures, no summary:\n%s", ok)
	}
}

func TestNetworkSummaryScopesFailuresToRecordedRequests(t *testing.T) {
	// The document loads, a subrequest fails and succeeds on a later page
	// load, and unrelated resources require authorization. All are in one tab.
	entries := []any{
		netEntry(1, "GET", "https://app.corp/form", 200, nil),
		netEntry(2, "GET", "https://api.corp/items?token=secret", 500, nil),
		netEntry(3, "GET", "https://app.corp/form", 200, nil),
		netEntry(4, "GET", "https://api.corp/items?token=secret", 200, nil),
		netEntry(5, "PUT", "https://api.corp/widgets", 503, nil),
		netEntry(6, "GET", "https://cdn.corp/asset.js", 403, nil),
		netEntry(7, "GET", "https://cdn.corp/profile", 401, nil),
	}
	got := strings.Join(networkSummary(entries), "\n")
	for _, want := range []string{
		"HTTP 5xx ×2（api.corp）", "所列请求返回服务端错误", "console", "--since",
		"HTTP 401/403 ×2（cdn.corp）", "所列请求未获授权", "ask-user --until-url",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
	for _, bad := range []string{"页面本身没问题", "稍后重试", "登录已失效", "app.corp", "/items", "secret", "/profile"} {
		if strings.Contains(got, bad) {
			t.Errorf("unexpected %q in summary:\n%s", bad, got)
		}
	}
}

func TestWriteReplyShowsRequestsThatFailedDuringTheAction(t *testing.T) {
	got := Format("click", map[string]any{
		"networkFailed": 2.0, "networkSince": 41.0,
		"networkFailures": []any{
			map[string]any{"method": "POST", "url": "https://api.corp/save", "status": 500.0},
			map[string]any{"method": "GET", "url": "https://cdn.corp/a.js", "status": 0.0, "error": "TypeError"},
		},
	})
	want := "动作期间 2 个请求失败：POST https://api.corp/save 500；GET https://cdn.corp/a.js 失败(TypeError)（argo browser network --failed --since 41）\n"
	if !strings.Contains(got, want) {
		t.Errorf("got:\n%s", got)
	}
	if strings.Contains(Format("click", map[string]any{}), "请求失败") {
		t.Error("a write without failed requests mentions them")
	}
}

func TestSnapshotTellsHowToAskForLessWhenItIsBig(t *testing.T) {
	small := Format("snapshot", map[string]any{"snapshot": strings.Repeat("- generic\n", 30)})
	if strings.Contains(small, "省 token") {
		t.Errorf("a small snapshot got a hint:\n%s", small)
	}
	big := Format("snapshot", map[string]any{"snapshot": strings.Repeat("- generic\n", bigSnapshotLines+5)})
	for _, want := range []string{"[快照 125 行；", "snapshot -i", "--root @ref", "--diff"} {
		if !strings.Contains(big, want) {
			t.Errorf("big snapshot lacks %q:\n%s", want, big[len(big)-200:])
		}
	}
}
