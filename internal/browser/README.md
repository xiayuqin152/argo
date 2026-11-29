# Browser local-host broker

`internal/browser` no longer owns a server browser runtime. The page executes in
the Mac Argo client's WKWebView; this package owns the persisted tab catalog,
workspace/current/active metadata, the authenticated host WebSocket, the
connection-scoped Agent control grant, and command routing for `loomd browser`.

- Wire contract: [PROTOCOL.md](PROTOCOL.md).
- The server catalog is loaded from the existing `$XDG_STATE_HOME/loom/browser/tabs.json`
  and is authoritative; the Mac reports page state only for matching IDs.
- No Chromium runtime/installer/viewer/DevTools path is used. Old server
  Chromium profile files are neither opened nor deleted.
- Agent page operations require a native, current-connection, workspace-scoped
  grant. Reconnect clears the grant; close/replacement/expiry fail pending
  commands and cancel native tasks. Offline `tabs`/`use` remain metadata-only.
- A caller without the grant may wait for the native user to allow it
  (`grantWaitMs`, grant.go); the server never grants by itself.
- `POST /api/browser/command` is metadata-only (`tabs`) over HTTP; page control
  is native/control-socket only. `loomd browser mcp` (mcp.go) serves the same
  commands as MCP tools; `GET/PUT /api/browser/settings` (settings.go) holds
  whether managed Agent launches register them.
- Frame refs (`f2e15`) and `drag` are host work; the server only validates
  arguments (args.go). Agent-tab downloads arrive at
  `POST /api/browser/downloads` (downloads.go) into
  `paths.BrowserDownloads(ws)`; `downloads` lists them without host or grant.
- Tests use a real WebSocket fake host (`broker_test.go`); they do not claim a
  physical Mac or production server browser.
- v1.48 user demonstrations: `loom-demo.js` captures trusted semantic input in
  the isolated native world; LoomKit `BrowserDemo` merges edits, applies the
  picker's selector formatter and redacts URLs. `replay.go` composes fresh
  semantic `locate` requests and existing broker actions, returning per-step
  results and stopping on the first failure. CLI and `browser_replay` share
  the same validation, permission and takeover rules. See PROTOCOL §13.
- Shared recording/lookup scenarios: `web/dev/browser-demo-scenarios.mjs`, run
  both by Node tests and `mac/Tests/BrowserJS/run.mjs` in real Chromium. Native
  models run under Linux Swift; WKWebView requires macOS device validation.

v1.49 `ask-user` uses the ordinary host command/reply path, with one tab-scoped
reservation in `assistance.go`. The native `BrowserAssistance` model retains the
request across pane/workspace changes; `BrowserTabsController` owns takeover and
answers, and `BrowserAutomation` returns the existing post-action page feedback.
Only the trusted Argo page receives the transient assistance bar. Waiting never
starts an input recorder; timeout retains takeover until explicit hand-back.
`ask-user --point` adds a persistent outline on one element for the life of the
request: `BrowserTabs.askUser` starts a polling task beside its loop (never in
it) and the `defer` that ends the request clears the outline, whichever way it
ends; LoomKit's `BrowserPointCue` holds the placement and state logic that runs
without a window.

`BrowserHistory` records sanitized Agent writes in memory, with generation
checks for grant/tab lifecycle. BrowserAutomation captures semantic facts through
`__loomAgent.historyStep`; it shares sensitive-field classification with the
v1.48 recorder. `history.go` forwards rejected writes without their input values.
The toolbar popover uses these records and saves through the existing demo upload
and draft delivery path. Replay also handles the bounded `command` extension and
relative drag steps; scripts/prompt values are variables.

v1.50 adds bounded `find --scroll` for virtual lists, with a global step budget
and per-frame scan ranges. Its scroll effects use ordinary grant/takeover gates;
the native shell checks between each step. `loom-agent.js` handles semantic
queries, CSS scrollport clipping, and native checkbox/radio label activation.
Empty editing hosts are visible in snapshots. Action-scoped private observers
return transient `notices`, retaining ARIA roles or explicitly labelling plain
visible text, without input values or persistent logs. See PROTOCOL §15.

The opt-in real-library tool is `web/dev/run-browser-dogfood.sh`; dependencies
and bundles stay outside the repository and Mac bundle. Its Agent policy uses
only CLI output. Default deterministic cases in `browser-aria-scenarios.mjs`
reproduce the observed HTML/ARIA patterns and run through both node:test and
BrowserJS without those npm dependencies.
