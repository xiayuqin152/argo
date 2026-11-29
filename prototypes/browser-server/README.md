# Server browser 技术原型

目的：Mac viewer 退出后，Agent 继续操作 server 上原来的网页；重连保留同一 target、profile 和页面内存。画面是 Chromium 的无损 PNG 串流，由 viewer canvas 显示。网页 DOM、网络、Cookie、IDB 和 JavaScript 都在 server Chromium 中。

这是独立样例，全部代码在本目录。没有接入或替换 Loom 的 Mac/Web/VSCode、BrowserHost 或 gateway。

Agent 请求 `{op:"reload",args:{hard:true}}` 使用 CDP `Page.reload({ignoreCache:true})`，
省略 `hard` 或传 `false` 则普通刷新。沿用标签归属与用户接管检查；硬刷新不删除 Cookie、站点存储。
此处仍是独立原型，主产品的普通浏览器窗格未接入该 Chromium 宿主；真实 Mac 走 WKWebView
`reloadFromOrigin`，缓存语义与 CDP `ignoreCache` 不同，需在私有 Mac 实例另行验收。

## 一条命令运行

在仓库根目录，使用已安装的 Node 22 和 Chromium：

```bash
node prototypes/browser-server/run.mjs --state prototypes/browser-server/.runs/demo-review
```

终端打印 alpha、beta 两个私有 viewer URL。浏览器打开对应 URL 即可查看、点击、输入、滚动、缩放和切换 tab。`Ctrl+C` 只关闭此样例启动的 Chromium；`cleanup.json` 记录 PID 和退出状态。再次执行同一命令，用保存的 tab 列表和各自 profile 显式恢复网页；页面会重新加载，JS 运行内存从新页面开始。

默认自动找到本机 Playwright 缓存中的完整 Chromium 1248 或系统 Chromium。其他已安装路径可通过 `LOOM_PROTOTYPE_CHROME=/path/to/chrome` 指定。不调用 agent-browser CLI，不下载浏览器或模型。省略 `--state` 每次创建新的 `.runs/demo-*` 私有测试目录。

所有 HTTP、fixture、CDP 均绑定 `127.0.0.1`，首次随机选端口。demo fixture 的随机端口记录在指定 state 的 `fixture.json`，再次运行时复用它，使已保存的 fixture URL 继续有效；端口占用会直接报错。不要给 `--state` 使用真实用户 profile。

远程查看需要已认证、由用户管理的 loopback 隧道，并使用这里的临时 token。本原型没有监听公网，也没有接入正在运行的 gateway。它不安装、更改出网代理；Chromium 使用 server 的直接网络。

关闭 viewer，保留 server 命令运行。用以下一次性 HTTP 调用模拟 Agent 修改同一测试页面，然后重新打开 viewer URL：

```bash
node --input-type=module <<'JS'
import fs from 'node:fs';
const runtime=JSON.parse(fs.readFileSync('prototypes/browser-server/.runs/demo-review/runtime.json'));
const r=await fetch(runtime.origin+'/w/alpha/agent', {
  method:'POST',
  headers:{Authorization:'Bearer '+runtime.credentials.alpha.agents.first.token,'Content-Type':'application/json'},
  body:JSON.stringify({op:'eval',args:{script:'document.querySelector("#agent").textContent="Agent updated while viewer closed"; ({url:location.href,ticks})'}}),
});
console.log(r.status,await r.json());
JS
```

这里调用的是原型的白名单 handler，没有启动模型或 Agent runtime。viewer 输入会接管当前 tab；仍在查看时先按「交还 Agent」，否则修改请求按协议返回 409。

## 复现实测

```bash
node prototypes/browser-server/verify.mjs
```

本轮 P2 返修仅执行以下真实 SSE 验证，首轮 42 项结果复用原证据：

```bash
node prototypes/browser-server/verify-presence-close.mjs
```

该场景读取 presence heartbeat 后由同 owner Agent 关闭 attached、未接管 tab，检查 SSE EOF/close、实际 interval 销毁、session/owner/tab 清理及关闭后 2100 ms 无新 heartbeat。回执见 [presence-close.json](evidence/presence-close.json)。

该命令自行启动通用 HTML fixture、alpha/beta 两个 server Chromium，以及只渲染 viewer 页面的隔离测试 Chromium。每个 workspace 的 Agent 和 viewer 共用其 server target，测试 viewer 浏览器不另开 fixture 来模拟同步。

结果在 [evidence/measurements.json](evidence/measurements.json)。当前截图：[DPR 2 fixture](evidence/retina-2x.png)、[viewer 页面](evidence/viewer-2x.png)、[断连后重连](evidence/reconnected-viewer.png)。临时日志、PID、私有 token、测试 state 在被 Git 忽略的 `.runs/`；验证结束删除测试 profile，保留日志与退出回执。报告和截图只使用通用测试数据。

## 设计与代码范围

|文件|职责|
|---|---|
|`chromium.mjs`|Node 原生 WebSocket CDP、现有 Chromium 启停、私有 profile、PID 回执|
|`server.mjs`|临时认证、workspace/run/tab 路由、持久 tab 清单、输入白名单、PNG pull/ACK、viewer presence|
|`viewer.html/js/css`|canvas 实像素显示、输入/组合文本转发、隐藏停帧、帧 ACK 和时延采样|
|`fixture.html/mjs`|小字、CJK、表单、storage、timer、直接网络回声的通用测试站|
|`run.mjs`|独立 demo 入口，随机 loopback 服务，退出清理|
|`verify.mjs`|真实 Chromium 集成实验与测量，不依赖生产服务|
|`verify-presence-close.mjs`|单项真实 SSE：Agent close 清理 presence/heartbeat/session/owner|

每个 workspace 是一个持续运行的 Chromium，使用独立持久测试 profile。客户端得到 PNG，Agent 命令发往同一个 target；不复制 Cookie/IDB/JS。tab 的稳定 id、顺序、URL、active、workspace、owner 和 run 当前 tab 保存到 `tabs.json`；重启后创建新的 CDP target 并重新导航。viewer 的 presence 断开只释放接管权和停止取帧。

CSS viewport 和 `deviceScaleFactor` 显式设置，PNG 使用 `Page.captureScreenshot(format=png, fromSurface=true)`。canvas backing size 取真实 PNG 尺寸，CSS size 对应远端 CSS viewport；不把 DPR 1 图像拉大。每个 session 只允许一个未确认帧，viewer 解码并经过两次 `requestAnimationFrame` 后才 ACK，最大请求频率 15 Hz。PNG 编码和绘制耗时决定实际帧率。隐藏时停取帧，presence 和 server 浏览器继续存在。

输入前用 `Page.bringToFront` 激活指定 target；同一 workspace 的输入与截图排队执行，避免原生焦点在并发 Agent/tab 间变化。每个 viewer session 固定 workspace/tab，新 session 替换旧 session；输入后进入接管，按钮或隐藏/断连交还 Agent。每个 Agent 凭据在 server 绑定固定 run 和 owner，不能通过请求覆盖它；原型对所有 Agent tab 操作都要求 owner 匹配，比现有仅限制 close 更严格。

## 认证及生产边界

临时测试 handler 沿用 `internal/auth/auth.go` 的 Bearer、loopback Host、同源 Origin、HttpOnly / SameSite=Strict cookie 模式，cookie 额外按 workspace 限定。`/?t=` 只用于 viewer 入口换取 cookie 并跳转，写接口不接受 query token。viewer 和 Agent 凭据分开；普通 viewer 没有 eval、裸 CDP、Cookie 或 header 导出入口。

Agent 仅实现 `internal/browser/browser.go` 现有白名单的子集：`tabs/use/open/goto/eval/text/screenshot/click/type/press/scroll/close`，并限制每项 args。它是测试 handler，未接入现有 control socket、完整 ref/snapshot/batch、生产鉴权或审计。`eval` 保持现有“页面内脚本执行”能力，仅对 Agent 凭据开放。

CDP 仍是官方 loopback 管理接口，没有单独的认证；只允许本机可信管理员使用 `.runs/<state>/runtime.json` 中的地址。原生 DevTools 的 WebSocket Origin 仅允许 `devtools://devtools`，没有启用通配 Origin。该文件含临时测试凭据，mode 0600；state/profile 目录 mode 0700。真实 gateway 的 TLS 1.3、证书 pinning、设备配对/设备 token、隧道路由和生产权限集成尚未实现，也没有修改现有服务。

始终保留 Chromium sandbox；启动失败就报错，不自动降级。当前 namespace 和 Seccomp-BPF sandbox 实测开启。测试 token、私有 profile 和 loopback CDP 的部署隔离还需要生产设计。

本样例未实现 popup 自动纳管、浏览器崩溃后的自动恢复、完整多窗口/原生文件对话框、clipboard 导出或生产运维。异常退出残留的 `server.lock` 会显式阻止二次打开同一个 state；确认记录的本任务 PID 已退出后，才可移除该测试锁。
