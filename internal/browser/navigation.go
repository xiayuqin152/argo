package browser

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// CallTimeout budgets the local control transport for operations that can
// exceed control.Call's default 10-minute deadline: ask-user (up to 1 hour
// plus grant wait), wait (up to 10 minutes plus grant wait), and explicit
// navigation waits. A zero duration keeps the existing control default.
func CallTimeout(p Params) (time.Duration, error) {
	switch p.Op {
	case "ask-user":
		a, err := checkArgs(p.Op, ops[p.Op], p.Args)
		if err != nil {
			return 0, err
		}
		if p.TimeoutMS < 0 || p.TimeoutMS > time.Hour.Milliseconds() {
			return 0, usage("timeoutMs 必须在 0..%d", time.Hour.Milliseconds())
		}
		if p.GrantWaitMS < 0 || p.GrantWaitMS > MaxTimeout.Milliseconds() {
			return 0, usage("grantWaitMs 必须在 0..600000")
		}
		askDuration := time.Duration(a["timeout"].(float64)) * time.Second
		if p.TimeoutMS > 0 {
			askDuration = time.Duration(p.TimeoutMS) * time.Millisecond
		}
		return time.Duration(p.GrantWaitMS)*time.Millisecond + askDuration + 15*time.Second, nil
	case "wait":
		a, err := checkArgs(p.Op, ops[p.Op], p.Args)
		if err != nil {
			return 0, err
		}
		if p.TimeoutMS < 0 || p.TimeoutMS > MaxTimeout.Milliseconds() {
			return 0, usage("timeoutMs 必须在 0..%d", MaxTimeout.Milliseconds())
		}
		if p.GrantWaitMS < 0 || p.GrantWaitMS > MaxTimeout.Milliseconds() {
			return 0, usage("grantWaitMs 必须在 0..600000")
		}
		waitDuration := commandTimeout(p, a)
		return time.Duration(p.GrantWaitMS)*time.Millisecond + waitDuration + 15*time.Second, nil
	default:
		return NavigationCallTimeout(p)
	}
}

// NavigationCallTimeout budgets a single explicit navigation wait, or an
// explicit timeout on eval/snapshot/find/type/scroll/screenshot/pdf/upload,
// for the local control transport. Grant waiting precedes the host's command
// deadline, and a final five seconds lets its reply cross the control socket.
// A zero duration keeps the existing control default, including batch's
// ten-minute total limit.
func NavigationCallTimeout(p Params) (time.Duration, error) {
	if p.Op != "open" && !navigates(p.Op) && !timeoutOps[p.Op] {
		return 0, nil
	}
	a, err := checkArgs(p.Op, ops[p.Op], p.Args)
	if err != nil {
		return 0, err
	}
	if _, explicit := a["timeout"]; !explicit {
		return 0, nil
	}
	if p.TimeoutMS < 0 || p.TimeoutMS > MaxTimeout.Milliseconds() {
		return 0, usage("timeoutMs 必须在 0..%d", MaxTimeout.Milliseconds())
	}
	if p.GrantWaitMS < 0 || p.GrantWaitMS > MaxTimeout.Milliseconds() {
		return 0, usage("grantWaitMs 必须在 0..600000")
	}
	return time.Duration(p.GrantWaitMS)*time.Millisecond + commandTimeout(p, a) + 5*time.Second, nil
}

// How a navigation ended, in one object the Agent can act on.
//
// The Mac's goto/back/forward/reload reply reports the page after waiting
// for the load; what it reports cannot tell a loaded page from one that never
// started: WebKit gives the *pending* URL and the old title while a navigation
// is unanswered, and a tab that stayed on about:blank looked "navigated,
// loading". The reply's `page` now carries `committed` (a new document really
// replaced the old one) and `status` (its HTTP status); navigationOf turns
// those into `navigation`, added to the reply without touching its fields:
//
//	state   loaded | timeout | failed
//	reason  (not loaded) no_response | slow | blank | http | login
//	message one Chinese sentence saying what happened and what to do
//	url     where the tab is now; requested/redirected when it is elsewhere
//	status  HTTP status of the document, when WebKit gave one
//	title   the page's title (only for a document that really committed)
//
// Load failures the Mac reports as errors (DNS, TLS, refused, timeout on
// open) already carry their reason as the error text and stay errors.

// loginPath marks a URL as a sign-in page. It is only consulted when the tab
// ended up somewhere other than the address it was asked for.
var loginPath = regexp.MustCompile(`(?i)(^|[/._-])(login|signin|sign-in|sso|passport|oauth2?|authorize)([/._-]|$)`)

func navigates(op string) bool {
	switch op {
	case "goto", "back", "forward", "reload":
		return true
	}
	return false
}

// addNavigation attaches `navigation` to a navigating write's reply.
func addNavigation(op, requested string, out map[string]any) {
	if !navigates(op) {
		return
	}
	page, _ := out["page"].(map[string]any)
	if page == nil {
		return
	}
	out["navigation"] = navigationOf(requested, page)
}

// pageSeen is what the last reply on a tab said about its page, and to whom.
type pageSeen struct {
	caller string
	page   string
}

// notePage adds `pageSame: true` to a write's reply when its `page` (URL and
// title) is what the previous reply on this tab, to this same caller, already
// said and the action neither navigated nor left the page loading. Every write
// reply used to repeat the title and URL (a quarter of a reply's tokens in a
// real session); the text form now prints「页面同上」instead. `page` itself is
// unchanged for --json callers.
func (h *Hub) notePage(c Caller, tab string, out map[string]any) {
	page, _ := out["page"].(map[string]any)
	if page == nil {
		return
	}
	navigated, _ := page["navigated"].(bool)
	loading, _ := page["loading"].(bool)
	now := pageSeen{caller: c.key(), page: fmt.Sprint(page["url"]) + "\x00" + fmt.Sprint(page["title"])}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pageSeen == nil {
		h.pageSeen = map[string]pageSeen{}
	}
	prev, seen := h.pageSeen[tab]
	h.pageSeen[tab] = now
	if seen && prev == now && !navigated && !loading {
		out["pageSame"] = true
	}
}

func navigationOf(requested string, page map[string]any) map[string]any {
	final, _ := page["url"].(string)
	title, _ := page["title"].(string)
	loading, _ := page["loading"].(bool)
	committed, _ := page["committed"].(bool)
	status := 0
	if n, ok := page["status"].(float64); ok {
		status = int(n)
	}
	nav := map[string]any{"url": final}
	if committed {
		nav["title"] = title
	}
	if status > 0 {
		nav["status"] = float64(status) // the shape every decoded reply field has
	}
	redirected := requested != "" && !sameLocation(requested, final)
	if requested != "" {
		nav["requested"] = requested
		if redirected {
			nav["redirected"] = true
		}
	}
	fail := func(state, reason, format string, args ...any) map[string]any {
		nav["state"], nav["reason"], nav["message"] = state, reason, fmt.Sprintf(format, args...)
		return nav
	}
	switch {
	case loading && !committed:
		return fail("timeout", "no_response", "导航没有完成：等待上限内没有收到 %s 的响应，标签仍是导航前的页面（标题和内容都不是目标页）；检查网络、代理或登录状态后用 goto 重试，或 wait --load 再等", hostOf(requested, final))
	case loading:
		return fail("timeout", "slow", "页面已开始显示，但等待上限内还没加载完；内容可能不全，可用 wait --load 再等")
	case committed && final == "about:blank" && requested != "" && requested != "about:blank":
		return fail("failed", "blank", "导航失败：页面停在 about:blank，没有真正到达 %s；用 goto 重试，持续如此检查网络或代理", requested)
	case status >= 400:
		return fail("failed", "http", "导航到的页面返回 HTTP %d（页面已加载，内容是服务器的错误页）", status)
	case redirected && committed && looksLikeLogin(final) && !looksLikeLogin(requested):
		return fail("failed", "login", "导航被重定向到登录页（%s），登录可能已失效；需要用户登录时用 ask-user --until-url 请用户完成，不要在登录页继续操作", clip(final, 120))
	}
	nav["state"] = "loaded"
	return nav
}

func hostOf(urls ...string) string {
	for _, raw := range urls {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			return u.Host
		}
	}
	return "目标页面"
}

// sameLocation compares scheme, host and path (a trailing slash, the
// fragment and the query are not a different place): "was the Agent sent
// somewhere else".
func sameLocation(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return a == b
	}
	trim := func(p string) string {
		if p = strings.TrimRight(p, "/"); p == "" {
			return "/"
		}
		return p
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host) && trim(ua.Path) == trim(ub.Path)
}

func looksLikeLogin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return loginPath.MatchString(u.Hostname()) || loginPath.MatchString(u.Path)
}
