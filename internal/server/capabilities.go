package server

import "sync"

// Capabilities is reported by GET /api/health (api.md v1.10). A page
// connected to a remote host or a separately installed client may run a
// different version from this loomd. Names never change meaning.
var Capabilities = []string{
	"files.source",          // Native text editing and symbol navigation
	"review.patch",          // GET /api/review/patch for a single changed file
	"terminal.display",      // accept renderer colors and cell measurements at creation and on the IO socket
	"agents.await-viewer",   // page-originated protected new Codex launch
	"agents.opening-images", // POST /api/agents accepts images with or without a prompt
	"agents.attention",      // Mac: native attention stream (with agents.replies)
	"agents.replies",        // Mac: replies from a notification
	"chat.changes",          // chat feed on /api/events, wake visible terminals on native transcript writes
	"terminal.dialog",       // GET/POST /api/terminals/{id}/dialog for screen-verified Claude Yes/No menus
	"terminal.suggestion",   // GET /api/terminals/{id}/suggestion and focus-retained dim prompt suggestion rows
	"tasks.scoped-history",  // GET /api/tasks accepts teamRun and parentTaskId on both lists
	"app.update",            // Mac: 2026-11-04 /api/app/latest and /api/app/download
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
	capMu.Lock()
	list := append([]func() []string(nil), capSources...)
	capMu.Unlock()
	for _, src := range list {
		out = append(out, src()...)
	}
	return out
}
