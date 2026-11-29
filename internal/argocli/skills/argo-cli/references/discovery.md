# Discover commands and diagnose Argo

```sh
argo-cli agent-context --group terminal
argo-cli agent-context --group settings
argo-cli agent-context --json
argo-cli skills guides
argo-cli skills get argo-cli references/workspaces.md
argo-cli host list
argo-cli doctor --json
argo-cli context --explain
```

`agent-context` prints JSON with a schema version, installed version/build,
commands, typed flags and positional arguments. `--group GROUP` limits the output
to the task's command group. The default keeps one usage line per group to stay
small; pass `--group <name>` when you need that group's full prose. Native
modules retain their own authoritative usage under `help`, including command
arguments. `aliases` lists every accepted alternative spelling (for example
`worktree delete`/`worktree rm` for `worktree remove`); an alias never changes
the command's effect class. This data is loaded only on request.

`session sources/transcript/handoff/resume/fork`, `files tree/search`,
`terminal create` and `agent create` require a workspace. Use `--workspace ID`
(alias `--ws ID`), or omit it to use the current workspace shown by
`argo-cli context`. If no current workspace is available, pass one explicitly.
Outside a managed Argo terminal, `session list/search`, `terminal list` and
`agent list` show all workspaces unless you pass a workspace filter.

`context` keeps its original JSON fields. `context --explain` adds an
`explanation` object alongside them, with readable `source`, `summary`, five
`dimensions` (run, terminal, task, external, workspace), and command `examples`.
Each dimension reports `present`, `missing`, or `unknown` with a `detail`.
An external session is `present` only when the response's `external` object has
nonempty string `engine` and `session` identifiers; an empty object or missing,
empty, or wrongly typed identifiers are `unknown`. The original value stays intact.
If the response already contains an `explanation` key, including `null`,
`--explain` returns a field conflict error (exit 1) without emitting a modified
response. Default `context` and `status` preserve that original field.
It describes one trusted `cli.context` response; missing bindings have no
inferred cause. A task's workspace comes from its kernel-verified owner and
recorded team's manifest, without claiming the interactive lead's run/terminal.
A task with no recorded team can have no workspace in that response; it must
not guess a workspace from a shared directory or create a terminal to execute
shell commands. Use native shell tools or the task's existing `--check`.
For explicit metadata reads, list workspaces and choose the intended one
(replace `ID` with an ID from the list):

```sh
argo-cli workspace list
argo-cli session sources --workspace ID
```

The explanation does not change caller identity, bindings, or permissions.
Transport and authentication errors keep their existing messages and exit codes.

A mistyped command never dumps the whole help. For `argo-cli task strt` you get
one line such as `未知命令 task "strt"；你是不是想用 "start"？` plus a `--help`
pointer; with `--json` the same hint arrives in the error envelope's
`data.suggestion` field. The suggestion is computed from the registered
commands only and is never executed.

`skills guides` lists the main built-in guide and reference topics bundled with the
current binary. It does not install or inject documents into conversations.

`host list` lists the current daemon and known Mac connection states. On a local
Mac daemon it also reuses the desktop's registered local/remote host directory.
It returns IDs, names, kinds, platforms when known and `connected`; no pairing
credentials. It inspects the current daemon; it does not change the target host.

`doctor` checks the daemon, ptyd, Mac connections, the argo-cli link, and CLI versus
daemon version/commit/build. Output is JSON even when a check fails. Error checks
exit 1, parameter errors exit 2; a disconnected Mac is a warning. It does not start
or restart processes, install links, request Mac authorization, or change settings.

For orchestration, use `task send|answer|wait|status` and `agent answer`.
To wait without enumerating workers, use
`task wait --run RUN --active --any --summary --timeout 30s`.
The explicit run is checked against the caller's verified team (trusted resumed
runs included). It selects unfinished and still-settling executions once, then
keeps their exact IDs through terminal states; it does not add new tasks or
automatic successors, dispatch queues, converge records or acknowledge messages.
Use `task inbox --run RUN` for results already settled before selection.
`--active` cannot mix with IDs, `--family`, `--name` or `--team`. Empty selection
returns 0 and an empty result; `--any` retains its ready/pending envelope and
semantic exit codes. Text/summary use stored metadata; raw `--json` retains the
execution snapshots. Explicit ID waits keep their existing semantics.

`task inbox [--run RUN] [--limit 50] [--after CURSOR] [--json]` reads the team's
unacknowledged result/question/blocked messages across all executions and retries.
It uses the existing coordination records and verified caller identity, with no
refresh, queue dispatch or automatic ack. JSON carries `items`, `next_cursor`
(when `has_more`), `incomplete` and bounded diagnostics. Incomplete observations
exit 1; invalid arguments exit 2. Use the exact `message_id` with `task ack`
after collection; ack is receipt only. Pages observe current metadata, so start
from the first page again after collection. There is no separate mailbox state.

Skill management uses `skills list --scope global --cli codex` (or `workspace` with `--workspace ID --root DIR`). `skills install` and `skills rollback` return a review first; inspect its runnable files with `skills show --review ID --path FILE`, then request the write with `skills install --review ID`. `skills uninstall --scope … --cli … --name NAME --confirm` deletes the skill directory together with its version backups and unapplied previews; show the user exactly which files are removed first.

An Agent's `--review ID` or `--confirm` records only its own inspection or intent, never user authorization. Install, rollback, and uninstall return HTTP 202 with `pending:true`, `id`, `statusUrl`, and `message:"已提交给用户确认，id=…"`; no target file changes until the user accepts the notification card in Argo. The Agent cannot approve or reject its own request. Poll `argo-cli api GET /api/agent-approvals/ID` (or the returned `statusUrl`) for `executed`, `rejected`, or `failed`; `result` carries the operation response. A user's own action in the page does not wait for this approval. Package code is never executed.
