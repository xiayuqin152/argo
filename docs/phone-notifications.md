# Argo iOS 手机提醒

手机与自己的 Argo gateway 配对后，可在 Settings → Notifications 中为当前 host 开启 Agent Alerts。
授权由 iOS 管理；未开启时不会主动弹通知授权。提醒覆盖待回复、错误、完成、疑似卡住和预算提醒，
遵守会话的已有通知级别。正文仅状态，不含问题、聊天、答复、工作树名称或路径。
当前手机 Agent 目录之外的 `external:*` 会话库事件继续走已有 webhook，不发送无对应手机会话的 APNs。

这里使用自己的 Argo server 直连 APNs，复用现有 notify 事件、去重、持久 outbox 和退避。
没有 Persona 产品服务器、第三方推送中继、Hub、健康或私人助手依赖。

## Server 的本地配置

部署者需要自己的 Apple Developer APNs signing key，以及启用了 Push Notifications 的 app identifier。
这是运行前配置说明；本次实现没有登录 Apple、写运行配置、部署或发送真实通知。

Server 启动时读取 `ConfigDir()/apns.json`。Linux 默认为 `~/.config/loom/apns.json`，
显式 `XDG_CONFIG_HOME` 则位于其下的 `loom/apns.json`。文件和 `.p8` 私钥权限需要 0600，目录建议 0700。
私钥相对路径以配置文件所在目录为基准。缺文件时 APNs 关闭；配置错误会明确阻止启动。

```json
{
  "keyID": "YOURKEYID1",
  "teamID": "YOURTEAMID",
  "keyFile": "keys/AuthKey.p8",
  "topic": "dev.argo.ios",
  "environment": "sandbox"
}
```

`environment` 只能是 `sandbox` 或 `production`；`topic` 必须等于已签名 App 的 bundle identifier。
一台 daemon 当前只服务一个 topic/environment。App 注册值与配置不相同会被拒绝，不回退环境。
密钥仅在 server 本地文件读取，不接收 API 上传，不在任何日志/API 响应中输出。
生产 endpoint 为 `api.push.apple.com`，sandbox 为 `api.sandbox.push.apple.com`，均用 TLS HTTP/2。

## App 签名与生命周期

App 的 provider 环境与 Apple 签名 entitlement 使用不同取值：

| APNs provider / `ArgoAPNSEnvironment` | Apple `aps-environment` entitlement |
| --- | --- |
| `sandbox` | `development` |
| `production` | `production` |

移动工程须分别设置这两个值；Debug entitlement 的修复由独立手机仓库交付。
Server 注册协议继续使用 `sandbox|production`，不接受 `development`，不按 DEBUG 猜测或回退环境。
签名 profile 需要允许对应环境/topic；App 使用显式的 provider 构建值注册。
普通无签名构建只用于编译核验，不是可安装或可真实推送的签名产物。

最新 token 会对每个已开启的 host 单独注册；一个 host 失败不会跳过其他 host。
关闭或 forget host 会先 DELETE server 注册；离线或保存失败时保留凭证并显示可重试错误。
重新配对同地址/端口前也会先移除旧通知注册。注销完成后清掉该 host 的本地已展示和待展示提醒。
已撤销的 gateway 设备在发送前再次认证，下一次投递检查清掉其注册和 outbox。

token 更新会清空旧目标和队列并生成新的 registrationID；点击需要同时匹配本地的
host UUID、gateway device ID 和 registrationID。App 使用当前 server GET 目录再定位 workspace/run；
失效会话提示错误。陌生 push 不新增 host、不访问 URL、不回复/启动/重放会话 POST。
打开真实会话后，正常的可见性与 seen 行为仍由原 UI 处理。

APNs alert 的 expiration=0，设备离线不积压 Apple 侧提醒。本地发送失败按现有 outbox TTL/退避重试；
429/5xx/网络错误可重试，其他 4xx 终止本条，失效 token 移除整个旧注册。
Apple 已接受的系统提醒由 App 在下次关闭/注销/轮换时清理；registrationID 校验拒绝旧提醒点击。

## 最小主机契约

`PUT /api/notify/device` 与 `DELETE /api/notify/device` 位于已有 API auth guard 内，
保留 Bearer、Host、Origin 检查；另外必须提交当前配对设备的 `X-Argo-Device-ID` 和
`X-Argo-Device-Token`。设备身份取自这些凭证，不从请求 JSON 接收。

PUT JSON 字段为 `token`、`environment`、`topic`、`hostID`。`hostID` 是 App 保存的 host UUID，
仅用于点击路由；APNs token 为 32–512 个偶数位十六进制字符。environment/topic 必须与本地主机配置相等。
成功返回 `enabled:true`、`hostID`、`deviceID`、`registrationID`，不返回任何 token。
相同字段重复注册复用 registrationID，字段变化生成新值并清除旧 outbox；一台主机最多注册 32 个设备。
DELETE 无需 body，幂等返回 `enabled:false`，仅移除当前认证设备的注册。
缺少或无效的设备凭证返回 403；设备表读取失败返回 503；PUT 未配置 APNs 返回 503，
字段无效或 environment/topic 不匹配返回 400。外层 API guard 的认证错误仍按原协议返回。

手机聊天还要求 [API 文档](api.md) 中的 `bounded=1`、`recordOffset:blockIndex` 游标和 fileRefs 契约。
HTTP api/gateway proto 仍为 1，客户端须核对 `bounded:true` 与 `byteLimit:1048576`，不能只按版本号判断支持。
已核验兼容的主线基线为 `033df5c59f2a4dbc05e085ee5b2a3a31b5162761` 加本分支后端增量；
该基线自身尚无这些新增接口。没有已发布的最低 Argo 版本号；部署者须使用包含这些增量的构建。
独立公开手机仓库不包含私有 loom server 源码或历史。

合成 APNs 测试使用内存 pipe 的真实 HTTP/2 framing，不发送外部请求。
完整 iOS 编译、entitlement 签名、真实 APNs 和手机后台收取/点击由移动侧与部署验收提供。
本后端分支不包含这些验收结果，也不修改运行配置。
