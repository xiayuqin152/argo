# 本机 Mac 资源采样

监控弹层「机器」标签里的「本机 CPU / 本机内存 / Argo」和本地项目窗口底栏机器项（D71）
的读数，来自 Mac 壳自己的只读采样，和开发机上的 `/api/host/resources` 是两套数据
（`web/js/hostmon-model.js` 的 `localDetails` / `barReading`）。界面上只放用户可理解的
指标范围与更新时间；API、公式和边界放在这里。

## 数据来源与口径

### 系统 CPU

- API：`host_statistics(mach_host_self(), HOST_CPU_LOAD_INFO, …)`。
- 读取 `CPU_STATE_USER/SYSTEM/IDLE/NICE` 的累计 ticks；用相邻两次可见采样的
  delta 计算 `(busy delta) / (total delta) × 100`。
- 范围：0–100，全部逻辑核心合计。
- 第一次采样没有前值、读取失败或间隔超过 90 s：这一次的 CPU 为未知，不显示 0，
  不沿用旧值。没有前值但计数器可读时（首次、隐藏超过 90 s 后恢复、最后窗口关闭
  后重开），0.5 s 后补读一次作为第二个点，CPU 立即补上，见下文「采样与生命周期」。

### 系统内存

- 总量：`ProcessInfo.processInfo.physicalMemory`。
- 页统计：`host_statistics64(mach_host_self(), HOST_VM_INFO64, …)` 与
  `host_page_size`。
- 可用 = `free_count` + `inactive_count`（乘以 page size，最后 clamp 到物理
  总量）；已用 = 物理总量 - 可用；百分比 = 已用 / 物理总量。
- SDK `mach/vm_statistics.h` 明确说明：`speculative_count` 已经包含在
  `free_count` 中，因此**不再重复加** `speculative_count`。
- 这是 Argo 的明确口径，不等同于 Activity Monitor 的“Memory Used”；后者还会
  按 App Memory / Wired / Compressed 等分类展示。用户需要精确对照时以
  Activity Monitor 为准。

### Argo 主进程 CPU

- API：`getrusage(RUSAGE_SELF)` 的 `ru_utime + ru_stime`。
- 这是进程的活跃累计 CPU 时间；相邻两次采样的 delta / wall time × 100，
  即“占单核百分比”，多线程时可超过 100。
- **不使用** `MACH_TASK_BASIC_INFO.user_time/system_time` 计算 CPU：SDK
  `mach/task_info.h` 明确标注这两个字段是 *terminated threads* 的时间，会遗漏
  当前活跃的主线程/UI 线程。
- 最终 Mac CI 有真实 Darwin 活跃线程测试：启动一个持续计算的线程，在它仍
  运行时读取 `getrusage` 差值，要求增长超过阈值。

### Argo 主进程 RSS

- API：`task_info(mach_task_self_, MACH_TASK_BASIC_INFO, …)` 的
  `resident_size`，只取 RSS，不取其中的 CPU 时间字段。
- 范围：仅 Argo 主进程。WKWebView 的 WebContent 是独立进程，公开 WebKit API
  不暴露它的 pid，因此不汇总、不伪造进程族 RSS。
- 失败时该字段未知（不显示 0）。

## 采样与生命周期

- `HostResourceCenter` 单例持有一个共享 `LocalResourceSampler`；所有窗口共用，
  不存在每个窗口各自采样。
- 页面沿用 v1.26 的可见性节奏：页面可见时每 30 s 发一次 `hostResources`，
  隐藏时暂停；本机采样只随该请求发生，没有常驻采样 timer。
- 补读：`LocalResourceSampler.needsCPUPrime` 为真（最新快照没有 CPU，但已有前值）
  时，`HostResourceCenter` 在 0.5 s 后（`Task.sleep`，不是常驻 timer）再读一次并
  push；补读本身不会再触发补读，计数器读取失败时 `needsCPUPrime` 为假，不会每次请求
  都多读。此前首次/隐藏恢复后要等下一个 30 s 才有 CPU，会长时间显示
  「本机 CPU —」。
- 本机采样在远端 fan-out 之前完成并立即 push，因此开发机请求超时/断线不会
  拖住本机状态；远端结果稍后到达时再 push 一次。
- 最后窗口关闭：重置 sampler、清空远端 cache、bump generation，旧的在途远端
  请求完成后被 generation guard 丢弃，不会污染新窗口。
- 应用退出：`HostResourceCenter.stop()` 同样清理并 invalidate 在途结果。
- 失败/不可用：native payload 的 `local` 为 `null`，页面显示“本机 状态未知”；
  不显示 0，也不复用旧样本。

## Native message

`loom:native` 的 `hostResources` 载荷：

```json
{
  "type": "hostResources",
  "hosts": [ ... existing dev-machine rows ... ],
  "local": {
    "cpu": { "percent": 12.5 },
    "memory": {
      "totalBytes": 34359738368,
      "availableBytes": 17179869184,
      "usedBytes": 17179869184,
      "usedPercent": 50
    },
    "argo": { "pid": 1234, "cpuPercent": 2.5, "rssBytes": 123456789 }
  }
}
```

`local` 为 `null` 表示本机读取失败；字段缺失表示该子项不可用。普通浏览器没有
`local` 键，因此只显示 server 的 host 行，不会伪装本机资源。

## 权限与限制

- 只用公开 Darwin/Foundation API；无 shell/ps 循环、无全盘遍历、无
  Accessibility 权限、无私有 API、无远程控制权限。
- 不依赖 Mac 能力总开关；关掉 Mac 能力后仍可显示本机资源。
- 首次 CPU 由 0.5 s 后的补读给出（跨度很短，数值是这半秒的占用，随后每 30 s 刷新
  为 30 s 区间的平均）。
- 隐藏不足 90 s 后恢复时，首个 CPU 是跨隐藏区间的平均；超过 90 s 时该次未知，由补读
  在 0.5 s 后补上。
- 本机物理内存口径与 Activity Monitor 可能不同；界面只显示简要值。
