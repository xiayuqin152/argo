# Browser local-host wire contract v2

Status: definitive for `feat/browser-local-broker` and the Mac author. This v2
resolves the root review in `browser-root-wire-review.md` and answers the Mac
questions. Do not change field names or semantics silently. Any change must be
written here, mirrored in `internal/browser/PROTOCOL.md`, and appended to
`browser-wire-changes.md`.

The server catalog is authoritative for tab identity, workspace, order,
active/current, owner, name/title, lifecycle and Agent current. The Mac host
owns page execution and reports page state only for catalog tab IDs. There is no
server Chromium runtime, no viewer pixels, no in-app DevTools, no fallback.

## 1. Transport, auth and one host

- `GET /api/browser/host` WebSocket through the existing authenticated
  gateway/local port.
- Required: `Authorization: Bearer <loomd token>` only. Cookie auth and `?t=`
  are rejected. `Origin` must be the exact expected local origin
  (`http://127.0.0.1:<port>`, HTTPS equivalent when applicable); otherwise 403
  before upgrade.
- Exactly one host per `loomd`. A new host replaces the old: server sends
  `{"type":"replaced","reason":"replaced","epoch":"<old>"}` then close 4000.
  The old host stops reconnecting/cancels its tasks. Server clears old grant,
  pending requests and old epoch state before accepting the new epoch.
- JSON text frames. Host/server message max 16 MiB. Screenshot/PDF decoded max
  8 MiB each.
- Server WebSocket ping 10 s; a silent socket is closed. Grant liveness is the
  separate heartbeat in section 3.
- Every host -> server message carries `epoch`, including replies, events and
  acknowledgements. Server binds a pending request to the originating host
  object; a claimed epoch never redirects a result to another connection.

## 2. Hello, catalog, readiness and revisions

Server -> host first frame:

```json
{
  "type": "hello",
  "protocol": 1,
  "connected": true,
  "epoch": "e_7f3c2a...",
  "revision": 42,
  "catalog": {
    "revision": 42,
    "workspaces": ["w1"],
    "tabs": [
      {
        "id": "t1", "ws": "w1", "order": 0,
        "url": "https://example.com/", "title": "Example", "name": "",
        "owner": "user", "context": "",
        "active": true, "takeover": false, "loading": false,
        "canGoBack": false, "canGoForward": false,
        "created": "2026-11-01T08:00:00Z"
      }
    ],
    "active": {"w1": "t1"},
    "current": {"w1/run/r1": "t1", "w1/user": "t1"}
  },
  "limits": {"messageBytes":16777216,"screenshotBytes":8388608,"pdfBytes":8388608},
  "deadlines": {"readyMs":10000,"heartbeatMs":5000,"grantTtlMs":15000,"commandMs":30000,"captureMs":120000,"maxMs":600000}
}
```

`Tab` exact fields: `id`, `ws`, `order`, `url`, `title`, `name` (optional;
user-visible saved name), `favicon` (optional), `owner`, `context` (optional),
`active`, `takeover`, `loading`, `canGoBack`, `canGoForward`, `created`.
`title` is the page title reported by navigation; `name` is the user-renamed
label; a page title change never overwrites `name`. The Web/native label uses
`name` when non-empty, else `title`, else URL/host.

- `tabs` contains **all workspaces**; `active` maps workspace -> UI-active tab
  (authoritative for the user's visible tab); `current` maps caller key
  (`<ws>/run/<run>`, `<ws>/terminal/<terminal>`, `<ws>/user`) -> Agent current.
  Agent current is independent of UI active.
- `catalog.revision` starts from persisted `tabs.json` and increases on
  structural changes only: open/close/adopt, order, active, rename/name,
  owner/workspace assignment. URL/title/loading/back/forward/takeover page
  state does **not** increase revision.
- The server sends a full `catalog` on every revision; there are no deltas.
  Native replaces its metadata view from the full catalog (subject to section
  5's page-state rules). The existing `tabs.json` is loaded and preserved; the
  host must not replace it from UserDefaults or an empty local list.

Readiness uses **one handshake plus ordered revision**, not an ack of every
catalog:

Host -> server, after applying hello catalog and creating lazy page
placeholders:

```json
{"type":"ready","protocol":1,"epoch":"e_7f3c2a...","revision":42,"hostID":"11111111-1111-4111-8111-111111111111"}
```

- `ready` may carry `"claims":true`: this host puts the `ui url` claim token on
  the `adopt` it sends for a page opened by the Argo page (§ adoption).
- Server marks the host ready when `ready.revision == current revision`. If
  older, server sends a full `catalog`; host applies and sends `ready` again.
- After ready, the host stays ready across catalog revisions. A catalog event
  always precedes any command carrying that revision on the ordered WebSocket.
  Native applies catalog in order; no per-revision ready is required.
- A command carries `catalogRevision`. If native has not applied that revision,
  it replies `catalog_stale`, sends `{"type":"resync","epoch":"...","revision":<seen>}`,
  and the server sends a full catalog. Readiness is not lost.
- Test: hello rev42, open rev43, next command rev43 succeeds on the same
  connection; grant stays active; no reconnect and no permanent
  `host_not_ready`.

Server -> host full catalog on every structural revision:

```json
{"type":"catalog","epoch":"e_...","revision":43,
 "catalog":{"revision":43,"workspaces":["w1"],"tabs":[/* all Tab objects */],"active":{"w1":"t1"},"current":{"w1/run/r1":"t1"}}}
```

Native reconciliation: new IDs create lazy placeholders; removed IDs close the
page; existing IDs update ws/order/owner/active/name; do not overwrite a live
page's URL/page title/state from a stale catalog; report state via section 5.
An older catalog revision is ignored. Native may send `resync` with the last
applied revision; server replies with the full current catalog.

## 3. Grant: native user, current connection, specified workspace

Default denied. No persisted lease, no `always`, no HTTP/Agent grant API. Only
the native Mac user may grant; the host sends the message after native
confirmation. Server records an in-memory grant; native also enforces local
policy. Reconnect starts a new epoch with no grant; a timeout/reconnect is not
permission.

Host -> server:

```json
{"type":"grant","epoch":"e_...","token":"g_9a1b...","workspace":"w1"}
```

Server accepts only from the current host, ready, with an existing workspace,
and one active grant for this connection. Server ack:

```json
{"type":"grantState","epoch":"e_...","active":true,"token":"g_9a1b...","workspace":"w1","expiresAt":"2026-11-01T08:00:15Z","reason":""}
```

- Native starts its **local monotonic TTL from receipt of this ack** (e.g.
  `ContinuousClock`/`DispatchTime`), not from wall-clock `expiresAt`; `expiresAt`
  is display-only. Native does not enable Agent permission before the ack.
- Server expiry uses monotonic elapsed time since the last accepted heartbeat
  (Go `time.Time` monotonic; tests may inject Now/AfterFunc). TTL 15 s.
- Heartbeat every 5 s:

```json
{"type":"heartbeat","epoch":"e_...","token":"g_9a1b...","workspace":"w1"}
{"type":"heartbeatAck","epoch":"e_...","token":"g_9a1b...","expiresAt":"2026-11-01T08:00:20Z"}
```

- Server expiry, explicit revoke, host close/replacement, server shutdown,
  workspace removal, or a bad epoch/token/workspace clears the grant
  immediately, fails all pending commands with `control_revoked`/
  `client_unavailable`, and cancels in-flight host tasks.
- Native revoke (also before sleep/session end/quit/close):

```json
{"type":"revoke","epoch":"e_...","token":"g_9a1b...","reason":"user|lock|sleep|quit|disconnect|replaced"}
{"type":"grantState","epoch":"e_...","active":false,"token":"g_9a1b...","workspace":"","expiresAt":null,"reason":"user"}
```

- Inactive `grantState` frames carry the ended or rejected valid `token` (and
  are serialized per host connection with stale frames dropped), rather than
  emitting a wildcard `token: null` that could clear a newer active grant.

- Native on ack timeout/expiry must clear local permission, cancel local tasks,
  and send `revoke` best-effort. No new delayed commands after revoke. Requests
  already handed to the website cannot be undone.

Rules:

- Both ends check exact `epoch`, grant token, workspace, current-liveness/TTL.
  The server also checks ready and tab.WS == workspace. The host also checks
  native allow state, sleep/session state, and user takeover for writes.
- All Agent page operations require grant, including reads/eval/open:
  `open`, `goto`, `back`, `forward`, `reload`, `snapshot`, `find`, `screenshot`,
  `pdf`, `text`, `eval`, `wait`, `click`, `hover`, `fill`, `select`, `type`,
  `press`, `scroll`, `console`, `network`, `dialog`, `upload`, `drag`, `close`.
- A caller may wait for the native user instead of failing at once
  (`grantWaitMs`, §11.4); the server still never grants anything itself.
- Server-local metadata ops `tabs` and `use` and `batch` work without host or
  grant. `tabs` returns the catalog; `use` changes Agent current only.
  `downloads` (§12.3) is server-local too: it lists files already on the dev
  machine.
- Native user browser controls (toolbar/tab close/navigation in the Mac UI) do
  not require Agent grant; they update metadata through `ui`/`closed`.
- HTTP cannot grant; only the native bridge can request the native confirmation.

## 4. Commands, pending open, replies, cancellation

Server -> host command:

```json
{
  "type": "command", "id": 17, "epoch": "e_...",
  "grant": "g_9a1b...", "workspace": "w1", "tab": "t1",
  "op": "goto", "args": {"url": "https://example.com/next"},
  "caller": {"run": "r1", "terminal": "", "user": false},
  "catalogRevision": 43, "deadlineMs": 30000
}
```

- `caller` is built by the server from trusted control metadata; `user` is
  server-set and never taken from CLI/HTTP args. It is included in audits.
- Command ids are unique per host epoch; host replies with the same id. Native
  must reject missing/unknown epoch/token/workspace.
- `deadlineMs` is a hard local deadline.

Agent `open` is **preallocated, not committed**: server allocates the next
unreused `tN`, persists `next`, and sends the command with the canonical pending
tab metadata so native does not read a nonexistent catalog entry or infer
owner:

```json
{
  "type":"command","id":18,"epoch":"e_...","grant":"g_...","workspace":"w1",
  "tab":"t43","op":"open","args":{"url":"https://example.com/"},
  "tabMeta":{
    "id":"t43","ws":"w1","order":7,"url":"https://example.com/",
    "title":"","name":"","owner":"agent:r1","context":"",
    "active":false,"takeover":false,"loading":true,
    "canGoBack":false,"canGoForward":false,
    "created":"2026-11-01T08:00:00Z"
  },
  "caller":{"run":"r1","terminal":"","user":false},
  "catalogRevision":43,"deadlineMs":30000
}
```

Success reply for `open` must include the initial page state (the host may also
send later `state` events with larger seq):

```json
{
  "type":"reply","id":18,"epoch":"e_...","ok":true,
  "result":{"tabState":{
    "url":"https://example.com/","title":"Example","loading":false,
    "canGoBack":false,"canGoForward":false,"takeover":false,"seq":1
  }}
}
```

Server commits the tab only after this success, applies `tabState`, bumps
revision/persists/broadcasts. It ignores page `state` for a tab not yet
committed (the reply is authoritative for initial state). On error/revoke/cancel
the server does not add the tab; native closes any page it created; the consumed
ID is never reused. No orphan catalog tab.

Replies/events include epoch. Exact reply:

```json
{"type":"reply","id":17,"epoch":"e_...","ok":true,"result":{}}
{"type":"reply","id":17,"epoch":"e_...","ok":false,"error":"用户已接管这个标签","code":"takeover"}
```

Server binds the reply to the originating `*host` and pending id; a reply with a
different epoch/host or an unknown/cancelled id is ignored. A late reply cannot
mutate the catalog.

Cancel:

```json
{"type":"cancel","id":17,"epoch":"e_...","reason":"revoked|closed|replaced|timeout|epoch","message":"..."}
```

Native aborts the matching task; after cancel it must not commit side effects or
send a late success. Server removes the pending entry before sending cancel; a
late reply is ignored.

Batch: server sends one step at a time; native rechecks grant/epoch before each
awaited step. Server aborts remaining steps on `client_unavailable`,
`host_not_ready`, `control_required`, `control_revoked`, `timeout`, or lost
grant/host, regardless of `bail=false`. Other errors continue when `bail=false`.

## 5. Page state, close, takeover, adoption, metadata

Host -> server page state (matching catalog ID + current epoch):

```json
{"type":"state","epoch":"e_...","tab":"t1","seq":17,
 "fields":{"url":"https://example.com/next","title":"Next","loading":false,
           "canGoBack":true,"canGoForward":false,"takeover":false}}
```

- `seq` monotonic per tab within epoch; server drops unknown tab/wrong epoch/
  `seq <= lastApplied`.
- Applies URL/page title/loading/back/forward/takeover only. Never changes
  id/ws/order/owner/active/name. A page title never overwrites `name`.
- Page state does not bump catalog revision. Server persists URL/title/loading/
  takeover and broadcasts tabs (same revision).

Host -> server explicit user/page close (only that tab):

```json
{"type":"closed","epoch":"e_...","tab":"t1","reason":"user_close|web_close"}
```

- Allowed reasons are exactly `user_close` (native user closes the tab) and
  `web_close` (the page's `window.close`). No `window`/`unload`/controller/
  disconnect close.
- Window/app close, view teardown, navigation to another page, host disconnect,
  sleep/quit and reconnect must **not** send `closed`. They send `revoke` (if
  granted) and close the WS; the server catalog stays unchanged. Reopen restores
  exact IDs/order/active/workspace.
- Server removes only that tab, reindexes order, clears active/current entries
  for it, persists and broadcasts. It never removes other tabs.
- Server-initiated close uses a command reply; native must not send `closed` for
  it. If it does, removal is idempotent.

Takeover (independent of Agent current; explicit user return):

```json
{"type":"ui","requestId":"u4","epoch":"e_...","action":"takeover","ws":"w1","tab":"t1","active":true}
{"type":"uiResult","requestId":"u4","epoch":"e_...","ok":true,"revision":44}
```

- Native user input sets takeover true; the Web/native shows a compact state and
  a "交还 Agent" control. The user must have an explicit return action; native
  bridge sends Web -> native `{"type":"browser","op":"releaseTakeover","ws":"w1","tab":"t1"}`;
  native sets local takeover false and sends the `ui` takeover false above.
  This works without a new app connection and does not require an Agent grant
  (it is a user action); server validates host epoch/ready and tab/ws.
- Agent writes return `takeover` while true; read-only ops remain. Grant scope
  still applies to Agent commands.
- Server updates `Tab.Takeover`, persists, broadcasts `takeover` and tabs.
- Takeover is user data (UK-F1, D72): it is kept in `tabs.json` across a loomd
  restart or upgrade, and only an explicit or automatic hand-back clears it.
  `loading` and `agentWaiting` are cleared on load.

Automatic hand-back (UD-04, 2026-11-05). The explicit return above stays; the
native host may also send the same `ui takeover false` on the user's behalf:

- A tab the user gave input to (click, key — including D51's look-only keys —,
  scroll, pointer move, drag or pinch on its view) within 5 minutes is in use
  and is never handed back on its own. Operating it from Argo's page counts
  too: the address bar, back/forward/reload/stop, find, zoom, pick, record and
  history ops name the tab. Argo's page also reports where the user is, since
  the host cannot see input on the page: Web -> native
  `{"type":"browser","op":"use","ws":"w1","tab":"t1"}` on a real pointer-down
  or key in that tab's pane (at most once a second per tab), and the same
  without `tab` when a pointer-down or focus lands outside every browser pane.
  While Argo's page holds the keyboard, the tab it last reported is the focused
  one.
- Input that arrives while an automatic release waits for `uiResult` takes the
  tab again as soon as the release is acknowledged.
- It goes back when another tab or pane has had keyboard focus for 5 minutes
  (counted from leaving it, without input since), or when its Agent asks for it
  and the user gave it no input for 5 minutes. A pending ask-user, a running
  demonstration recording and a release still waiting for `uiResult` are never
  handed back. A takeover with no input seen in this app run (from before a
  restart/reconnect) counts as idle from the moment the host first sees it.
- The host reports when a taken-over tab it may hand back has had no input
  for 5 minutes, and withdraws the report on the next input (checked every
  15 s; withdrawn immediately on input). Reports belong to the connection:

```json
{"type":"takeoverIdle","epoch":"e_...","tab":"t1","idle":true}
```

  The server keeps it only while the tab is taken over; any takeover change
  drops it. When an Agent write is refused for takeover (not during ask-user)
  and the tab is reported idle, the server releases it itself (a write that
  finds the tab already released by a concurrent one simply runs): `Tab.Takeover`
  false, persist, `takeover` event, tabs, full catalog; then the write runs. The
  catalog precedes the command on the socket, so the host has applied the
  release (takeover is server-authored in catalog merges).
- Otherwise the write fails `takeover` as before, at once, and the server sets
  `Tab.agentWaiting:true` and broadcasts tabs and the catalog; it is cleared
  whenever takeover becomes false and on load. While set, the host itself
  releases the tab once it has had no input for 5 minutes, even with focus. The
  page shows 「Agent 在等这个标签」 and 「交还」 in the tab's existing Agent bar.
  An older host that never reports idle keeps the explicit return only.

Native popup / new tab adoption (server allocates stable ID):

```json
{"type":"adopt","requestId":"a1","epoch":"e_...","provisional":"p1",
 "opener":"t3","ws":"w1","url":"https://example.com/","user":false}
```

- `window.open`/`target=_blank`: native returns a provisional WKWebView
  synchronously with the opener/configuration, does not independently navigate a
  fake separate page, and sends the opener + provisional ID. Server inherits
  ws/owner/context from the opener, allocates `tN`, commits, replies:

```json
{"type":"adopted","requestId":"a1","epoch":"e_...","provisional":"p1","tab":{/* full Tab */}}
```

- `ui url` claim: a page that was told to open a link for an Agent
  (`loomd ui url`) sends the native `open` with loomd's one-time `claim` token
  (`c` + 32 hex) and no group; the host puts it as `"claim":"c…"` on the `adopt`
  of the new tab. The Hub takes the pending claim of that token (same `ws`
  only), puts the tab in the claimer's own group and owner, and emits
  `browserActivity {op:"open", claim, group, tab, …}`. A host announces that it
  does this with `"claims":true` on `ready`; an `adopt` without a token from such
  a host never takes a claim (a user's own page for the same URL stays theirs),
  while one from a host without `claims` is still matched by `ws` + URL.
- Native user new tab: `opener` null, `user:true`, `ws` current workspace; server
  assigns owner `user`, active tab, and user current. Native user popup with
  `opener` inherits owner/ws and does not change active/current.
- Rejection:
  `{"type":"adoptError","requestId":"a1","provisional":"p1","epoch":"e_...","code":"...","error":"..."}`.
  Native closes the provisional; it must not invent a local catalog ID. A late
  adopted reply after epoch change/replacement is ignored and native closes the
  provisional. Server sends a full catalog after adoption; native may apply the
  adopted Tab immediately (same metadata) but must accept the subsequent
  catalog as authoritative.
- New tab while host not ready/offline fails explicitly; no local-only catalog
  that later replaces the server.

Metadata UI intents (native user; no grant required; server validates, commits,
broadcasts full catalog; native applies server result and does not keep a stale
local order/name):

```json
{"type":"ui","requestId":"u1","epoch":"e_...","action":"activate","ws":"w1","tab":"t2"}
{"type":"ui","requestId":"u2","epoch":"e_...","action":"reorder","ws":"w1","tabs":["t2","t1"]}
{"type":"ui","requestId":"u3","epoch":"e_...","action":"rename","ws":"w1","tab":"t1","name":"My tab"}
{"type":"uiResult","requestId":"u1","epoch":"e_...","ok":true,"revision":44}
```

- `activate`: UI active for ws, not Agent current.
- `reorder`: exactly all IDs of ws, desired relative order; server commits order.
- `rename`: sets `name`; page title stays in `title`; UI label uses name first.
- Conflict/race: native applies the server full catalog revision; local stale
  order/name is discarded. No optimistic permanent local authority.

## 6. HTTP and events

All HTTP routes require `ws`; responses/events contain only that workspace.
No endpoint creates/replaces the catalog; the Mac never provides a full
replacement list.

`GET /api/browser/tabs?ws=w1`:

```json
{
  "revision": 43,
  "tabs": [/* Tab objects for w1 only */],
  "active": "t1",
  "current": "t1",
  "host": {
    "connected": true, "ready": true, "stale": false,
    "available": false,
    "leaseActive": false, "leaseWorkspace": "", "leaseExpiresAt": null,
    "reason": ""
  }
}
```

- `connected`: host WS current. `ready`: initial readiness done. `stale`:
  `!connected`; persisted tabs remain readable. `available`: grant active for
  the requested ws and host connected/ready. `leaseWorkspace` is the granted
  workspace (never token). `leaseExpiresAt` is display-only. `reason` is the
  latest host/grant reason (`disconnected|denied|expired|revoked|sleep|replaced|...`).
- `current` in the HTTP response is the HTTP user's Agent current; the Web uses
  `active` for UI only. No `runtime`/install field.

The `browser` feed of the window socket `GET /api/events` (subscribe `{type:"subscribe",src:"browser",ws:"w1",sub:N}`; existing auth/Origin; docs/api.md 「窗口事件连接」). Each message below is the `data` of a frame `{src:"browser",ws:"w1",sub:N,data}`: the first is the current directory, then every change:

```json
{"type":"tabs","ws":"w1","revision":43,"tabs":[/* w1 */],"active":"t1","host":{/* above */}}
{"type":"host","ws":"w1","host":{"connected":true,"ready":true,"stale":false,"available":true,"leaseActive":true,"leaseWorkspace":"w1","leaseExpiresAt":"...","reason":""}}
{"type":"browserActivity","ws":"w1","run":"r1","tab":"t1","op":"click","at":"..."}
{"type":"takeover","ws":"w1","tab":"t1","active":true}
{"type":"dialog","ws":"w1","tab":"t1","id":"d1","kind":"alert|confirm|prompt|beforeunload","message":"...","defaultPrompt":"...","autoHandled":false}
{"type":"dialogClosed","ws":"w1","tab":"t1","id":"d1","accepted":true}
{"type":"download","ws":"w1","tab":"t1","id":"d1","name":"file.txt","state":"inProgress|completed|canceled","receivedBytes":1,"totalBytes":2}
{"type":"notice","ws":"w1","tab":"t1","code":"unsupported","message":"..."}
```

Native dialogs are handled by WKUIDelegate. `autoHandled:false` means the native
dialog awaited/will await user input; `autoHandled:true` is only for a dialog
auto-dismissed without asking (e.g. beforeunload auto-accept). There is no
Agent/HTTP dialog answer; `dialogClosed` reports the native result. Agent
uploads/dialog answers are unsupported explicitly (`unsupported`) in this
iteration.

Native downloads remain on the Mac; server forwards progress only and never a
server file URL/Mac path/cookies. Agent uploads are unsupported; native user
file chooser must work. No arbitrary Mac path or Cookie crosses the wire.

`POST /api/browser/command?ws=w1`:
Only `{"op":"tabs"}` is accepted over HTTP. Any other op returns
`HTTP 403`, `code":"control_required"`, exit 3 (the HTTP path cannot execute
page ops or grant). Agent page ops use the `browser` control method; native
toolbar uses the native bridge.

## 7. Native Web <-> Mac bridge

Existing native bridge entry points: `window.webkit.messageHandlers.loom.postMessage`
and `window.loom.browser(event)`. Only the native shell exposes it; plain Web is
metadata-only.

Web -> native:

```json
{"type":"browserFrame","pane":"browser:abc","ws":"w1","tab":"t1","rect":{"x":10,"y":80,"width":900,"height":700},"visible":true}
{"type":"browserControl","action":"grant|revoke|status","ws":"w1"}
{"type":"browserInspect","ws":"w1","tab":"t1"}
{"type":"browser","op":"open|close|navigate|back|forward|reload|stop|activate|reorder|openExternal|releaseTakeover|use","ws":"w1","tab":"t1","url":"https://...","tabs":["t1","t2"]}
{"type":"browser","op":"reload","ws":"w1","tab":"t1","hard":true}
{"type":"browser","op":"pick","ws":"w1","tab":"t1","on":true}
{"type":"browser","op":"groupClosePrepare","hostID":"<original-host-uuid>","ws":"w1","group":"g1","requestId":"<request-uuid>"}
{"type":"browser","op":"groupCloseCancel","hostID":"<original-host-uuid>","ws":"w1","group":"g1","requestId":"<request-uuid>"}
{"type":"browser","op":"groupClosed","hostID":"<original-host-uuid>","ws":"w1","group":"g1","requestId":"<request-uuid>","closure":{"epoch":"e_...","revision":14,"tabs":[{"id":"t1","created":"2026-11-13T01:00:00Z"},{"id":"t2","created":"2026-11-13T01:01:00Z"}],"live":[{"id":"t3","created":"2026-11-13T01:02:00Z"}]}}
```

- `browserFrame.rect` is the placeholder `getBoundingClientRect()` in CSS
  viewport pixels. Native overlays the local WKWebView there.
- Visibility rule (root review 6): hide only when the browser pane/workspace/
  window/document is actually hidden, the tab is null, the pane is zero-sized/
  not laid out, or an overlay/menu/dialog/editor fullscreen actually covers the
  page. **Ordinary focus in a side-by-side terminal/editor must not hide it.**
  Do not use first-responder equality or unrelated pane focus. The Web sends
  `visible:false` for pane close/hide, workspace switch, tab null, document
  hidden, overlay covering, zero geometry; it keeps `visible:true` when the
  terminal beside it is focused. Native also enforces actual window/pane
  occlusion but must not hide for ordinary focus.
- `browserControl` requests native confirmation for the specified workspace; the
  native user grants/revokes and host sends grant/revoke. Web must not show
  "allowed" before the host ack/server event.
- `browserInspect` opens Safari's official Web Inspector for the local page
  (`isInspectable`). No in-app DevTools/CDP.
- Closing a group in the native shell is one request, bound to the original
  host/workspace/group and a fresh `requestId`, with these local stages:
  1. After recording confirmation, `browser groupClosePrepare` captures only the
     canonical `id`/`created` instances currently in that group. It does not
     release views or change catalog metadata. Native replies via the existing
     browser event path with `type:groupCloseResult`, the same host/scope/requestId,
     `op:groupClosePrepare`, and `ok:true` (or `ok:false,error`). The page sends
     HTTP DELETE only after the matching successful reply. Replies for another
     host/scope/request/stage cannot advance the close; active-host selection is
     irrelevant to this transaction.
  2. `DELETE /api/browser/groups/{id}` returns `{"ok":true,"closure":...}` only
     after saving successfully. Under the same deletion lock, `closure.tabs`
     captures all actually removed `id`/`created` instances, `closure.live` captures
     **all** surviving instances across groups and workspaces, `revision` is the
     saved commit revision, and `epoch` is the host connection holding a possible
     pre-delete hello (empty when no host exists). Empty lists are explicit `[]`.
     Save failures and 404s return no receipt. The page validates and forwards
     this receipt unchanged; missing/malformed/duplicate or overlapping member
     lists are errors and cannot authorize native release.
  3. `browser groupClosed` carries that receipt and requestId. Native consumes the
     matching snapshot once. It confirms the explicit deleted instances plus
     captured instances absent from `live`; only current canonical entries with
     the original workspace/group/id/created enter the existing release path.
     A captured instance still present anywhere in `live` is protected even if
     its move has not reached native yet. An instance first created after the
     request cannot be inferred closed merely from absence in the old commit.
     Explicit deleted members still cover R1's previously unseen late hello.
     Native sends `groupCloseResult` with `op:groupClosed`; the page awaits this
     result before reporting successful close. Unprepared, expired, malformed
     or duplicate completions cannot recapture current instances.
     The committed Web directory may arrive before the HTTP receipt. A missing
     group is recorded immediately, but its pane's automatic close/disposal
     waits for the pending close transaction to finish. Duplicate pane closes
     cannot bypass that wait. Once confirmation or cancellation completes, the
     missing pane is removed without another DELETE; the directory never
     substitutes for a successful receipt or authorizes native release.
  4. `browser groupCloseCancel` discards only the matching pending snapshot.
     Success, HTTP/bridge errors, recording cancellation, pane disposal and
     timeout leave no pending snapshot/request. The transaction has the existing
     local handshake deadline (`BrowserHostTimeouts.ready`, 10 seconds), enforced
     by both the page timer and a cancellable native task; it is an error deadline,
     never evidence of a committed DELETE. Late responses after cancellation do
     not resume the close. Native page reset/shutdown cancels all snapshot tasks.
     A host-socket disconnect alone does not cancel this ordinary-HTTP operation.
     A timeout can leave the HTTP outcome unknown; the visible error asks the user
     to refresh and check the result. 404 retains the existing already-absent
     pane behavior without sending `groupClosed`. Outside the native shell,
     ordinary HTTP closing does not need a native snapshot.
  Matching uses workspace/group/id/created, never mutable URL or wall-clock
  comparisons; absent legacy `created` matches the saved empty string. A new
  instance with a different `created` can load even after revision reset.
  Receipt retirement requires a catalog in its recorded, nonempty epoch at or
  beyond the commit revision. Across other epochs (or no host at DELETE), the
  small confirmed receipt stays with this controller and only matching old
  instances are blocked; changing epoch alone never clears it. The server
  catalog is unchanged by local capture/confirmation. Ordinary hiding or
  workspace switching preserves views; reconnect applies the authoritative catalog.
- `browser` user actions: `open` uses adoption; `close` sends host `closed` only
  for that tab; `activate`/`reorder` send `ui`; `navigate`/`back`/`forward`/
  `reload`/`stop` drive local WKWebView and state events update the server;
  `reload` accepts optional boolean `hard` (also in Agent command args). When true,
  the Mac uses `reloadFromOrigin()` for end-to-end cache revalidation; normal reload
  and stop retain their behavior. Successful Agent hard reloads are audited as
  `hard_reload` through the existing browser audit and timeline path. The independent
  Chromium prototype implements `hard` with CDP `Page.reload({ignoreCache:true})`;
  that is not the Mac WKWebView path, whose `reloadFromOrigin` cache behavior needs a
  private Mac cache fixture (the prototype e2e does not cover it).
  `openExternal` uses the system browser; `releaseTakeover` sets local takeover
  false and sends `ui takeover false` (no new connection, no Agent grant).

Native -> Web (`window.loom.browser(event)`):

```json
{"type":"groupCloseResult","op":"groupClosePrepare|groupClosed","hostID":"<original-host-uuid>","ws":"w1","group":"g1","requestId":"<request-uuid>","ok":true}
{"type":"host","ws":"w1","host":{"connected":true,"ready":true,"stale":false,"available":true,"leaseActive":true,"leaseWorkspace":"w1","leaseExpiresAt":"...","reason":""}}
{"type":"tabs","ws":"w1","revision":43,"tabs":[/* w1 */],"active":"t1"}
{"type":"takeover","ws":"w1","tab":"t1","active":true}
{"type":"activity","run":"r1","tab":"t1","op":"click","at":"..."}
{"type":"pick","ws":"w1","tab":"t1","active":false,"error":"...","selection":{/* §11.6 */}}
```

Native state pushes are immediate hints; the HTTP tabs/events stream remains the
authoritative scope-filtered view. Web applies native `tabs` only if
`revision` is not older than current.

## 8. Limits, deadlines, exact errors

- Host/server message max 16 MiB. Screenshot/PDF decoded max 8 MiB. Dialog/
  notice text 64 KiB. Download name 4 KiB. URL 8 KiB. Title/name 4 KiB.
- Ready 10 s; heartbeat 5 s; grant TTL 15 s (monotonic local receipt/heartbeat,
  not wall-clock). Command default 30 s; screenshot/PDF 120 s; wait timeout/ms +
  5 s, cap 600 s.
- Navigation `open/goto/back/forward/reload` accepts optional `args.timeout`
  (integer milliseconds, 1..585000, default 15000; CLI `--timeout <ms>`, MCP
  `timeout`). Its command deadline is at least 30 s, or timeout + 15 s, capped
  at 600000 ms. The 15 s reserve covers page feedback and the host reply.
  Explicit control `timeoutMs` still overrides the overall deadline, even when
  shorter than the load wait. An omitted timeout stays absent on the wire.
  `open` forwards it through both new-page creation and reused-page `goto`,
  including reuse at the tab limit. Its same-URL activation shortcut remains;
  new-page open still waits for load and closes its uncommitted page on error.
  For a single explicit navigation timeout, CLI/MCP control transport budgets
  grantWaitMs + command deadline + 5000 ms; an earlier caller context deadline
  still wins. The host command ceiling remains 600000 ms. Default calls and
  batch retain the existing ten-minute control total (grant wait and all steps
  included); long navigations should be separate calls.
- Exact HTTP status and CLI exit:

| code | HTTP | CLI exit | meaning |
|---|---:|---:|---|
| usage | 400 | 2 | malformed params/unsupported argument shape |
| client_unavailable | 503 | 3 | no host / disconnected / server stopping |
| host_not_ready | 503 | 3 | hello sent, initial ready not complete |
| control_required | 403 | 3 | no native grant for this connection/workspace |
| control_revoked | 409 | 3 | grant expired/revoked/replaced/in-flight lost |
| workspace_not_found | 404 | 1 | unknown/removed workspace |
| tab_not_found | 404 | 1 | unknown/cross-workspace tab |
| scope_mismatch | 403 | 1 | caller/explicit workspace conflict |
| forbidden | 403 | 1 | owner/close permission |
| takeover | 409 | 1 | user took over a write |
| unsupported | 400 | 1 | capability not implemented |
| too_large | 400 | 1 | size limit |
| timeout | 504 | 1 | command deadline |
| load_failed | 502 | 1 | the page did not load (cancels and downloads are not failures) |
| cancelled | 409 | 1 | caller/cancel/host abort |
| catalog_stale | 409 | 1 | host has not applied the command revision; resync |
| failed | 500 | 1 | host/internal failure |

No `or current mapping`: the table above is exact. HTTP user command page ops
return 403/`control_required`; the CLI/control path returns the table codes.
A host reply code outside the table (`dialog_pending`, `not_found`,
`js_error`, …) reaches callers as `failed` (500, exit 1) with the host's
message kept verbatim. Actionability failures use `timeout` (§11.1).

## 9. Screenshot/PDF, uploads/downloads/dialogs, cleanup, extension

- `screenshot` requires grant; result:
  `{"png":"<base64>","width":900,"height":700,"dpr":2,"bytes":12345}`, decoded
  PNG <= 8 MiB. Server returns it to Agent/CLI; this is not continuous viewing.
  `copy:true` uses the existing Mac clipboard capability/audit; failure explicit.
- `pdf`: `{"pdf":"<base64>","bytes":...}`, decoded <= 8 MiB; public
  WKWebView `createPDF`; unsupported -> `unsupported`, never fake success.
- Agent uploads: `upload` (§11.5); the native user's NSOpenPanel still works
  whenever the chooser is not routed to the Agent.
- Native downloads use public WKDownload and stay on the Mac; server forwards
  progress only; no server file URL/Mac path. Exception (§12.3): a download in a
  tab the Agent controls (the §11.5 dialog rule) goes to the dev machine through
  the managed transfer path.
- Native dialogs via WKUIDelegate; informational events, `autoHandled` truthful.
  On Agent-controlled tabs the Agent answers them with `dialog` (§11.5).
- Cleanup: no server profile is deleted/opened. `tabs.json` is preserved; no
  empty-catalog reset. The ext cleanup may write the existing Mac cleanup
  manifest, but must not claim the Mac profile/cookies were cleared while the
  host is offline; local cleanup is an explicit native user action.
- The existing `browser` control method and 22 ops remain for the extension
  (`markdown-pdf.js` browserCall), now routed to the scoped local host; if no
  host/grant, it gets the exact `client_unavailable`/`control_required` error
  (exit 3), never a server Chromium fallback. The old runtime/viewer/DevTools routes are
  no longer registered; there is no fallback.
- The local Mac engine's network uses its existing SOCKS/gateway `connect` path
  for loopback/inner fixture URLs, with normal TLS verification; no new tunnel.

## 9b. Integration corrections (2026-11-01 root review)

- `catalog.tabs` and every catalog `tabs` value are **always arrays**, including
  a brand-new installation: `"tabs":[]`, never `null`. A Swift `[Tab]` decode
  must succeed for an empty catalog.
- `adoptError` exact envelope:
  `{"type":"adoptError","requestId":"a1","provisional":"p1","epoch":"e_...","code":"...","error":"..."}`.
  Native correlates by requestId+provisional and drops the provisional on error,
  epoch change or disconnect; no orphan popup.
- Explicit host close acknowledgment (no grant required):
  `{"type":"closed","epoch":"e_...","tab":"t1","reason":"user_close|web_close"}`
  then server:
  `{"type":"closedAck","epoch":"e_...","tab":"t1","ok":true,"revision":42}`
  or `{"type":"closedAck","epoch":"e_...","tab":"t1","ok":false,"code":"usage|failed|client_unavailable","error":"...","revision":42}`.
  Only the current host with a valid reason may commit removal. Native keeps the
  canonical catalog until success/catalog; on failure it retains/restores the
  page and shows the error. Duplicate successful close is idempotently `ok:true`.
  Window/app teardown never sends closed.
- `uiResult` failure is a real failure:
  `{"type":"uiResult","requestId":"u1","epoch":"e_...","ok":false,"code":"...","error":"...","revision":42}`.
  On any local metadata persistence failure the server sends the current full
  catalog for native reconciliation. Native must not enable Agent input because
  a releaseTakeover/rename failed; `ok:false` keeps the prior canonical state.
- Initial stale ready: native applies the full catalog, then sends `ready` again
  until the initial handshake revision matches. After initial ready, later
  catalog revisions never set host ready=false. Server sends a full catalog for
  an older ready revision; no permanent non-ready state.
- Every event envelope includes `ws`: `tabs`, `host`, `browserActivity`,
  `takeover`, `dialog`, `dialogClosed`, `download`, `notice`. The client may
  reject any event without the exact scope; this is not optional. The first
  `tabs` frame after a subscription also carries `downloads` (the workspace's
  persisted records, newest 30); later `tabs` frames do not.
- Native page-frame clear: `browserFrame` with `tab:null`, `visible:false` clears
  the native page overlay (new/start/closed tab). Parse `pane`/`ws` first, then
  handle null before any string tab requirement. Ordinary side-by-side focus is
  not a hide reason; pane/workspace/window/document/overlay/zero geometry is.
- Uncommitted Agent open ownership: server sends a rollback/cancel if the host
  succeeded but the catalog commit cannot happen (revoke/epoch loss/save failure):
  `{"type":"rollback","id":18,"epoch":"e_...","tab":"t43","reason":"revoked|save_failed|epoch"}`.
  Native closes only that uncommitted page; canonical tabs are untouched. The ID
  stays consumed and is never reused. `open` success requires a bounded
  `tabState` with valid URL/loading/back/forward/takeover/seq; `{}` is failure.
- Server validates screenshot/PDF result bytes even without `copy`: PNG magic and
  decoded <=8 MiB; PDF magic and decoded <=8 MiB. Invalid/empty/error result is
  failure, never `{}` success. Existing clipboard grant remains for `copy`.
- `HostState.available` is true only for the **requested/displayed workspace**
  equal to the grant workspace; another workspace sees `available:false` and
  `leaseWorkspace` only as display metadata.
- Ready deadline is 10 s; a host that never sends a matching initial ready is
  detached and its grant/pending/provisional state cleared. WS ping is 10 s;
  a silent socket is closed. Short broken sockets cannot leak grant/pending.

## 10. State guards and late data

- Host object + epoch: server binds pending to the `*host`; replies from another
  host/epoch or unknown/cancelled id are ignored. Every host message carries
  epoch.
- Catalog revision: full ordered catalog; readiness once; command revision
  guard + resync; no permanent host_not_ready after a revision.
- Page state: per-tab `seq`; lower/duplicate/late state ignored.
- Pending open: canonical `tabMeta`; commit only on success; initial `tabState`
  applied after commit; no catalog on error/revoke/cancel; ID consumed, never
  reused; native closes orphan page.
- Cancel: server removes pending then sends cancel; late reply/side effect
  ignored; native aborts and does not commit.
- Grant: exact epoch/token/workspace; expiry/close/replaced fail pending and
  cancel tasks; reconnect has no grant; no replay.
- `closed` only explicit user/page close of that tab; window/app/controller
  teardown never modifies catalog.

## 11. Agent browser upgrade (2026-11-02)

Additive: every message above keeps its shape. New ops, args and reply fields;
three grant-request messages; one bridge op/event. Unknown fields stay ignored.

### 11.1 Actionability and `timeout`

`click`/`hover` (ref), `fill`, `select` and `press` with a ref take
`args.timeout` (ms, 0..600000, default 5000; 0 = one check). Native scrolls the
element into view and retries (backoff 0, 20, 100, 100, 500 ms) until it is
visible, enabled (`fill`: editable), stable over two animation frames and the
hit target at its center. The server extends `deadlineMs` to timeout + 15 s.
Failure: `code:"timeout"`, message names the op, ref, wait and the last reason
(not visible, disabled, read-only, still moving, outside the viewport, covered
by `<element>`). Visibility failures add recovery instructions scoped to the
failed tab: covered targets suggest a viewport snapshot; offscreen targets
suggest inspecting the target/scroll container and explicitly scrolling before
finding a fresh ref; hidden targets suggest checking the visible page state.
These are instructions only: no force click, automatic dismissal or additional
page action. Blocker descriptions use the existing credential redactor. The
error remains `code:"timeout"` with the same reply fields and CLI exit code;
CLI and MCP display the host message unchanged. `fill` replaces the value with native text input
(`insertText`), so frameworks see real input events; contenteditable works.

### 11.2 Write feedback

`goto|back|forward|reload|click|hover|fill|select|type|press|scroll|dialog|upload`
accept `args.snapshot` / `args.diff` (booleans, not both). Their reply adds:

```json
{"page":{"url":"https://a.test/done","title":"完成","navigated":true,"loading":false},
 "dialog":{"id":"pd3","kind":"confirm","message":"确定？","origin":"a.test"},
 "consoleErrors":2,"consoleSince":41,
 "snapshot":"[与上次快照相比：+1 -0 行]\n+ - heading \"完成\" [ref=e9]\n"}
```

`navigated`: a main-frame document committed or the URL changed; `loading`
only when still loading after the 5 s settle. `dialog` only while one is still
pending. `consoleErrors`/`consoleSince` only while console is recorded (§11.3).
`snapshot` with `snapshot:true` is the interactive snapshot, with `diff:true`
the diff of §11.3.

Token round (2026-11-12), additive and optional: the Hub (not the host) adds
`pageSame:true` to a write reply when `page` (URL and title) equals what the
previous write reply on the same tab already said to the same caller, the reply
is not `navigated` and not `loading`. The record is memory-only, per tab and
caller, dropped when the tab closes; reads neither set nor clear it. `page`
stays in the reply, so `--json` readers lose nothing; only the text output
prints `页面同上（…）` instead of the title and URL. The host needs no change.

Additive fields of efficiency round (2026-11-10), all optional:

```json
{"navigation":{"state":"timeout","reason":"no_response","message":"…","url":"https://a.test/","requested":"https://a.test/x","redirected":true,"status":200,"title":"…"},
 "effect":{"dialogs":{"opened":[{"role":"dialog","name":"新建任务","text":"…","fields":[{"ref":"e3","role":"textbox","name":"名称","required":true}],"buttons":[{"ref":"e4","name":"提交"}]}],"closed":[{"role":"dialog","name":"提示"}]},
           "options":{"total":3,"items":[{"ref":"e9","role":"option","name":"流式","selected":true}]},
           "changed":[{"ref":"e5","role":"combobox","name":"类型","value":"流式","expanded":false}],
           "errors":[{"ref":"e3","role":"textbox","name":"名称","message":"必填"}]},
 "networkFailed":2,"networkSince":41,"networkFailures":[{"method":"POST","url":"https://a.test/save","status":500}]}
```

`navigation` is added by the server to goto/back/forward/reload (and the goto
path of `open`) from `page.committed`/`page.status` the host reports
(`committed` only when a new main-frame document replaced the old one; `status`
its HTTP status); `state` is `loaded|timeout|failed`, `reason`
`no_response|slow|blank|http|login`. `effect` is produced in the content world
(`__loomAgent.feedbackStart` records a per-control baseline, `effectsFinish`
diffs it before `feedbackFinish`) and merged/redacted by the host
(`BrowserFeedback.effect`); lists are capped as shown in docs/api.md, text goes
through the same redaction as notices, password/one-time-code/card fields only
`masked:true`. `fill` skips its own target. `networkFailed/Since/Failures`
come from the tab's observe buffer (requests with `ok:false` after the seq the
command started at). `relocated.via:"role+name"` marks a document-wide
role+name recovery (§ relocation below); scoped recoveries have no `via`.
`open` for a URL a page the caller may drive already shows (its own group's
pages first, then pages the user handed to it; never another session's or the
user's) answers `{"tab":{…},"reused":true}` without a host command; no match
opens a new page. `use` activates the tab for the UI and emits
`browserActivity {op:"use"}`. A tab adopted for a `ui url` claim joins the
claiming caller's own group (a new group bound to it when it has none and the
pane's group is not empty-and-unbound), so every page command is permitted by
`canOperateLocked`; refused commands are answered before the Mac is asked.
An Agent's page requests move its own pages instead of opening more (see
docs/api.md 「Agent 少开标签」): default navigation of its current page, `--new`
only under a per-Agent limit (`agentTabLimit`, default 3; at the limit the
least recently used own page that is not under takeover or ask-user navigates,
reply `reused:true, reason:"tab_limit"`). A user page grant follows its tab
across same-origin and cross-origin navigation (host `state` messages with a
new `url` do not clear `grantedRuns`), including SSO redirects and Agent `goto`.
`DELETE /api/browser/grant` revokes it by hand, and closing the tab removes it.

### 11.3 Snapshot, find, console, network

- `snapshot` args: `interactive`, `diff`, `viewport`, `max` (1..100000 lines),
  `root` (ref). Reply adds `lines`, `total`, `diff`. Diff header lines:
  `[与上次快照相比：+N -M 行]`, `[与上次快照相比没有变化]`,
  `[没有可比较的上次快照（新页面或首次快照），返回完整快照]`,
  `[变化太多，返回完整快照]`; truncation `[已截断：还有 N 行；…]`; viewport
  `[--viewport：省略视口外 N 行]`. The baseline is per document and root.
  Token round: the `变化太多` re-read is also taken when the rendered diff is
  not shorter than reading the page again (a route change lists the old page
  as removed and the new text as added); the re-read is interactive-only when
  the last whole read of that root was (`…；上次是 -i，这次同样只列可交互元素…`),
  otherwise the whole page. A snapshot (not a diff) of a root with an earlier
  snapshot, ≥ 40 lines of which ≥ 50 % equal the earlier ones (compared
  trimmed, without a trailing colon), ends with
  `[与上次快照相同的行占 N%（共 M 行）；操作后只想看变化，用 --diff]`; the note
  is not counted in `lines`.
- `find` (read): exactly one of `role` (ARIA role, optional `name`), `text`,
  `label`, `placeholder`, `testId`; `exact`, `limit` (1..200, default 20),
  `root`. Playwright getBy* semantics (case-insensitive substring unless
  exact). Reply `{"matches":[{"ref":"e12","role":"button","name":"提交","line":"- button \"提交\" [ref=e12]"}],"total":3,"selector":"internal:role=button[name=\"提交\"i]"}`.
- `console` (read): `errors`, `since` (seq), `limit` (1..500, default 50).
  Reply `{"entries":[{"seq":42,"level":"error","text":"...","uncaught":true,"at":"..."}],"total":1,"last":42,"dropped":0}`.
- `network` (read): `failed`, `filter` (URL substring ≤500), `since`, `limit`.
  Entries `{"seq","type":"fetch|xhr","method","url","status","ok","duration","size","contentType","error","at"}`.
  No request bodies or headers. Only local and project hosts can include
  a redacted error response preview. URL userinfo and secret-looking
  parameters are `***`. Records are added on response or failure and persist
  across navigation in the same tab. Use `since` for new records. Optional `redirect` is the final (redacted) URL of a
  redirected request. The CLI/MCP text adds `失败汇总：` lines (HTTP 5xx,
  401/403, redirect to a sign-in page, 4xx, XHR `timeout`, network errors by
  duration — WebKit reports DNS/TLS/refused/timeout/CORS alike — and aborts).
- Recording exists only for tabs of the workspace the current connection
  allows (main frame, from the grant on), at most 500 entries per kind per tab;
  it stops and is cleared when the grant ends or moves. A tab without records
  answers `failed` with that explanation.

### 11.4 Grant requests

Control params gain `grantWaitMs` (0..600000; CLI `--grant-wait <s>`, default
60 s; MCP default 60 s). When the connected, ready host has not allowed the
caller's workspace, the server asks the native user and waits; any other state
(granted, no host, not ready) behaves as before at once. Server -> host:

```json
{"type":"grantRequest","epoch":"e_...","id":"q3","workspace":"w1","workspaceName":"loom","agents":[{"run":"r1","label":"Claude · 修复登录"}],"current":"w2"}
{"type":"grantRequestCancel","epoch":"e_...","id":"q3","reason":"timeout|cancelled|granted"}
```

- One request per workspace: later callers of the same workspace join it and
  the same `id` is sent again with the merged `agents` (update, not a new
  prompt). `current` is the workspace this connection allows now ("" none).
- Allowing is the ordinary `grant` of §3 for that workspace (switching away
  from `current`); every waiter then proceeds, and the server sends
  `grantRequestCancel reason:"granted"` for the prompt. There is no "always".
- Host -> server when the user denies or the prompt goes away:

```json
{"type":"grantRequestResult","epoch":"e_...","id":"q3","allowed":false,"reason":"denied|sleep|lock"}
```

  Every waiter fails `control_required` (exit 3) with a reason message (any
  other reason gets a generic "closed on the Mac" message). A
  waiter's own timeout fails it `control_required`; the prompt closes
  (`timeout`) when its last waiter leaves; a cancelled caller gets `cancelled`.
  Host disconnect/replacement fails all waiters `client_unavailable`.
- Batches ask once before the first step when any step needs the grant.
- Native shows a non-modal card (title「Agent 请求使用 Argo 浏览器（「name」）」,
  the callers, buttons「拒绝」/「允许」); sleep/lock decline all open
  prompts with that reason;
- Global grant (D66 修订, 2026-11-06): hello carries
  `"grantScopes":["workspace","all"]`. A Mac whose user allowed Agents once
  (persisted, all hosts) sends `grant` with `"workspace":"*"` as soon as the
  connection is ready, and again after every reconnect; that grant covers every
  workspace of this loomd (commands, downloads, host state `available`) with
  the same heartbeat/TTL. One `revoke` ends it for all workspaces. System sleep
  always revokes (`sleep`) and grants again on wake; screen sleep, lock screen
  and session switches also revoke (`sleep`/`lock`) only when `loom.browser.allowWhenLocked`
  (Settings › 浏览器「锁屏或熄屏时仍允许 Agent 使用浏览器」, default true) is off. A
  hello without `grantScopes` is an older loomd: the Mac answers its
  per-workspace `grantRequest`s without a card. quitting ends the connection (waiters fail
  `client_unavailable`). Revocation is unchanged (§3).

### 11.5 Page dialogs and uploads

- alert/confirm/prompt on a tab the Agent controls (its own tab, or a user tab
  it acted on in the last 10 s; workspace granted; not taken over) wait for
  the Agent instead of a native sheet. Everything else (no grant, takeover,
  beforeunload) stays native. While one blocks the page script, commands other
  than `dialog|console|network|close|snapshot` fail `dialog_pending` (exit 1,
  §8) with the dialog in the message; `snapshot` returns a marker plus
  `dialog`.
- `dialog` args: `action` (`accept|dismiss`; absent = status), `text`
  (accept of a prompt only; default the page's default value), plus
  `snapshot`/`diff`. Status reply `{"dialog":{…}|null}`; answer reply
  `{"handled":"accept","answered":{…}}` plus §11.2 feedback.
- `upload` args from callers: `ref` (optional when a chooser is already open),
  `paths` (1..10 absolute dev-machine paths). The server resolves each inside
  the caller's workspace roots or its Agent terminal cwd (symlinks resolved),
  regular files only, ≤50 MiB each, ≤100 MiB total, and forwards instead:

```json
{"op":"upload","args":{"ref":"e7","files":[{"path":"/w/a.png","name":"a.png","size":1234,"terminal":"t9"}]},"deadlineMs":300000}
```

  Native downloads each file through the managed transfer path
  (`/api/download?ws=&path=&terminal=`) into a private staging directory kept
  until the tab closes, then fulfils the page's chooser (input element, its
  label, or a button that opens it). Reply `{"files":["a.png"],"via":"input|click|chooser"}`
  plus feedback. Outside paths fail `forbidden` (exit 1); bad shapes `usage`.

### 11.6 User element pick (bridge only)

Web -> native `{"type":"browser","op":"pick","ws","tab","on":true|false}` starts
or ends picking on a shown tab. Native covers the page with an overlay (mouse
and keys never reach the page; scrolling is forwarded) and reads it with
`__loomAgent.pickAt/pickInfo` in the loom-agent content world. Native -> Web:

```json
{"type":"pick","ws":"w1","tab":"t1","active":true}
{"type":"pick","ws":"w1","tab":"t1","active":false,"selection":{
  "tab":"t1","url":"https://a.test/p?token=***","title":"设置",
  "pageRef":"@page:a.test/p#[data-testid=\"save\"]","selector":"[data-testid=\"save\"]",
  "ref":"e400123","frameURL":"…","shadow":false,
  "html":"<button data-testid=\"save\">保存</button>",
  "styles":[["display","inline-flex"],["color","rgb(0, 0, 0)"]],
  "rect":[10,20,80,30],"tag":"button","role":"button","name":"保存","password":false,
  "png":"<base64>","screenshotError":"…"}}
```

`active:false` without `selection` is a cancel (Esc, button, navigation, tab
hidden/closed, workspace switch); with `error` a failure. Only http(s) pages.
`html` ≤4 KB with password/hidden input values removed, URL secrets and long
tokens masked; `name` is empty for password fields; `png` ≤4 MiB, the visible
part of the element. No server wire changes: the page uploads the details and
screenshot through `POST /api/upload` and puts the reference into an Agent's
draft without sending.

## 12. Frames, drag, Agent downloads (v1.42, 2026-11-02)

Additive. No existing message changes shape.

### 12.1 Frames

- Refs inside an iframe carry the frame name the Mac gives it: `f2e15`
  (`^(f[0-9]{1,6})?e[0-9]{1,9}$`, unchanged). Frame names are per tab,
  monotonic, never reused; `e15` stays the main frame. Every op that takes
  `ref` accepts a frame ref.
- `snapshot` text: each frame's lines are indented under its iframe line,
  `- iframe "登录" [ref=e12] [frame f2 https://sso.example.com/login]:`
  (origin + path). Unreadable frames are named, not skipped:
  `[frame 不可访问：sandbox 未允许脚本]`, `[frame 不可访问：跨源 frame 的脚本未就绪]`,
  `[未展开：frame 太多或嵌套太深]` (64 frames, depth 12), `[读取失败：…]`.
- `find` arg `frame` (`f2`, not with `root`): search one frame; default all.
  Reply may add `frameErrors:[{frame,error}]` for frames that could not be
  searched.
- `scroll` arg `ref` (optional): scroll the element's scroller in any frame;
  reply `scroll{x,y,scroller}` (`scroller` is `document` or a short element
  label).
- A ref whose frame document went away fails with host code `frame_reloaded`
  and message `@f2e15 所在的 iframe 已重新加载，请重新 snapshot` (or `…已移除…`;
  `@e3 所在的页面已跳转或重新加载…` for the main frame). Not in the §8 table:
  callers get `failed`/exit 1 with the message kept.
- console/network entries gain `frame` (`f2`, when the Mac named it) and
  `frameURL` (redacted like `url`; the Mac's redaction is authoritative).
  Agent dialogs (`dialog` replies, pending `dialog` objects) gain `frameURL`
  for a subframe's dialog.

### 12.2 Drag

```json
{"op":"drag","args":{"ref":"e3","to":"f2e7","offset":[10,-4],"timeout":5000,"diff":true}}
{"op":"drag","args":{"ref":"e3","by":[150,0]}}
```

- `ref` required; exactly one of `to` (ref) and `by` (`[dx,dy]` page CSS
  pixels); `offset` (`[x,y]`, the target document's CSS pixels from the
  target's top-left) only with `to`; numbers |v| ≤ 100000. Usage errors exit 2.
  Write op: grant, takeover and feedback rules as for `click`.
- Reply: `{"method":"pointer","from":{"x":…,"y":…},"to":{…}}` (trusted mouse
  events), or `{"method":"html5-synthetic","started":true,"accepted":true,
  "dropped":true,"target":"<snapshot line>","note":"…","switched":true?,
  "from":…,"to":…}` (script DragEvents; `switched` when the page turned
  draggable on at mousedown). Plus §11.2 feedback.
- Errors: end point outside the view `not_visible`; HTML5 between two frame
  documents `unsupported`; actionability as §11.1 (`drag` source: visible,
  stable, hit; `drop` target: visible, stable).

### 12.3 Agent downloads

Host -> server `download` gains, for a download in a tab the Agent controls
(decided by the Mac when the download starts, §11.5 rule):

```json
{"type":"download","epoch":"e_…","tab":"t1","id":"d4","name":"报表.csv","state":"inProgress|failed","receivedBytes":1,"totalBytes":2,"agent":true,"error":"超过 200 MiB"}
```

The server records it (a new record needs the active grant for the tab's
workspace; an existing one is always updated) and forwards it to Web events
with `agent` and `error`. The finished file is not sent on the socket:

`POST /api/browser/downloads?ws=w1&tab=t1&id=d4&epoch=e_…&name=<suggested name>`
with `Authorization: Bearer <loomd token>` (no `?t=`), `Content-Length`
required, body = the file bytes.

- Accepted only from the current host (`epoch`), while its grant covers `ws`,
  for a tab of `ws`. Otherwise `409 control_revoked` (other epoch),
  `403 control_required` (no grant / other workspace), `404 tab_not_found`,
  `400 usage`, `411` (no length).
- Limits: `413 too_large` over 200 MiB; `507 too_large` when the workspace's
  downloads (on disk plus in flight) would pass 1 GiB; a body shorter than
  `Content-Length` is discarded. The grant is checked again before the file
  is kept.
- Stored at `paths.BrowserDownloads(ws)/<tab>/<name>` (`$XDG_STATE_HOME/loom/
  browser/downloads/<ws>/<tab>/`, dirs 0700, files 0600), name cleaned like
  `/api/upload`, `name (1).ext` on a clash, never replaced. Reply
  `{"seq":1,"name":"报表.csv","path":"/…/报表.csv","size":18}`; Web events get
  `{"type":"download",…,"state":"completed","agent":true,"path":"…"}`.
- The directory is a root of `artifact.NewScope` for that workspace, so
  `upload`, `/api/download` and `/api/artifact` accept the files.
- Grant revoke/expiry/switch/disconnect: the server fails the workspace's
  running records (`授权已撤销或已切换 workspace，下载已取消`); the Mac cancels
  its running Agent downloads and uploads.
- Files older than 7 days are removed whenever a download arrives or the list
  is read; `RemoveDownloads` runs on workspace deletion.
- Records are persisted in `browser/downloads.json` (statefile kind
  `browser-downloads`, class `browser`), newest 200 per workspace, with seq,
  tab, run, name, state, size, path, error and at. Startup reconciles them
  with the disk: a record still `downloading` becomes `failed` with
  `Argo 重启时下载未完成`; a `completed` record is kept only while its file
  is a regular file below the workspace's download directory and not past
  `DownloadKeep`; anything else is dropped from the list (reconciliation
  never deletes a file). A record with a bad shape is quarantined next to the
  file (`downloads.json.invalid-items-*`) and skipped; an unreadable file is
  quarantined (`*.invalid-*`) and the list starts empty with a health warning.
  No file is re-uploaded, and tab ownership/workspace scope checks are the
  same as for live records.

`downloads` (server-local, no host or grant):

```json
{"op":"downloads","tab":"t1?","args":{"wait":30,"since":3}}
→ {"downloads":[{"seq":4,"tab":"t1","run":"…"?,"name":"报表.csv","state":"downloading|completed|failed","size":18,"receivedBytes":…,"totalBytes":…,"path":"…","error":"…","at":"…"}],"last":4,"pending":0,"timedOut":true?,"waited":30?}
```

`wait` 0..300 s: return once a record newer than `since` exists and none of
them is `downloading`, else after `wait` (`timedOut`). Write replies gain
`downloads:[{seq,name,state}]` (added by the server) when the tab's page
started a download before the reply.

## 13. User demonstration and semantic replay (v1.48)

A demonstration records the user's trusted input in the `loom-agent`
WKContentWorld. `loomDemo` is a WKScriptMessageHandler in that world only;
websites have no recorder globals or handlers in their page world. It requires
no Agent grant. Recording takes the tab over, so Agent native events cannot
enter a user demonstration. A tab/workspace/pane change or close ends recording.
The toolbar and command palette use the existing native page bridge:

```json
{"type":"browser","op":"record","ws":"w1","tab":"t1","on":true}
{"type":"browser","op":"record","ws":"w1","tab":"t1","on":false}
```

Native -> Argo UI (not a host-WebSocket message):

```json
{"type":"demo","ws":"w1","tab":"t1","active":true,"count":3}
{"type":"demo","ws":"w1","tab":"t1","active":false,"demo":{"version":1,"url":"https://a.test/login","steps":[]},"error":"optional explicit partial-recording error"}
```

Isolated frame -> native: `{session,token,step}`. The native session and known
frame token must match (terminal events already queued by a departing document
are retained). `step.target` and `step.to` carry role, accessible name,
testId, selectorPath (the picker's ancestor facts), framePath (top-relative
indexes), frameURL. Native formats CSS with `BrowserDesignSelector` and redacts
URLs with `BrowserRedact`. Input `edit` ids are document-scoped; native replaces
the last fill of the same edit, and turns sensitive `secret` values into
`{{password}}`, `{{otp}}`, `{{cc_number}}`, etc. The script never reads a
password/`current-password`/`new-password`/`one-time-code`/`cc-*` field's value. Classification is retained for the recording session when
type/autocomplete changes; cc-* selects use variable values too. Open shadow
roots receive non-composed trusted change events, deduplicated against the
document capture listener.
File selections carry basenames only; native adds `{{file_1}}` path variables.
Click/double/right click, select, check/radio, Enter/Tab/Escape/shortcuts, drag
source/destination, navigation and popup are distinct actions. Changes to
named alert/status/dialog elements produce optional visible/hidden waits.
No fixed sleeps are recorded. At most 500 steps and 2 MiB; overflow ends explicitly.

`demo.json` schema (version 1; 2 MiB maximum on CLI/MCP input):

```json
{"version":1,"url":"https://a.test/login","steps":[
 {"action":"fill","target":{"testId":"password","role":"textbox","name":"密码","css":"#password","framePath":[0],"frameURL":"https://sso.test/login"},"text":"{{password}}","secret":"password"},
 {"action":"click","target":{"role":"button","name":"登录","css":"#login","framePath":[]}},
 {"action":"wait","target":{"role":"status","name":"保存成功","css":"#saved","framePath":[]},"state":"visible","optional":true}
]}
```

Other action payloads: select `values:[string]`; check `checked:bool`; press
`key`; drag `to:target,offset:[x,y]`; upload `files:[basename],paths:["{{file_1}}"]`;
navigate/popup `url,observe:bool` (observe means the preceding user action
caused it; replay waits for that navigation/popup rather than duplicating it).
The UI uploads `demo.json` then `demo.md` through `POST /api/upload`, inserts
`@<demo.md> @<demo.json> 按这个演示做：` into the visible Agent's draft, focuses it,
and never sends it. With no visible Agent, copies the references and shows a
notice. Upload/clipboard failures stay visible and the toolbar offers retry.

Control-socket request, shared by CLI and MCP `browser_replay`:

```json
{"op":"replay","tab":"t1","args":{"demo":{"version":1,"url":"https://a.test/","steps":[]},"from":1,"to":3,"vars":{"password":"supplied-at-runtime"},"dryRun":false}}
```

CLI: `loomd browser replay <demo.json> [--from N] [--to N] [--var name=value]…
[--dry-run]`. MCP fields: `path,from,to,vars,dryRun,tab`. The file is read by
CLI/MCP on the Agent's machine, not by a daemon API accepting arbitrary paths.
Variables in the entire document are checked before page effects; missing is
usage/exit 2. `from/to` are 1-based and inclusive. At from=1 the initial URL is
opened (or navigated in the caller's current tab). Later ranges continue in the
current page. Dry run performs lookups and reads, with no navigation/actions.

Each lookup and action is an ordinary broker request and independently checks
the current grant, workspace, deadline and takeover rules. Internal host op
`locate` args: `{target,state:"visible|hidden",timeout:5000}`; reply:
`{ref,via:"testid|role+名称|CSS",attempts:[string],checked?:bool}` or an explicit
error. Lookup stays within the recorded frame path, tries testid, exact
role/name, then CSS. A CSS fallback must still match recorded role/name.
Ref actionability uses the existing action pipeline. `click` also accepts
`button:"left|right",clickCount:1|2`; select accepts `values:[string]`;
wait accepts `url` for a redacted URL assertion. No eval or page-world shortcut
is used by replay.

Replay reply: `{ok,dryRun,tab,results:[{step,description,ok,locator,result?,error?,
diff?,optional?}]}`. First nonoptional failure stops. CLI prints every step and
`第 N 步 <描述> 失败：<原因>（定位用了 …）`, followed by the current snapshot diff,
and exits 1; MCP returns the same text with isError. Runtime variable values
are scrubbed from results, including failure snapshots. Optional waits report
their miss and continue; authorization loss and cancellation stop replay. Agent can use the reported refs/diff to repair the
page or resume a selected step range manually.

### v1.49: ask-user

Standard host `command` with `op:"ask-user"`, `args:{message:string,timeout:number}`
(timeout in whole seconds, default 600, 1..3600), `deadlineMs` up to 3600000.
Other commands retain their 600000 ms ceiling. One pending ask per tab is reserved
by the broker before dispatch; concurrent asks fail `failed`/1. During the wait,
other Agent writes fail `takeover`/1. The native host uses ordinary `ui` takeover
and release, and waits for the release's `uiResult` before replying.

Native -> trusted Argo page (never the visited page):
`{type:"assistance",ws,tab,request:{id,ws,message}|null}`. ID is native generated;
message is BrowserRedact.text-filtered and at most 200 characters. Page -> native:
`{type:"browser",op:"assistAnswer",ws,tab,id,completed:boolean,reason?:string}`.
A stale ID or duplicate answer is ignored. The optional reason is redacted and
limited to 200 characters. The request lives with the tab, not its pane.

Success: ordinary `reply`, `ok:true,result:{completed:true,page:{url,title,navigated}}`.
Unable: `ok:false,code:"failed",error:"用户无法完成：<reason>"`.
Timeout/tab disappearance/cancel while waiting map to `client_unavailable`/3;
revocation retains `control_revoked`/3, disconnect `client_unavailable`/3.
Cancellation removes the native bar, retains takeover and records no page input.

`args.point` (optional, a ref normalized by the server: `e12`, `f2e15`) asks the
host to keep an outline on that element of the tab while the task runs. The
outline lives exactly as long as the task: reply, error, `cancel`, revoke, tab
close and disconnect all end it, so the broker needs no separate clear message.
The host reads the box with `__loomAgent.cueOf` (never scrolls) about every
150 ms, so scroll, layout and zoom changes move the outline; a box it cannot
read or place (stale ref, hidden control, remote-process frame) draws nothing
and never fails the ask. The reply carries `pointed:boolean` and, when false,
`pointNote` (redacted, ≤200 chars); a reply to a request with `point` that lacks
`pointed` comes from a client that ignored it, and the broker fills in
`pointed:false`. The assistance event's `request` gains `point:"shown"|"offscreen"|"gone"`
for the Argo page's help bar. `point` is not recorded in history and is refused
in a demo's `command.args`.

### v1.49: Agent history / save as demo

CLI/MCP `history` uses a standard `command`, `op:"history",args:{limit?:integer}`
(1..200, default 200). It is read-only during takeover; the ordinary workspace
and grant checks still apply. Reply: `{entries:[entry,...]}` newest first.
Each entry: `{seq:number,at:ISO8601,op,command,target:{role?,name?,ref,framePath?,
frameURL?,testId?,css?},ok:boolean,error?:string,url,startURL,step?,exportError?}`.
Strings/URLs are filtered by BrowserRedact. Attempted input values are removed
from error text before storage. No script bodies or user page inputs are logged.

A write refused by the broker during takeover never reaches the native runner.
Server -> native: `{type:"historyRejected",epoch,token,ws,tab,op,ref,error}`. Only the
command name/ref and broker-authored failure text are sent, never its values.
The host ignores events outside the exact current epoch/token/workspace. Rejected notifications are asynchronous so a slow host cannot delay the caller’s failure. Native
BrowserHistory uses workspace/tab generation tickets to discard late records.

Native -> trusted Argo page: `{type:"history",ws,tab,entries:[...]}` (same order).
Page -> native:
- `{type:"browser",op:"history",ws,tab}`: refresh that tab's memory book.
- `{type:"browser",op:"historyHighlight",ws,tab,seq}`: locate the stored semantic
  target in the current document, show a native ring; a gone target is reported.
- `{type:"browser",op:"historySave",ws,tab}`: normalize successful entries in
  original order, then the existing `demo` event/delivery path (v1.48). Error:
  `{type:"historyError",ws,message}`. Never silently omit a successful step.

Version 1 demo adds `{action:"command",op,args,target?}` for the explicit set
`hover,scroll,back,forward,reload,eval,dialog,ask-user`. `args` has only that op's
normal keys except ref/snapshot/diff; never saved ref/x/y. Refs are supplied after
fresh target resolution on replay. Eval script is `{{script}}`, dialog prompt
text `{{dialog_text}}`; all variables remain mandatory even for dry-run/ranges.
Drag may use `by:[dx,dy]` instead of `to`; offset is still for a `to` target.
The native book is limited to 200 entries per tab and is never persisted; it is
cleared with console/network grant lifecycle, tab close/workspace transfer,
and when the displayed workspace changes. Pending assistance survives pane and
workspace display changes until answered/cancelled; its history follows the
memory-book lifecycle, independently of its request.

## 15. Component semantics and bounded scroll search (v1.50)

The existing `command`/`reply` envelopes and protocol revision are unchanged.
CLI `find ... --scroll [--scroll-steps N]` / MCP `browser_find` add exactly
`scroll?:boolean, scrollSteps?:integer` to `find.args`. `scrollSteps` is 1..200
and requires `scroll:true`; the omitted budget is 80. Example:

```json
{"op":"find","tab":"t3","args":{"role":"button","name":"编辑 500","exact":true,"root":"e8","scroll":true,"scrollSteps":120}}
```

The host first runs the existing query in each selected document. If no visible,
unclipped match exists, it considers at most 8 vertical scrollports per document
(including overflow:hidden when scrollHeight exceeds clientHeight). It scans
from zero, advances 80% of the viewport height, yields two rendering frames,
and queries again. The step budget is shared across documents. Every scroll
is a separate gated content-world call: user takeover/revoke/cancellation stops
further effects, including while an earlier await was in flight. Plain find
stays readable during takeover; `find.args.scroll == true` is mutating for
broker/native authorization. Search scrolls do not become demonstration steps.

A successful reply retains `matches,total,selector,frameErrors?` and adds:

```json
{"matches":[{"ref":"f2e14","role":"button","name":"编辑 500","line":"- button \"编辑 500\" [ref=f2e14]"}],"total":1,"selector":"internal:role=button[name=\"编辑 500\"s]","search":{"steps":74,"limited":false,"containers":[{"ref":"f2e7","frame":"f2","label":"- grid 客户记录","from":0,"to":11840,"end":15400}]}}
```

`containers` lists only searched ports; `from/to/end` are CSS scrollTop units.
`frame` is empty for the main document, otherwise the existing `fN` name.
`limited:true` means the step/candidate cap prevented a complete sweep, not
that the target is absent. An empty search remains a normal find reply (CLI 0).
The host leaves the final scroll position. A found target can end the sweep early.

Write replies may add `notices:[{role:string,text:string,frame?:string}]`.
`role` is the live region's explicit role (alert/status/log etc.), `live` for
aria-live without a role, or `text` for newly added visible text without ARIA.
No success/failure classification is inferred from plain text. Notices have at
most 20 entries per action and 300 UTF-16 code units per text before native
BrowserRedact filtering. The text output joins consecutive `text` notices of
one frame into one line (`页面新增文本：a | b | c`); other roles stay one line
each; the JSON is unchanged. Example:

```json
{"page":{"url":"https://example.test/customers","title":"客户","navigated":false},"notices":[{"role":"alert","text":"保存失败：余额不足","frame":"f2"},{"role":"text","text":"客户保存成功"}]}
```

Observers live only in Argo's isolated world, are ticketed per overlapping
command/document, and are disconnected on completion/error/cancel. Cancellation
cleanup only disconnects Argo-owned observers and discards their memory; it does
not read the page and may run after a grant ends. No input/textarea/select or
contenteditable values are captured. ask-user never starts observation. A blocking
native JS dialog is returned immediately; observer cleanup can finish once the
page resumes. Navigation destroys the old document's observer. No new persistent
log or pane message is introduced.

Snapshots additionally expose empty editing hosts as
`- generic [ref=eN] [contenteditable]` (or annotate an already represented host).
The marker is retained by interactive snapshots and uses the existing ref scope;
no role/name is fabricated. Find lines for progressbar/meter/slider/spinbutton append declared ARIA values
as `[value="25"] [min="0"] [max="100"] [valueText="..."]` when present;
indeterminate values are never invented. Structured `role/name/ref` stay unchanged.
Native label activation and CSS clipping corrections use the existing action
command/reply fields without new wire keys. IntersectionObserver is rooted in
the target document; native frame maps handle parent clipping/transform once.

### Same-document pointer target relocation (v1.50, round 4)

No command arguments change. `click`/`hover` replies may include:

```json
{"x":118,"y":421,"relocated":{"from":"f2e12","to":"f2e19","role":"button","name":"展开","locator":"internal:role=button[name=\"展开\"s]"}}
```

Only a detached, previously issued ref with a recorded exact semantic identity
can be recovered. The content world resolves its original semantic scope, in
its original document; every scope and target must match exactly one element.
Snapshot descendants retain their nearest represented named semantic ancestor
inside the requested root (for example, the treeitem around an expand button).
Explicit find roots are retained. This prevents identical descendant names in
sibling branches from being searched across the whole tree.
The target lookup must have a concrete local scope: an explicitly supplied
find/snapshot root or a represented named semantic ancestor. An unnamed testid
ancestor is not an implicit semantic scope. Document/body/html are prohibited
target scopes. Scope identity must resolve uniquely, including a still-connected
named anchor. Resolving an anchor may search its document; target lookup never
falls back to the document.
An original testid, exact role/name, or exact text query is retained, never CSS
or coordinates. Scope refs may themselves be resolved by their original query.
A new document/removed frame, missing target, renamed target or ambiguity fails
with a fresh-snapshot hint. Ordinary ref access and all other operations stay
strict. The shell permits one recovery for the entire pointer command, keeps
the resolved ref during actionability retries, and rechecks its normal gate.
The recovered target's pre-action history step is captured in the same content
world call and retained natively for history/demo export; it is not an extra
public reply field. Refs are never silently rebound for subsequent commands.

The content-world-only `commitWrite(args, ctx)` records consumed ref identities
immediately before automation dispatches input. `args` contains `ref` plus optional
`from` (the pre-relocation alias), or `focused:true`, or `x/y`; `ctx` is the existing
`key/prefix/remote` frame context. It reads no input values and returns only `{ref}`.
All ref-based writes, focused keyboard/text input and coordinate pointer input
use this commit path. Hover counts as a write, consistent with takeover/history.
Both original and resolved refs stay consumed until their ref/document is gone;
partial/failed dispatch does not reset them. A consumed detached ref (including
an anchor) cannot be recovered, while connected refs remain operable. Actionability
and other read-only checks alone do not consume refs. No public command arguments
or additional host wire messages are introduced.

### Document-wide role+name recovery (efficiency round, 2026-11-10)

Relaxes the "target lookup never falls back to the document" rule above for one
case, still for `click`/`hover` only. When the scoped lookup finds nothing, the
content world falls back to the whole document iff the ref (a) recorded an exact
role+name, (b) has no named semantic scope (`locator.root` is empty), (c) had
`named.single` set when issued — a role query over the whole document that
matched one control (`find`), a whole-document snapshot where the role+name
occurs once, or a dialog field/button/error row whose role+name was unique at
that moment — (d) never took a committed write, (e) is still in its original
document, and (f) the role+name now matches exactly one connected element that
has not been used. Otherwise nothing is retargeted and nothing is clicked; the
error lists the live same-name/similar controls and a local snapshot, each with
a usable ref. The reply carries `relocated.via:"role+name"`.

### Background hover

For a `hover` by ref, a parked web view or a hidden target document can drop
native mouse moves. After the usual actionability checks and write commit,
the shell dispatches DOM pointer and mouse events at the hit target in that
frame (`method: "dom-synthetic"`). These events are untrusted and cannot
activate CSS `:hover`. The reply identifies the method. Visible foreground
refs and coordinate commands use `method: "native"`. The two paths are
exclusive, even on error, since hovering can trigger requests.

## Browser activity audit

`ready.hostID` identifies the Argo host whose browser this connection serves
(the Mac host session UUID, lowercase). It is bound once per server-generated
epoch. It is never taken from Agent command arguments.

After successfully applying each catalog, the Mac sends:

```json
{"type":"catalogApplied","epoch":"e_7f3c2a...","hostID":"11111111-1111-4111-8111-111111111111","revision":42}
```

The receipt contains no event content. It confirms server-owned, user-session
page grant/revoke and same-URL reuse transitions queued for that revision.
Only the current ready connection, epoch and bound hostID may acknowledge them.
Replacement drops its pending queue; duplicate receipts add no events.

Other facts come from existing checked grant/revoke, adopted-page, takeover,
download frames and command results (open and navigation, including operations
whose result reports `page.navigated`). Run/workspace/tab association is resolved
from the server catalog and the pending caller, not an event supplied by an Agent.
No HTTP/control audit writer is exposed. Read through `GET /api/activity?type=browser`.

The independent `browser-audit` v1 statefile (`browser/audit.json`) retains at most
2,000 events; the per-connection catalog queue has the same bound. It stores
only action, association IDs, server time and the origin. Userinfo, URL path,
query, fragment, titles, DOM, cookies, form values, page text and download names
are excluded. A write failure is reported by timeline reads. Older releases do
not know this file and leave it untouched when writing tabs.json.

Collection starts with an identified current Mac connection. There is no backfill
for earlier history, disconnected operations or unacknowledged catalogs. Native
user address-bar navigation and individual redirect hops are not collected.
Downloads are associated with the tab's owning session; a specific initiating
run on a shared, user-owned granted page is not available in the download frame.
