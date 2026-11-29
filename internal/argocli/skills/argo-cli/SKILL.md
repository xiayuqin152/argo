---
name: argo-cli
description: Operate Argo workspaces, terminals, sessions, the visible Mac browser, and Argo settings when the user requests an Argo operation.
---

# Argo CLI

The CLI is built into Argo. In a managed session use `argo-cli` from PATH;
`ARGO_CLI_COMMAND` identifies its absolute path. Outside a session use the
installed `argo-cli` or `argo cli`. No separate download or other product is
required. `argo-cli context` shows the caller identity and current workspace.

Load only what the task needs. Prefer `argo-cli <group> --help` for command
syntax; ordinary coding tasks do not need this guide or any references.

- Command discovery, hosts and diagnostics: [references/discovery.md](references/discovery.md).
- Workspaces, files, terminals and automations: [references/workspaces.md](references/workspaces.md).
- History, resume and handoff: [references/sessions.md](references/sessions.md).
- Author/reviewer debate: [references/review-debate.md](references/review-debate.md).
- Visible browser on the connected Mac: [references/browser.md](references/browser.md).
- iOS Simulator on the paired Mac (also from Linux workspaces): [references/simulator.md](references/simulator.md).
- LD prompt, workers, roles, concurrency and automatic continuation: [references/settings.md](references/settings.md).
- Token usage and cost by day, CLI, model, project and Agent: [references/usage.md](references/usage.md).

Read a reference with `argo-cli skills get argo-cli references/settings.md`
(substitute the relevant reference). Guides and help match the installed version.
Most commands return JSON; `browser` prints compact text, which is what to read (do not add `--json` there). Use returned IDs and the current connection; inspect saved
values after changing settings. Operations must stay within the user's task and
the current task's permissions. Agent write-global and destructive API calls
return a pending approval id instead of executing; the user decides in Argo's
notification card. Never treat `--review`, `--confirm`, or your own inspection as
user approval. Approval decisions and execution completion are sent back to
the original bound session as a status plus a one-line summary. If the receipt
contains `feedbackError`, the approval still exists but will not send feedback.
From the originating run/terminal use `argo-cli api GET /api/agent-approvals/ID`
for the full result. Without a run/terminal identity, ask the user to check the
approval card in Argo; this caller cannot poll the existing read route.
Use `argo agent wake --in 30m "message"` to return after an external wait;
`wake list/cancel` inspect or cancel it, also in hand-started Agent terminals.
For terminal events, prefer `argo agent wake --when "terminal:<id> exit|idle|text:<RE2>" --max 2h "message"` over foreground sleep. See the workspaces reference for conditions and managed `agent queue` management.
Starting a task does not finish an assignment
that requires following it to completion. Do not edit runtime state to bypass
Argo's APIs or permissions.
