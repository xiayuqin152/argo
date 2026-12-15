package server

import (
	"runtime"
	"sync"
)

// Capabilities is reported by GET /api/health (api.md v1.10). loomd embeds
// the web page, so the page needs no switch for anything this binary always
// serves; the list holds only names a separately installed client checks
// before using a route: the Mac app (HostSession, AppUpdateCenter) may be
// older or newer than this loomd. Names are lowercase words joined by dots
// and never change meaning.
var Capabilities = []string{
	"terminal.display",    // accept renderer colors and cell measurements at creation and on the IO socket
	"agents.await-viewer", // page-originated protected new Codex launch
	"agents.attention",    // Mac: native attention stream (with agents.replies)
	"agents.replies",      // Mac: replies from a notification
	"app.update",          // Mac: 2026-11-04 /api/app/latest and /api/app/download
}

// CapDesktopRouter is reported by the Mac app's own local serve only (NewLocal):
// it serves GET /api/hosts and routes /api/hosts/{id}/… to the dev machines the
// app registered. The page asks for the host directory only from a daemon that
// says so, so an ordinary serve never sees (or 404s) that request.
const CapDesktopRouter = "desktop.router"

var (
	capMu      sync.Mutex
	capSources []func() []string
)

// AddCapabilities registers names that come and go at run time, such as a
// feature module's switch.
func AddCapabilities(src func() []string) {
	capMu.Lock()
	defer capMu.Unlock()
	capSources = append(capSources, src)
}

// CurrentCapabilities is Capabilities plus the registered sources' names now.
func CurrentCapabilities() []string {
	out := append([]string(nil), Capabilities...)
	if runtime.GOOS != "darwin" {
		out = append(out, "editor")
	}
	capMu.Lock()
	list := append([]func() []string(nil), capSources...)
	capMu.Unlock()
	for _, src := range list {
		out = append(out, src()...)
	}
	return out
}
