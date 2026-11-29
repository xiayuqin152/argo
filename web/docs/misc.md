# Web misc (api.md v1.10)：页面侧约定

本分支（f-web-misc）在网页里实现 v1.10 的终端协议、Agent 状态、多仓库任务、`argo ui` 事件与连接状态。
这里记录页面依赖、但 api.md 没写死或需要集成者补一行的格式。

## 能力名（`GET /api/health` 的 `capabilities`）

页面由 Argo 内嵌（go:embed），和服务端同一个版本，所以 Argo 一定提供的功能不做能力判断（docs/api.md「能力表收敛」）。
页面只按下面这些会随平台或配置变化的名字开关功能，不比较版本号。列表随 `index.html` 内联（docs/api.md「首屏数据内联」），首屏不等 `/api/health`：

| 名字 | 打开的页面功能 | 后端 |
|-|-|-|
| `editor` | 右侧 VS Code 编辑器窗格、⌘B、编辑器标签、审阅/diff 入口；没有该能力时全部隐藏，文件链接走本机默认应用 | vscode (Linux serve) |
| `ext` / `ext.tracker` | 字节内部适配（web/docs/ext.md） | ext（开关打开时注册） |

## 终端流（`web/js/termflow.js`）

- attach 用 `?flow=1`，重连时再带 `&since=<下一个字节的流偏移>`。偏移从 snapshot 的 `offset` 开始，
  按收到的二进制字节累加；snapshot 里 `prefix > 0` 时，紧随的第一帧（恰好 `prefix` 字节）是模式恢复序列，不计入偏移。
- `resume:true` 且 offset 等于页面记录的偏移：不 reset、不回放。否则（含 gap 之后）先 `term.reset()`，回放字节收齐后一次 `write`。
- 回放结束的判定：第一个不满 64 KiB 的帧（服务端只有追上时才发短帧），或 40 ms 没有新帧。
- ack：所有二进制字节（含 prefix）都要确认。回放字节收到即确认（否则服务端在 100 KiB 处停发，回放收不齐）；
  实时输出在 xterm `write` 回调后确认。每累计 ≥ 5000 字节发一次 `{type:"ack", n}`（xterm 每处理完一帧回调一次，所以通常一帧一个 ack）。
- gap：服务端在同一条流上紧接着发新 snapshot，页面据此静默重置并回放，不新开连接，不显示提示。gap 之前未回调的 write 不再确认
  （服务端的确认窗口已从 0 重新开始）。

## xterm 实例预算（`web/js/termpool.js`）

- 隐藏的终端（别的标签、别的上下文、别的工作区）保留 xterm 和 socket，照常接收输出。
- 全部工作区合计最多 40 个 xterm 实例（`__loom.term.termPool.setMax(n)` 可调，无界面设置），按「最近显示/聚焦」排序淘汰。
  被淘汰的：当前工作区的释放 xterm 与 socket，下次显示时新建实例并一次 write 回放；其他工作区的直接丢弃，回到那个工作区时重建。
- 切工作区不再释放 xterm（修订 v1.7），切回来不回放。

## 粘贴

- Agent 终端：多行文本一律 bracketed paste（终端没开 2004 时页面自己包，换行按 xterm 的做法转成 CR；开了 2004 交给 xterm）；
  「复制即引用」的引用文本同样按这条规则包裹。普通 shell 仍只在 2004 开启时包。
- 截图：粘贴事件里有 `image/png` 或 `image/jpeg` 文件时，请求体是图片原始字节，`Content-Type` 为图片类型，
  返回 `{path, size, type}`；页面把 `path + " "` 写进终端。超过 10 MiB 页面直接提示，不上传。

## alt-screen 滚轮

终端处于备用屏时，一次滚轮事件之后到下一个动画帧之间产生的所有输入合并成一个 WebSocket 帧发出（同帧内的按键也一起、保持顺序）。

## Agent 状态（`web/js/agentstate.js`）

- 页面只看 `state`（working|waiting|done|error）、`interrupted`、`stateText`、`stateStartedAt`、`unread`；不再看 `status`（旧的 lead 状态）。
  团队成员（members）的 `status` 仍是 model.Status。
- 画法：working 黄色转圈；waiting 橙色问号（「等你回答」徽标）；done 绿色对勾；done+interrupted 灰色对勾（已中断）；
  `stateStartedAt` 为零值的 done 是空闲（灰点）；error 红点，侧栏 Agent 行与抽屉显示 `stateText`（「上游出错」/「出错」）。
- 注意力：waiting 4 > error 3 > 30 分钟内完成且未看 2 > working 1 > 空闲 0。页面本地按同样规则计算（30 分钟到期时用一次性定时器重排，不轮询）。
  侧栏同组内按「60 秒内新建的上下文 → 注意力 → 原顺序」排序；标签上的状态取标签内注意力最高的窗格。
- 未读：`unread && state != working` 且未过 30 分钟时，侧栏行与终端标签加粗（标签另有琥珀底色和铃铛）。聚焦该 Agent 的终端或打开它的抽屉时
  `POST /api/agents/{run}/seen`，页面先本地清除。
- 通知：首次看到的 run 不通知；变为 waiting 立即通知；变为 done（非 interrupted）1.5 秒后通知，期间离开 done 则取消；
  该 Agent 的终端正显示在有焦点、可见的窗口里时不通知。Dock 角标 = 全部工作区 waiting 数。
- 「重置状态」：抽屉按钮与终端标签右键菜单 → `POST /api/agents/{run}/reset` 后刷新该工作区。
- 未托管 Agent：页面读终端对象的 **`unmanaged`**（`GET /api/terminals` 的每个 terminalView）：
  `{engine, process?, cwd?, title?, session?:{engine,id,binding}, usage?}`。`engine` 是必需的 `claude|codex`；
  其余字段只在**可证明**时出现——`process` 是命中的前台进程名，`cwd` 是该进程的实际目录，
  `session.binding` 是 `process-fd`（CLI 打开着原生 transcript，Codex）、`new-transcript`（进程启动后新建的 transcript，fork 或 `/clear`）或 `argv-session`
  （`--session-id/--resume` 指向的原生会话，Claude 系 wrapper）；`title`/`usage` 从该原生记录只读得到。
  服务端用终端自己的前台进程组/进程链识别，绝不按目录最新会话绑定；没有证据时这些字段省略（未知），
  但 Agent 仍被计数。窗格标题栏显示「未托管 Agent」标签、CLI 原生标题（可证明时）和只读用量。
  页面在回车后做有界启动观察（600ms，以及 1.6/4/8s），覆盖“wrapper 睡几秒后才 exec 真 CLI”的启动；
  只在仍有未托管 Agent 时每 3 秒重读，CLI 退出/切回 shell 后及时清除，不对所有 shell 常驻高频扫描。
- 终端对象带 `pinned`（`title` 是用户创建/重命名设置的值）。标签优先级：管理型 Agent 用 Agent 标题；
  plain terminal（含未托管 Agent）先看 `pinned && title`，再看原生标题/自动标题/目录名，绝不靠比较标题文本猜是否自定义。
  原生标题记录按 custom-title > ai-title > summary 取值，后续 summary 不会覆盖用户命名。
  合并计数按 terminal id 去重（`web/js/manual-agents.js`），managed 的状态不会被 unmanaged 影响。

## 多仓库任务（`web/js/tasks.js`）

- 新建：侧栏工作区/仓库右键、命令 `newTask`。容器工作区只列 `kind: "main"` 的仓库；`repos` 传仓库根目录的绝对路径。
- 409 响应带 `suggestion` 时（重名或退役名）显示「改用 <建议>」按钮。
- 成功后用响应里的 `workspace` 替换页面里的工作区（bus `workspace-updated`），切到新任务；新任务与新 worktree 上下文 60 秒置顶。
- 删除：先 `GET …/tasks/{name}/changes`，对话框列出每个 worktree 的分支、未提交改动数（`truncated` 时加 +）、未推送提交数和前 6 个文件，再 `DELETE`。

## `argo ui` 事件（`web/js/uievents.js`）

- 窗口事件连接（`web/js/events.js`，`/api/events`）上的 `ui` 订阅，订阅当前工作区；切工作区时对同一条连接重新订阅，不重连。事件的 `ws` 不是当前工作区时先切过去。
- 上下文：调用者终端（`terminal`）所在上下文包含该路径时用它，否则用包含路径的最深根目录；都没有时 ack 失败「路径不在当前工作区的根目录里」。
- `open`/`diff`/`changed` 交给 VS Code bridge 后 ack ok；8 秒内对应窗口没上线则 ack `{ok:false, error:"该上下文的 VS Code 还没打开"}`（Argo 等 10 秒）。
  `open` 与终端链接一样会切到该上下文并展开右侧。
- **bridge 新消息** `{type:"changed", context, repo}`（页面 → Argo → 扩展执行 vscode.changes）。Argo 的 `bridge` 订阅转发和扩展处理需要对应分支补上。
- `terminal.new`：在所属上下文后台加标签（不切上下文、不改该上下文的当前标签、不抢焦点）；`focus:true` 时切过去并聚焦。ack `result: {terminal}`。
- 同一个事件 id 只执行一次。

## 连接状态与 RTT（`web/js/link.js`）

读 Mac 壳写入的 `window.loomNative {connection, rtt}` 和 `loom:native` 事件。`connection: "unknown"` 时：状态栏显示「状态未知」，
所有终端窗格显示「状态未知：与开发机的连接中断…」横幅、标签状态为未知（虚线圈），不显示「已退出」；`live` 后恢复。
`rtt` 显示在状态栏（`42 ms`）。普通浏览器里两者都不出现。

## 上游错误一键自愈（`web/js/heal.js`、`healrules.js`）

- 规则存在 `~/.config/loom/config.json` 的 `heal.rules`：`{id, match, description, command:[…], timeoutSeconds}`。没有这个键时
  `GET /api/heal/rules` 返回内置示例并带 `builtin:true`；示例只是显示，Argo 不会自动执行。
- `GET /api/heal/rules` → `{rules, defaults, builtin, config, views}`；`views[i].available/path` 说明本机能否找到命令。
  `PUT /api/heal/rules {rules}` 保存（保留 config.json 其他键；空数组表示关闭）。
- `POST /api/heal/run {rule, run}` 由用户点击触发，按参数数组直接 `exec`（不拼 shell），输出最多 64 KiB，结果同时写入该 run 的
  `heal.json`；`GET /api/heal/latest?run=` 供页面刷新后恢复卡片输出。
- 错误卡片只在 Agent `state === "error"` 时出现，匹配文本来自 `GET /api/agents/{run}.error`（主 Agent 最新一条原生错误）；
  执行完成后「续跑」按 v1.22 的写终端路径发送「继续」。

## 使用说明（`web/js/guide.js`、`guide-content.js`，FT8-05）

- 命令 id `userGuide`（标题「使用说明」，分类「帮助」）：命令面板可搜到；Mac 壳的帮助菜单用 `window.loom.command('userGuide')` 打开。
- 内容随页面打包，打开时同步渲染，没有请求和加载态。快捷键、命令名和 Mac 菜单项在正文里写成 `{key:id}`、`{cmd:id}`、`{menu:Argo › 体检…}`，打开时按当前平台从命令表取值，不手写。
- 守卫 `web/dev/test/guide.test.mjs`：引用的命令 id 必须已注册，作为快捷键列出的命令必须有按键，菜单项必须在 `Commands.swift` 对应菜单里，「」里的界面词必须在登记的源文件里，正文不出现手写快捷键和「开发机」（U160）。只写已上线的功能。

## 测试

- `node --test web/dev/test/*.test.mjs`（新增 `misc.test.mjs`）
- `node web/dev/e2e-misc.mjs [--shots /tmp/loom-misc]`：本分支的端到端场景（70 项断言），截图 `/tmp/loom-misc-*.png`
- mock：`web/dev/mock-misc.mjs`（mock.mjs 里一行 `installMisc`），调试路由 `/__mock/terminals/{id}/{flow,gap,foreground,output}`、
  `/__mock/agents/{run}/state`、`/__mock/ui/{emit,acks}`。
