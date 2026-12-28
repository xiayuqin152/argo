package server

import (
	"net/http"

	"loom/internal/uimcp"
)

func (s *Server) registerRoutes(mux *http.ServeMux) {
	s.registerSystemRoutes(mux)
	s.registerWorkspaceRoutes(mux)
	s.registerFileAndGitRoutes(mux)
	s.registerTerminalRoutes(mux)
	s.registerAgentRoutes(mux)
	s.registerTaskRoutes(mux)
	s.registerSessionAndSkillRoutes(mux)
}

func (s *Server) registerSystemRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("POST /api/dependencies/rg/retry", s.retryRGInstall)

	// Managed device-bridge tools (R9): status + in-settings self-update.
	mux.HandleFunc("GET /api/device-tools", s.handleDeviceTools)
	mux.HandleFunc("POST /api/device-tools/update", s.handleDeviceToolsUpdate)
	mux.HandleFunc("PUT /api/device-tools/config", s.handleDeviceToolsConfig)
	mux.HandleFunc("GET /api/runtime/herdr-core", s.handleRuntimeHerdrCore)
	mux.HandleFunc("POST /api/runtime/herdr-core/update", s.handleRuntimeHerdrCoreUpdate)

	mux.HandleFunc("GET /api/browse", s.browse)
	s.registerNetwork(mux)                 // U132: dev-machine proxy settings
	s.registerReplySuggestionSettings(mux) // global reply suggestion settings (UI-only)
	s.registerRedact(mux)                  // FT119-01: page text for an Agent, masked like outbound text
	// 性能诊断: the page's own 20 s sample, stored under <state>/diag.
	s.registerPerfDiag(mux)

	mux.HandleFunc("GET /api/storage", s.storage)                  // FT14-02: stat only
	mux.HandleFunc("POST /api/storage/{id}/clean", s.cleanStorage) // the module's own expiry sweep
	mux.HandleFunc("GET /api/app/latest", s.appLatest)
	mux.HandleFunc("GET /api/app/download", s.appDownload)

	s.registerQuickCommands(mux)  // v1.29
	s.registerConfigTransfer(mux) // FT28-01 导出配置 / 导入配置

	mux.HandleFunc("GET /api/ui/settings", uimcp.GetSettings) // FT169-01 「为 Agent 自动注册界面工具」
	mux.HandleFunc("PUT /api/ui/settings", uimcp.PutSettings)

	mux.HandleFunc("POST /api/exports", s.writeExportFile)
	mux.HandleFunc("DELETE /api/exports", s.deleteExportFile)
}

func (s *Server) registerWorkspaceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/workspaces", s.listWorkspaces)
	mux.HandleFunc("GET /api/projects", s.listProjects)
	mux.HandleFunc("GET /api/project-layout", s.projectLayout)
	mux.HandleFunc("POST /api/project-groups", s.createProjectGroup)
	mux.HandleFunc("PUT /api/project-groups/order", s.reorderProjectGroups)
	mux.HandleFunc("PUT /api/project-groups/{id}", s.updateProjectGroup)
	mux.HandleFunc("DELETE /api/project-groups/{id}", s.deleteProjectGroup)
	mux.HandleFunc("PUT /api/projects/{id}/group", s.setProjectGroup)
	mux.HandleFunc("PUT /api/projects/{id}/pin", s.setProjectPinned)
	mux.HandleFunc("PUT /api/workspaces/{id}/pin", s.setWorkspacePinned)
	mux.HandleFunc("POST /api/projects", s.createProject)
	mux.HandleFunc("POST /api/projects/import", s.importRepositories)
	mux.HandleFunc("POST /api/repositories/clone", s.cloneRepository)
	mux.HandleFunc("GET /api/repositories/scan", s.scanRepositories)
	mux.HandleFunc("POST /api/projects/{id}/roots", s.addProjectRoot)
	mux.HandleFunc("GET /api/projects/{id}/roots/remove-plan", s.projectRootRemovalPlan)
	mux.HandleFunc("POST /api/projects/{id}/roots/remove", s.removeProjectRoot)
	mux.HandleFunc("PUT /api/projects/{id}", s.updateProject)
	mux.HandleFunc("DELETE /api/projects/{id}", s.deleteProject)
	mux.HandleFunc("POST /api/workspaces", s.createWorkspace)
	mux.HandleFunc("PUT /api/workspaces/{id}", s.updateWorkspace)
	mux.HandleFunc("PUT /api/workspaces/{id}/parent", s.setWorkspaceParent)
	mux.HandleFunc("DELETE /api/workspaces/{id}", s.deleteWorkspace)
	mux.HandleFunc("GET /api/workspaces/{id}/delete-plan", s.deletePlanHandler)
	mux.HandleFunc("GET /api/workspaces/deleted", s.listDeletedHandler)
	mux.HandleFunc("POST /api/workspaces/deleted/{name}/restore", s.restoreDeleted)
	mux.HandleFunc("PUT /api/workspaces/{id}/notify", s.setWorkspaceNotify)
	mux.HandleFunc("PUT /api/workspaces/{id}/status", s.setWorkspaceStatus)
	mux.HandleFunc("GET /api/workspaces/{id}/notes", s.workspaceNote) // WN-01
	s.simulatorRoutes(mux)
	mux.HandleFunc("PUT /api/workspaces/{id}/notes", s.setWorkspaceNote)                // WN-01
	mux.HandleFunc("GET /api/workspaces/{id}/links", s.workspaceLinks)                  // WN-02
	mux.HandleFunc("POST /api/workspaces/{id}/links", s.addWorkspaceLink)               // WN-02
	mux.HandleFunc("DELETE /api/workspaces/{id}/links/{linkId}", s.removeWorkspaceLink) // WN-02
	s.registerDebates(mux)
	mux.HandleFunc("GET /api/workspaces/{id}/consults", s.listConsults)
	mux.HandleFunc("POST /api/workspaces/{id}/consults", s.createConsult)
	mux.HandleFunc("POST /api/workspaces/{id}/consults/{consult}/targets/{run}/replies", s.addConsultReply)
	mux.HandleFunc("PATCH /api/workspaces/{id}/consults/{consult}/targets/{run}/replies/{reply}", s.updateConsultReply)
	mux.HandleFunc("POST /api/workspaces/{id}/tasks", s.createTask)
	mux.HandleFunc("POST /api/workspaces/{id}/tasks/{name}/repos", s.addTaskRepo)
	mux.HandleFunc("PUT /api/workspaces/{id}/tasks/{name}/requirement", s.setTaskRequirement)
	mux.HandleFunc("PUT /api/workspaces/{id}/task-of", s.setTaskOf)
	mux.HandleFunc("POST /api/workspaces/{id}/tasks/{name}/restore", s.restoreTask)
	mux.HandleFunc("POST /api/workspaces/{id}/task-base", s.taskBase)
	mux.HandleFunc("POST /api/workspaces/{id}/review-fetch", s.reviewFetch)
	mux.HandleFunc("GET /api/workspaces/{id}/tasks/{name}/changes", s.taskChanges)
	mux.HandleFunc("DELETE /api/workspaces/{id}/tasks/{name}", s.deleteTask)
	mux.HandleFunc("GET /api/workspaces/{id}/ports", s.workspacePorts)
	mux.HandleFunc("GET /api/workspaces/{id}/layouts", s.workspaceLayouts)             // FT28-03
	mux.HandleFunc("PUT /api/workspaces/{id}/layouts/{device}", s.saveWorkspaceLayout) // FT28-03
	mux.HandleFunc("GET /api/worktree-setup", s.worktreeSetupGet)
	mux.HandleFunc("PUT /api/worktree-setup", s.worktreeSetupPut)
	mux.HandleFunc("GET /api/worktree-setup/status", s.worktreeSetupStatus)
	mux.HandleFunc("POST /api/worktree-setup/run", s.worktreeSetupRun)
	mux.HandleFunc("GET /api/worktree-setup/hint", s.worktreeSetupHint)
	mux.HandleFunc("POST /api/worktree-setup/hint/off", s.worktreeSetupHintOff)
}

func (s *Server) registerFileAndGitRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/stat", s.stat)
	mux.HandleFunc("GET /api/stats", s.stats)
	mux.HandleFunc("POST /api/redact/spans", s.redactSpans)
	mux.HandleFunc("GET /api/files/writer", s.FileWriter) // FT85-01
	mux.HandleFunc("GET /api/files/tree", s.fileTree)
	markdown := fileEditor{server: s, markdownOnly: true}
	text := fileEditor{server: s}
	mux.HandleFunc("GET /api/files/content", markdown.content)
	mux.HandleFunc("PUT /api/files/content", markdown.save)
	mux.HandleFunc("GET /api/files/text", text.content)
	mux.HandleFunc("PUT /api/files/text", text.save)
	mux.HandleFunc("GET /api/files/mermaid.js", s.markdownMermaid)
	mux.HandleFunc("GET /api/files/search", s.fileSearch)
	mux.HandleFunc("GET /api/git/status", s.gitStatus)
	mux.HandleFunc("GET /api/git/settings", s.gitSettings)       // WF-FF
	mux.HandleFunc("PUT /api/git/settings", s.updateGitSettings) // WF-FF
	mux.HandleFunc("GET /api/git/abort", s.gitAbortPlan)
	mux.HandleFunc("POST /api/git/abort", s.gitAbort)
	mux.HandleFunc("POST /api/git/abort/restore", s.gitAbortRestore)
	// FT80-01: which hex words are commits (commit links)
	mux.HandleFunc("POST /api/git/objects", s.gitObjects)
	s.registerWorktrees(mux) // v1.44: list/remove/prune Git worktrees of a Project

	mux.HandleFunc("GET /api/index/status", s.indexStatus)
	mux.HandleFunc("GET /api/index/symbols", s.indexNavigation(s.indexSymbols))
	mux.HandleFunc("POST /api/index/outline", s.indexNavigation(s.indexOutline))
	mux.HandleFunc("POST /api/index/definition", s.indexNavigation(s.indexDefinition))

	mux.HandleFunc("POST /api/upload", s.upload)
	mux.HandleFunc("GET /api/download", s.download)
	mux.HandleFunc("GET /api/download/dir/plan", s.downloadDirPlan)
	mux.HandleFunc("GET /api/download/dir", s.downloadDir)
	mux.HandleFunc("POST /api/paste-image", s.pasteImage) // v1.17: alias of /api/upload
}

func (s *Server) registerTerminalRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/terminals", s.listTerminals)
	mux.HandleFunc("POST /api/terminals", s.createTerminal)
	mux.HandleFunc("GET /api/terminals/search", s.searchTerminals)
	mux.HandleFunc("GET /api/terminals/{id}", s.getTerminal)
	mux.HandleFunc("POST /api/terminals/{id}/seen", s.terminalSeen)
	mux.HandleFunc("GET /api/terminals/{id}/chat", s.terminalChat)
	mux.HandleFunc("GET /api/terminals/{id}/chat/navigation", s.terminalChatNavigation)
	mux.HandleFunc("GET /api/terminals/{id}/chat/image", s.terminalChatImage)
	mux.HandleFunc("GET /api/terminals/{id}/chat/models", s.terminalChatModels)
	mux.HandleFunc("POST /api/terminals/{id}/model", s.idempotent(s.terminalModel))
	mux.HandleFunc("GET /api/terminals/{id}/dialog", s.terminalDialog)
	mux.HandleFunc("POST /api/terminals/{id}/dialog", s.idempotent(s.answerTerminalDialog))
	mux.HandleFunc("GET /api/terminals/{id}/suggestion", s.terminalSuggestion)
	mux.HandleFunc("POST /api/terminals/{id}/cancel-dialog", s.idempotent(s.cancelTerminalDialog))
	mux.HandleFunc("GET /api/terminals/{id}/user-turns", s.terminalUserTurns)
	mux.HandleFunc("POST /api/terminals/{id}/interrupt", s.idempotent(s.interruptTerminal))
	mux.HandleFunc("PUT /api/terminals/{id}", s.renameTerminal)
	mux.HandleFunc("DELETE /api/terminals/{id}", s.deleteTerminal)
	mux.HandleFunc("POST /api/terminals/{id}/input", s.idempotent(s.inputTerminal))
	mux.HandleFunc("GET /api/terminals/{id}/io", s.terminalIO)
	mux.HandleFunc("GET /api/terminals/new/io", s.createTerminalIO) // N8: create + attach in one upgrade
	mux.HandleFunc("GET /api/terminals/{id}/wakes", s.getTerminalWakes)
	mux.HandleFunc("POST /api/terminals/{id}/wakes", s.postTerminalWake)
	mux.HandleFunc("DELETE /api/terminals/{id}/wakes/{wake}", s.cancelTerminalWake)
	mux.HandleFunc("GET /api/terminals/{id}/continue", s.terminalContinue)
	mux.HandleFunc("POST /api/terminals/{id}/wakes/{wake}/continue", s.continueTerminalNow)
	mux.HandleFunc("POST /api/terminals/{id}/compact", s.idempotent(s.compactTerminal))
	mux.HandleFunc("POST /api/terminals/{id}/adopt", s.adoptTerminal) // FT81-01
}

func (s *Server) registerAgentRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/agents/profiles", s.agentProfiles)
	mux.HandleFunc("POST /api/agents/profiles", s.editAgentProfile) // v1.21: hide/show/add
	s.registerBackground(mux)                                       // v1.26: Claude --bg sessions and terminal attach
	mux.HandleFunc("POST /api/agents", s.createAgent)
	mux.HandleFunc("GET /api/agents", s.listAgents)
	mux.HandleFunc("GET /api/agents/launch-hints", s.launchHints) // FT33-01/FT21-01: ＋ menu hints
	mux.HandleFunc("GET /api/attention", s.attention)
	mux.HandleFunc("GET /api/activity", s.activityTimeline) // feat/activity-timeline: 跨 Agent 全局活动时间线（read 级）
	mux.HandleFunc("POST /api/agents/{run}/reply", s.idempotent(s.replyToQuestion))
	mux.HandleFunc("GET /api/agents/events", s.agentEvents)
	mux.HandleFunc("GET /api/agents/{run}/report-search", s.searchTeamReports)
	mux.HandleFunc("GET /api/agents/codex-rules", s.codexRules) // FT77-03
	mux.HandleFunc("GET /api/agents/lead-prompt", s.getLeadPrompt)
	mux.HandleFunc("GET /api/agents/tool-drift", s.agentToolDrift) // FT52-02
	mux.HandleFunc("PUT /api/agents/lead-prompt", s.putLeadPrompt)
	mux.HandleFunc("DELETE /api/agents/lead-prompt", s.resetLeadPrompt)
	mux.HandleFunc("GET /api/launches", s.listLaunches)
	mux.HandleFunc("POST /api/launches/{id}/cancel", s.cancelLaunch)
	mux.HandleFunc("POST /api/launches/{id}/skip", s.skipLaunch)
	mux.HandleFunc("POST /api/launches/{id}/retry", s.retryLaunch)
	mux.HandleFunc("GET /api/agents/{run}", s.agentTeam)
	mux.HandleFunc("GET /api/agents/{run}/members/{id}", s.agentMember)
	mux.HandleFunc("GET /api/agents/{run}/task-reports/{execution}/previous", s.agentPreviousTaskReports)
	mux.HandleFunc("GET /api/agents/{run}/rules/file", s.agentRuleFile)
	mux.HandleFunc("GET /api/agents/{run}/answer", s.agentAnswer)
	mux.HandleFunc("POST /api/agents/{run}/conclusions", s.addConclusion)
	mux.HandleFunc("DELETE /api/agents/{run}/conclusions/{id}", s.removeConclusion)
	mux.HandleFunc("GET /api/agents/{run}/plan", s.agentPlan)
	mux.HandleFunc("GET /api/agents/{run}/commands", s.agentCommands)
	mux.HandleFunc("GET /api/agents/{run}/background", s.agentBackground)
	mux.HandleFunc("GET /api/agents/{run}/background/{id}/output", s.agentBackgroundOutput)
	mux.HandleFunc("GET /api/agents/job-commands", s.agentJobCommands)
	mux.HandleFunc("GET /api/agents/{run}/ledger", s.getAgentLedger)
	mux.HandleFunc("PATCH /api/agents/{run}/ledger/{item}", s.setAgentLedger)
	mux.HandleFunc("GET /api/agents/{run}/lead-prompt", s.getRunLeadPrompt)          // FT150-02
	mux.HandleFunc("POST /api/agents/{run}/ledger/{item}/split", s.splitAgentLedger) // FT159-02
	s.registerLedgerDispatch(mux)
	mux.HandleFunc("POST /api/agents/{run}/reset", s.agentReset)
	mux.HandleFunc("POST /api/agents/{run}/interrupt", s.idempotent(s.agentInterrupt)) // FT13-01
	mux.HandleFunc("POST /api/agents/{run}/restart", s.agentRestart)                   // FT13-02
	mux.HandleFunc("GET /api/agents/profile-switch", s.agentProfileSwitch)
	mux.HandleFunc("POST /api/agents/{run}/seen", s.agentSeen)
	mux.HandleFunc("GET /api/agents/{run}/trust-notice", s.getTrustNotice)
	mux.HandleFunc("POST /api/agents/{run}/trust-notice/seen", s.trustNoticeSeen)
	s.registerQueue(mux)
	mux.HandleFunc("POST /api/agents/{run}/fork", s.forkAgent)
	mux.HandleFunc("GET /api/agents/{run}/handoff", s.agentHandoff)
	mux.HandleFunc("PUT /api/agents/{run}/handed", s.markHandOff)
	mux.HandleFunc("DELETE /api/agents/{run}/handed", s.clearHandOff)
	mux.HandleFunc("POST /api/agents/{run}/model", s.idempotent(s.agentModel))
	mux.HandleFunc("GET /api/agents/{run}/model-state", s.agentModelState)
	mux.HandleFunc("POST /api/agents/ping", s.pingCLI)
	mux.HandleFunc("GET /api/agents/{run}/export", s.agentExport)
	mux.HandleFunc("PUT /api/agents/{run}/follow", s.agentFollow)
	mux.HandleFunc("PUT /api/agents/{run}", s.renameAgent)
	mux.HandleFunc("PUT /api/agents/{run}/notify", s.setAgentNotify)
	mux.HandleFunc("PUT /api/agents/{run}/budget", s.setAgentBudget)
	mux.HandleFunc("POST /api/agents/{run}/resume", s.agentResume)
	// v1.45 automatic continuation: the global switch and per-run overrides.
	mux.HandleFunc("GET /api/agents/continue/settings", s.continueSettings)
	mux.HandleFunc("PUT /api/agents/continue/settings", s.updateContinueSettings)
	mux.HandleFunc("GET /api/agents/auto-manage/settings", s.autoManageSettings)
	mux.HandleFunc("PUT /api/agents/auto-manage/settings", s.updateAutoManageSettings)
	mux.HandleFunc("GET /api/agents/{run}/continue", s.agentContinue)
	mux.HandleFunc("PUT /api/agents/{run}/continue", s.setAgentContinue)
	mux.HandleFunc("POST /api/agents/{run}/continue/cancel", s.cancelAgentContinue)

	mux.HandleFunc("GET /api/agent-approvals", s.listAgentApprovals)
	mux.HandleFunc("GET /api/agent-approvals/{id}", s.readAgentApproval)
	mux.HandleFunc("POST /api/agent-approvals/{id}/approve", s.approveAgentApproval)
	mux.HandleFunc("POST /api/agent-approvals/{id}/reject", s.rejectAgentApproval)
}

func (s *Server) registerTaskRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/roles", s.getRoles)
	mux.HandleFunc("PUT /api/roles", s.putRoles)
	mux.HandleFunc("DELETE /api/roles", s.resetRoles)
	mux.HandleFunc("GET /api/model-tiers", s.getModelTiers)
	mux.HandleFunc("PUT /api/model-tiers", s.putModelTiers)
	mux.HandleFunc("DELETE /api/model-tiers", s.resetModelTiers)
	mux.HandleFunc("GET /api/tasks/capacity", s.getTaskCapacity) // FT89-01
	mux.HandleFunc("PUT /api/tasks/capacity", s.setTaskCapacity)
	mux.HandleFunc("PUT /api/tasks/limits", s.setTaskLimits)      // FT176-01
	mux.HandleFunc("GET /api/tasks", s.listTasks)                 // UT-01: read-only, ?ws=
	mux.HandleFunc("GET /api/tasks/{first}/{second}", s.tasksGet) // {id}/transcript and race/{id}
	mux.HandleFunc("POST /api/tasks/race", s.startRace)
	mux.HandleFunc("POST /api/tasks/{id}/continue", s.continueTask)        // FT55-03: 在新 Agent 里接着问
	mux.HandleFunc("POST /api/tasks/{id}/stop", s.stopTask)                // U166: verified resource action
	mux.HandleFunc("GET /api/tasks/{id}/stop-preview", s.taskStopPreview)  // Stage 65: read-only cascade stop preview
	mux.HandleFunc("POST /api/tasks/{id}/stop-tree", s.stopTaskTree)       // Stage 65: stop single or cascade subtree
	mux.HandleFunc("POST /api/tasks/{id}/check", s.confirmTaskCheck)       // D76: the user runs an unconfirmed default check
	mux.HandleFunc("POST /api/tasks/{id}/check/cancel", s.cancelTaskCheck) // BG192-01: give up a queued check
	mux.HandleFunc("GET /api/tasks/{id}/mutation", s.offerTaskMutation)    // FT29-05: what the confirmation shows
	mux.HandleFunc("POST /api/tasks/{id}/mutation", s.startTaskMutation)   // FT29-05: run it, on the user's click
	mux.HandleFunc("POST /api/tasks/race/{id}/pick", s.pickRace)
	mux.HandleFunc("GET /api/tasks/board", s.taskBoard)
	mux.HandleFunc("GET /api/tasks/preflight", s.taskPreflight)
	mux.HandleFunc("POST /api/tasks/merge", s.mergeTask)
	mux.HandleFunc("POST /api/tasks/{id}/handoff", s.handoffTask)
	mux.HandleFunc("GET /api/tasks/{id}/check-fix", s.taskCheckFix) // FT115-02
	mux.HandleFunc("POST /api/tasks/{id}/send", s.sendTask)
	mux.HandleFunc("POST /api/tasks/race/{id}/share", s.shareRace) // FT56-05: a member's diff as a reference
}

func (s *Server) registerSessionAndSkillRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/sessions", s.listSessions)
	mux.HandleFunc("GET /api/sessions/external", s.externalSessions)
	mux.HandleFunc("GET /api/skills", s.listSkills)
	mux.HandleFunc("GET /api/skills/show", s.showSkill)
	mux.HandleFunc("GET /api/skills/argo-cli/missing", s.listMissingArgoCLI)
	mux.HandleFunc("POST /api/skills/argo-cli/preview", s.previewArgoCLI)
	mux.HandleFunc("POST /api/skills/preview", s.previewSkill)
	mux.HandleFunc("POST /api/skills/rollback", s.rollbackSkill)
	mux.HandleFunc("GET /api/skills/reviews/{review}", s.readSkillReview)
	mux.HandleFunc("POST /api/skills/install", s.installSkill)
	mux.HandleFunc("POST /api/skills/uninstall", s.uninstallSkill)
	mux.HandleFunc("GET /api/sessions/vault", s.listSessionVault)
	mux.HandleFunc("PUT /api/sessions/{id}/favorite", s.setSessionFavorite)
	mux.HandleFunc("GET /api/sessions/{id}/details", s.sessionDetails)
	mux.HandleFunc("GET /api/sessions/{id}/log", s.sessionLog)
	mux.HandleFunc("GET /api/sessions/{id}/location", s.sessionLocation)
	mux.HandleFunc("DELETE /api/sessions/{id}", s.deleteSession)
	mux.HandleFunc("GET /api/sessions/trash", s.listSessionTrash)
	mux.HandleFunc("POST /api/sessions/cleanup-plans", s.createSessionCleanupPlan)
	mux.HandleFunc("POST /api/sessions/cleanup-plans/{plan}/execute", s.executeSessionCleanupPlan)
	mux.HandleFunc("POST /api/sessions/trash/{token}/restore", s.restoreSessionTrash)
	mux.HandleFunc("GET /api/sessions/search", s.searchSessions)
	mux.HandleFunc("GET /api/sessions/{id}/export", s.sessionExport)
	mux.HandleFunc("GET /api/sessions/sources", s.sessionSources)      // FT32-02: where the library looked
	mux.HandleFunc("GET /api/sessions/{id}/transcript", s.sessionPage) // sessions_ux S1: read-only page
	mux.HandleFunc("GET /api/sessions/{id}/answer", s.sessionAnswer)
	mux.HandleFunc("GET /api/sessions/{id}/resume-command", s.sessionResumeCommand)
	mux.HandleFunc("POST /api/sessions/{id}/send", s.sendHostedSession)
	mux.HandleFunc("GET /api/sessions/{id}/wakes", s.hostedWakes)
	mux.HandleFunc("POST /api/sessions/{id}/wakes", s.postHostedWake)
	mux.HandleFunc("DELETE /api/sessions/{id}/wakes/{wake}", s.cancelHostedWake)
	mux.HandleFunc("POST /api/sessions/{id}/resume", s.resumeSession)
	mux.HandleFunc("GET /api/sessions/{id}/resume-check", s.checkSessionResume)
	mux.HandleFunc("POST /api/sessions/{id}/fork", s.forkSession)
	mux.HandleFunc("GET /api/sessions/{id}/handoff", s.sessionHandoffPreview)
}
