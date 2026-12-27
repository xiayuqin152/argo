package desktop

import (
	"net/http"
	"strings"
)

// slowResponse identifies APIs whose first response depends on business work,
// rather than just the Tunnel connection. Do not flush a fictitious 200 before
// that work: its eventual status and error body must reach the caller intact.
// See docs/api.md and the P1-Go supplement's endpoint audit for leaf deadlines.
func slowResponse(r *http.Request) bool {
	// Upload speed and mutations (Git, Agent/CLI startup, repair, restore,
	// notifications) have no common 15-second application deadline.
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || (r.Body != nil && r.Body != http.NoBody) {
		return true
	}
	p := r.URL.Path
	switch p {
	case "/api/git/status", "/api/worktrees", "/api/worktrees/precheck", "/api/browse", "/api/stat", "/api/stats",
		"/api/restore", "/api/restore/ended", "/api/doctor", "/api/diag/bundle", "/api/digest", "/api/host/resources", "/api/roles",
		"/api/attention", "/api/artifact", "/api/artifacts", "/api/image", "/api/download",
		"/api/download/dir/plan", "/api/download/dir", "/api/runtime/argo",
		"/api/repositories/scan", "/api/usage/summary", "/api/usage/upstream", "/api/upstream/gate", "/api/files/search",
		"/api/storage", "/api/device-tools", "/api/model-tiers":
		return true
	}
	for _, namespace := range []string{"/api/ext/", "/api/review/", "/api/terminals", "/api/agents", "/api/sessions", "/api/tasks/", "/api/checkpoints", "/api/workspaces/"} {
		if p == strings.TrimSuffix(namespace, "/") || strings.HasPrefix(p, strings.TrimSuffix(namespace, "/")+"/") {
			return true
		}
	}
	return false
}
