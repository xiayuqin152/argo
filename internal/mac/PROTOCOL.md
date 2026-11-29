# Mac 宿主协议（loomd ↔ Mac 壳）

实现 docs/api.md v1.13 正式版。开发机 Agent 执行 `loomd mac …`（或 `loomd mac mcp`）→ 本机 control socket（方法 `mac.<op>`）→ `loomd serve`
→ 本协议 → Mac 壳。壳按「Mac 能力」开关放行、写审计、选执行层级。端口通道（`internal/channel`）也经本连接通知壳。

## 连接

- `GET ws://127.0.0.1:<端口>/api/mac/host`（经 v1.14 网关的 `http` 流到达），必须带 `Authorization: Bearer <token>` 和
  `Origin: http://127.0.0.1:<端口>`。只有 cookie 或 `?t=` 的连接被拒（401）：网页不能当宿主。
- 同一 loomd 只有一个宿主。新宿主连上后旧宿主先收到 `{"type":"replaced"}`，随后被关闭（close code 4000）；旧宿主上未完成的请求以
  「另一个 Loom 窗口接替了 Mac 能力」失败。被替换的窗口不要自动重连。
- loomd 每 20 s 发 WebSocket ping，10 s 内没有 pong 就断开。单条消息上限 16 MiB。全部是 JSON 文本帧。
- 壳未连接时 `loomd mac` 退出码 3。
- 宿主连上后，第一条消息为 `{"type":"channels","channels":[<internal/channel.Info>,…]}`，来自当前 Manager（空清单为 `[]`）。它先于此连接上的所有 `channel.open`/`channel.close` 请求。
  壳先删除本地已关闭、参数已变或带 `error` 的旧项，断开对应现有/待连接流；只恢复清单中与本机已批准 Spec 完全一致且当前权限允许的通道。
  未收到清单时不恢复本地 saved intent。新通道仍走独立的 `channel.open` 授权和 TCP 确认，不从清单自动授权。

## loomd → 壳

请求：

```json
{"id": 17, "op": "click", "args": {"ref": "e12"}, "caller": {"run": "<LOOM_RUN_ID>", "terminal": "<LOOM_TERMINAL_ID>"}}
```

- `caller` 用于审计（`agent:<run>`；都为空表示用户在终端里直接运行）。
- loomd 已校验参数（只会出现下表的键与类型），壳仍要按自己的策略（开关、目录排除、realpath）再判一次。
- 等待时间：默认 30 s；`screenshot`、`fs.*` 2 min。`allowForeground:true` 已停用，在开发机和壳侧均拒绝。
  超时或调用方中断后 loomd 发 `{"type":"cancel","id":17}`，壳应停止后续输入，已经按下的键/按钮先释放；之后的回复被忽略。
- `{"type":"replaced"}` 见上。
- `{"type":"activity","id":N,"op":"phone.tap","done"?:true}`（PM-03）：loomd 自己在用户设备上执行的 Agent 操作（手机工具走 adb 通道字节流，不是本协议的请求），供壳的菜单栏「正在操作」计数。
  按 `id` 计数，重复的开始/结束无效；宿主连上时（channels 清单之后）先收到仍在进行的操作，断开时壳清零。壳自己执行的请求不发这个帧。
- `{"type":"phoneControl","active":bool}`：`internal/phone` 的用户接管/控制事实按浏览器会话 owner 归属，只有该 owner 仍有页面连接才对其发布 true；最后一个同源连接断开发布 false，其他 owner 的页面不能延续 hold，接管权限本身不因此提前结束。显式交还、关闭手机通道立即发布 false；最后一次输入 30 分钟是无页面/设备事件的硬上限。宿主连上时重放所有 owner 的有效合并状态，断开时壳清除。它与 Agent `activity` 分开，供防休眠与 App Nap 使用。

| op | args | result |
|-|-|-|
| `status` | — | 开关、各项能力、系统权限状态（结构由壳定义，原样给 Agent） |
| `apps` | — | `{"apps":[{pid, name, active, hidden, bundleId?}]}`（`bundleId` 仅在有 bundle 时出现） |
| `windows` | `app?` | `{"windows":[{id, pid, app, title?, onScreen, bounds:{x,y,width,height}}]}` |
| `tree` | `target`（App 名/bundle/窗口 id）、`depth?` 1–50、`maxNodes?` 1–1200（默认200） | `{"tree":"<紧凑文本，可交互元素带 [ref=eN]>"}`（CLI 直接打印该文本） |
| `screenshot` | `target`（窗口）、`maxSize?` 256–2560（默认1280） | `{"png":"<base64>", "width", "height", "scale"}`，必须是 PNG，解码后 ≤ 8 MiB |
| `click` | `ref` 或 `x`+`y`（窗口内点坐标）、`win?`、`button?` left/right/middle、`count?` 1–3 | `{}` |
| `press` | `ref`、`win?` | `{}`（AXPress） |
| `setvalue` | `ref`、`value`、`win?` | `{}` |
| `type` | `text`、可选 `ref` 或 `x`+`y`、`win?` | `{}`；目标是密码框（Secure Input）一律拒绝 |
| `key` | `keys`（如 `cmd+s`、`Enter`）、可选 `ref`/`x`+`y`、`win?` | `{}` |
| `open` | `target`：http(s) URL、Mac 路径（`/…`、`~/…`）或 App 名（不含 `/`、`:`） | `{app,pid,alreadyRunning}`（App）；已运行不发reopen，未运行才以activates=false启动；URL/文件可能由App自己显示窗口 |
| `fs.ls` | `path` | `{"path":…, "entries":[{name, path, type, size, mtime, mode}], "truncated":bool, "hidden":int}` |
| `fs.stat` | `path` | `{name, path, type, size, mtime, mode}` |
| `fs.read` | `path`、`offset`（默认 0）、`length`（1–4 MiB，loomd 默认填 4 MiB） | `{"path":…, "data":"<base64>", "offset":…, "size":<整文件字节数>, "eof":bool}`；data 不超过 length，`size` 必填 |
| `fs.write` | `path`、`data`（base64，每段 ≤ 4 MiB）、`offset`、`total`、`upload`（本次上传 id）、`overwrite?` | 中间 ACK（每个未完成分段，loomd 不解析）：`{"path":…, "offset":…, "total":…, "upload":…, "complete":false}`；最终成功：`{"path":…, "size":…, "overwrote":…}`。按 upload 收集分段，`offset+len == total` 时原子替换；目标已存在且无 `overwrite` 时报错；空文件是一段空 data。 |
| `fs.find` | `path`、`name`（文件名通配符）、`maxResults?` ≤1000、`maxDepth?` ≤32 | `{"path":…, "results":[{name, path, type, size, mtime, mode}], "truncated":bool}` |
| `clip.get` | — | `{"text":"…"}` |
| `clip.set` | `text`（≤ 1 MiB） | `{}` |
| `channel.open` | 通道 Spec：`name`、`kind`（`from-mac`/`to-mac`/`adb`/`phone`）、`target?`（Mac 侧 `127.0.0.1|localhost|::1:端口`）、`port?`、`serial?`、`tcp?` | `{}`；壳记下 name→target 供网关 `attach` 使用并按主机持久化；带 `tcp` 的必须弹确认，拒绝时回错误；`to-mac` 由壳在本机 127.0.0.1:`port` 监听并用网关 `connect` 到开发机同端口；`adb` 先在 Mac 上 `adb start-server`；`phone` 只用于展示与审计 |
| `channel.close` | `name` | `{}` |

`open` 请求带 `in` 时在开发机和壳侧都明确拒绝，避免调用页面专用的前台打开器；页面用户入口保留。

电脑输入成功结果包含 `execution:{level,via,note}` 和 `feedback:{status,verified,retrySafe:false}`。AX设值的原文读回相同才 `status:observed,verified:true`；其他为 `dispatched,false`。投递后失败会明确提示先观察，不要自动重试。像素单击需要设置中开启本次实验、准确窗口和窗口内点坐标；当前只支持左键单击，窗口被遮挡可按窗口投递，最小化/其他Space拒绝。键盘需要准确 ref/win 和已有焦点；用户正在输入或目标App处于前台时暂停。电脑操作不写系统剪贴板；显式clip能力另行授权。

文件路径只会是绝对路径或 `~/` 开头；整文件上限 32 MiB 由 loomd 分段保证。

## 壳 → loomd

回复（同一 `id`）：

```json
{"id": 17, "result": {}, "effect": "L1", "escalation": ""}
{"id": 18, "error": "需要在前台操作，用户拒绝了", "code": "denied", "effect": "L2", "escalation": "L3"}
```

- `effect`：实际执行层级（`L0`–`L3`，或 `vm`）；`escalation`：本步需要/发生的升级（如 `L3`）。两者 ≤ 32 个 `[A-Za-z0-9:._-]`，否则整条回复判无效。
- `code`：`usage`（参数不对，退出码 2）、`off`（Mac 能力或该项能力已关闭，退出码 3）、`unavailable`（通道正在打开/恢复，退出码 3）、`denied`、`takeover` 或空（退出码 1）。
- 事件（无 `id`）：`{"type":"macActivity", …}`、`{"type":"status", …}` 原样转发给页面（≤ 64 KiB），用于总开关变化、前台接管开始/结束。

## loomd → 页面：`GET /api/mac/events`（WebSocket，常规鉴权）

- 连上先收到 `{"type":"host","connected":bool}`，宿主上线/下线时再推。
- Agent 每次调用推两条：`{"type":"macActivity","id","run","terminal","op","target","at"}`，结束时同样字段加 `done:true, ok, effect?, escalation?`；两条 `id` 相同（loomd 分配）。
  新页面在 `host` 之后先收到仍在进行的调用（开始那条）。壳转发来的 `macActivity` 回显没有 `id`，页面不据此计数。
- 页面也收到同一条 `{"type":"phoneControl","active":bool}`；新页面在运行中调用之后收到自己 owner 的有效快照。最后一个同源 socket 断开立即把该 owner 的 effective 状态改为 false，重连后按仍存在的接管事实和新快照恢复；显式交还或硬上限到期后不会复活。
- 壳发来的 `macActivity`/`status` 事件原样转发。跟不上的页面被断开，重连后重新拿 `host`。

## v1.47 设备桥、流式工具与通道观测

- `channel.open` 的 kind 另有 `hdc`（name=hdc,target=127.0.0.1:8710）和 `usbmux`（name=usbmux,target=/var/run/usbmuxd）。adb 固定 name=adb,target=127.0.0.1:5037；三种设备桥同时受 channels/phone 策略约束。其他 from-mac 仍仅允许回环 TCP（含 `[::1]:PORT`）；不能把任意 Mac Unix socket 作为目标。
- `device.status {}` → `{adb:{…},hdc:{available,running,path?,version?,error?,environment},usbmux:{available,path,protocol,pairRecords,error?}}`，受 phone 策略约束。
- `device.pair-record {pairRecordID}` → `{}`，仅内部代理使用；phone 策略外再单独确认读取配对密钥，默认拒绝，允许仅本次连接会话有效。Mac 的 usbmux 流本身也解析 plist（每帧最多 1 MiB），不依赖开发机代理是否调用过此内部 op；ListDevices/Listen/Connect/ReadBUID 无配对密钥确认，ReadPairRecord 必须经确认，其他写配对记录操作拒绝。Connect 后转入设备原始字节流。
- `run {tool:string,argv:string[],timeoutMs:int}` → `{exitCode:0…255,warning?:string}`，受 tools 策略约束（默认 always，允许所有已安装工具；可改为 off/ask/session）。`status`/状态事件携带 `allowAllTools` 和前台免确认开关 `unrestricted`。`allowAllTools=true` 时，绝对路径直接解析，名称按 Mac 进程 PATH 的绝对目录及系统/Homebrew 目录顺序查找；false 时只在用户允许列表内匹配。已有自定义工具列表升级后继续限制，已保存的关闭/询问档位保持。argv 最多 256 项、合计 ≤64 KiB，无 NUL，按数组传给绝对可执行文件，不经过 shell。timeoutMs 为 1…3600000，CLI 默认 600000；loomd 的 RPC deadline 另加 65 秒供用户确认。
  host 先推零个或多个输出帧，每个 `data` 是 ≤16 KiB 的二进制 base64：
  ```json
  {"type":"run-output","id":17,"seq":1,"stream":"stdout","data":"aGkK"}
  ```
  loomd 校验 op/序号/大小，将块交给 control CLI 并等其消费确认，再回：
  ```json
  {"type":"run-ack","id":17,"seq":1}
  ```
  leader 退出后输出排空宽限为 250 ms；仍未 EOF 的读端以非阻塞轮询停止并关闭，不等待脱离会话/进程组的后代。结果可带 `warning`（「有子进程仍持有输出或输出未排空，已关闭输出管道」），CLI 写 stderr，Mac 审计写 warning；超时/取消仍返回原错误码，消息带该提示。
  Mac 电脑输入边界拒绝宿主进程自身的 AXPress/设置值/文字/按键/坐标动作；本协议的权限卡片只能由用户确认。
  每个请求 stdout/stderr 共用一个 credit，seq 从 1 严格递增；最后一块确认后，host 用普通同 id result 回复退出码。确认等候最多 30 秒；输出错误、无消费者或取消都结束该进程组。`cancel` 同时取消确认等待和进程；总开关关闭用 `off` 返回退出码 3。
  本地 control 的中间响应形状为 `{id,chunk:{seq,stream,data}}`，CLI 消费后发送 `{streamAck:seq}`；最终是原有 Response。普通 `control.Call` 遇到 chunk 显式报需要流式接收端。
- host 事件（无 id）：`{"type":"channels-revoked","scope":"all"|"phone"}` 同步撤销开发机通道；`status.state.enabled=false` 同样触发全关，开发机不得仅向页面转发。
- host 每 2 秒可推 `{"type":"channel-stats","channels":[{"name":"…","state":"ready"|"opening"|"error","conns":0,"bytesIn":0,"bytesOut":0,"lastError"?:"…"}]}`。只接受当前宿主、最多 32 条、事件 ≤64 KiB；开发机只用 Mac 字节/连接计数更新 to-mac，其他种类由开发机计数；初始/重连 state=restoring，直到实际恢复被观测。断开/恢复中的 conns 输出 0，字节累计保留。
- Mac 执行中断连、被另一窗口接替、未连接，以及 off，loomd 均返回中文错误、退出码 3。状态/字节是运行事实，不授予权限；恢复仍需精确已批准 Spec 和当前策略。
