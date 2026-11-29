# 浏览器窗格（Mac 本地引擎）

页面在 Mac Argo 客户端的 WKWebView 本地执行；server 只保存权威 tab 目录、active/current 和当前连接的 Agent 控制租约。首次打开、重连或普通 Web 都必须显示 server 目录，不能用本地 UserDefaults 覆盖或生成空目录。普通 Web 只显示目录/宿主状态和「在新标签页打开」，不嵌任意站点 iframe、不显示像素或伪造授权。

- `browser-client.js`：窗口事件连接（`events.js`，`/api/events`）上的 `browser` 订阅；订阅的第一条消息就是该工作区的完整 tab 目录（不再有 HTTP 预检），之后每次变化再推。传输由窗口连接负责（同源 cookie 鉴权，三次自动失败后停止，手动恢复重新计数）；这一路被 Argo 以瞬时原因结束时按同样的 3 次预算重新订阅，scope/revoked/协议错误停止，用户重试才恢复。切换工作区只是对同一条连接重新订阅，切回来第一条消息就是最新目录。事件只接受同 workspace 的 `tabs`/`host`/activity/takeover/download/notice。
- `browser.js`：原生 Mac 壳内显示目录、active/order、地址/导航工具栏、Agent grant 状态和 Safari 检查入口；页面区域是 native placeholder，通过 `browserFrame {pane,ws,tab,rect,visible}` 交给 Mac 覆盖 WKWebView。普通 Web 没有 native bridge，只显示 metadata 和 external open。
- 授权：`browserControl {action:"grant|revoke|status",ws}` 只请求 Mac 原生确认；Web 不能通过 HTTP/POST 授权。等待 `host` 事件确认后才显示“已允许”。默认无授权；D66 修订起用户允许一次后对所有主机、所有工作区持久有效，重连自动恢复，「停止 Agent」一次撤销全部（见 `docs/api.md`）。
- 检查：`browserInspect {ws,tab}`：WebKit 提供开发者扩展时打开应用内 Web Inspector（右键也有「检查元素」，B-06），否则打开 Safari；本页面不创建 DevTools iframe，也不透传 CDP。
- 用户操作：`browser {op:"open|close|navigate|back|forward|reload|stop|activate|reorder|openExternal|releaseTakeover",...}` 由原生用户路径执行，无需 Agent grant；`releaseTakeover` 交还被用户接管的标签。URL `%` 转义不再二次解码。
- 可见性：`visible:false` 只在 pane 隐藏/换 workspace/无 tab/文档隐藏/真实 overlay 覆盖/零几何时发送；旁边终端或地址栏获得普通焦点不隐藏页面。`browserFrame` 的 `tab:null` 明确清除 native page；Mac 壳也按真实窗口/pane 遮挡隐藏，但不按 first responder 一律隐藏。
- 所有 HTTP/WS 事件带精确 `ws`；`closedAck`/`adoptError`(requestId+provisional+epoch)/`rollback`/`uiResult` 失败按 canonical wire 处理；空 catalog 是 `tabs:[]`。
- 截图/PDF 返回 bytes；`copy=true` 仍走既有 Mac clipboard grant/audit。Agent 用 `upload` 选择开发机上的文件、用 `dialog` 回答它引起的对话框；Agent 引起的下载传到开发机（BG5-01：用户自己点出来的对话框和下载永远归用户）。用户下载默认存到「下载」文件夹，下载条可以「发给 Agent」「上传到开发机」；文件选择框可以「从开发机选择…」（B-07/B-08/B-12）。Web 不能读取任意 Mac 路径/Cookie。
- `mock-browser.mjs`/`e2e-browser-server.mjs` 是目录/租约/原生 bridge fixture，不是物理 Mac、真实 WK 引擎或 Safari Inspector 验收。精确 wire 见 `internal/browser/PROTOCOL.md`。

## 终端链接动作

裸 http(s) URL 与 xterm OSC 8 链接共用一个动作模块。OSC 8 使用隐藏的 URI 目标，不读取可见标签；只接受 http/https，
拒绝 `javascript:`、`data:`、`file:`、`command:` 等，并原样保留查询、片段和 `%` 转义。

- 普通主键点击只打开紧凑菜单：截断的可读目标（完整 URL 在 `title`）、复制链接、Argo 浏览器、系统浏览器（原生壳）。
- Mac：Cmd+点击第一项，Shift+Cmd+点击第二项；其他平台 Ctrl / Shift+Ctrl。`browserLinkSwap` 对调两项顺序和提示。
- 菜单「系统浏览器」不受对调影响，直接调用原生 `openExternal`（WK 主框架可信桥接到默认系统浏览器）；普通 Web
  只有「在新标签页打开」一项，用 `window.open` 新标签打开，不嵌入任意站点。
- Escape/菜单动作关闭后回到原终端；点击外部、窗口失焦、切换 pane 或打开新菜单时保留用户的新焦点；复制写入原始字符且不打开任何页面；拖动选择、仅 Shift、Alt/TUI、
  非主键点击不触发链接动作。终端路径/相对文件链接保持原有的 VS Code/图片预览行为。

### 已知局限：普通 Web 下的开发机环回链接（N5）

不在 Mac 壳里（普通浏览器）打开页面时，页面没有隧道可用。焦点在一台开发机上时，终端里/页面里的 `http://localhost:<port>` 链接由浏览器自己打开，会到达**用户本机**的同号端口，而不是开发机。这是 A 包就有的行为，本轮只登记为已知局限，不改变纯 Web 的系统打开路径；需要开发机端口时请用 Mac 客户端（Argo 浏览器，或经隧道的系统浏览器）。端口弹层对开发机在纯 Web 下已不提供「Argo」入口，与此一致。

## 第三方 Cookie（U142）

WKWebView 对 Argo 默认开启 ITP（Intelligent Tracking Prevention），没有 Storage Access 授权的跨站 Cookie 一律被 WebKit 拒绝；Chrome 和 Orca（Chromium）默认允许。依赖「跨站写 Cookie 再读回」的站点（例如云控制台对 `check-3pcookie.byteintl.net` 做带凭据的 `fetch`）因此提示「第三方 Cookie 被阻止」。Storage Access API 只对子框架有效，顶层请求用不上，所以不是这条路。

- 默认允许（和 Chrome 一致）。设置 › 浏览器 › 「允许第三方 Cookie」可以改回 Safari 式阻止；每台宿主（本机和每台开发机）一份、各一行，存在 UserDefaults `loom.browser.thirdPartyCookies.<hostID 小写>`，只作用于该开发机的浏览器数据存储（`WKWebsiteDataStore(forIdentifier: hostID)`，弹出的窗口沿用同一个配置）。Argo 主页面和编辑器用默认数据存储，不受影响。切换后已打开的网页需要刷新才生效。
- 机制：私有 SPI `-[WKWebsiteDataStore _setResourceLoadStatisticsEnabled:]`（macOS 10.12+；已对照 WebKit 源码 `WebKit-7619.1.24`、`WebKit-7619.2.8`、`WebKit-7621.2.5.14.9` 和 main，实现都只是转给 `WebsiteDataStore::setTrackingPreventionEnabled`，没有调用方限制）。允许 = 这个存储的 ITP 关闭，阻止 = ITP 打开（WebKit 自己的默认）。`BrowserTabsController.init` 在任何网页创建之前应用，所以第一次导航就按策略走。
- 为什么是私有 SPI：公开 API 和 Info.plist 都放不开（`NSCrossWebsiteTrackingUsageDescription` 只把决定权交给 TCC，`WKAppBoundDomains` 在 macOS 上没有这个机制）。不要换成 `WKWebViewConfiguration._shouldRelaxThirdPartyCookieBlocking`：WebKit 对非 Safari 的调用方直接抛 `NSObjectNotAvailableException`，Swift 抓不住，会崩溃。
- 调用方式：`BrowserCookieSwitch.swift` 先 `responds(to:)` 检查两个 selector 都存在，再用 `method(for:)` 取 IMP 调用；不用 KVC（KVC 找不到 `_setResourceLoadStatisticsEnabled:` 对应的 setter，会抛 `NSUnknownKeyException`）。调用之后读回 `_resourceLoadStatisticsEnabled` 确认存储真的接受了。
- 降级：selector 不存在 → `unsupported`；存在但读回不符 → `failed`。两种都不崩（`unsupported` 时不碰存储），Argo 浏览器保持 Safari 式阻止；设置里的开关显示为关并禁用，写明原因，每次启动最多弹一次说明（`BrowserCookies.degradedNotice`），并写 NSLog。用户保存的选择不变，系统升级后自动恢复。
- 代价：关闭 ITP 同时去掉这个存储里 ITP 的其他保护（按 WebKit 源码：脚本写入 Cookie 的时长上限、链接装饰上限、`document.referrer` 的跨站截断等），和 Chrome 一致；想要这些保护的用户把开关关掉即可。不用于 App Store 分发（私有 selector）；只走 Developer ID 或 ad-hoc 签名，不受影响。
- 页面与壳的消息：一个窗口显示所有宿主，每台宿主的浏览器各有自己的数据存储和策略，所以消息都带宿主 id。页面 → 壳 `{type:"browserCookies", hostID, allowThirdParty:boolean}`（只接受主框架、本窗口的 Argo 页面；壳按 `hostID` 交给那台宿主的浏览器，缺失或不认识的 `hostID` 丢弃，不会落到本机；其他字段或类型一律忽略）；壳 → 页面 `loom:native` 的 `{type:"browserCookies", hostID, allowThirdParty, status:"applied|unsupported|failed"}`，同时写入 `window.loomNative.browserCookies[hostID]`。每次页面加载完成、每次请求之后、以及一台宿主在页面加载后才加入窗口时都会推送；设置 › 浏览器 里每台有状态的宿主一行（多台时标出宿主名），只显示壳报告的状态，点击只发请求（带这一行的宿主），不在本地乐观地改开关。没有这个状态（普通 Web、旧壳）就不显示这一行。

## 网页缩放（U148）

浏览器窗格和 Agent 终端并排时只有 800 px 左右宽，桌面版网页（云控制台之类，最小宽度 1200–1300 px）右半边会被切掉。原生标签按窗格宽度自动缩放页面，用户可以接管。

- **自适应**（默认，每个标签）：页面在 100% 放得下就保持 100%，绝不自动放大；放不下时一次只缩一级（先 90%，量到溢出确实减少后再继续 80 / 75 / 67%）。**下限 67%**，再小文字就看不清；67% 还放不下就保持 67% 并允许横向滚动。溢出 ≤ max(1 px, 视口 2%) 时不试缩（`100vw` 加传统滚动条就是这种情况）；缩一级后溢出没有明显减少（离屏抽屉、负 margin）时退回原级别，并记住这个文档缩放无用，直到导航、加载完成或窗格宽度变化。
- **什么时候判断**：主框架加载完成时一次、第一次排版稳定后（0.4 s）再一次；页面内路由变化；窗格宽度变化（停止拖动 0.3 s 后）；每次换级别之后在新宽度下再量一次。量的是 `scrollingElement.scrollWidth`（内容要的宽度）和 `documentElement.clientWidth`（视口宽度），都是当前缩放下的 CSS 像素。
- **不振荡**：窗格变宽时一次只往上试一级，而且要放得下并留 3% 余量（上次溢出时量到的页面宽度 × 1.03）；往下不要余量（页面已经被切掉）。响应式页面在缩放后重排得到的新宽度会覆盖旧的记录。新文档从 100%（或该站点记住的级别）开始。逻辑在 `LoomKit/BrowserZoom.swift`（`BrowserFit`、`BrowserTabZoom`），Linux 上有单元测试。
- **手动优先**：浏览器窗格有焦点时 ⌘= / ⌘- / ⌘0（View 菜单，命令 `browserZoomIn` / `browserZoomOut` / `browserZoomReset`；别处不处理）。⌘= ⌘- 按 Chrome 的级别表（25%–500%）步进，从当前显示的级别起算；⌘0 回到自适应。手动级别**按站点（主机名）记住**，该站点关闭自适应，同站点的其他标签跟着变；存在 UserDefaults `loom.browser.zoom.<hostID 小写>`（每台开发机一份，最多 256 个站点，损坏的值当作没有）。
- **工具栏药丸**：缩放不是「自适应的 100%」时地址栏右边显示药丸（`67%`，手动的级别颜色更深；手动 100% 也显示，是回到自适应的入口）。点开：自适应、100%、放大、缩小（带快捷键）。页面 → 壳 `{type:"browser", hostID, op:"zoom", tab, action:"in|out|adaptive|actual", ws}`；壳 → 页面 `loom.browser` 的 `{type:"zoom", hostID, ws, tab, level, mode:"adaptive|manual"}`（级别变化时和页面加载完成时发送）。一个窗口显示所有宿主，标签 id 在不同宿主上会重复，所以缩放记录按宿主分开保存，页面只接受当前显示的宿主发来的事件（壳发出的 `loom.browser` 事件都带 `hostID`，不带的一律丢弃）。
- **Agent 不受影响**：Agent 的快照、点击、输入、截图、元素选取的坐标本来就按 `pageZoom × magnification` 换算，截图尺寸只由区域和 `--dpr` 决定，与缩放无关。Agent 命令不写缩放设置；会把页面位置换算成原生坐标的命令（`click`、`hover`、`fill`、`select`、`press @eN`、`snapshot --viewport`、`screenshot`、`pdf`、`drag`、`upload` 等）执行期间该标签的自适应判断被挂起，命令结束后补量一次。不读原生几何的命令不挂起：`ask-user`、`wait`、`console`、`network`、`history`、导航类（`goto`/`back`/`forward`/`reload`/`stop`）、`close`、`dialog`、`text`、`eval`、`type`、`find`、`locate`、不带 ref 的 `press`、以及 `scroll`（含 ref，滚动在页面内完成）；完整清单在 `BrowserZoomHoldPolicy`。用户在命令期间的 ⌘= / ⌘- / ⌘0 按用户按下的顺序排队，命令结束（以及它触发的、仍在同一站点的导航）之后再生效；如果命令把页面带到了另一个站点，这些按键会被丢弃，不会写进新站点的缩放记录。被挂起的标签也不跟随同站点其他标签的缩放变化。
- **触控板**：保留捏合与智能缩放（`allowsMagnification`）。有 magnification 时该标签暂停自适应（页面是用户在看）；导航提交时把 magnification 复位到 1，与 A 包原来的 restoreActualSize 一致。性能诊断（`browserViews`）报每个标签的 `pageZoom`、`magnification`、`mode` 和 `fitMin`（页面需要的宽度）；magnification 不为 1 时标为“用户触控板捏合/智能缩放，自适应暂停”，自适应产生不了的 `pageZoom` 单独点名。
- 与 Agent 终端并排自动打开的浏览器窗格占 60%（终端 40%）：Agent 在浏览器上工作时自动打开、「打开 Agent 的标签」、在 Agent 终端里点链接用 Argo 打开。用户自己拆出或拖出的分栏保持 50 : 50 和用户的比例。
- 并排显示可以取消（窗格布局菜单、标签右键菜单、命令「取消拆分」）：浏览器从终端标签的真实拆分树移到紧挨着的独立顶层标签，分组与 Agent 会话的绑定不变；之后的 activity、catalog 更新和 reload 都保留这个布局，Agent 之后的 open 仍落在同一个分组里，不会自动塞回终端旁。想放回去：右键这个浏览器标签 →「拆分到当前标签右侧」（当前标签是终端标签），或把它拖到终端窗格旁。
- 浏览器窗格头没有「拆分」「关闭」按钮：拆分、关闭窗格是顶部窗格布局菜单、标签菜单和 ⌘D / ⌘W 的事；窗格头里只剩网页标签和 ＋。

## 键盘在原生视图和 Argo 页面之间（U148 跟进）

原生标签视图和 Argo 页面在同一个窗口里，只有一个 first responder。视图握着键盘却从屏幕上消失（关窗格、切标签、被弹层盖住）时，first responder 可能还停在看不见的 WKWebView 上，之后打字去了没人看得见的页面，直到用户点一下页面。

- 壳（`BrowserTabsController.yieldKeyboard`）在视图被收起（`layout()` 里不再显示）或关闭（`drop`）时，如果 first responder 是这个视图或它里面的东西，就把 first responder 交给 Argo 页面，并推送 `{type:"focusReturn", tab}`。页面在 DOM 焦点没有地方可去（body、已经不在 DOM 的元素、被隐藏的元素、浏览器视图的占位元素 `.bw-view`）时，把焦点放到当前窗格（`focusCurrent()`，例如刚拆出来的终端）；焦点在地址栏、终端、面板输入框这类能收键盘的地方就不动。
- 弹层盖住视图时（视图停放并换成快照），只有占着页面焦点的弹层（菜单的第一项、命令面板的输入框）才把键盘从视图手里拿走；toast 不拿，用户可以继续往页面里打字。页面在 `browserOverlay` 里带上 `hostID`、`focus`（焦点在弹层里吗）和 `view`（焦点在哪个标签视图的占位元素上）。壳把这条消息交给每台宿主的浏览器：`focus` 对整个页面生效，`view` 只对消息里 `hostID` 那台宿主生效，别的宿主即使有同名标签（`t1`）也不会把键盘拿回去。弹层消失的那一条消息里 `view` 指向这个视图、且壳之前为这个弹层拿走过它的键盘时，壳把键盘还给视图（菜单和面板关闭时是同步恢复焦点的，所以消息里的 `view` 是准确的）。
- 逻辑的纯部分在 `LoomKit/BrowserKeyboard.swift`（`BrowserOverlayFocus`），Linux 上有单元测试；页面一侧用壳替身测（`e2e-browser-focus.mjs`）。`makeFirstResponder` 本身只能在 Mac 上验证，见真机清单。
## Session 与浏览器 group

自动空窗格回收还要求当前文档、当前连续浏览器连接中创建的内存所有权证据。持久化的 `autoBrowser` 仅记录来源，不证明用户从未接管：断线、协议停止、切换工作区或重新加载后，既有窗格一律保守保留，即使恢复时目录已空、当前 `takeover=false`。恢复连接后新建的自动窗格仍可在持续在线且未被接手时随最后一页回收；不补删既有保留窗格。

每个托管 run 绑定一个浏览器 group；手动启动的 Agent 与 argo-cli 按调用终端绑定，缺少终端环境变量时由 control gate 按进程祖先恢复。外部 CLI 按操作系统会话绑定。一个 group 是同一浏览器窗格里的内部页面标签集合，默认与所属终端共处一个顶层「×2」标签，不是额外的工作区顶层标签。`open` 默认导航该 group 当前的页面；CLI `--new` / MCP `new=true`（或 `newTab=true`）才在其中增加页面标签，而且每个 Agent 自己最多开 3 个页面标签（设置 › 浏览器「每个 Agent 最多开几个标签」可调，1–20）：到上限时 `--new` 不再新开，改在它最久没用、且用户没接管的标签里打开，结果带 `reused:true, reason:"tab_limit"`；用户接管的、等待用户的、用户交办的和别的会话的页面既不计数也不会被动用。Agent 的 `argo ui url` 也一样：自己已有页面时默认在当前页打开（`reason:"current_page"`），只有第一个页面或 `--new` 才新开标签。不同 session 与用户手动浏览器各自独立。Agent 的 `tabs` 只列自己绑定的 group 内的页面，以及用户明确交给它的页面（引用此页/选取元素放进它的输入框时，页面记一条 `grantedRuns`，tabs 里标 `granted`）；别的会话或用户没交给它的页面即使知道 id，`--tab`、`use`、`close`、`downloads --tab` 与不带 `--tab` 的当前页命令也会被拒绝（`forbidden`：用 `open` 在自己的 group 里打开）。授权只给收到内容的那个 run，随 tabs.json 持久化，标签关闭时消失；被授权也不能 close 用户的页面。授权跟着标签走，同站点和跨站点导航都保留：用户自己改地址、页面跳转（包括 SSO 往返）或 Agent 自己 `goto` 都不会清空 `grantedRuns`，标签继续复用 Argo 浏览器原有的登录态和 Cookie。用户接管期间仍按接管规则限制 Agent 写操作。用户可以随时在该页面窗格上方的「已交给 …」条上点「撤销」收回（`DELETE /api/browser/grant?ws=&tab=&run=`，不带 run 收回全部）。用户和 Web UI 不受此限制。

服务端 `tabs.json` 的 `groups` 保存绑定、当前页与用户组名，页面的 `group` 指向所属浏览器 group。组名可在工作区 tab 上双击或右键改名，网页 title 不覆盖它。首次 Agent 操作把浏览器作为真实窗格拆到终端右侧，原顶层标签显示「×2」，不新增顶层标签，也不切换标签或抢终端焦点；后续操作复用。没有已登记的所属终端时才在当前上下文新建独立浏览器标签。关闭浏览器组保留旁边的终端，下次显式打开可重建绑定；同一已关闭 group 的重复 activity 不反复重建窗格。关闭终端沿用原清理规则：用户接管的页面转为用户组保留，其余关闭。

自动 activity 创建的窗格保存 host、workspace、group 与 session 所有权。该组最后一页关闭后，客户端只撤掉尚未被用户接手的自动空窗格及其布局状态，不删除持久化 group，不触碰旁边的终端，也不把此次回收记成用户关闭；同一会话以后打开真实页面仍可自动显示。关闭操作、迟到的 activity 或已不存在的页面不再新建空窗格。用户手建或旧版本未记录所有权的容器保留；用户在窗格操作、获得焦点、显式展示、接管网页、命名或独立放置后也保留。录制和浏览器组关闭事务期间不执行自动回收。`browser tabs` 为空仅能证明网页关闭，不能作为客户端外层容器清理回执；旧容器清理由用户确认，不按标题批量删除。

后台自动回收保留前台对话框、搜索和 Chat 输入框的键盘焦点。仅当焦点属于被回收窗格或当前没有焦点 owner 时，才恢复到剩余窗格或空态按钮；回收期间新获得焦点的控件优先。用户显式关闭窗格仍恢复到剩余窗格或空态按钮。

`POST /api/browser/groups?ws=…` 创建用户组；`PATCH /api/browser/groups/{id}?ws=… {name}` 改名（空串恢复自动标题）；`DELETE` 关闭组及其页面。页面导航与 Agent 操作仍走原生宿主和用户授权。
