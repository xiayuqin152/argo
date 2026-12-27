# `loomd ui` page events (docs/api.md v1.10)

Agent → `argo ui …` or `argo review open …` → control socket → loomd → workspace page → `POST /api/ui/ack`.

## Page connection

- The `ui` feed of the window socket `GET /api/events` (same auth as every route; Origin must be `http://<Host>`;
  docs/api.md 「窗口事件连接」): `{"type":"subscribe","src":"ui","ws":"<workspace id>","sub":N}`. Unknown ws → error frame `notfound`.
  The page keeps one connection per window; switching workspace subscribes again on it. Every message below is the
  `data` of a frame `{src:"ui",ws,data}`.
- First message: `{"type":"hello","ackTimeoutMs":10000}`. The client messages are the v1.39 presence report
  `{"type":"present"}` (visible + focused + recent input, at most every 30 s) and `{"type":"leave"}`
  (「我先走了」: away now, until the next present), both on the same subscription; receipts still come by POST.
- Theme state uses a separate message on that subscription: on open and on the existing appearance/settings events the page sends `{type:"theme",known:true,appearance:"dark"|"light",id:"argo-dark",name:"Argo Dark"}`; an unresolved state is `{type:"theme",known:false}`. It reports only the already resolved Argo/xterm scheme, not localStorage or a CLI's private SGR state.
- `loomd ui status --json` adds `theme` only to the page matching the caller's workspace while its presence is fresh within the existing two-minute away window. `appearance` is the effective dark/light (never `auto`), `id`/`name` are the applied terminal scheme, and `updatedAt` is the serve's receipt time, not the presence time or a preference modification time. An old page, a disconnected or inactive page, an invalid report, or a call without that workspace leaves `theme` absent (unknown). Presence keeps an active unchanged theme current regardless of `updatedAt`; text status prints `unknown` when no bound active page has reported.
- FT16-01: after hello every ui subscription gets the health snapshot `{"type":"health","seq":N,"warnings":[…]}`
  (the same list as `GET /api/health` `warnings`); each change is pushed in the same shape with a higher `seq` to every
  ui subscription, and one pushed while the subscription opened may arrive before the snapshot. Frames need no
  receipt. The page keeps the frame with the highest `seq` of its current subscription (a new one starts over).
- `ws` is the caller's workspace: the run's manifest (`LOOM_RUN_ID`), else the terminal's (`LOOM_TERMINAL_ID`).
  A path outside its roots is refused, even when another workspace contains it. Caller metadata that cannot be
  read is an error.
- A call without a caller workspace (typed outside Loom, or a run started outside any workspace) goes to the
  workspace containing the path. When several do, the first one a page shows wins; when no page shows any, the
  event has no `ws` but `candidates` (workspace ids, in list order) and the page asks the user which one to use,
  acknowledging `{"asked":[…ids]}` at once. The CLI then prints that the user was asked.
- An event goes to **one** page (BG3-02: every page used to run it, so a Mac window plus a browser tab made two
  terminals; one-way `Bus.Post` notices such as `review.replied` still go to every page): among the pages on the event's `ws` (every page when none is, or for `notify`), the one with the latest
  presence report (a `leave` clears it until the next `present`), else the newest connection; a page whose queue is full is skipped. That page switches to
  `ws` first only for `open`/`diff`/`editor.diff`/`changed`/`review.open`/`preview` and a `terminal.new` with `focus`. If it disconnects before its receipt the call fails at once (`可能没有执行`, exit 1) instead of waiting
  10 s. No page connected → the CLI exits 3. `loomd ui status --json` shows each page's `present`.
- With several `candidates`, the one shown by the best-ranked page among them wins.
- `preview` (artifact service, `ui.preview`) follows the same rules: a caller terminal binds it to the terminal's
  workspace (and its output grant); without one, the run's workspace (`Bus.Target`), else the candidates (BG40-01).

## Event

`argo-cli terminal read ID --diagnostics` uses `ui.terminal.diagnostics` with
`{id}` and emits `terminal.diagnostics` with `ws` and `targetTerminal`. The
control gate verifies the caller process; the handler requires a caller
workspace, agreement of run/terminal claims, and a target in that workspace.
Only a page on that host/workspace with presence in the existing two-minute
window receives it. There is no other-workspace fallback, switch, focus,
terminal creation or revival. The page reads that host's existing pool entry
directly; hidden/released/missing panes remain as they are.

The JSON reply has `schemaVersion:1`, `source:"page-localStorage+xterm-public-api"`,
`hostID/ws/id`, the diagnostic module's content hash `moduleVersion` (null in
an unversioned development page), and server receipt time `observedAt`.
`savedScrollback` is the field actually stored in this page origin's
`loom.settings` record; `settingsScrollback` is the page's current target;
`scrollback` is the xterm instance option. `rows`, `normal.baseY`,
`normal.length` and `activeBuffer` describe physical rows, including wraps;
normal capacity is history N + viewport R even while alternate is active.
Missing values are null with `savedReason` / `unavailableReason`; `status` is
`known` only when every requested value is available, otherwise `unknown`.
No page, timeout, disconnect, rejection or invalid reply yields an explicit
unknown `reason`, never a default N. Scope refusals remain errors.

`switchTiming` is null when no switch was observed (including older pages).
Otherwise it contains only the requested `hostID/ws/id`,
`source:"page-terminal-switch"`, monotonic `sequence`, `requestedAt`
(`performance.now()` in this page), `status` and `reason`, and nullable offsets
in milliseconds from that request:

- `revealMs`: the existing tab/context handler removed its DOM hidden state;
- `outputFlushMs`: the reveal's existing TermBatch flush submitted queued output;
- `outputParsedMs`: the existing valid fit fence entered after that output;
- `gridMs`: the local fit completed at the measured columns/rows;
- `nextFrameMs`: one following animation-frame callback began while this
  host/workspace/pane was still visible. This is **not** pixel presentation,
  first paint, input delay, a PTY resize acknowledgement or control/API RTT.

The request starts at this page's tab/context reveal handler, after any earlier
network/navigation work. Flush submission precedes parser completion and grid
fit. Offsets are ordered; missing stages remain null. `pending` has no final
frame; `complete` has all five stages; `partial` has reason `not-visible`,
`non-xterm-surface` or `same-grid-no-fence` and no final frame. The settled warm
path has no fit fence to observe: `same-grid-no-fence` leaves `outputParsedMs`,
`gridMs` and `nextFrameMs` null, without adding a parser wait for diagnostics.
Buffer `status` remains independent of
this observation's status. Invalid scope, extra fields, a missing request origin
or out-of-order/non-prefix phases reject the page receipt as `invalid-page-report`.

These are event marks, not a continuous sample: at most 64 identities are kept
per page, only the latest event per identity. Reads do not change that order.
Eviction, replacement and release cancel the event's pending rAF; hiding the
page ends pending events without turning background delay into a frame timing.
No extra parser write/fence, input, reveal, pool traversal, timer, setting or
persistent report is triggered by a diagnostic read.

One request waits at most 10 seconds (CLI transport deadline 15 seconds).
The page parses only the settings key, bounded to 64 Ki UTF-16 code units;
the server accepts at most 4 KiB of diagnostic JSON with fixed fields,
bounded numbers and enumerated reasons. Work is constant in buffer size:
no line reads, terminal text, environment, storage enumeration or state writes.
This observes the ordinary terminal pool, not task TranscriptPane buffers.
An older page rejects the new operation; an older daemon reports an unknown
method. Neither is replaced by an inferred setting.

```json
{"type":"ui","id":"<24 hex>","op":"open","ws":"<workspace id>","run":"<LOOM_RUN_ID>","terminal":"<LOOM_TERMINAL_ID>", …}
```

`run`/`terminal` identify the calling agent (may be empty); use them to pick the context (the caller terminal's context).
Every path is absolute, already checked to lie inside a root of `ws` (of every candidate; symlinks resolved).

| op | fields | what the page does |
|-|-|-|
| `open` | `path`, `line?`, `column?` (1-based) | show the file and position in the workspace’s code area, reusing its preview tab |
| `diff` | `path` (may no longer exist: deleted file) | open the file’s working-tree patch in the changes view |
| `changed` | `repo` (git top level) | list uncommitted changes in the repository |
| `review.open` | `repo`, `title?`, `review: {mode, base?, head?, compareMode?, mr?}` | open the requested comparison in the changes view. `mode` selects the comparison kind, `compareMode` is the ref comparison strategy and `mr` is the merge request URL. The page acknowledges after opening the view |
| `notify` | `title`, `body?`, `key?` | native bridge `notify` (Notification API in a browser); use `key` as the notification tag |
| `terminal.new` | `cwd`, `title?`, `focus` (absent = false) | `POST /api/terminals {ws, cwd, title, context}` in the context owning `cwd`; do **not** switch workspaces, tabs or take focus unless `focus` (BG481-01: in a workspace the page does not show, it is made there and a toast offers 「查看」). Agent control calls receive the existing creation approval receipt before this event is sent; task calls are refused |
| `terminal.split` | `targetTerminal`, `direction` (`right` or `down`) | focus that terminal and reuse the page's split action, which creates a new PTY/shell; Agent CLI and control calls go through the existing terminal creation approval before this event is sent; task UI split is refused |
| `terminal.focus` | `targetTerminal` | focus that terminal through the existing tab/context action |
| `terminal.set-title` | `targetTerminal`, `title` (empty clears) | persist the title through the normal terminal API and update the pane |
| `url` | `url` (http(s) with a host, ≤ 8 KiB, no whitespace) | open it like a ⌘/Ctrl+click on a link in the caller's terminal: native shell → the primary destination (Argo browser beside `terminal`, or the system browser with 终端链接打开方式对调); plain Web → a toast with 「打开」 (a new tab needs a user gesture); ack `{"opened":"argo"\|"system"\|"offer"}`; for an identifiable Agent caller the event also carries `claim` (loomd's one-time token), which the page hands to the native `open` and the shell to its `adopt`, so loomd takes only that page as the Agent's tab and answers with `browserActivity {op:"open", claim, …}` that tells the page which pane shows it (docs/api.md, internal/browser/PROTOCOL.md). With a page of its own the Agent's link is not opened in a new tab: the event then also carries `reuse` (the Agent's own tab that loomd would navigate), and a page that opens the link in Argo answers `{"opened":"argo","reused":true}` without any native open — loomd navigates that tab, replies with `reused:true, reason, navigation`, and announces it with the same `claim`. A page that does not answer `reused` (older page, system browser, offer) never has its tab moved. Sent by `loomd ui url`, the `$BROWSER` of Argo's terminals and Agents (FT64-02) |
| `review.replied` | `run`, `note`, `repo`, `path` (absolute), `line?` | WF-08, one-way (`Bus.Post`, sent to every page, **no receipt**, no workspace switch): an Agent answered a review note with `loomd review reply`; the page shows 「回复了你的评论 · 查看」 on that run's pane head until clicked, which opens `path:line` in the code area |

## Receipt

`POST /api/ui/ack` `{"id":"<event id>","ok":true,"result":{…}?}` or `{"id":…,"ok":false,"error":"<中文可读信息>"}`.

- Answer within 10 s, after the action is done (or failed). Late or unknown ids → 404.
- `result` is passed back to the agent verbatim in `--json` output as `page`; for `terminal.new` return `{"terminal":"<id>"}`.
- `error` is shown to the agent and the CLI exits 1, e.g. `"无法打开文件改动"` if the comparison could not be opened.
- `review.open` can also reach an independent review event listener if no page received the request. A failed or missing page receipt never triggers a second delivery.

## Server-side rules (no page action needed)

- `open` stats the path (missing → error; directory → usage error); `diff` refuses directories.
- `notify`: the same `key` within 60 s is not sent again (CLI reports `deduped`); at most 6 notifications per 60 s
  across all agents (over → exit 1). A notification that was not delivered does not count.
- Paths outside every workspace root, or outside the caller's workspace → `拒绝访问：…`, exit 1, nothing sent.

`ui.terminal.split|focus|set-title` resolves `targetTerminal` using terminal metadata.
A bound caller must share that workspace; `run`/`terminal` remain caller identity.
Each operation switches to the target workspace and returns an acknowledged result.
