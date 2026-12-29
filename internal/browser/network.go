package browser

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// Why requests failed, in one line per kind (`network` and the write reply).
//
// What the page can see of a failed fetch/XHR is the HTTP status, the error
// name and how long it took: WebKit reports every transport failure (DNS, TLS,
// refused, timeout, blocked by CORS) as the same TypeError "Load failed". So
// the summary names what is known (HTTP class, 401/403, a redirect that ended
// on a sign-in page, an XHR timeout) and labels the rest as an inference from
// the duration; the exact transport reason of a *page* load is the `load_failed`
// error of open/goto.

const (
	fastFailMs = 300    // answered (or refused) before any real network round trip
	slowFailMs = 10_000 // the usual connect/response timeouts are 10 s and up
)

type netFailure struct {
	method, url, error string
	status             int
	duration           int
	redirect           string
}

func netFailureOf(m map[string]any) (netFailure, bool) {
	f := netFailure{}
	f.method, _ = m["method"].(string)
	f.url, _ = m["url"].(string)
	f.error, _ = m["error"].(string)
	f.redirect, _ = m["redirect"].(string)
	if n, ok := m["status"].(float64); ok {
		f.status = int(n)
	}
	f.duration = -1
	if n, ok := m["duration"].(float64); ok {
		f.duration = int(n)
	}
	toLogin := f.redirect != "" && looksLikeLogin(f.redirect) && !looksLikeLogin(f.url)
	return f, f.status >= 400 || f.error != "" || toLogin
}

func hostSample(urls []string) string {
	count := map[string]int{}
	for _, raw := range urls {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			count[u.Host]++
		}
	}
	hosts := make([]string, 0, len(count))
	for h := range count {
		hosts = append(hosts, h)
	}
	sort.Slice(hosts, func(i, j int) bool {
		if count[hosts[i]] != count[hosts[j]] {
			return count[hosts[i]] > count[hosts[j]]
		}
		return hosts[i] < hosts[j]
	})
	if len(hosts) > 3 {
		hosts = hosts[:3]
	}
	if len(hosts) == 0 {
		return ""
	}
	return "（" + strings.Join(hosts, "、") + "）"
}

// networkSummary returns the summary lines for the failed entries of a
// `network` result; none when nothing failed.
func networkSummary(entries []any) []string {
	var (
		s5xx, auth, s4xx, login, timeout, aborted []netFailure
		fast, slow, other                         []netFailure
	)
	for _, v := range entries {
		m, _ := v.(map[string]any)
		f, failed := netFailureOf(m)
		if !failed {
			continue
		}
		switch {
		case f.redirect != "" && looksLikeLogin(f.redirect) && !looksLikeLogin(f.url):
			login = append(login, f)
		case f.status == 401 || f.status == 403:
			auth = append(auth, f)
		case f.status >= 500:
			s5xx = append(s5xx, f)
		case f.status >= 400:
			s4xx = append(s4xx, f)
		case f.error == "timeout":
			timeout = append(timeout, f)
		case f.error == "abort" || f.error == "AbortError":
			aborted = append(aborted, f)
		case f.duration >= 0 && f.duration <= fastFailMs:
			fast = append(fast, f)
		case f.duration >= slowFailMs:
			slow = append(slow, f)
		default:
			other = append(other, f)
		}
	}
	urls := func(list []netFailure) []string {
		out := make([]string, len(list))
		for i, f := range list {
			out[i] = f.url
		}
		return out
	}
	var lines []string
	add := func(list []netFailure, format string, args ...any) {
		if len(list) > 0 {
			lines = append(lines, fmt.Sprintf(format, append([]any{len(list), hostSample(urls(list))}, args...)...))
		}
	}
	add(s5xx, "HTTP 5xx ×%d%s，所列请求返回服务端错误。请对照当前页面、console 和 --since 后的新增记录，勿自动重放写请求")
	add(auth, "HTTP 401/403 ×%d%s，所列请求未获授权。请核对相关资源的权限，确需登录时用 ask-user --until-url")
	add(login, "被重定向到登录页 ×%d%s，如当前仍在登录页，请暂停操作并用 ask-user --until-url 请用户登录")
	add(s4xx, "HTTP 4xx ×%d%s：请求被服务端拒绝（参数、路径或权限）；失败请求的响应内容见 network --failed 的“响应”行（仅本地 localhost 和项目主机）")
	add(timeout, "请求超时 ×%d%s：页面设置的 XHR 超时已到，服务端或网络没有及时响应")
	add(fast, "网络错误 ×%d%s，耗时 ≤%dms：页面层看不到具体原因（WebKit 统一报 TypeError / Load failed）；这么快失败通常是 DNS 解析失败、连接被拒、证书错误，或被跨域/拦截策略挡下（推测）", fastFailMs)
	add(slow, "网络错误 ×%d%s，耗时 ≥%ds：通常是连接或响应超时，检查网络、代理和目标主机是否可达（推测）", slowFailMs/1000)
	add(other, "网络错误 ×%d%s：请求没有拿到响应，页面层看不到 DNS/TLS/连接超时的区别；主页面加载失败时 goto/open 的报错会给具体原因")
	add(aborted, "被页面取消 ×%d%s：通常是页面切换或自己中止了请求，不是故障")
	return lines
}

// failureLine is one failed request, short enough for a write reply.
func failureLine(m map[string]any) string {
	f, _ := netFailureOf(m)
	what := fmt.Sprintf("%d", f.status)
	switch {
	case f.error != "":
		what = "失败(" + f.error + ")"
	case f.status < 400 && f.redirect != "":
		what = "重定向到 " + clip(f.redirect, 80)
	}
	return strings.TrimSpace(fmt.Sprintf("%s %s %s", f.method, clip(f.url, 100), what))
}
