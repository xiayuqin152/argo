# Workspaces, files and terminals


```sh
argo-cli status
argo-cli project list
argo-cli project create --name demo --path /absolute/repository
argo-cli project clone --url git@host:team/repo.git --parent /absolute/repos
argo-cli project scan --path /absolute/repos --depth 3 --limit 200 --timeout-ms 10000
argo-cli project import --name demo --paths '["/absolute/repos/a","/absolute/repos/b"]'
argo-cli project import --name repos --paths '["/absolute/repos/a","/absolute/repos/b"]' --separate
argo-cli project remove-root PROJECT_ID --path /absolute/repos/old
argo-cli project remove-root PROJECT_ID --path /absolute/repos/old --plan TOKEN_FROM_PREVIOUS_OUTPUT
argo-cli workspace list
argo-cli workspace current
argo-cli workspace create --name review --project-id PROJECT_ID
argo-cli workspace ports WORKSPACE_ID
argo-cli workspace status get [WORKSPACE_ID]
argo-cli workspace notes get [WORKSPACE_ID]
argo-cli workspace notes set [WORKSPACE_ID] --file note.md
argo-cli workspace links list [WORKSPACE_ID]
argo-cli workspace links add [WORKSPACE_ID] --kind requirement --title '账单 PRD' --url https://example.com/doc
argo-cli workspace links remove [WORKSPACE_ID] LINK_ID
argo-cli terminal list
argo-cli terminal create --workspace WORKSPACE_ID --cwd /absolute/repository
argo-cli terminal read TERMINAL_ID --lines 200 --json
argo-cli terminal wait TERMINAL_ID --for 'text:finished' --timeout 60 --json
argo-cli terminal split TERMINAL_ID --direction right
argo-cli terminal focus TERMINAL_ID
argo-cli terminal set-title TERMINAL_ID --title "Build pane"
argo-cli terminal send TERMINAL_ID --text 'requested command' --submit
argo-cli files tree --workspace WORKSPACE_ID
argo-cli files search --workspace WORKSPACE_ID --path src --mode content --q 'search text'
argo-cli ui open /absolute/repository/file.go:42
```

`workspace status get` returns the same manual `status` field as `workspace
list|show`: empty, `todo`, `in-progress`, `in-review`, or `completed`. This is
human-owned state, not the Agent's derived state. There is deliberately no CLI
setter and `PUT /api/workspaces/{id}/status` is not in the JSON route allowlist;
Agents read it but do not change it. If a future capability-tier policy grants
a write, it is `write-own-ws` and must be scoped to the caller's own workspace;
Agent writes remain disabled by default.

`project remove-root` only unregisters a directory; it never deletes the
folder, files, Git data or history. Without `--plan` it returns the default and
focus changes, affected task worktrees and active writers, and writes nothing.
Show that plan to the user. If there are no active writers and the user confirms,
repeat the command with the returned token as `--plan`. A changed plan or a new
writer is refused with a fresh plan. The write is **write-global** for Agents.

`project clone` writes a new parent/repository directory and returns its path;
then use `project create` or `add-root` to register it. Existing targets are
refused. Hooks, template hooks and recursive submodules are disabled; URL
credentials are used in memory and omitted from saved origin config and output.
This is a **write-global** operation: Agent and background-task callers are
denied by default; the user can clone from the new-project dialog or their CLI.
Ctrl+C cancels clone and removes its own partial checkout. The web dialog streams
progress; the CLI returns the final JSON result.

`project scan` is read-only and registers nothing. Defaults: depth 3 (root is
depth 0), 200 repositories, 10 seconds, 500 ms per directory; hard bounds:
depth 10, 1000 repositories, 30 seconds, 1000 ms per directory. It skips
node_modules, .git interiors and symlinks, and reports skipped/timed-out paths.
Directory/entry counts are also bounded. Ctrl+C stops the read. Select paths
explicitly before `project import`: it creates a default workspace per project
and commits a batch atomically. Discovered repositories retain the ordinary
script/MCP trust notice; discovery never grants trust or alters worktree scans.

`workspace notes` keeps one Markdown note and `workspace links` titled
requirement/MR/document links in the workspace record; both are shown in the
workspace's details popover and go with the workspace when it is deleted.
Inside a managed session the workspace id may be omitted.

`terminal read|wait` reads terminals within the caller's Argo workspace and
masks credentials. A full background task uses its verified recorded team's
workspace; tasks below full keep their existing restrictions. Save a read's
mark and use `--since MARK` when waiting for
output after an action. Timeout exit code 124 means the terminal is still
running; continue waiting when completion is required. `terminal send` uses
the normal guarded input delivery and only presses Enter with `--submit`.
Use `--file FILE` to send exact multiline text.

Run ordinary commands and acceptance checks with the native shell tool or the
task's existing `--check CMD`; these paths create no terminal tabs. Background
tasks cannot create visible terminals, even with an explicit workspace or full
autonomy. A main Agent's `terminal create` and `terminal split` return the
existing HTTP 202 pending approval receipt; only the user's approval creates
the visible terminal. Split creates a new shell beside its existing target,
so it uses the same creation approval, with the source terminal and direction
stored in the request. The source must belong to the caller's workspace.
User-originated terminal creation/split in the page or their own CLI stays
immediate. Main Agent UI new/split calls return the same pending approval
receipt before delivery; task UI calls remain refused. Retrying does not
create a terminal before approval. Moving/reusing existing panes is unchanged.

`split` accepts `right` (default) or `down`; split/focus/set-title use the
connected UI and wait for its receipt after any required creation approval.
They resolve the named terminal, and a managed caller stays in its workspace.
An empty `--title ""` restores the automatic title. `switch` aliases `focus`;
`set-pane-title` aliases `set-title`. A missing UI exits 3.

`terminal read ID --diagnostics [--json]` returns only bounded JSON metadata
from the active page in the caller's host/workspace: saved/page/instance
scrollback, viewport rows, normal physical buffer length and active buffer
type, with schema/source/module version. Normal capacity is history N plus
viewport R; wrapping counts physical rows. It never reads terminal text,
changes settings, focuses/opens/restores a pane or lists localStorage.
No trustworthy page, timeout/disconnect, unreadable settings or absent/released
pane is explicit `unknown` with null values and reasons. Do not replace it
with a default. This option cannot be combined with text read flags.

A hand-started Claude Code or Codex in an Argo terminal can be compacted between
turns with `argo-cli api POST /api/terminals/TERMINAL_ID/compact` (terminals of
your own workspace). Argo types `/compact` only while the CLI has finished its
turn, asks nothing, shows an empty input box and no dialog, and its context is
over Argo's warning line; otherwise it answers 409 with the reason and types
nothing. The CLI's own automatic compaction stays on. A managed run's `/compact`
goes through its queue as any other message.

For tree/search, omitted `--path` means the workspace's first root. Relative paths
resolve from that root; absolute paths may select any authorized root. Symlinks
and parent traversal still pass the ordinary workspace boundary check. Creating or closing terminals,
submitting commands and changing settings must stay within the user's task.

Use `worktree --help`, `task --help`, `agent --help`, `index --help`,
`review --help` and `ledger --help` for their complete operations. A task that
was started must be followed to its terminal result when the task requires
completion; starting it does not finish the assignment.

## Automations and other capabilities

`automation list|show|create|set|remove|restore|run|runs|preview` manages scheduled
tasks. Creation and updates accept a JSON object with `--data` or `--file`.
`mac`, `phone`, `device`, `channel`, `app`, `slot` and `digest` expose the existing
Argo modules; read each command's help before changing state.

Saved port forwards use the existing Mac authorization and audit policy:

```sh
argo-cli channel open --to-mac 3000 --host 127.0.0.1 --local-port 0 --name preview --label 'App preview' --json
argo-cli channel open --from-mac localhost:8080 --local-port 9000 --name mac-service --json
argo-cli channel list --json
argo-cli channel edit preview --to-mac 3001 --host internal.example --local-port 9001 --label 'Updated preview' --json
argo-cli channel close preview
```

`--local-port 0` allocates a listener and saves the actual port for reconnects.
For `--to-mac`, `--host` is reached from the remote machine; `--from-mac`
targets are restricted to Mac loopback. Names identify a forward, labels are
editable. A label-only edit keeps current clients and Mac consent. Changing
the mapping rebuilds that forward and disconnects its current clients.
Busy ports return an error; existing listeners remain in place.

`argo-cli api --help` lists supported JSON endpoints. Use
`argo-cli api METHOD /api/path --data @request.json` for fields beyond convenience
flags. It uses the same local process identity, task permissions and HTTP
validation. It does not expose tokens or streaming endpoints. Do not edit Argo's
runtime files to bypass these interfaces.

## Self-wake and pending messages (this host only)

```sh
argo agent wake --in 30m "复查 Hive 分区"
argo agent wake --at '2026-11-12T09:00:00+08:00' "查看审核结果"
argo agent wake list
argo agent wake cancel MESSAGE_ID
argo agent queue list                       # managed run; human may add --run RUN
argo agent queue show MESSAGE_ID
argo agent queue add --text "稍后复查" --submit --not-before '2026-11-12T09:00:00+08:00'
argo agent queue edit MESSAGE_ID --text "更新后的指令"
argo agent queue move --order '["id2","id1"]'
argo agent queue withdraw MESSAGE_ID
argo agent queue send MESSAGE_ID            # explicit send now
argo agent queue flush                      # explicit send all now
```

`wake` gets the run or terminal from the authenticated caller context, never
from a destination argument. It supports managed runs and hand-started Agent
CLIs in Argo terminals, up to three pending messages and seven days ahead.
`--at` accepts RFC3339 (with timezone), or local `YYYY-MM-DDTHH:MM`.
There is no `--until`: the daemon does not run shell conditions for an Agent.
Messages start with `[Argo 定时]`. They survive a daemon restart and wait until
the Agent is free, including an empty input box and no open question/dialog.
A closed unmanaged terminal leaves a discarded receipt, with no delivery to
another terminal. After host sleep, the next daemon tick checks overdue
messages. Seven days is the scheduling horizon; a due message continues
waiting while its Agent is busy.
Pending messages do not keep a Mac awake. IDs and schedules belong to this host.

All queue commands retain `items`, `later`, `hold`, `pasted`, `ended` response
state. Agents can only access their own run/terminal, including list and cancel;
a managed Agent cannot target a different run in the same workspace.
`wake list/cancel` also work for unmanaged terminals; their list includes
pending, delivered, cancelled and discarded receipts.

### Wait without foreground sleep

Use `argo agent wake --when "terminal:<id> exit|idle|text:<RE2>" --max 2h "复查结果"` to register a bounded wait and end the current turn. Argo observes the existing terminal, never executes a shell command. `--max` is required (1s–7d), cannot combine with --in/--at. The target must belong to this host and workspace. `idle` excludes questions, approvals and errors. `exit` means the terminal itself exited.

The original native session receives one `[Argo 条件]` result on a match or timeout. A busy source waits up to seven days; drafts/dialogs are protected and session replacement stops delivery. Inspect/cancel with `argo agent wake list` / `argo agent wake cancel <id>`. Prefer this to `sleep; poll`: registering the wake returns immediately and does not keep the host awake.

For text, use `--when "terminal:<id> text:partition registered" --max 2h`. RE2 is limited to 1024 bytes and only sees output emitted after registration (no --since). Matching uses masked terminal text; patterns and matches are never pasted into the source. Replay gaps or buffer limits stop observation with an explanation. Restart retains the mark and masked cross-line context; cancellation releases the shared target subscription.
