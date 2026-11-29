# R13：Orca 插件机制与 Argo 设备工具的取舍

2026-11-12。需求来源是项目 backlog 的 R13：先确认 Orca 的插件机制，再决定 Argo 如何支持设备工具的安装、启停和独立更新。

结论：Orca 有完整的命令、面板和事件插件运行时。Argo 当前设备需求沿已有 `devicetools` 版本化工具注册表实现；设备更新、配置和授权共用现有 API。第三方 JavaScript 面板运行时是另一项尚未实现的能力，本次调研没有把它算作设备工具已经具备的功能。

## 固定来源

本次读取本地 `repos/orca/main` 的 `fcf55f2d68d678c4e41df4d6c18149190cb0cd37`，上游为 [stablyai/orca](https://github.com/stablyai/orca/tree/fcf55f2d68d678c4e41df4d6c18149190cb0cd37)。旧版 asar 解包目录本次不可用，因此以下结论只对应这份源码，没有冒称复核旧版打包产物。未运行或修改 Orca，没有复制其实现代码。

| 事实 | Orca 源码证据 |
|---|---|
| 清单有身份、版本、引擎/API 版本、入口、能力及贡献点 | `examples/plugins/hello-orca/orca-plugin.json`；`src/shared/plugins/plugin-manifest-fields.ts` |
| 贡献点包括命令、HTML 面板、工作区/Agent 事件 | `examples/plugins/hello-orca/orca-plugin.json` 的 `contributes` |
| 能力由桌面和远端共用的函数检查，默认拒绝；面板只能调用更窄的宿主方法集合 | `src/shared/plugins/plugin-capability-gate.ts` |
| 安装同一身份的新版本若增加能力，旧授权不能直接套用；启用与授权共用写入口 | `src/main/plugins/plugin-enablement.ts` |
| worker 按需启动，有并发上限、取消、重启策略和空闲回收 | `src/main/plugins/plugin-worker-manager.ts` |
| 面板使用受限 iframe/CSP；宿主退出或 renderer 崩溃后撤销会话，异步打开不能复活旧面板 | `src/shared/plugins/plugin-panel-shell.ts`；`src/main/plugins/plugin-panel-owner-lifecycle.ts` |

这些机制说明通用插件需要同时承担脚本宿主、IPC 权限、面板隔离和进程生命周期。仅增加一个 `main` 字段或执行任意下载脚本，并不能完成这个运行时。

## Argo 当前已经覆盖的设备插件行为

| 用户行为 | 现有实现 |
|---|---|
| 按稳定 ID 查询版本、来源、是否可用 | `internal/devicetools/registry.go` 的 `Plugin`、`Registry` |
| 使用版本化目录及已校验的工具包 | `internal/devicetools/devicetools.go`、`download.go` |
| 检测更新，下载后启用指定版本 | `internal/devicetools/manifest.go`；`internal/server/device_tools_api.go` |
| 启用/停用、指定本地工具路径，配置错误明确返回 | `internal/devicetools/settings.go`；`PUT /api/device-tools/config` |
| 更新与配置继续走用户授权 | `internal/argocli/protocol.go` 中设备工具写 API 的 `WriteGlobal` 能力 |
| 在设置界面管理工具 | `web/js/device-tools.js`、`settings.js` 及 `GET /api/device-tools` |

已有回归 `internal/server/device_tools_api_test.go::TestDeviceToolsCheckInstallActivateAndDisable` 覆盖检查、安装、激活、停用与未授权写请求。这里引用既有代码和测试契约；本次文档调研没有执行新测试。

## 本次决定

设备工具扩展继续接入现有注册、版本目录、更新、设置与授权入口。原生协议可标记为内置能力；需要外部工具时，工具来源、版本、平台、可执行路径及缺失原因必须真实呈现。新增 iOS 截图后端的工具分发和真机适配分别验收，不能因为 usbmux 内置就声称所有 iOS 服务都已可用。

不增加第二套安装器、常驻插件主管或重复权限系统。需要短命工具进程时，由发起操作的既有 owner 负责取消并等待退出；这也保留当前资源生命周期要求。

若后续明确需要第三方命令或 HTML 面板，范围应包含清单及 API 版本、宿主能力授权、脚本/面板隔离、来源与升级规则、退出撤销和资源回收，并沿 Argo 现有工作区与主机边界设计。当前未实现这些通用贡献点，也没有把它们写成已交付功能。

R13 的“调研并明确取舍”到此有固定源码证据。设备安装、启停和独立更新已有实现；通用 JS/UI 插件运行时保留为独立需求，不以本次调研创建空框架。
