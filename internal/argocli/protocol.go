// Package argocli contains the version-matched Argo CLI guide and its local
// JSON transport contract. It has no desktop or third-party CLI dependency.
package argocli

import (
	"embed"
	"encoding/json"
	"io/fs"
)

//go:embed skills/argo-cli/SKILL.md
var Guide string

//go:embed skills/argo-cli/references/*.md
var references embed.FS

func ReadGuide(reference string) (string, error) {
	if reference == "" {
		return Guide, nil
	}
	b, err := references.ReadFile("skills/argo-cli/" + reference)
	return string(b), err
}

type GuideTopic struct {
	Name      string `json:"name"`
	Reference string `json:"reference"`
}

// Guides derives the topics from the embedded files, so list and get agree.
func Guides() ([]GuideTopic, error) {
	files, err := fs.Glob(references, "skills/argo-cli/references/*.md")
	if err != nil {
		return nil, err
	}
	out := []GuideTopic{{Name: "argo-cli", Reference: ""}}
	for _, path := range files {
		out = append(out, GuideTopic{Name: "argo-cli", Reference: path[len("skills/argo-cli/"):]})
	}
	return out, nil
}

// SkillFiles exposes the exact version shipped with this daemon for inspection
// and an explicitly selected install. It never installs into a CLI on startup.
func SkillFiles() (map[string][]byte, error) {
	out := map[string][]byte{"SKILL.md": []byte(Guide)}
	topics, err := Guides()
	if err != nil {
		return nil, err
	}
	for _, t := range topics {
		if t.Reference == "" {
			continue
		}
		b, err := ReadGuide(t.Reference)
		if err != nil {
			return nil, err
		}
		out[t.Reference] = []byte(b)
	}
	return out, nil
}

type Request struct {
	Method  string          `json:"method"`
	Path    string          `json:"path"`
	Body    json.RawMessage `json:"body,omitempty"`
	IfMatch string          `json:"ifMatch,omitempty"`
}

type Response struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body,omitempty"`
}

// Capability is the greatest effect an Agent call to one route may have.
// User-originated page requests keep their ordinary validation in every tier.
type Capability string

const (
	Read        Capability = "read"
	WriteOwnWS  Capability = "write-own-ws"
	WriteGlobal Capability = "write-global"
	Destructive Capability = "destructive"
)

// Route couples an exact API mux pattern with its Agent capability. Keep every
// admitted route in this one table: adding a pattern without choosing its
// effect is a compile-time omission that TestJSONRoutes rejects.
type Route struct {
	Pattern    string
	Capability Capability
}

// JSONRoutes is deliberately finite: no streams, socket upgrades, downloads,
// auth credentials, approval decisions or internal event injection cross the
// CLI JSON transport. Entries are exact patterns from the full API mux, never
// wildcard aliases for fixed endpoints.
var JSONRoutes = []Route{
	{"GET /api/workspaces/{id}/simulator/devices", Read}, {"GET /api/workspaces/{id}/simulator/status", Read},
	{"GET /api/workspaces/{id}/simulator/screenshot", Read},
	// Connecting reserves a shared Mac Simulator and can boot its OS. Install
	// reads an authorized Mac app bundle and writes the shared device. Both ask.
	{"POST /api/workspaces/{id}/simulator/connect", WriteGlobal}, {"POST /api/workspaces/{id}/simulator/install", WriteGlobal},
	{"POST /api/workspaces/{id}/simulator/disconnect", WriteOwnWS}, {"POST /api/workspaces/{id}/simulator/input", WriteOwnWS}, {"POST /api/workspaces/{id}/simulator/launch", WriteOwnWS},
	{"GET /api/skills", Read}, {"GET /api/skills/show", Read}, {"GET /api/skills/argo-cli/missing", Read}, {"POST /api/skills/argo-cli/preview", Read}, {"POST /api/skills/preview", Read}, {"GET /api/skills/reviews/{review}", Read}, {"POST /api/skills/install", WriteGlobal}, {"POST /api/skills/uninstall", Destructive}, {"POST /api/skills/rollback", WriteGlobal},
	{"GET /api/health", Read},
	// 通知外发投递记录（feat/notify-outbox）：读取为 read；手动重试会再次
	// 向外部 webhook 发消息，属于外部效果，Agent 调用归 write-global 审批。
	// 目标配置和测试消息仍只给页面用户，不放进这张表。
	{"GET /api/notify/history", Read}, {"POST /api/notify/history/{id}/retry", WriteGlobal},
	// The doctor's check of the env values Claude Code's settings.json and
	// Codex's config.toml will not expand (feat/doctor-cli-env): the scan and
	// the preview only read; the fix rewrites the user's own settings.json or
	// config.toml in their home directory, so an Agent's call waits for the
	// user's approval.
	{"GET /api/doctor/cli-env", Read}, {"POST /api/doctor/cli-env/preview", Read}, {"POST /api/doctor/cli-env/fix", WriteGlobal},
	{"GET /api/usage/upstream", Read},
	{"GET /api/upstream/gate", Read},
	// Read-only cross-Agent activity timeline (feat/activity-timeline): it
	// assembles existing cached Agent records, never writes anything. Read is
	// not scoped to the caller's workspace (same as GET /api/agents); Agents
	// narrow the read themselves with the ws/run query parameters.
	{"GET /api/activity", Read},
	// The live token rate and the recorded usage of the native transcripts:
	// a read samples what was appended, it never writes a transcript.
	{"GET /api/tps/history", Read},
	// The user's own price table (feat/usage-by-repo): reading it is harmless;
	// writing it edits config.json, which the gateway also reads, so an Agent
	// call waits for the user's approval.
	{"GET /api/usage/pricing", Read}, {"PUT /api/usage/pricing", WriteGlobal},

	// Token usage and cost aggregated from the local transcripts (feat/mew-borrow
	// A3): an Agent answers "how much did I spend this week" itself. Read, not
	// scoped to the caller's workspace (same as GET /api/agents). The handler's
	// tz parameter would persist the caller's zone as the user's (usertz), so the
	// CLI transport refuses it (dispatchCLIRequest); refresh=1 only asks for one
	// more incremental scan of Argo's own cache.
	{"GET /api/usage/summary", Read},
	{"GET /api/channels", Read}, {"POST /api/channels/open", WriteGlobal}, {"PUT /api/channels/{name}", WriteGlobal}, {"POST /api/channels/close", WriteGlobal},
	{"GET /api/cli/hosts", Read},
	{"GET /api/projects", Read}, {"POST /api/projects", WriteGlobal}, {"PUT /api/projects/{id}", WriteGlobal}, {"DELETE /api/projects/{id}", Destructive}, {"POST /api/projects/{id}/roots", WriteGlobal}, {"GET /api/projects/{id}/roots/remove-plan", Read}, {"POST /api/projects/{id}/roots/remove", WriteGlobal},
	{"GET /api/repositories/scan", Read}, {"POST /api/repositories/clone", WriteGlobal}, {"POST /api/projects/import", WriteGlobal}, // clone additionally denies Agent/task by default
	{"GET /api/workspaces", Read}, {"POST /api/workspaces", WriteGlobal}, {"PUT /api/workspaces/{id}", WriteOwnWS}, {"DELETE /api/workspaces/{id}", Destructive},
	{"GET /api/workspaces/{id}/ports", Read}, {"GET /api/workspaces/{id}/delete-plan", Read}, {"PUT /api/workspaces/{id}/notify", WriteOwnWS},
	{"GET /api/workspaces/{id}/notes", Read}, {"PUT /api/workspaces/{id}/notes", WriteOwnWS},
	{"GET /api/workspaces/{id}/links", Read}, {"POST /api/workspaces/{id}/links", WriteOwnWS}, {"DELETE /api/workspaces/{id}/links/{linkId}", WriteOwnWS},
	{"GET /api/workspaces/{id}/consults", Read}, {"POST /api/workspaces/{id}/consults", WriteOwnWS},
	{"POST /api/workspaces/{id}/consults/{consult}/targets/{run}/replies", WriteOwnWS}, {"PATCH /api/workspaces/{id}/consults/{consult}/targets/{run}/replies/{reply}", WriteOwnWS},
	// 对抗审阅: an author Agent starts and stops its own debate (the handler
	// also requires the caller to be the author) and reads the status. The
	// brief's confirmation, pause, resume, the ruling and the defaults are the
	// user's, from the page only.
	{"GET /api/review-debates/settings", Read}, {"GET /api/workspaces/{id}/review-debates", Read}, {"POST /api/workspaces/{id}/review-debates", WriteOwnWS},
	{"GET /api/workspaces/{id}/review-debates/{debate}", Read}, {"POST /api/workspaces/{id}/review-debates/{debate}/stop", WriteOwnWS},
	{"GET /api/terminals", Read}, {"GET /api/terminals/{id}", Read}, {"GET /api/terminals/{id}/chat", Read}, {"GET /api/terminals/{id}/chat/navigation", Read}, {"POST /api/terminals/{id}/interrupt", WriteOwnWS}, {"POST /api/terminals", WriteOwnWS}, {"PUT /api/terminals/{id}", WriteOwnWS}, {"DELETE /api/terminals/{id}", Destructive}, {"POST /api/terminals/{id}/input", WriteOwnWS},
	{"GET /api/agents", Read}, {"POST /api/agents", WriteOwnWS}, {"GET /api/agents/{run}", Read}, {"PUT /api/agents/{run}", WriteOwnWS},
	{"GET /api/agents/{run}/task-reports/{execution}/previous", Read},
	{"POST /api/agents/{run}/interrupt", WriteOwnWS}, {"POST /api/agents/{run}/restart", WriteOwnWS}, {"POST /api/agents/{run}/reply", WriteOwnWS},
	{"GET /api/agents/{run}/queue", Read}, {"GET /api/agents/{run}/queue/{id}", Read}, {"POST /api/agents/{run}/queue", WriteOwnWS}, {"PUT /api/agents/{run}/queue", WriteOwnWS}, {"DELETE /api/agents/{run}/queue", WriteOwnWS},
	{"PUT /api/agents/{run}/queue/{id}", WriteOwnWS}, {"DELETE /api/agents/{run}/queue/{id}", WriteOwnWS}, {"POST /api/agents/{run}/queue/{id}/send", WriteOwnWS}, {"POST /api/agents/{run}/queue/flush", WriteOwnWS},
	// Wakes also admit bounded same-workspace conditions; handlers bind the caller and native session.
	{"GET /api/terminals/{id}/wakes", Read}, {"POST /api/terminals/{id}/wakes", WriteOwnWS}, {"DELETE /api/terminals/{id}/wakes/{wake}", WriteOwnWS},
	{"GET /api/terminals/{id}/continue", Read}, {"POST /api/terminals/{id}/wakes/{wake}/continue", WriteOwnWS},
	// 「现在压缩」 of a hand-started Claude Code / Codex: types /compact into a terminal of the
	// caller's own workspace, only while it is idle with a high context (an input write, so write-own-ws).
	{"POST /api/terminals/{id}/compact", WriteOwnWS},
	{"GET /api/agents/{run}/answer", Read}, {"GET /api/agents/{run}/handoff", Read}, {"POST /api/agents/{run}/fork", WriteOwnWS},
	{"GET /api/agents/{run}/continue", Read}, {"PUT /api/agents/{run}/continue", WriteOwnWS}, {"POST /api/agents/{run}/continue/cancel", WriteOwnWS},
	{"PUT /api/agents/{run}/budget", WriteOwnWS}, // dispatch also requires the caller's own Run
	{"GET /api/agents/profiles", Read}, {"POST /api/agents/profiles", WriteGlobal},
	{"POST /api/agents/ping", WriteGlobal}, // one prompt to a CLI's model: spends the user's quota
	{"GET /api/agents/lead-prompt", Read}, {"PUT /api/agents/lead-prompt", WriteGlobal}, {"DELETE /api/agents/lead-prompt", Destructive},
	{"GET /api/roles", Read}, {"PUT /api/roles", WriteGlobal}, {"DELETE /api/roles", Destructive},
	{"GET /api/model-tiers", Read}, {"PUT /api/model-tiers", WriteGlobal}, {"DELETE /api/model-tiers", Destructive},
	{"GET /api/tasks/capacity", Read}, {"PUT /api/tasks/capacity", WriteGlobal}, {"PUT /api/tasks/limits", WriteGlobal},
	{"GET /api/agents/continue/settings", Read}, {"PUT /api/agents/continue/settings", WriteGlobal},
	{"GET /api/agents/auto-manage/settings", Read}, {"PUT /api/agents/auto-manage/settings", WriteGlobal},
	{"GET /api/browser/settings", Read}, {"PUT /api/browser/settings", WriteGlobal}, {"GET /api/phone/settings", Read}, {"PUT /api/phone/settings", WriteGlobal},
	{"GET /api/ui/settings", Read}, {"PUT /api/ui/settings", WriteGlobal}, {"GET /api/automation/settings", Read}, {"PUT /api/automation/settings", WriteGlobal},
	{"GET /api/automation/handoff", Read}, {"PUT /api/automation/handoff", WriteGlobal},
	{"GET /api/device-tools", Read}, {"PUT /api/device-tools/config", WriteGlobal}, {"POST /api/device-tools/update", WriteGlobal},
	{"GET /api/runtime/herdr-core", Read}, {"POST /api/runtime/herdr-core/update", WriteGlobal},
	{"GET /api/sessions", Read}, {"GET /api/sessions/vault", Read}, {"GET /api/sessions/trash", Read}, {"POST /api/sessions/cleanup-plans", Read}, {"POST /api/sessions/cleanup-plans/{plan}/execute", Destructive}, {"GET /api/sessions/{id}/location", Read}, {"GET /api/sessions/{id}/details", Read}, {"DELETE /api/sessions/{id}", Destructive}, {"GET /api/sessions/search", Read}, {"GET /api/sessions/sources", Read},
	{"GET /api/sessions/external", Read},
	{"POST /api/sessions/{id}/send", WriteOwnWS},
	{"GET /api/sessions/{id}/wakes", Read}, {"POST /api/sessions/{id}/wakes", WriteOwnWS}, {"DELETE /api/sessions/{id}/wakes/{wake}", WriteOwnWS},
	{"GET /api/sessions/{id}/resume-command", Read}, {"GET /api/sessions/{id}/answer", Read}, {"GET /api/sessions/{id}/transcript", Read}, {"GET /api/sessions/{id}/handoff", Read}, {"GET /api/sessions/{id}/resume-check", Read},
	{"POST /api/sessions/{id}/resume", WriteOwnWS}, {"POST /api/sessions/{id}/fork", WriteOwnWS},
	{"GET /api/agent-approvals/{id}", Read},
	{"GET /api/files/tree", Read}, {"GET /api/files/search", Read}, {"GET /api/stat", Read}, {"GET /api/git/status", Read}, {"GET /api/index/status", Read},
	{"GET /api/git/settings", Read}, {"PUT /api/git/settings", WriteGlobal},
	{"GET /api/worktrees", Read}, {"GET /api/worktrees/precheck", Read},
	{"POST /api/projects/{id}/worktrees/scan-roots", WriteGlobal}, {"POST /api/projects/{id}/worktrees/scan-roots/remove", WriteGlobal}, {"POST /api/projects/{id}/worktrees/external", WriteGlobal},
	{"GET /api/scheduled/tasks", Read}, {"POST /api/scheduled/tasks", WriteGlobal}, {"PUT /api/scheduled/tasks/{id}", WriteGlobal}, {"DELETE /api/scheduled/tasks/{id}", Destructive},
	{"POST /api/scheduled/tasks/{id}/restore", WriteGlobal}, {"POST /api/scheduled/tasks/{id}/run", WriteGlobal}, {"GET /api/scheduled/tasks/{id}/runs", Read}, {"GET /api/scheduled/runs/{id}", Read}, {"POST /api/scheduled/preview", Read},
	{"GET /api/quick-commands", Read}, {"POST /api/quick-commands", WriteGlobal}, {"PUT /api/quick-commands/order", WriteGlobal}, {"PUT /api/quick-commands/{id}", WriteGlobal}, {"DELETE /api/quick-commands/{id}", Destructive}, {"POST /api/quick-commands/restore", WriteGlobal},
	// Read-only ext MR data powers recipe {mr} and reviewer display. Reviewer
	// updates are page-confirmed writes and deliberately absent here.
	{"GET /api/ext/mr/badge", Read}, {"GET /api/ext/example/mr/badge", Read}, {"GET /api/ext/example/mr/reviewers", Read}, {"GET /api/ext/example/mr/reviewers/search", Read},
	{"GET /api/network/proxy", Read}, {"PUT /api/network/proxy", WriteGlobal}, {"POST /api/network/proxy/test", Read},
	{"GET /api/worktree-setup", Read}, {"PUT /api/worktree-setup", WriteGlobal},
}

// LookupRoute returns the one exact admitted pattern, never a prefix match.
func LookupRoute(pattern string) (Route, bool) {
	for _, route := range JSONRoutes {
		if route.Pattern == pattern {
			return route, true
		}
	}
	return Route{}, false
}
