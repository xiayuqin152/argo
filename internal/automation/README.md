# Loom automation (v1.25 #10 / #11)

两个开关默认关闭。独立配置位于 `$XDG_CONFIG_HOME/loom/automation.json`，
`crossReview` / `failureFeedback` 是布尔字段；不会改写共享的 `config.json`。
次数、完成事件、失败执行 ID、通知存于 `$XDG_STATE_HOME/loom/automation.json`，
原子 0600 写入。损坏状态会明确报错，避免丢失次数上限。

- `GET /api/automation/settings`：开关（含 `reviewHandoff`）、`unavailable` 原因和最近 50 条通知。
- `PUT /api/automation/settings`：只更新指定开关；依赖缺失时开启返回 409，仍可关闭。
- `GET /api/automation/events`：鉴权 WebSocket，先发 `{type:"history",notices:[]}`，
  再发 `{type:"notice",notice:{id,level,kind,title,body,at,review?}}`。无页面时通知保留，
  重连后补发；同一 id 再发一次是更新（例如已交给 coder），页面只刷新记录，不再弹提示。
- `POST /api/automation/notices/{id}/handoff`：把这一轮审阅意见放进 coder 的输入队列，
  至多一次。已交过、正在交、或之后已有新一轮审阅时 409；记录已不在最近 50 条时 404；
  队列拒绝时 500，不留任何标记，可以重试。

通知分两级（FT126-03）：`level:"error"` 需要用户处理；`level:"info"` 是记录。两个文件
因此升到版本 2（D68）：1→2 给旧通知写上 `level:"error"`（分级前只有错误），配置补上
`reviewHandoff`（缺省即这个新开关的关）；版本 1 的 loomd 只读打开版本 2 的文件。每轮交叉审阅结束（含无问题）写一条 `kind:"review"`
信息通知，`review` 带仓库、分支、coder（run/member）、reviewer 任务、各级数量和最严重
那条行评论的 id（页面据此打开 Agent 对比并定位）。交接文本只存在状态文件里，不发给页面。
coder 是后台任务时投递目标是派它的 lead，文本要求 lead 用 `loomd task send` 转交。
`reviewHandoff` 打开时每轮有意见就直接投递；默认关闭，点通知或设置记录里的「交给 coder」。
- 事件只允许进程内订阅，没有给 Agent 的开关/事件注入 control 方法。

`cmd/loomd/automation.go:newAutomation` 组合角色、审阅和三个失败源；
`cmd/loomd/automation_failures.go` 把真实包事件转换为失败记录和共享队列投递。

- `Agents`：`Server.SubscribeAgentSnapshots` 复用已有 agent hub，区分原生完成、
  初始快照、进程退出/中断。单个成员的文件列表独立传递，不合并兄弟 Agent 文件。
- `Changes`：复用 review 的 Agent 起始提交口径，只读 git；包含已提交、暂存、
  未暂存、未跟踪文件。路径按工作区 realpath 校验，git 使用 literal pathspec。
- `Notes`：`review.Service.CreateAgentNote` 复用行号、锚点、未读、事件和本地存储。
  old 侧用审阅基准提交，删除文件也能评论；没有远端发布路径。审阅中代码变化会报错，
  保留任务结果并跳过本轮行评论，避免挂错行。
- `Owners`：匹配同工作区、同检出、同分支的唯一在线托管 Agent。
  没有负责人或存在多个负责人时报错，绝不按焦点/MRU 猜测。
- `Roles`：`task:<id>` 从 `providers.ReadTask` 读取角色，核对所属 run；
  reviewer 来自 `FindRole("reviewer")`，以 `TaskProfile` 规范化 CLI。
- `Reviewer`：真实 `StartTaskSpec` 外派、强制 readonly、不同 CLI；
  等待任务终态和完成汇报，解析 `output.md` 的 findings，填真实 task ID。
  partial/blocked 或非法结果报错。关闭开关只取消等待，不杀 coder。
- `Delivery`：`Server.Deliver(When:"queue", Submit:true, Source:"automation")`。
  working、waiting、error 的处理交给共享队列；waiting 的问题不会收到自动文本或回车。

## 真实失败事件

|来源|接入位置与口径|
|---|---|
|命令块|ptyd 现有全局订阅新增 `command_failed`，只在 `Block` 完成且 exit 非零时发出。ID 为 terminal ID + Seq；按 Start/End 从 replay 截取本块尾部 ≤64 KiB，含 terminal 工作区及块 cwd。清理控制符后使用；没有命令或片段时报错，不从终端自由文本猜测。|
|MR check|`Module.SubscribeCheckFailures` 订阅现有 `Module.Checks` 的读取结果（页面、Agent CLI 均可产生）；不新增后台远端轮询。同一 check run 每个订阅只通知一次。真实 `MRBackend.Get` 的源分支匹配在线 Agent 的本地 remote/checkout，再用 `CheckLog` 取 ≤200 行片段；返回的执行 ID 必须一致。|
|SCM|`Service.SubscribeBuilds` 复用已有 `changed` 信号，无计时器、无新查询；初始快照和后续状态均可观察。Build 保存 WS/Root/Branch，只有版本状态明确失败才回传 LogLines；跟踪/鉴权/超时和日志读取错误作为原文通知。自动化从不调用 Start、重跑或编译。|

每个 `FailureSource` 返回可取消的频道，负责初始状态/后续失败事件的观察。
命令块只观察开启后的完成事件；MR 观察开启后的 checks 读取；SCM 含已保存终态。
`Failure.Kind` 必须匹配来源，三个来源均已接通，可直接在设置里开启失败回传。
`Branch.Repo` 必须是已通过工作区校验的本地 worktree 根，不能是远端仓库名。
负责人目标是共享队列支持的在线 run；无终端 worker 不会被猜成可投递目标。
ext 关闭时 MR 源不查日志、不回传，SCM 自身跟踪也暂停查询。两项自动化各自关闭时
均取消订阅和在途等待。已进入共享队列的消息按队列契约保留，用户可编辑或撤回。

本分支实际集成的稳定依赖（未修改其他 worktree，也未合入正在集成的 main）：

|分支|SHA|
|---|---|
|f-queue|`f265d9f0533295d58e9c61fa689a568f98600f8a`|
|f-checklog|`6fef8710ad868fe3fdee1de2b553c2eb6ef2131e`|
|f-scm-logs|`5653f280fa4fd30385d39e8e9597d10b0c3227cf`|
|f-cmdblocks|`81ad177f894f6a58640bdab53d317e7ecb108364`|

## 次数与结果口径

交叉审阅仅处理 coder 的正常 Stop 且有实际改动；同一成员的完成时间去重，同一 diff
不重审，每 `(run,首任务 chain)` 最多两轮；`task send` / `--again` 沿同一任务链共享预算。
后续 coder 改动后的 Stop 才进入第二轮，
不会直接把 reviewer 外派回 coder，也不会因 reviewer Stop 递归审阅。
上轮审阅中重复快照不会堆积；只保留最新的后续 Stop，结束后重新检查时间和预算。
提示词要求对新增测试做隔离副本内的变异验证，并如实汇报未执行项。

失败的稳定签名由适配器使用结构化元数据组成：MR/check 名/结论、命令/exit、SCM 仓库/类型/状态，
不应包含执行 ID 或时间戳。去重范围是工作区 + 本地检出 + 分支 + 来源 + 签名：
同一次执行重复观察零次新增投递；同签名新的执行最多三次；第四次生成一条持久通知。
其他分支、仓库、来源、签名互不消耗次数。日志按尾部最多 200 行、总消息小于 64 KiB
清理终端控制字符后入队，并标明日志为不可信数据。

外派/入队前先保存次数预留，采用至多一次尝试：不确定错误或重启后不重复外部动作。
投递错误明确通知并保留本次尝试记录；没有负责人时不消耗投递次数。
已经启动但在关闭/重启后取消等待的 reviewer，不会由本包恢复等待，结果保留在原任务里。

验证：`make check`、`node --test web/dev/test/*.test.mjs`；单独并发检查可运行
`go test -race ./internal/automation ./internal/server ./internal/ext/... ./internal/ptyd`。
`cmd/loomd/e2e_automation_test.go` 用假 coder/reviewer 验证两轮、只读和本地行评论；
`e2e_feedback_test.go` 用假 Agent/extcli 验证三个真实来源进正确分支队列、waiting 零输入、
关闭零投递/零日志查询、重复和次数上限、鉴权错误原文通知。所有测试使用临时 HOME/XDG，
真实 serve 的 gateway 使用 `127.0.0.1:0`，不调用真实 Agent CLI 或远端写操作。
