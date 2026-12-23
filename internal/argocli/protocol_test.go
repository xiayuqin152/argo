package argocli

import (
	"slices"
	"strings"
	"testing"
)

func TestSimulatorCapabilities(t *testing.T) {
	for op, capability := range map[string]Capability{
		"GET devices": Read, "GET status": Read, "GET screenshot": Read,
		"POST connect": WriteGlobal, "POST install": WriteGlobal,
		"POST input": WriteOwnWS, "POST launch": WriteOwnWS, "POST disconnect": WriteOwnWS,
	} {
		method, action, _ := strings.Cut(op, " ")
		pattern := method + " /api/workspaces/{id}/simulator/" + action
		if route, ok := LookupRoute(pattern); !ok || route.Capability != capability {
			t.Errorf("%s = %+v %v; want %s", pattern, route, ok, capability)
		}
	}
	for _, op := range []string{"erase", "delete", "shutdown", "shell"} {
		if _, ok := LookupRoute("POST /api/workspaces/{id}/simulator/" + op); ok {
			t.Errorf("unsafe action registered: %s", op)
		}
	}
}

func TestModelTierCapabilities(t *testing.T) {
	for pattern, want := range map[string]Capability{
		"GET /api/model-tiers": Read, "PUT /api/model-tiers": WriteGlobal, "DELETE /api/model-tiers": Destructive,
	} {
		route, ok := LookupRoute(pattern)
		if !ok || route.Capability != want {
			t.Errorf("%s = %+v, %v; want %s", pattern, route, ok, want)
		}
	}
}

func TestDeferredMessageCapabilities(t *testing.T) {
	for pattern, capability := range map[string]Capability{
		"POST /api/sessions/{id}/send":                   WriteOwnWS,
		"GET /api/sessions/{id}/wakes":                   Read,
		"POST /api/sessions/{id}/wakes":                  WriteOwnWS,
		"DELETE /api/sessions/{id}/wakes/{wake}":         WriteOwnWS,
		"GET /api/agents/{run}/queue":                    Read,
		"GET /api/agents/{run}/queue/{id}":               Read,
		"POST /api/agents/{run}/queue":                   WriteOwnWS,
		"PUT /api/agents/{run}/queue":                    WriteOwnWS,
		"DELETE /api/agents/{run}/queue":                 WriteOwnWS,
		"PUT /api/agents/{run}/queue/{id}":               WriteOwnWS,
		"DELETE /api/agents/{run}/queue/{id}":            WriteOwnWS,
		"POST /api/agents/{run}/queue/{id}/send":         WriteOwnWS,
		"POST /api/agents/{run}/queue/flush":             WriteOwnWS,
		"GET /api/terminals/{id}/chat":                   Read,
		"POST /api/terminals/{id}/interrupt":             WriteOwnWS,
		"GET /api/terminals/{id}/continue":               Read,
		"POST /api/terminals/{id}/wakes/{wake}/continue": WriteOwnWS,
		"GET /api/terminals/{id}/wakes":                  Read,
		"POST /api/terminals/{id}/wakes":                 WriteOwnWS,
		"DELETE /api/terminals/{id}/wakes/{wake}":        WriteOwnWS,
		"POST /api/terminals/{id}/compact":               WriteOwnWS, // types /compact into a terminal of the caller's workspace
	} {
		t.Run(pattern, func(t *testing.T) {
			route, ok := LookupRoute(pattern)
			if !ok || route.Capability != capability {
				t.Fatalf("%s: %+v, exists=%v; want %s", pattern, route, ok, capability)
			}
		})
	}
}

func TestDoctorCLIEnvCapabilities(t *testing.T) {
	for pattern, capability := range map[string]Capability{
		"GET /api/doctor/cli-env":          Read,
		"POST /api/doctor/cli-env/preview": Read,
		"POST /api/doctor/cli-env/fix":     WriteGlobal, // rewrites the user's ~/.claude/settings.json or ~/.codex/config.toml
	} {
		route, ok := LookupRoute(pattern)
		if !ok || route.Capability != capability {
			t.Errorf("%s = %+v, exists=%v; want %s", pattern, route, ok, capability)
		}
	}
	// GET /api/doctor probes every CLI for seconds and stays a page/Mac route.
	if _, ok := LookupRoute("GET /api/doctor"); ok {
		t.Error("GET /api/doctor must stay outside the Agent transport")
	}
}

func TestJSONRoutesDeclareOneCapabilityEach(t *testing.T) {
	valid := map[Capability]bool{Read: true, WriteOwnWS: true, WriteGlobal: true, Destructive: true}
	seen := make(map[string]bool, len(JSONRoutes))
	for _, route := range JSONRoutes {
		if route.Pattern == "" {
			t.Fatal("route with an empty pattern")
		}
		if seen[route.Pattern] {
			t.Fatalf("duplicate route %q", route.Pattern)
		}
		seen[route.Pattern] = true
		if !valid[route.Capability] {
			t.Errorf("%s has no declared capability: %q", route.Pattern, route.Capability)
		}
		got, ok := LookupRoute(route.Pattern)
		if !ok || got != route {
			t.Errorf("LookupRoute(%q) = %+v, %v; want %+v", route.Pattern, got, ok, route)
		}
	}
	for _, pattern := range []string{
		"POST /api/skills/install", "POST /api/skills/rollback", "DELETE /api/sessions/{id}",
		"PUT /api/agents/lead-prompt", "PUT /api/automation/settings", "PUT /api/network/proxy",
	} {
		route, ok := LookupRoute(pattern)
		if !ok || route.Capability != WriteGlobal && route.Capability != Destructive {
			t.Errorf("sensitive route %s = %+v, %v", pattern, route, ok)
		}
	}
	for pattern, want := range map[string]Capability{
		"GET /api/sessions/{id}/resume-command":                              Read,
		"GET /api/sessions/{id}/answer":                                      Read,
		"GET /api/sessions/external":                                         Read,
		"GET /api/usage/upstream":                                            Read,
		"GET /api/upstream/gate":                                             Read,
		"GET /api/sessions/trash":                                            Read,
		"POST /api/agents":                                                   WriteOwnWS,  // recipe run
		"GET /api/quick-commands":                                            Read,        // recipe list
		"GET /api/activity":                                                  Read,        // feat/activity-timeline: read-only cross-Agent timeline
		"GET /api/usage/pricing":                                             Read,        // the user price table
		"PUT /api/usage/pricing":                                             WriteGlobal, // edits shared config.json
		"GET /api/tps/history":                                               Read,        // live rate and recorded usage from the native transcripts
		"PUT /api/workspaces/{id}/notes":                                     WriteOwnWS,
		"POST /api/workspaces/{id}/links":                                    WriteOwnWS,
		"DELETE /api/workspaces/{id}/links/{linkId}":                         WriteOwnWS,
		"GET /api/workspaces/{id}/consults":                                  Read,
		"POST /api/workspaces/{id}/consults":                                 WriteOwnWS,
		"POST /api/workspaces/{id}/consults/{consult}/targets/{run}/replies": WriteOwnWS,
		"POST /api/sessions/cleanup-plans":                                   Read,
		"POST /api/sessions/cleanup-plans/{plan}/execute":                    Destructive,
		"PATCH /api/workspaces/{id}/consults/{consult}/targets/{run}/replies/{reply}": WriteOwnWS,
		"PUT /api/agents/{run}/budget":                           WriteOwnWS,
		"GET /api/review-debates/settings":                       Read,
		"GET /api/workspaces/{id}/review-debates":                Read,
		"POST /api/workspaces/{id}/review-debates":               WriteOwnWS,
		"GET /api/workspaces/{id}/review-debates/{debate}":       Read,
		"POST /api/workspaces/{id}/review-debates/{debate}/stop": WriteOwnWS,
		"GET /api/worktrees":                                     Read,
		"GET /api/worktrees/precheck":                            Read, // featscan4 #5: read-only merge prediction
		"POST /api/projects/{id}/worktrees/scan-roots":           WriteGlobal,
		"POST /api/projects/{id}/worktrees/scan-roots/remove":    WriteGlobal,
		"POST /api/projects/{id}/worktrees/external":             WriteGlobal,
		// feat/notify-outbox: reading the delivery history is read; retrying
		// sends again to an external webhook, so an Agent needs approval.
		"GET /api/notify/history":                  Read,
		"POST /api/notify/history/{id}/retry":      WriteGlobal,
		"GET /api/git/settings":                    Read,
		"PUT /api/git/settings":                    WriteGlobal,
		"PUT /api/worktree-setup":                  WriteGlobal,
		"GET /api/ext/mr/badge":                          Read,
		"GET /api/ext/example/mr/badge":                  Read,
		"GET /api/ext/example/mr/reviewers":              Read,
		"GET /api/ext/example/mr/reviewers/search":       Read,
		"POST /api/skills/uninstall":               Destructive,
		"GET /api/skills/argo-cli/missing":         Read,
		"POST /api/skills/argo-cli/preview":        Read,
		"POST /api/skills/install":                 WriteGlobal,
		"GET /api/repositories/scan":               Read,
		"POST /api/repositories/clone":             WriteGlobal,
		"POST /api/projects/import":                WriteGlobal,
		"GET /api/projects/{id}/roots/remove-plan": Read,
		"POST /api/projects/{id}/roots/remove":     WriteGlobal,
		"GET /api/workspaces":                      Read,
		"POST /api/agents/ping":                    WriteGlobal, // one prompt to the CLI model spends quota
		"GET /api/runtime/herdr-core":              Read,
		"POST /api/runtime/herdr-core/update":      WriteGlobal,
	} {
		route, ok := LookupRoute(pattern)
		if !ok || route.Capability != want {
			t.Errorf("route %s = %+v, %v; want %s", pattern, route, ok, want)
		}
	}
	for _, pattern := range []string{"POST /api/agent-approvals/x/approve", "POST /api/ext/example/mr/reviewers", "POST /api/browser/grant", "DELETE /api/browser/grant", "POST /api/browser/audit", "POST /api/activity", "POST /api/sessions/trash/{token}/restore", "PUT /api/workspaces/{id}/status", "PUT /api/workspaces/{id}/parent", "POST /api/tasks/{id}/stop", "worktree.protection",
		"GET /api/runtime/argo", "POST /api/runtime/argo/update",
		// 对抗审阅: only the user decides these.
		"PUT /api/review-debates/settings", "PUT /api/workspaces/{id}/review-debates/{debate}/brief", "POST /api/workspaces/{id}/review-debates/{debate}/confirm",
		"POST /api/workspaces/{id}/review-debates/{debate}/pause", "POST /api/workspaces/{id}/review-debates/{debate}/resume", "POST /api/workspaces/{id}/review-debates/{debate}/verdict"} {
		if _, ok := LookupRoute(pattern); ok {
			t.Errorf("route must stay outside the Agent transport: %s", pattern)
		}
	}
}

// An Agent that never opened the guide still gets the habit from the help and
// the Lead prompt; the guide must say the same: text replies, not --json.
func TestBrowserGuideTeachesTextRepliesAndTheSnapshotRules(t *testing.T) {
	flat := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	browser, err := ReadGuide("references/browser.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"prints compact text by default: read it as it is and do not add `--json`",
		"about 26% fewer tokens than JSON",
		"205737→151913",
		"页面同上",
		"与上次快照相同的行占 N%",
		"`--diff` re-reads instead",
		"变化太多，返回完整快照",
	} {
		if !strings.Contains(flat(browser), want) {
			t.Errorf("browser guide lacks %q", want)
		}
	}
	if !strings.Contains(flat(Guide), "prints compact text, which is what to read (do not add `--json` there)") {
		t.Error("the skill's overview does not tell the Agent to read browser text")
	}
}

func TestNativeSubcommandCapabilities(t *testing.T) {
	valid := map[Capability]bool{Read: true, WriteOwnWS: true, WriteGlobal: true, Destructive: true}
	for group, sub := range NativeSubcommands {
		caps, ok := NativeCapabilities[group]
		if !ok {
			t.Fatalf("group %q has subcommands but no capability table", group)
		}
		for _, name := range sub {
			if !valid[caps[name]] {
				t.Errorf("%s %s has no valid capability: %q", group, name, caps[name])
			}
		}
		if len(caps) != len(NativeSubcommands[group]) {
			t.Errorf("group %q: %d subcommands but %d capabilities (a private verb or missing entry)", group, len(NativeSubcommands[group]), len(caps))
		}
	}
}

func TestAliasCapabilities(t *testing.T) {
	seen := map[string]bool{}
	for _, alias := range CommandAliases() {
		key := alias.Group + " " + alias.Alias
		if seen[key] {
			t.Fatalf("duplicate alias %s", key)
		}
		seen[key] = true
		if !slices.Contains(NativeSubcommands[alias.Group], alias.Canonical) {
			t.Errorf("alias %s -> %s points at an unknown canonical command", key, alias.Canonical)
		}
		want := NativeCapabilities[alias.Group][alias.Canonical]
		if alias.Capability != want {
			t.Errorf("alias %s -> %s is %s but canonical is %s; aliases must not change capability", key, alias.Canonical, alias.Capability, want)
		}
	}
}

func TestSuggestEditDistance(t *testing.T) {
	cases := map[string]string{
		"strt":   "start",
		"stp":    "stop",
		"lits":   "list",
		"zzzz":   "",
		"stat":   "start",
		"statu":  "status",
		"checkk": "check",
	}
	for typed, want := range cases {
		if got := Suggest(typed, NativeSubcommands["task"]); got != want {
			t.Errorf("Suggest(%q) = %q, want %q", typed, got, want)
		}
	}
	if got := Suggest("pickk", NativeSubcommands["task race"]); got != "pick" {
		t.Errorf("race suggestion: got %q, want pick", got)
	}
	if got := Suggest("deleet", SortedSubcommands("worktree")); got != "delete" {
		t.Errorf("worktree alias suggestion: got %q, want delete", got)
	}
	if got := Suggest("remvoe", SortedSubcommands("worktree")); got != "remove" {
		t.Errorf("worktree typo: got %q, want remove", got)
	}
	// Unrelated words must not produce a confident wrong hint.
	if got := Suggest("xyzzzz", NativeSubcommands["task"]); got != "" {
		t.Errorf("unrelated word hinted %q", got)
	}
}

// feat/mew-borrow A3: the token-usage summary is a read an Agent can make. The
// zone it observes and the usage-adjacent writes stay outside the transport.
func TestUsageSummaryIsAReadRoute(t *testing.T) {
	route, ok := LookupRoute("GET /api/usage/summary")
	if !ok || route.Capability != Read {
		t.Fatalf("GET /api/usage/summary = %+v, exists=%v; want read", route, ok)
	}
	for _, pattern := range []string{
		"PUT /api/timezone",     // pins the user's zone
		"GET /api/timezone",     // page-owned zone state
		"GET /api/digest",       // observes tz as well and builds a report
		"POST /api/digest/send", // sends a message to the user's channel
		"GET /api/checkpoints/usage",
	} {
		if _, ok := LookupRoute(pattern); ok {
			t.Errorf("route must stay outside the Agent transport: %s", pattern)
		}
	}
}
