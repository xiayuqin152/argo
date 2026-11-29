# Visible browser on the Mac


```sh
argo-cli browser tabs
argo-cli browser open https://example.com
argo-cli browser open https://example.com/other --new
argo-cli browser open https://example.com/slow --timeout 45000
argo-cli open-url --url https://example.com --workspace WORKSPACE_ID --json
argo-cli browser --tab t1 snapshot --interactive
argo-cli browser --tab t1 click @e12
argo-cli browser --tab t1 fill @e15 'text'
argo-cli browser --tab t1 snapshot --diff
```

`browser` prints compact text by default: read it as it is and do not add
`--json`. The same result as text uses about 26% fewer tokens than JSON
(replay 205737→151913; `find`, `tabs`, `network` JSON is more than twice the
text; a `snapshot` has its newlines and quotes escaped twice once the harness
wraps the output). `--json` is for a script that parses the result.

Each session owns one browser tab; your session is the Agent CLI you run in, so
every command you run and its MCP server share it, and a page one command opened
can be used by the next. `open` reuses its current page by default;
add `--new` only when you need a second page next to it, e.g. to compare two
pages side by side (MCP: `new=true`). You may have at most 3 pages of your own
(Settings › 浏览器 changes it): at the limit `--new` opens nothing and moves the
page you used longest ago instead, and says so (`reused: true`,
`reason: "tab_limit"`); close pages you no longer need first. A page the user is
operating (`takeover`) or that waits for the user is never moved, and neither
are the user's or another Agent's pages.
`open`, `goto`, `back`, `forward` and `reload` accept `--timeout <ms>` (MCP:
`timeout`): default 15000, integer range 1..585000 milliseconds. The command
reserves another 15 seconds for page feedback and transport within the existing
600000 ms overall ceiling. `open` still waits for loading to finish; a new page
that times out is closed. An already open identical URL still only comes to the
front. Actionability and `wait` keep their own timeout rules.
For a single explicit navigation timeout, CLI/MCP transport also allows the
grant wait and five seconds for the reply; an earlier caller deadline still
wins. `batch` retains its existing ten-minute total limit, including grant
waiting and every step. Run long navigations as separate commands.
`tabs` lists only the pages in that browser tab, plus pages the user handed to
you by quoting or picking from them (marked `granted`); other sessions' pages
and pages the user did not hand over are neither listed nor operable, so use
`open` instead of `--tab` on an id you did not open yourself.
Pages render in the connected Argo Mac app, and
Agent activity opens the browser beside its terminal on the right by default.
Use the browser's snapshot/ref and wait commands to inspect and act. Login or
human confirmation uses `browser ask-user`; when the user has to operate a
control on the page themselves (change a setting, pick an option, grant access),
point at it with `ask-user "<what to do>" --point @e12` (the ref from `snapshot`
or `find`) instead of describing where it is: that tab keeps an outline on the
control while the request waits, follows it as the page scrolls, and clears it
when the request ends. Bring the control into view first (`scroll`, `find
--scroll`): nothing is drawn while it is off screen. The user still does the
clicking and typing; if the result says the control could not be outlined
(`没能在页面上描出`), the user only saw your words. If Argo reports disconnected or
permission denied, report that exact state and wait for the required user
action. Keep the same Argo connection and tab; do not create a development-host
browser as an automatic recovery. `browser --help` documents uploads, downloads,
screenshots, PDF, iframe refs, find, dialogs, network and console inspection.

## Fewer commands, fewer tokens

- **Verify the entry first.** Before opening an internal platform, check the
  address is the official entry (the one the user named or the platform's own
  docs); an unfamiliar look-alike is not a reason to log in there.
- **Open once, then reuse.** `open` of an address your browser tab already shows
  (ignoring `#fragment`) brings that page forward (`reused`) instead of loading
  or opening it again; `use <tN>` also brings a page to the front. Reuse only
  finds your own pages and pages the user handed to you (`granted`); another
  Agent's or the user's page at that address is not touched, a new page opens.
  A page opened for you by `ui url` / `open-url` is yours, in your own browser
  tab: you can `use`, `--tab`, `snapshot` and `close` it, and it is cleaned up
  with your terminal.
- **Show a link in the page you are on.** `argo ui url <link>` (also what
  `$BROWSER` calls) opens the address in your current page when you already
  have one, and says so (`reused: true`, `reason: "current_page"`); it opens a
  new tab only for your first page or with `--new` (same limit as `open --new`).
  When the user's link settings send links to the system browser, nothing in
  Argo moves. Do not call it again for each address of one task.
- **A page the user handed to you follows its tab.** A page you got by
  `granted` (the user quoted it or picked an element from it) stays yours across
  same-site and cross-site navigation, including SSO redirects, user navigation
  and your own `goto`; keep using the same tab and its existing Argo login state
  and cookies instead of asking the user to hand it over again. The user can
  revoke it from the page pane's 「已交给 …」 bar, and closing the tab removes the
  grant. User takeover still blocks writes while it is active.
- **硬刷新。** `argo browser reload --hard` 忽略缓存刷新当前页面，Mac 会向源站重新验证资源（`WKWebView.reloadFromOrigin()`，允许条件请求）。页面内未保存的状态会重置，Cookie 和站点存储保留；成功后时间线显示「硬刷新（忽略缓存）」。可照常加 `--snapshot` 或 `--diff`。右键或长按刷新按钮可选刷新方式；浏览器窗格内网页键盘和 Mac 原生视图的 ⇧⌘R 按键都硬刷新、⌘R 普通刷新，其他区域的 ⇧⌘R 仍用于审阅 Agent 改动；菜单/命令面板的「审阅 Agent 改动」始终只审阅，显式硬刷新菜单始终硬刷新。正式非 Mac 浏览器宿主当前未接入硬刷新。独立 Chromium 原型用 CDP `ignoreCache` 验证，真实 Mac 用 `reloadFromOrigin`，缓存语义需在私有 Mac 实例验收。
- **Read the navigation result.** `open`/`goto`/`back`/`forward`/`reload` end
  with `navigation.state` = `loaded`, `timeout` or `failed`. Only `loaded`
  means the page arrived. `timeout` (no answer within the wait, tab still the
  old page) and `failed` (stuck on `about:blank`, HTTP 4xx/5xx, redirected to a
  sign-in page) carry the reason and the final URL; do not keep acting on the
  old page. A sign-in redirect means the login expired: `ask-user --until-url`.
- **Snapshot once, then scope.** Take the full snapshot once; afterwards use
  `snapshot -i` (actionable elements), `snapshot --root @ref` (one region) or
  `--diff` (only what changed since the last snapshot). A write with `--diff`
  or `--snapshot` returns the page state in the same command. Refs stay with
  their elements, so the lines you already read are still good: when a snapshot
  taken again has half or more of its lines unchanged it ends with
  `与上次快照相同的行占 N%`; take `--diff` next time instead of the whole list.
  When most of the page was replaced (another route) a diff would be longer
  than reading it again, so `--diff` re-reads instead, headed
  `变化太多，返回完整快照`: interactive elements only if your last snapshot was
  `-i`, the whole page otherwise.
- **Use what a write returns.** `click`/`fill`/`select` already report the
  effect: controls whose value or state changed (`select` shows what the page
  really selected), dialogs that opened with their fields and buttons as refs,
  dropdown options as refs, validation errors with the field ref and the page's
  message, console errors and failed requests during the action. Continue from
  those refs; a follow-up `snapshot` or `find` is only needed when the reply
  lacks what you need. Password-like values are never echoed. The page's title
  and URL are given once: a reply whose page is what the previous reply on that
  tab already said reads `页面同上`, and a navigation, a change or a page still
  loading says it in full. Plain text the action made appear (no ARIA role)
  is one line, items separated by ` | `.
- **Stale refs.** When a page re-renders, an old ref may disappear. A control
  with no scope and no twin is found again by role+name for `click`/`hover`
  ("已按 role/name 重新定位 @old → @new"). With twins, after a committed write,
  after a rename, or for `fill`/`select`, Argo does not retarget and does not
  click: the error lists the live same-name controls with refs. Pick one on
  purpose (a second submit is your decision) or re-snapshot the region.
- **Batch with `--bail`.** `batch` runs every step even after a failure. Steps
  that depend on each other (fill, fill, click submit) need `batch --bail`: it
  stops at the first failure and reports how many steps did not run.
- **Recover from a visibility failure.** The error keeps the failed `--tab` in
  its snapshot command. For an overlay, inspect the current viewport and handle
  the visible page state; for an offscreen target, inspect its scroll container
  and use `scroll` with the same tab, then `find`/`snapshot` again for a fresh ref.
  Retry the original action after inspecting it. No click or popup dismissal
  is performed by the recovery hint.
- **Network trouble.** `network --failed` ends with a summary: HTTP 5xx,
  401/403 (login expired or no permission), a redirect that ended on a sign-in
  page, XHR timeouts, and network errors. WebKit reports every transport
  failure of a page request alike, so DNS/TLS/connect timeouts are told apart
  only by duration (labelled as a guess); the exact reason of a failed *page*
  load is in the `open`/`goto` error.

