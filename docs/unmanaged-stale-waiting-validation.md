# 手动 CLI 回复后的等待状态修复

分支：`fix/unmanaged-stale-waiting`，基线：`25860e658`。

以下首轮记录对应 `bc46a3560`；第二轮的最终实现、测试和性能数据见文末。

## 范围与根因

1.0.9 的 `web/js/sidebar.js:330` 会在进行中的 GET 完成后补一次读取，解决旧快照复用。它没有修改服务端的状态裁决，也没有将原有 3 秒/20 秒观察周期缩短到 2 秒，未完整覆盖本问题。

- `internal/ptyd/server.go:1086` 的公共输入函数成功写入后更新 `InputAt`。私有环境实测确认：WebSocket 逐键输入、bracketed paste 加 Enter、HTTP 输入框 `submit:true` 三种方式都会更新时间戳。
- `internal/server/generic_state.go:47` 和 `:125` 无条件采信保留的 OSC 7501 状态；旧 blocked 可以覆盖已经开始的新回合。
- `internal/server/program_status.go:149` 将回放中的旧状态记在最新 `OutputAt` 上。这个时间可能已包含新回合的 spinner，单纯比较 `InputAt` 无法消除旧状态。
- `internal/server/generic_state.go:108` 直接返回绑定 transcript 的结果，缺少“新回合已显示 Working、下一条原生记录尚未落盘”期间的裁决。
- 未托管对象不携带 `endsAsking/unread`，前端 `web/js/agentstate.js` 的 `asking()` 不参与这条状态链。

修复在 `internal/server/terminals.go:219` 的公共未托管状态汇合点完成，终端单项、终端列表和 `/api/attention` 共用。`manualInputState`（`internal/server/generic_state.go:152`）用当前输入框上方的运行提示核对旧状态：权限菜单优先，确认运行后清除旧 Ask，最新原生完成/错误记录优先于尚未重绘的 spinner。无记录的静默 CLI 也能保持运行状态。

问句结尾复用已有 `endsAsking()` 规则，未回复和未提交草稿保持等待；收到新回合记录后转为 working，收到完成记录后转为 done。`web/js/sidebar.js:302` 每秒为已识别的未托管 CLI 读取一次共享快照，并通过已有 `agent-terminals` 分发到标题、tab、侧栏和计数；移除各 pane 原有的重复手动 CLI 轮询。普通 shell 保持原刷新节奏。

## 生成的用例与结果

新增 65 个 Go 子用例（20 个状态、9 个屏幕识别、36 个端到端组合），新增 1 个 Web 共享观察用例；现有状态规则另补未回复问句和中断问句断言。新增用例全部通过。

覆盖：旧问句/Ask → 用户回复 → Working；新原生 user/turn 记录接续；真实完成；权限菜单导航、粘贴仍等待，输入框投递被 409 拒绝；OSC 通知或 blocked 且无新记录；回放时间晚于输入；静默但屏幕仍在运行；未提交草稿；读屏失败；Codex/Claude 直接启动及 wrapper 启动；三种输入方式。

端到端复用仓库已有 `fakeStatusCLI`，运行于 `newEnv` 创建的私有 HOME、私有 ptyd Unix socket 和随机端口 HTTP server。夹具故意先只绘制 Working，不写新 OSC/记录；分别通过真实 HTTP 请求断言 `/api/attention` 和 `/api/terminals` 在回复后 2 秒内均为 working，等待队列为空，旧 Ask 已清除，并检查 `InputAt` 更新。再追加原生记录，验证绑定继续读取同一文件及最终 done。

最终 race 运行中的 36 组 API 转换耗时为 **9–56 ms**，全部小于 2 秒。

```sh
go test ./internal/server ./internal/agent/providers -count=1
```

```text
ok  loom/internal/server          15.229s
ok  loom/internal/agent/providers 14.089s
```

```sh
LOOM_TEST_ISOLATED_CHILD=1 go test -race ./internal/server ./internal/agent/providers \
  -run '^(TestManualInputState|TestManualTerminalStateRules|TestTerminalUnmanagedReplyState|TestComposerRunning)$' \
  -count=1 -v
```

```text
--- PASS: TestTerminalUnmanagedReplyState (9.96s)
ok  loom/internal/server          11.121s
ok  loom/internal/agent/providers 1.069s
```

```sh
node --test web/dev/test/*.test.mjs
```

```text
# tests 2240
# pass 2239
# fail 0
# skipped 1
```

`git diff --check` 退出码 0。覆盖率统计按单测流程跳过：本任务未指定覆盖率目标或 CI 覆盖率门禁。

## 变异验证

临时移除 `manualInputState` 内的 `ComposerRunning` 裁决块，保留测试和权限保护，执行下列命令，最后在 `finally` 恢复原文件。

```sh
LOOM_TEST_ISOLATED_CHILD=1 go test ./internal/server -count=1 -v -run '^TestManualInputState$'
LOOM_TEST_ISOLATED_CHILD=1 go test ./internal/server -count=1 -v \
  -run '^TestTerminalUnmanagedReplyState$/^codex$/^direct$/^transcript$/^keyboard$'
```

```text
MUTATION unit exit 1
--- FAIL: TestManualInputState
  reply_before_transcript_flush
  done_transcript_before_next_user_record
  stale_blocked_OSC
  replayed_blocked_dated_by_new_output
  stale_done_OSC
  claude_reply
  quiet_notification-only_CLI_is_still_running
MUTATION e2e exit 1
/api/attention and /api/terminals did not both become working within 2s
RESTORED core Working reconciliation
```

恢复后执行上述 Go 全包及 race 命令，全部复绿。确认了两类已修复缺陷：保留的 OSC 状态覆盖新回合，以及记录落盘前旧 transcript 状态覆盖新回合。

## 改动文件

| 文件 | 内容 |
| --- | --- |
| `internal/agent/providers/composer.go` | 复用输入框、运行提示、对话框识别 |
| `internal/server/generic_state.go` | 旧状态与当前屏幕的公共裁决、未回复问句 |
| `internal/server/terminals.go` | 公共未托管状态接入 |
| `web/js/sidebar.js` | 每秒一次共享观察 |
| `web/js/terminals.js` | 复用共享观察，保留 SSH 观察 |
| `internal/agent/providers/composer_test.go` | 9 个识别用例 |
| `internal/server/terminals_manual_state_test.go` | 20 个裁决用例及问句规则断言 |
| `internal/server/terminals_manual_reply_test.go` | 36 组私有 daemon 端到端验证 |
| `internal/server/program_status_chain_test.go` | 扩展已有 fake CLI 的可控画面 |
| `web/dev/test/sidebar-refresh.test.mjs` | 共享刷新周期及适用范围 |
| 本报告 | 命令、输出、根因、范围记录 |

## 未覆盖范围

- 已验证已有 fake CLI、原生解析器、实际 PTY 和两个 HTTP API；真实 Codex/Claude 二进制的落盘时延没有测量。本修复通过当前运行画面处理记录延迟。
- 已验证 Web 共享刷新调度及完整模型测试；Mac GUI 的各展示点实测留给 LD，本任务遵守不触碰 GUI 和真实终端的约束。
- 读屏失败时保留原有记录/信号状态；不支持 screen 操作的旧 ptyd、无法识别的 CLI 画面或其他引擎未验证 2 秒转换。
- 实机 `127.0.0.1:3432` 只做 GET 读取，当时手动 Codex 返回 done；截图发生时的实际 OSC/记录顺序未采集。上述根因由代码和可控回归链路确认。

## 第二轮：隐藏页、观察开销与 nodejs

### 范围和缺陷分析

- `web/js/sidebar.js:303`：隐藏时撤销 1 秒观察定时器，可见时立即读取一次。`refreshAgentTerminals`（`:333`）同时约束直接调用和在途 GET 的后续补读。首轮已有的 debounce 内可见性检查能拦住普通定时请求，本轮补全了共享入口和恢复时机。
- `internal/agent/providers/manual.go:178`、`:202`、`:276`：移除独立的解释器名称表，预筛选、解释器判定、入口参数解析统一调用 `classifyInterpreter`。支持 `node/nodejs`、已有 POSIX shell 和 Python 数字版本，统一路径、大小写和 `.exe` 归一化；`python-wrapper` 等名称不再与 Python 参数解析规则分叉。真实 `nodejs` 运行官方 Claude 入口路径形态的测试脚本，现可识别。
- `internal/server/terminal_observation.go:50`、`:71`：只复用显示查询的进程观察和屏幕。输入、输出、终端 PID 变化触发进程重扫；观察到的进程退出或更换 start identity 立即失效；静默进程树每 5 秒复查。屏幕还按行列尺寸失效。原生 transcript 每次照常增量读取，终端退出/删除时释放观察。
- `internal/server/terminals.go:326` 与 `internal/server/attention.go:127` 共用观察；投递、接管的 `unmanagedOf` 和实际权限检查继续查询实时进程/画面。新增测试确认：即使显示观察里还是 Working，投递前新出现的权限菜单也会被拒绝。
- 全量回归捕获一次快速通知未进入 waiting 的失败。确定性管道测试进一步证实：`internal/ptyd/server.go:1090` 原来在写完后才取 `InputAt`，CLI 可以先响应，使响应通知被判为已回答。现记录写入开始时间，成功后发布；失败写入保留原时间戳。这个公共入口同时覆盖逐键、粘贴和 HTTP 输入框。

### 性能采样

使用仓库内 `web/dev/perf/manual-terminals.mjs`，启动独立的 `argo serve --local` 和 ptyd。每次使用新私有 HOME/XDG、随机 loopback 端口，创建 30 个终端：20 个普通 shell、5 个 fake Codex、5 个 fake Claude。每个 CLI 先写 1000 行历史输出（约 94 kB）并停在等待状态；采样期间没有新输入输出。

预热 3 次 GET 后，以每秒一次的频率测 30 次 `/api/terminals`，再测 30 秒零 GET 的隐藏阶段。CPU 用独立进程 `/proc/<pid>/stat` 的 `utime+stime` 差分和 `getconf CLK_TCK`，**100% 表示一个 CPU 核**。HTTP 时延包含读取完整 JSON 响应。隐藏行为由正式 JS 测试验证，性能脚本中的隐藏阶段停止发 GET。

| 场景 | GET p50 | GET p95 | serve 平均 CPU | ptyd 平均 CPU |
| --- | ---: | ---: | ---: | ---: |
| 修改前 `bc46a3560`，可见轮询 | 382.20 ms | 400.75 ms | 1.97% | 41.16% |
| 最终二进制，可见轮询 | 10.11 ms | 16.92 ms | 2.43% | 0.47% |
| 最终二进制，隐藏零请求 | — | — | 0.10% | 0.30% |

主要开销在 ptyd 重建相同的历史屏幕，serve CPU 单独统计没有覆盖这部分。优化将重扫/重建限定到证据变化的终端；静默显示轮询不会每秒重建全部画面。最终可见阶段的 serve 单秒 p95 为 7.00%、最大 36.96%；30 秒里有两个窗口超过 5%，其余为 0–3.00%，均值为 2.43%。

测量命令（`argo-before` 在修改前构建，`argo-final` 从最终源码构建）：

```sh
timeout 120s node web/dev/perf/manual-terminals.mjs \
  --bin /tmp/tmp.cWbVkD1dNn/argo-before \
  --out /tmp/tmp.cWbVkD1dNn/perf-before-pair --samples 30
timeout 120s node web/dev/perf/manual-terminals.mjs \
  --bin /tmp/tmp.cWbVkD1dNn/argo-final \
  --out /tmp/tmp.cWbVkD1dNn/perf-final --samples 30
```

每次运行的 `result.json` 保存全部 1 秒 CPU 样本、进程 PID、时延统计和夹具参数；`serve.log` 为对应私有 daemon 日志。脚本用唯一 XDG 标记及进程 start identity 清理本次创建的进程，不接触用户 daemon。

### 正式测试与变异验证

新增正式测试涵盖：隐藏入口零请求、隐藏时停止 pending 补读、停止/恢复定时器和可见立即读取；解释器规则一致性与真实 nodejs；进程/屏幕观察的失效、静默复查、并发读取、退出清理、实时权限检查；输入与响应时间顺序及失败写入。

原有 36 组 Codex/Claude × 直接/wrapper × 三种来源 × 三种输入方式继续通过，最终 race 运行的 API 转换为 **10–44 ms**。新增真实 nodejs 的私有 daemon 用例由 waiting 转 working 为 **40 ms**，同样断言终端列表和 `/api/attention` 在 2 秒内一致更新。

```sh
go test ./internal/ptyd ./internal/server ./internal/agent/providers ./internal/sessions -count=1
```

```text
ok  loom/internal/ptyd            9.375s
ok  loom/internal/server          17.671s
ok  loom/internal/agent/providers 16.460s
ok  loom/internal/sessions        2.359s
```

```sh
LOOM_TEST_ISOLATED_CHILD=1 go test -race ./internal/ptyd ./internal/server ./internal/agent/providers \
  -run '^(TestTerminalInput|TestTerminalObservations|TestManualScreen|TestManualInputState|TestManualTerminalStateRules|TestTerminalUnmanagedReplyState|TestTerminalUnmanagedNodejs|TestInterpreterClassification|TestUnmanagedNodejsProcess|TestComposerRunning)$' \
  -count=1 -v
timeout 300s node --test web/dev/test/*.test.mjs
```

```text
ok  loom/internal/ptyd            1.073s
ok  loom/internal/server          10.621s
ok  loom/internal/agent/providers 1.087s
# tests 2243
# pass 2242
# fail 0
# skipped 1
```

变异均通过原地暂时回退核心逻辑、真实执行正式测试、最后恢复原文件完成；未放宽断言：

| 回退 | 测试命令的关键参数 | 实际输出 |
| --- | --- | --- |
| sidebar 恢复首轮版本 | `node --test web/dev/test/sidebar-refresh.test.mjs` | exit 1，3 个隐藏/恢复用例失败 |
| manual.go 恢复首轮版本 | `go test ./internal/agent/providers ./internal/server -run '^(TestInterpreterClassification\|TestUnmanagedNodejsProcess\|TestTerminalUnmanagedNodejs)$' -count=1 -v` | exit 1，规则一致性、真实 nodejs 进程、HTTP 端到端均失败 |
| 禁用静默进程和相同屏幕复用 | `go test ./internal/server -run '^(TestTerminalObservations\|TestManualScreen)$' -count=1 -v` | exit 1，10 个重复扫描/读屏子用例失败 |
| 恢复写完后取 InputAt | `go test ./internal/ptyd -run '^TestTerminalInput$' -count=1 -v` | exit 1，`response ... preceded InputAt ...` |

恢复后上述四包、race、完整 Web 测试均复绿；`git diff --check` 通过。覆盖率统计仍按未设置覆盖率门禁跳过。

### 本轮文件与覆盖边界

| 用途 | 文件 |
| --- | --- |
| 统一解释器规则 | `internal/agent/providers/manual.go`、`manual_test.go` |
| 显示观察与接入 | `internal/server/terminal_observation.go`、`terminal_observation_test.go`、`server.go`、`terminals.go`、`attention.go`、`generic_state.go` |
| 输入时间顺序 | `internal/ptyd/server.go`、`signals_test.go` |
| 端到端与诊断 | `internal/server/terminals_manual_reply_test.go`、`terminals_manual_test.go` |
| 隐藏页刷新 | `web/js/sidebar.js`、`web/dev/test/sidebar-refresh.test.mjs` |
| 可复现性能基准 | `web/dev/perf/manual-terminals.mjs`、`web/dev/test/e2e-suite-list.test.mjs` |
| 结果 | 本报告 |

性能数据覆盖静止等待 CLI 的 30 终端场景；10 个 CLI 同时持续输出的负载未测量。真实 nodejs 二进制已验证，Claude/Codex 应用仍为测试夹具；未操作 Mac GUI。静默进程树的无 I/O 变化最长 5 秒复查，新输入/输出及已观察到的进程退出即时使观察失效。
