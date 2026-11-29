# web/dev/perf — 可重复的交互性能基准

一条命令跑完，产物是一张汇总表（`summary.md`）和每个组合的原始 JSON。与
`web/dev/run-e2e.sh` 分开：它不是 e2e，不进全量 e2e，也不做断言；它测量
真实 Argo + ptyd + 4 个持续输出的 fake Agent 下的交互延迟。

```bash
# 两个引擎 × 三档网络 × 30 次
web/dev/perf/run-perf.sh

# 冒烟：10 次、跳过 soak
web/dev/perf/run-perf.sh --quick

# 只跑交互矩阵，不跑 20 分钟 soak
web/dev/perf/run-perf.sh --no-soak

# 指定组合
web/dev/perf/run-perf.sh --engines webkit --nets 85,jitter --iters 30
web/dev/perf/run-perf.sh --only switchWs,agentRow,echo --iters 30
```

`run-perf.sh` 会：

1. 用本工作树源码编译 `argo`（也可 `--bin` 复用已有二进制）；
2. 在 `sandbox.sh` 的私有 user/PID/network/mount 命名空间里用
   `--seed-live` 启动，线上 install/state/config 不会被写；
3. 经 `heavy.sh` 的机器级准入并 `nice -n 10` 运行；
4. 结束时再跑一次 live-guard。

## 场景

- 4 个工作区。A 里 4 个 managed fake Agent（50/100/150 行/秒，带 ANSI；
  第 4 个每 15 s 突发 2 s ≈2000 行/秒）和 2 个普通终端；B/C 各 1 个 Agent +
  1 个 shell；D 有 8 个 bash（一个终端一个 tab，各 3000 行回滚加结尾标记），
  只给 `tabWindow` / `tabAt` 用。
- `--only tabWindow`（台账 D59）：每次新开浏览器上下文，停在 A，等它自己的
  连接完成后切到 D；可见 tab 的画面一出现就打开第 3 或第 4 个 tab（交替），量
  到它的画面进入 xterm 缓冲区为止（`tab3`/`tab4`），同一次切换的点击 → 可见屏
  记为 `firstVisit`。加载次数 `--tab-loads N`（默认 12）。这个指标跟着各自的首
  屏走：首屏早的构建点击也早，所以同时报 `--only tabAt`：在切换后固定时刻
  （`--tab-at 0:700,85:1300,jitter:2000`，按网络档）打开同一个 tab，`tabAt3/4`
  从打开算起，`tabAtAbs3/4` 从切换点击算起。
- Chromium（Playwright headless shell）与 WebKit（WPE，见
  `run-e2e.sh --webkit` 的环境）执行同一套场景。
- 网络三档：`0`、`85`（固定 RTT 85 ms）、`jitter`（RTT 40–280 ms）。
  两个引擎都经 `delay-proxy.mjs`，保证可比；代理模型见文件头。
- 每项 30 次，报 p50/p95/max。冷启动每次新建 browser context（空 HTTP cache）。
- `warm`（缓存命中冷启动）：同一个 browser context 保留 localStorage 与 HTTP
  cache，先预热一次，再各 `--warm-starts N`（默认 20）次「窗口重载」（`page.reload`）和「重开」
  （关页面、新页面打开同一 URL）。从导航开始计：首帧（首个 rAF / FCP）、首个侧栏
  行、首个可见终端出画面、可输入（可见终端 io 已 open）、全部实时（列表、可见终端
  io、每个工作区的 Agent 事件流都已 open 且侧栏没有「状态未知」的托管 Agent），以及
  首个可见终端 io 之前创建了几条 WS。防闪探针（MutationObserver，从文档开始）记录
  启动过程中出现过的加载/空态文字、被移除的侧栏行/标签/窗格、缺席过一帧的窗格、焦点
  移动次数；Chromium 另报 CLS（WebKit 没有 layout-shift）。只跑启动场景：
  `--only warm`（或 `--only cold,warm`）不打开交互页。
  网络档可以写任意固定 RTT，例如 `--nets 0,85,250`。
默认每个引擎在 `net=0` 组合上再跑 20 分钟 soak，采样 JS heap、DOM 节点、WS 流量与 CPU。

两个只在 `--only` 点名时运行的场景（不进默认矩阵）：

- `bg`：Agent 输出、无人操作时的背景代价：每个 5 s 窗口的侧栏 render、
  `patch.*`、`browser.mutation/flushFrames` 速率，帧率与定时器迟到，Chromium
  下按文件的包含式 CPU；每次点击 Agent 行触发的侧栏 render 数、单次 render
  耗时；`#main` 的变更记录速率和 browser.js 观察者的每帧开销。
- `webgl`：多建一个工作区 D（20 个终端，前 2 个流式输出），依次显示一遍，
  超过页面 16 个 WebGL 上下文；比较最早与最后显示的终端的切标签、输出帧率
  和滚动帧率，并记录每个终端是否在用 WebGL。

## 采集

- 冷启动：ready、首个 Agent 行、首帧徽标（`badges`：3 个有 Agent 的工作区的列表已到且侧栏行显示 Agent 数）、可交互、WebSocket 数与全部打开时刻。
- 页面内：longtask、20 ms timer 迟到、输出风暴中的 rAF 帧间隔、按 socket
  的 WS 消息数/字节数；WebKit 没有 longtask，以帧时间和 timer 迟到代替。
- 输出端到端（outLatency）：从页面收到输出字节（WebSocket message 到达）到
  renderer 画出该行；另报 arrival→parsed、parsed→painted。标记由终端的行规程回显，
  不经过应用输入路径。
- `--click-timing`（默认关，N6）：把交互矩阵里的每次点击拆成输入延迟 / 处理 / 呈现
  三段（`web/js/clicktiming.js`）：引擎有 Event Timing 时报它的条目（只含 ≥16 ms 的事件），
  同时总是报页面自算的 `event.timeStamp` → 第一个捕获监听 → 最后一个冒泡监听 → 下一帧的
  rAF 回调（帧开始，绘制在其后，所以呈现段是下限）。Agent 行点击按同/跨工作区汇总进 `summary.md`，其余点击在 `clickTiming`。
- `--storm-trace`：在 scrollStorm 分段采一次 trace，按事件名统计 style/layout、
  frame、GPUTask、RunTask 的次数和耗时（只用于定位，不影响默认测量）。
- Node 侧：Argo / ptyd 进程树 CPU、负载下所有 GET 接口耗时（30 次）。
- Chromium：CDP CPU profile 按交互分段 + `Performance.getMetrics`；
  CDP tracing 尽力而为，headless shell 不产出事件时会在 JSON 里写明。

## 产物

```
<out>/combo-<engine>-<net>.json   每组合的原始样本
<out>/summary.md                  汇总表
<out>/summary.json                汇总原始数据
<out>/loomd.log                   沙箱内 Argo 日志
<out>/run.log                     运行日志
```

## 隔离与清理

- 运行目录自建 `sandbox/`，退出时 `chmod -R u+rwx && rm -rf`。
- 不调用 `/api/restore`：`--seed-live` 只复制数据结构，恢复会 resume 真实
  原生会话。
- 不在仓库或线上目录写任何东西；`XDG_CACHE_HOME`、`XDG_RUNTIME_DIR` 都在
  运行目录内。
