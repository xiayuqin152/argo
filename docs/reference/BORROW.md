# 同类产品借鉴清单（2026-10-31）

# Loom 借鉴点：去重归并、对照 api.md 分类、Top 12

## 核验基线

- 仓库：`/home/dev/workspaces/demo_workspace/repos/loom/main`，HEAD 为 `d094a31`。契约文件是 `docs/api.md`，共 642 行，写到 v1.9。
- 实现进度：`mac/` 目录为空，`vscode-ext/` 不存在，`internal/` 下没有 vscode、bridge、browser 相关的包。所以 v1.4 到 v1.9（Mac 壳、远程部署、openvscode、loom-bridge、浏览器、分支对比）目前只有契约，没有实现。下文「契约已规划」指写进了 api.md，不代表已经实现。
- 本次复核过的代码事实：
  - `internal/agent/providers/hooks.go:81` 已注册 SessionStart、UserPromptSubmit、SubagentStart、SubagentStop、Stop、TaskCompleted、Notification。`:271-292` 处理子成员事件，没有 TTL，也没有 launch 围栏。
  - `LOOM_RUN_ID` 只在 `internal/server/agents.go:305` 注入，普通终端没有终端 ID 环境变量。
  - `internal/ptyd/server.go:587-591` 的 `client.send` 在队列满时走 `default: c.drop()`。`:633-655` 的 readLoop 每读一次就直接发给所有客户端，没有合帧。
  - `web/js/terminals.js`：`:62` scrollback 为 8000，契约 v1.7 写的是 5000；`:102` 每次重连先 `term.reset()`；`:111` 调用 `this.term.write(b)` 没有回调。
  - `web/vendor/xterm` 里只有 xterm、addon-fit、addon-unicode11，没有 WebGL 插件。
  - `internal/watch/watch.go` 里搜不到 max/limit，即没有监听目录上限。
  - `internal/agent/model/model.go:111` 的 Ask 只有 Kind、Text、Options、At；`:127` 的 Change 只有计数字段，没有 hunk，也没有 baseline。
- 外部来源的结论以四路调研原文为准，我没有重新抓取。

## 去重合并后的分类

分类口径：已有 = 代码已实现；契约已规划 = api.md 写了；值得新增 = api.md 没写、建议补；不适合 = 当前不建议做。

### A. Agent 状态与投递

1. 下一轮次边界投递队列 + 送达确认（gastown nudge/queue.go、Zed 和 Conductor 的消息排队、herdr-projects 的 handing-over.md）→ 值得新增。
   - 现状：v1.1 的 `POST /terminals/{id}/input` 和 sendToAgent 都直接写进 PTY。gastown 的注释写明这样做会打断正在执行的工具调用。
   - 可复用：UserPromptSubmit hook 已经注册（hooks.go:81）。
2. 普通终端识别并认领 Agent（herdr 的 HERDR_PANE_ID 加全局 SessionStart hook、Paradev 的 env 门控 hook）→ 值得新增。
   - 已有部分：经 POST /api/agents 启动的 Agent 已经由 hook 驱动状态。
   - 缺口：用户在普通终端里手敲 claude 时 Loom 识别不到。核实依据是 LOOM_RUN_ID 只在 agents.go:305 注入。
3. Hook 事件按 LaunchID 围栏 + 子成员 5 分钟 TTL + 墓碑 + 手动 Clear Status（agent-orchestrator subagent_activity.go、Paradev）→ 值得新增。
   - 缺口：hooks.go:271-292 只按 AgentID 匹配。SubagentStop 丢失时，成员会一直显示 Active。
4. 状态防抖：Working 转 Idle 要连续确认 3 次、新 Agent 有 3 秒启动宽限期，阻塞类状态不防抖（herdr agent_detection.rs）→ 值得新增。
   - 现状：v1.7 只有「拉快照前防抖 200 ms」，没有对状态本身防抖，系统通知可能误报。
5. 注意力优先级聚合 + 父子状态分开（herdr aggregate.rs 的优先级为 Blocked > 完成未看 > Working > 已看 Idle；Warp 规定父 Agent 成功不能掩盖子 Agent 失败）→ 部分已有，需补规则。
   - 已有：v1.3 有「等你回答排最前」，model 里有 Seen 字段。
   - 值得新增：侧栏、标签栏、badge 三处共用一个优先级函数，再加一个「子成员失败」聚合态。
6. 上游错误态 + 退避自动续跑（herdr-projects 的 provider-errors.md）→ 值得新增。
   - 现状：模型网关 返回 429/503 导致一轮被截断时，Loom 会把它当 Stop 处理，显示成「等你回答」，这是假黄点。
7. 开发机重启或 ptyd 崩溃后自动恢复 Agent（herdr agent_resume.rs 的 dedupe_key 且 cwd 计入身份、Paradev 的 Resuming 和 Failed to resume 加 Retry）→ 值得新增。
   - 现状：v1.1 的常驻机制只覆盖 loomd 重启，不覆盖整机重启。
8. 布局快照存在 loomd，带版本号和轮转备份（herdr persist/snapshot.rs、writer.rs）→ 值得新增。
   - 现状：v1.1 把布局只存在 localStorage，换一台 Mac 或重装 app 就丢。
9. 向已结束的成员单次提问，基于 fork（gastown seance.go）→ 值得新增，成本 S。fork 参数已有（hooks.go:97，来自调研，我没有复核这一行）。
10. 换一个 Agent 续接：带最近 36k 字符的终端输出，并声明以工作区现状为准（Paradev agent-sessions）→ 值得新增，成本 M。同一 Agent 内的 fork 已有。
11. 每轮之后显示上下文用量百分比（Sculptor）→ 值得新增，成本 S。usage 字段已在 v1 Agents 节。
    - 配额和成本仪表盘不适合放进 Loom：模型网关 侧已有 aster-cache-stats，重复建设。

### B. 终端与远程性能

12. 端到端 ACK 流控（xterm.js 的 flowcontrol 指南，VS Code FlowControlConstants：100k/5k/5000）+ 慢客户端按时间暂停并用快照重同步，不断开（tmux 的 pause-after）→ 值得新增，并且要修订 v1.7。
    - v1.7 现在写的「暂停读 socket 让背压传回」正是 xterm 文档说不可靠的方案。
    - 实现上，server.go:591 队列一满就断开客户端。按代码推断，cat 一个 50 MB 文件会触发断线、重连、再回放 1 MiB；这一点我没有实际复现。
13. ptyd 按 8 ms 或 64 KiB 合帧 → 契约已规划（v1.7），未实现（server.go:633-655）。
14. 回放序列化后的屏幕状态（VS Code 的 ptyService 加 @xterm/headless、addon-serialize）+ 按字节偏移续传（Eternal Terminal）→ 值得新增，成本 L。
    - 现状：v1 回放原始的最后 1 MiB 字节，terminals.js:102 每次都先 reset 再全量回放。
15. WebGL 渲染器 + 上下文丢失时回退 → 契约已规划（v1.7），未实现。
    - vendor 目录里没有 addon-webgl。scrollback 代码写 8000、契约写 5000，两边要统一。
16. 预测式本地回显 typeahead（VS Code typeahead、mosh、wezterm）→ 值得新增，但成本 L，优先级低。在 Claude Code 输入框里的预测命中率未知。
17. alt-screen 下滚轮事件按帧合并（xterm 的 attachCustomWheelEventHandler；memory 里 herdr 滚动卡顿的根因）→ 值得新增，成本 S。
18. 状态栏显示 RTT 和抖动（VS Code 的 heartbeat 和延迟测量）→ 值得新增，成本 S。它也是第 16 条的前置条件。
19. 每台主机一个 SSH ControlMaster，复用给探测、上传和隧道（Zed 的 remote-development.md、ssh.rs）→ 值得新增，成本 S，属于 v1.4 连接流程。
    - 推断：终端流量和大文件下载走同一条 TCP 会互相阻塞，要实测终端流量是否需要单独一条 ssh 连接。
20. loomd 按版本号分目录安装，用软链原子切换，保留 2 个旧版本（Zed）→ 值得新增，成本 S，修订 v1.4。
    - 现状：v1.4 是 `mv -f` 覆盖同一个文件，两台装了不同版本 Loom 的 Mac 会互相覆盖（由契约推断，未实测）。
    - 「Mac 下载后上传」作为兜底：不违背 v1.8，因为没有打包进 app。只在开发机下载失败时启用。
21. openvscode-server 显式设置 `--reconnection-grace-time`（VS Code 源码默认 10800 秒）→ 值得新增，成本 S。
    - 现状：v1.5 的启动参数没设，默认 3 小时。被 LRU 淘汰的 iframe 对应的扩展宿主会在开发机上残留 3 小时。这是推断，没有实测内存。
22. 端口发现：读 /proc/net/tcp 按 inode 找到 pid，再按 ptyd 进程树归到任务；可标注、可点开（VS Code ForwardedPorts、Paradev ports）→ 值得新增，成本 M。
    - 已有基础：v1.8 已规划按需 `-L` 转发，缺的是自动发现和归属。
23. 文件监听上限 + 变更清单缓存（agent-orchestrator 的 workspacewatch、file-viewer.md）→ 契约已规划了更彻底的做法。
    - v1.5 规定 `watch` 订阅（原 `/api/watch`，现为窗口事件连接 `/api/events` 的一路）只保留 git 推送，实现到位后就不需要递归 addTree，所以实现 v1.5 即可。
    - 补充（推断，未实测）：openvscode-server 自己的文件监听在大量根目录下也会占用 inotify，建议在默认设置里配 `files.watcherExclude`。

### C. 编辑器联动与审阅

24. Claude Code IDE 协议：lock 文件 + WebSocket MCP，提供 openDiff、getDiagnostics、selection_changed、at_mentioned（coder/claudecode.nvim 的 PROTOCOL.md，属于逆向文档）→ 值得新增，成本 M。
    - 推断：包装过的 Claude 系 CLI 底层都是 Claude Code 客户端（memory 里有 `[claude-code:unrecognized_model]` 的记录），所以大部分引擎都能直接受益。
25. 引用格式改成 `@path#L-L`（Claude Code VS Code 文档）→ 值得新增，成本 S，修订 v1.1 和 v1.5 的引用格式。
    - claude 系引擎改用 @ 范围；其他 CLI 是否支持 #L 语法要逐个确认，确认前保留代码块。
26. Agent 提问定位到编辑器位置（Claude Code 文档）→ 值得新增，成本 M。需要给 model.Ask 补 path 和行号范围。
27. 诊断信息发给 Agent（getDiagnostics、「发送问题给 Agent」）→ 值得新增，成本 S。并入第 24 条，非 claude 引擎走一个单独命令。
28. 每轮 checkpoint：私有 ref 或 shadow git、按 Agent 记 baseline、在时间线上标记（Conductor、Cline、Roo、Cursor、Claude checkpointing）→ 值得新增，成本 L。多根目录下的回滚复杂度未验证。
29. 用 vscode.changes 打开某个 Agent 的改动 → 契约已规划（v1.9 已采用 vscode.changes）。按 Agent 过滤依赖第 28 条。
30. 按 hunk 接受或拒绝 + 键盘流程（Claude Code、Continue）→ 值得新增，成本 L，排在第 24 和 28 条之后。需要 hunk 模型，目前没有。
31. 选中 diff 行发给 Agent → 契约已规划。v1.5 的 send 在 diff 编辑器的修改侧同样可用，最多补一个 side 字段。
32. 审阅时标记文件已看，绑定 blob hash；Focus Mode 一次看一个文件（Codex、Paradev）→ 值得新增，成本 S，挂在 v1.9 分支对比视图下。
33. 一键让 reviewer Agent 审阅当前任务的多仓库改动（Cursor、Copilot）→ 值得新增，成本 M。可复用 sp-code-review skill，入口挂在 v1.9。
34. 显示「将附带的上下文」小标签 → 契约已规划。v1.5 已有 selection 上报和复制即引用，只差一个 UI 小增量，优先级低。

### D. 多仓库任务与交付

35. 以任务为审阅单元：按仓库分组汇总改动、逐仓提交、逐仓开 MR 并互相链接（Cursor、Conductor 0.92、Zed）→ 部分已规划。
    - 已规划：v1.2 有 tasks，v1.9 有单仓分支对比。
    - 值得新增：任务级跨仓汇总，成本 M。提交、推送、开 MR 都必须由用户显式点击。
36. 合并就绪面板 + CI/MR 失败回传给负责该分支的 Agent，去重且最多 3 次（agent-orchestrator reactions.go、Conductor Checks、Sculptor）→ 值得新增，成本 L。Codebase 的 API 字段未核实。
37. 删除或归档前收集未提交证据：只读、有上限、不 stash（oh-my-claudecode worktree-evidence.ts）→ 值得新增，成本 S。数据来自已有的 `/api/git/status`。
38. worktree 的 setup/teardown/run 脚本 + `.worktreeinclude`（Paradev、Codex、Zed、Conductor）→ 值得新增，成本 M。调研给的是 S，但多仓批量创建、失败回滚要和 v1.1 的回滚逻辑配合，我改评为 M。
39. 归档任务时删除 worktree，之后可重建（Zed、Claude Squad）→ 暂不适合。v1.1 明确「删除工作区不删任何 worktree」，用户的 worktree 按目录约定由人管理，自动删除属于不可逆写操作。等第 37 条做好之后再评估。

## Top 12（按对用户价值除以成本排序）

1. **端到端 ACK 流控 + 合帧 + 慢客户端暂停（不断开）**
   - 来源：xtermjs.org/docs/guides/flowcontrol；VS Code 的 `terminal.ts` FlowControlConstants、`ptyService.ts`；tmux.1 的 pause-after。
   - 做法：
     - 页面用 `write(chunk, cb)`，每处理约 5000 字符回一个 `{type:"ack",n}`。
     - ptyd 对每个客户端记 `unacked`：超过 100k 停发给它，所有客户端都超过时暂停读 PTY，降到 5k 以下恢复。
     - 落后超过阈值的客户端标记为 paused，不再 drop。
     - readLoop 按 8 ms 或 64 KiB 合帧。
   - 为什么：现在一满队列就断线重连（server.go:591），v1.7 的「cat 50 MB 仍可操作」做不到，后面的详细测试必然会碰到。
   - 成本：M。
   - 契约位置：v1.7「输出洪泛」整段重写，v1「Terminals」的 io 控制帧增加 ack 和 paused。
2. **Hook 事件按 launch 围栏 + 子成员 TTL + 墓碑 + Clear Status**
   - 来源：agent-orchestrator 的 `backend/internal/lifecycle/subagent_activity.go`、`herdr_test.go`（2c58085cc）；Paradev 的 docs/agent-status。
   - 做法：
     - 每次启动生成 launch_id，经 env 注入 hook，readHooks 丢弃不匹配的事件。
     - 子成员 5 分钟内没有生命周期事件时，允许父 Agent 回落。
     - 已停止的子成员留墓碑，最多 128 个。
     - 卡片加一个「重置状态」操作。
   - 为什么：fork 和 resume 共用 run 目录，旧进程迟到的 hook 会覆盖新状态；SubagentStop 丢失会让成员永远显示 Active（hooks.go:271-292）。
   - 成本：S。
   - 契约位置：v1「Agents」节增加「状态来源与围栏」小节。
3. **状态防抖 + 统一注意力优先级 + 父子状态分开聚合**
   - 来源：herdr 的 `src/pane/agent_detection.rs`、`src/workspace/aggregate.rs`；Warp 的 docs/platform/managing-cloud-agents。
   - 做法：
     - Working 转 Idle 连续确认 3 次（间隔 100 ms，上限 700 ms），新 Agent 有 3 秒宽限期，Waiting 和阻塞类状态立即生效。
     - 侧栏、标签栏、badge 共用一个优先级函数：等你回答 > 完成未看 > 运行中 > 已看空闲。
     - 父 Agent 完成但有子成员失败时，显示「完成 · 1 个子成员失败」。
   - 为什么：避免状态点闪烁和误报系统通知，让「哪里需要我」在三处显示一致。
   - 成本：S。
   - 契约位置：v1.1「联动」第 4 条（系统通知），加上 v1.3 的上下文树状态。
4. **下一轮次边界投递队列 + 送达确认**
   - 来源：gastown 的 `internal/nudge/queue.go`（de2ce8ef）；Zed 的 docs/ai/agent-panel；Conductor changelog 0.91.0；herdr-projects 的 docs/handing-over.md。
   - 做法：
     - `POST /api/terminals/{id}/input` 增加 `deliver:"now"|"next-turn"`。
     - next-turn 的消息写进 run 目录下的队列文件，由 UserPromptSubmit 或 Stop hook 取走后注入。
     - 卡片显示「排队 N 条」。
     - 文本写入后若 40 秒还停在输入框里，显示「未开始」并附最后几行输出。
   - 为什么：直接写 PTY 会打断正在执行的工具调用；Codex 和 Gemini 首屏慢的时候会吞掉输入，用户无法判断有没有发出去。
   - 成本：M。
   - 契约位置：v1.1「接口增补」中的 terminals input，以及 v1「Agents」。
5. **上游错误态 + 退避自动续跑**
   - 来源：herdr-projects 的 docs/provider-errors.md（a6787e1）。
   - 做法：
     - 从原生记录里识别错误：Claude 的 isApiErrorMessage、Codex 的 task_complete.error。
     - 新增状态 `upstreamError`，原文引用上游错误信息。
     - 429 和 503 这类可重试错误按 1、2、4、8 分钟退避，可选自动发「continue」（默认关），超过上限才通知用户。
   - 为什么：模型网关 的 429/503 在 memory 里有多次记录；现在会被显示成「等你回答」，用户得一直盯着。
   - 成本：M。
   - 契约位置：v1「Agents」的状态枚举。
6. **在 openvscode-server 启动参数里加 `--reconnection-grace-time`**
   - 来源：VS Code 的 `src/vs/server/node/serverEnvironmentService.ts`（默认 10800 秒）、`remoteExtensionHostAgentServer.ts`。
   - 做法：显式设为 600 到 1800 秒。隧道重连期间不重载 iframe，交给 workbench 自己重连。
   - 为什么：v1.7 的 LRU 会淘汰 iframe，默认 3 小时的宽限期会让开发机上残留扩展宿主进程。只需改一行参数。
   - 成本：S。
   - 契约位置：v1.5「openvscode-server · 运行」。
7. **引用格式改为 `@path#L-L`（claude 系引擎）**
   - 来源：code.claude.com/docs/en/vs-code.md。
   - 做法：按引擎选格式。claude 系发 `@rel/path#5-10 `；其他 CLI 逐个确认是否支持该语法，确认前保留代码块格式。
   - 为什么：省 token，避免代码块和文件内容不一致；改动只在发送路径上。
   - 成本：S。
   - 契约位置：v1.1「联动 1 · 引用格式」、v1.5「loom-bridge · 规则沿用 v1.1」。
8. **删除工作区或任务前列出未提交、未推送的改动**
   - 来源：oh-my-claudecode 的 `src/hooks/subagent-tracker/worktree-evidence.ts`（5.7.19）。
   - 做法：基于 `/api/git/status` 的 dirty、ahead 字段，在删除确认框和任务卡片上列出「N 个根目录有未提交或未推送的改动」。只读，单次 git 调用 2.5 秒超时，最多列 20 个路径。
   - 为什么：一个需求改多个仓库，用户看不出哪个 worktree 还有没保存的东西。
   - 成本：S。
   - 契约位置：v1.1「接口增补」中 DELETE 工作区的说明，加上 v1.2「任务」。
9. **alt-screen 下滚轮按帧合并**
   - 来源：xterm.js 的 `attachCustomWheelEventHandler`；memory 中 herdr 远程滚动卡顿的记录（最后一跳 RTT 10~290 ms）。
   - 做法：在 alternate buffer 且开启鼠标跟踪时，每个 rAF 累计 deltaY，一次性发出该帧的全部滚轮序列；触控板的小 delta 用固定倍率换算。
   - 为什么：这是用户已经遇到过的卡顿根因，把每个滚轮刻度一个 RTT 合并成每帧一次。
   - 成本：S。用 tc netem 加人为延迟来测效果。
   - 契约位置：v1.7「终端渲染」。
10. **远程安装：按版本分目录 + 软链切换 + SSH ControlMaster**
    - 来源：Zed 的 docs/src/remote-development.md、`crates/remote/src/transport/ssh.rs`；vscode-docs 的 remote.SSH.localServerDownload。
    - 做法：
      - loomd 装到 `~/.local/share/loom/bin/loomd-<ver>-<commit>`，`~/.local/bin/loomd` 指向它的软链原子切换，保留 2 个旧版本。
      - 每台主机先起一个 `ssh -M -S <path>`（ControlPersist=no），后续的探测、上传、取 token、`-L`/`-D` 都复用它。
      - 开发机下载 rg 或 openvscode 失败时，由 Mac 下载、校验 sha256 后经 stdin 上传。
    - 为什么：避免两台 Mac 互相覆盖二进制；连接从多次握手降到一次；没有代理时也能装上。
    - 成本：S（Mac 壳还没开始写，现在改契约成本最低）。
    - 契约位置：v1.4 连接流程，v1.8「大文件不打包」。
11. **普通终端认领 Agent**
    - 来源：herdr 的 `src/integration/assets/claude/herdr-agent-state.sh`（integration v11）；Paradev 的 docs/add-agent-support。
    - 做法：
      - ptyd 给每个终端注入 `LOOM_TERMINAL_ID` 和 `LOOM_SOCKET`。
      - 安装一个由 env 门控的全局 SessionStart hook：没有 LOOM_TERMINAL_ID 时什么都不做，跳过子 Agent。
      - hook 把 session_id 和 transcript_path 上报给 loomd，loomd 把这个终端升级为 Agent 终端。
    - 为什么：用户习惯手敲 claude 或 codex，现在这类会话没有状态点，也进不了团队面板。
    - 风险：全局 hook 会写进用户的 `~/.claude` 配置，属于用户级配置改动，落地前要征得用户同意。
    - 成本：M。
    - 契约位置：v1「Agents」，加上 v1.1「接口增补」的终端对象 `agent`。
12. **loom-bridge 实现 Claude Code IDE 协议**
    - 来源：raw.githubusercontent.com/coder/claudecode.nvim/main/PROTOCOL.md（逆向文档，字段可能随版本变化）。
    - 做法：
      - 扩展或 loomd 为每个窗口起一个仅监听 loopback 或 unix socket、带 token 校验的 WS MCP 服务。
      - 写 `~/.claude/ide/<port>.lock`，目录权限 0700。
      - Agent 终端注入 `CLAUDE_CODE_SSE_PORT` 和 `ENABLE_IDE_INTEGRATION=true`。
      - 先实现 openFile、openDiff、getDiagnostics 和 selection_changed。
    - 为什么：claude 系引擎可以原生拿到选区和诊断，改动提议直接用 VS Code diff 审，比粘贴文本可靠。
    - 依赖：依赖 v1.5 的 loom-bridge 先落地。按 workspaceFolders 匹配 cwd 的行为要端到端实测。
    - 成本：M。
    - 契约位置：v1.5「loom-bridge 扩展与联动」。

没进 Top 12 的第二梯队：开发机重启后恢复 Agent + 布局存 loomd（第 7、8 条，M）、端口发现（第 22 条，M）、RTT 状态栏（第 18 条，S）、审阅已看标记（第 32 条，S）、每轮 checkpoint（第 28 条，L）、多仓合并就绪与 CI 回传（第 35、36 条，M/L）、序列化屏幕回放（第 14 条，L）。另外，WebGL 和合帧已经写进契约但没实现，要在测试计划里当作缺陷跟踪，不算新增。

## 已核实与推断

- 已核实：上文「核验基线」列出的代码行，以及 api.md 各节的原文。
- 推断，未实测：
  - 50 MB 洪泛会导致断线。
  - iframe 淘汰后扩展宿主残留 3 小时。
  - 多台 Mac 互相覆盖 loomd。
  - 各 *cc 包装器都兼容 Claude Code 的 IDE 协议。
  - openvscode-server 的 inotify 占用。

  这些都应该写进后续的详细测试用例里验证。
