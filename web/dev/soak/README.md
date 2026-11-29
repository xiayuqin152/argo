# soak-monkey

A long-running, seeded random-operation soak of the Argo Web UI against a real
`argo` (supervisor path) and real `ptyd`. It uses a Playwright WebKit page by
default and Chromium as a control. The point is to use the product the way a
person does for an hour and catch what a fixed e2e scenario would not: stale
panes, state that never settles, focus/selection drift, socket or DOM growth,
and daemon resource creep.

This is **not** part of the e2e suite and is not run by `run-e2e.sh`.

## One command

```sh
web/dev/soak/run.sh                       # 64 min: 20m WebKit + 12m WebKit + 32m Chromium
web/dev/soak/run.sh --quick               # ~6 min smoke (3m WebKit + 3m Chromium)
web/dev/soak/run.sh --plan "7:20:webkit,8:20:chromium"
OUT=/tmp/my-run BIN=/tmp/argo web/dev/soak/run.sh
```

`run.sh` builds `argo` from the current tree (including the embedded `web/`),
checks `live-guard` before and after, then runs everything inside
`web/dev/sandbox.sh`: a private user/PID/network/mount namespace, private
`XDG_*`/loom state, and the real `~/.claude` mounted read-only as an overlay so
session search sees a realistic corpus. The sandbox command path contains
`soak`, so `sandbox.sh`'s machine-wide heavy-test admission applies; the whole
run is wrapped in `nice -n 10`. A live-guard change aborts before any test
process starts.

During development you can run one segment directly inside the sandbox:

```sh
SANDBOX_DIR=/tmp/sb BIN=/tmp/argo \
  web/dev/sandbox.sh /tmp/sb -- env SANDBOX_DIR=/tmp/sb \
  node web/dev/soak/segment.mjs --bin /tmp/argo --out /tmp/one \
    --seed 7 --minutes 10 --engine webkit --sandbox-root /tmp
```

## World

One project, two workspaces, four contexts. Each workspace has a chatty shell,
a slow shell and a quiet shell; seven fake Agent CLIs (`web/dev/fake-agent.mjs`)
live in their own directories. The page is the real one, with the editor column
hidden so the VS Code iframe's one-time listeners do not swamp the leak
metrics. The page talks to argo through a loopback TCP proxy adding 85 ms ± 20
ms in each direction; Chromium's offline emulation cannot delay an existing
WebSocket and WebKit has no equivalent, so a real TCP hop is the engine-neutral
choice.

A minimal Mac host stands in for the WKWebView (`browser-host.mjs`): it answers
the page's native `browser` messages by driving the real broker catalog
(`adopt`/`state`/`closed`/`ui`). The page's browser pane therefore runs its real
catalog, focus, find, zoom and tab code; actual page pixels remain a native
concern and are out of scope.

## Random walk

`segment.mjs` draws weighted actions from a seeded PRNG. The same seed replays
the same order and the same parameters. The vocabulary covers:

- switch workspace / context (⌘K palette or the public switch) / tab;
- click a sidebar Agent row; type in a shell; prompt an Agent;
- new terminal (＋ menu), split (toolbar), close + reopen (tab × and palette);
- command palette (sidebar toggle), settings, history search (title and body),
  team/session drawer;
- browser pane: open, address navigation, ⌘L, ⌘F, ⌘+ / ⌘- / ⌘0;
- Agent rail hover and click; fork an Agent (dialog);
- hover stability on sidebar rows, tabs and the status bar;
- reload the page, restart argo through `argo stop` + `serve --daemon`,
  and a 5–30 s network cut with manual reconnect;
- Agent states: normal turns, AskUserQuestion (`waiting`) answered from the
  terminal, and a quota error (`error`) followed by a normal turn.

Ambient load keeps the fake Agents turning over at a realistic CLI rate. Each
interaction has a 5 s feedback deadline; slow lifecycle operations (reload,
restart, network cut, fork, session body search) are measured and logged but do
not use the 5 s rule.

## Invariants checked after every step

- no new uncaught exception or `unhandledrejection`; console errors are
  whitelisted only with a reason (see below);
- the workspace/terminal list never stays in `loading`/`unknown`, and no
  panel stays "正在读取";
- server `/api/terminals` == `app.terms` == terminal pane objects == tab-layout
  leaves; the DOM has no ghost or duplicate pane; the sidebar Agent rows match
  the server's Agent terminals;
- the fake CLI transcript (the ground truth) == `/api/agents` state == the
  page's card state;
- open WebSocket count is bounded by the live terminal count plus per-workspace
  event streams;
- sampled every 30 s: DOM nodes, JS heap/listeners (Chromium CDP), xterm/JS
  object counts, WebSockets, timers; Argo/ptyd goroutines, fds, RSS, Go heap,
  and new panic/error-level log lines.

A failed check takes a screenshot and records seed, step, action, engine and a
small DOM/state snapshot in `problems.jsonl`.

## Evidence

```
OUT/summary.json          combined plan and problems
OUT/report-data.md        tables for the final report
OUT/seed-*/summary.json   per-segment verdicts, trends, bounds
OUT/seed-*/samples.jsonl  one row per 30 s
OUT/seed-*/problems.json  findings with screenshots
OUT/seed-*/evidence/*.png
OUT/seed-*/loomd.log, ptyd.log
OUT/live-guard-{start,end}.txt
```

## Console/page-error whitelist

- `ResizeObserver loop…`: browser warning; no application state.
- `favicon`: the page has no favicon route.
- `vscode|workbench|coder`: the editor column is deliberately hidden; the
  separately served VS Code build is not part of this test.
- `The user aborted a request` / `AbortError`: page-initiated cancellation.
- `WebSocket is closed before the connection is established`: the page
  replaces sockets on workspace/context/layout changes; WebKit reports the
  in-flight close even though no application call failed.
- During a network cut/argo restart: WebSocket/net/failed-resource errors are
  the expected transport loss. Outside those windows they are findings.
- `Fetch API cannot load … due to access control checks` during `reloadPage`:
  WebKit reports the cancellation of an in-flight same-origin fetch as a
  pageerror. The page's own `unhandledrejection` instrumentation records no
  rejection, and the reloaded page reaches ready and passes all invariants.
  Counted as `knownEngineErrors` in `summary.json`, never silently hidden.

## Bounds and trends

- Page trends use a trailing-minimum regression on the second half of the run,
  normalized by the number of extra live terminals (an extra xterm legitimately
  adds DOM, listeners, sockets and fds). Trends are enforced only for segments
  of 10 minutes or more.
- Daemon bounds are the warm median plus a materiality floor and a
  per-terminal allowance. Persistent growth across the run is a finding even
  when the peak stays under the absolute bound.
- WebKit does not expose a JS heap. WebKit segments report DOM nodes and object
  counts; the 32-minute Chromium control segment supplies the JS heap and
  listener series for the 30-minute trend.
