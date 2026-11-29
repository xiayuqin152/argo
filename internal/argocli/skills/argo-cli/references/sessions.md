# Native session history (Claude and Codex)

Find a session before reading its details: name the workspace and engine, use a
nonblank query and start with a small page. `list` without `--body` searches
metadata (title, first/recent prompts, cwd and ID); `search` with the same filters
searches the transcript body. Keep selection and paging state while omitting global filter
choices and unrelated prompt/reply previews from stdout:

```sh
argo-cli session list --workspace WORKSPACE_ID --engine claude --q 'request cache' --limit 5 --offset 0 |
  jq -c '{total,nextOffset,scan,truncated,sessions:[.sessions[]|{engine,id,source,title,ws,updated,matches}]}'
argo-cli session show SESSION_ID --workspace WORKSPACE_ID --engine claude --source SOURCE_FROM_LIST
```

For the next page, repeat the list or search command with all the same filters
and limit, changing only `--offset` to the returned `nextOffset`; 0 means the
last page. `--limit` bounds session rows; `projects/workspaces` choices remain
global, so keep the jq projection on each page. Select a row's engine, ID and
opaque `source` unchanged for `show`, rather than guessing from a preview.
Vault `--offset` is a row offset; transcript `--before`, `--after` and `--around`
are byte cursors, not vault page offsets.

Managed `list/search` calls default to the current workspace; an external caller
without run/terminal identity defaults to all workspaces. Explicit
`--workspace` keeps the search scope the same in either case.

```sh
argo-cli session sources
argo-cli session sources --workspace WORKSPACE_ID
argo-cli session show SESSION_ID --engine codex
argo-cli session show SESSION_ID --engine codex --source SOURCE_FROM_LIST
argo-cli session transcript SESSION_ID --engine codex --workspace WORKSPACE_ID --before 1234
argo-cli session resume-check SESSION_ID --engine codex --workspace WORKSPACE_ID
argo-cli session resume-check SESSION_ID --engine claude --workspace WORKSPACE_ID --profile NAME --context focused --new-tab
argo-cli session resume SESSION_ID --engine codex --workspace WORKSPACE_ID --profile codex --new-tab
argo-cli session resume SESSION_ID --engine claude --workspace ORIGINAL_WORKSPACE_ID --profile fake-cc
argo-cli session handoff SESSION_ID --engine codex --workspace WORKSPACE_ID --context focused
argo-cli session fork SESSION_ID --data @fork.json
argo-cli session remove SESSION_ID --engine claude --source SOURCE_FROM_SHOWN_DETAILS --confirm
```

`sources` lists the native history directories Argo scanned and their session
counts. `sources`, `transcript`, `handoff`, `resume-check`, `resume` and `fork` use the current
workspace shown by `argo-cli context` when none is given, including sessions
detected without Argo environment variables. Pass `--workspace` (alias `--ws`)
to choose one explicitly; this is required when there is no current workspace.
`argo-cli session sources --help` shows its options without contacting Argo.

`resume-check ID --engine codex|claude [--workspace WS] [--source SOURCE] [--profile NAME]
[--context CTX] [--new-tab]` is a read-only GET, not a launch. Engine and ID are
required; workspace defaults to the trusted current context and is required
explicitly when none exists. Its `--help` makes no request. It does not start a
CLI, switch models, or save settings. The preview does not freeze later config.
It reads the published session index, cached CLI catalog and existing login
environment only. Stale data never triggers discovery, a shell, background
refresh, PATH updates or index writes. Missing required snapshots return an
explicit inability to confirm (HTTP 400); a successful summary also states
that current launch availability is unknown. Actual resume rechecks it.
The API, like the CLI, rejects a missing or invalid engine even for a unique ID.
The response retains `leader` and `codexContext` and adds a whitelist `summary`:
profile name/engine, `profileOrigin` (`saved-launch`, `explicit-current-profile`,
or `current-profile`), trusted original run ID when available, explicit launch
model, prepared LD/autonomy, workspace/context/cwd and resolved native
home/transcript/origin/kind. `profileOrigin` describes only the profile, not the
origin of LD or permissions. By default a trusted saved launch wins, even if
the current same-name profile uses another model; `--profile NAME` explicitly
selects today's profile while retaining trusted LD/permission inheritance.
Without a trusted original run, the original configuration is unknown; current
configuration and the prepared LD/autonomy must not be read as historical facts.
An empty `launchModel` with `modelStatus: not-recorded-cli-decides` means no
explicit model was recorded; the CLI decides, and Argo does not guess. Native
session `/model` changes do not rewrite the launch snapshot. Wrapper and native
profile file contents are not frozen. The opaque `source` identifies the selected
physical record. `sourceResolution: explicit-source` means `--source` passed the
same preparation checks as resume; `resolved-source` means existing unique-source
or profile/home selection resolved it. Without a source, remaining duplicate-ID
ambiguity is refused. Explicit source does not bypass home checks or the native
CLI's same-home duplicate-ID refusal. Pass the same source to resume; it is checked
again, not frozen by preview. Args, environment, credentials and LD prompt
bodies are never included. All existing workspace/context/home refusals apply.

`list` returns `sessions`, `total`, `nextOffset` (0 when finished), project and
workspace choices, and `scan` with `scanning/scanned/total/error`. Reuse the
published incremental index; poll while scanning. `--refresh` explicitly checks
for new files. Each page is at most 200 sessions. Search text is at most 2048
bytes. `--body` uses a bounded full-text search and reports `truncated` on timeout.
Use `--who mine` to hide program sessions. Unassigned directories use project
`other`. Default list includes all projects within its workspace scope and hides
empty sessions.

`show` returns the first/recent prompts, created/updated times, project/workspace,
log path/size, six bounded latest turns, original terminal (when live), resume
command, and deletion availability. If the original wrapper is ambiguous,
select a `--profile`; never infer a wrapper from prompt text. Native homes come
from the ordinary home, CLI environment and profile `native_home` settings.

An engine and native ID can have several physical sources. `list` keeps each
source and returns its opaque `source` token. `show`, `transcript`, `location`,
`handoff`, `resume` and `fork` accept `--source SOURCE_FROM_LIST`; copy the token
unchanged, never pass a file path. Without `--source`, an explicit `--profile`
selects the source whose canonical native home matches that profile. Symlink
aliases of one home are indexed once. Otherwise multiple sources return HTTP
409 `session_ambiguous` with `sources:[{source,engine,id,home,logPath}]`; the error
text also lists source choices. Modification time only sorts the list and never
selects a source. A unique source keeps the existing behavior.

An explicit source takes precedence over profile-based source selection;
resume/native fork still require the chosen CLI to match its engine and home.
For a handoff fork onto another CLI, `--profile` names the target: use `--source`
to choose among ambiguous source sessions. Source selection grants no extra
workspace, write or deletion permission.

If several transcripts share one canonical home, engine and ID, a native CLI
cannot address the selected transcript. Resume, native fork and copied resume
commands refuse with HTTP 409 `session_native_ambiguous`, including an explicit
`--source`. Details still show that source, with `resumeError` explaining the
restriction and an empty `resumeCommand`. Transcript reads, export and handoff
remain source-specific; a handoff fork can start from the selected transcript.
Session `handoff` returns the selected opaque `source` token even when a path
in its text is masked; use that token with `show` or `transcript` for exact lookup.

`resume --new-tab` creates a new terminal in the requested current workspace.
Without it, specify the original workspace; Argo refuses an outside cwd and
concurrent writers. A live original pane is returned in a conflict response
as `terminal`. The GUI switches workspaces before original-worktree resume.
`transcript` retains byte-cursor paging (`--before`, `--after`, `--around`).

Before `remove`, show the exact session and log path to the user and pass that detail's `source` unchanged with `--source`. A missing source returns 400; a changed source returns 409 and requires showing and confirming the refreshed detail. `--confirm` records the Agent's intent; it is not user authorization and must never be treated as self-approval. Agent removal returns HTTP 202 with `pending:true`, `id`, and `statusUrl`, leaving the transcript untouched until the user accepts Argo's notification card. Poll `argo-cli api GET /api/agent-approvals/ID` for `executed`, `rejected`, or `failed`; a rejection is also returned in this status query.

Only a uniquely indexed local regular transcript under a known native home can be deleted. Symlinks, changed records and active sessions are refused. An approved deletion moves the native log into Argo's recycle bin for 7 days, so CLI resume is unavailable during that time. The page offers undo; only expiry permanently removes the record. No other files or directories are removed. A user's own page deletion goes straight to the same recycle bin and offers undo.
