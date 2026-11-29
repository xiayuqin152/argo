# Mac 电脑操作：后台执行边界

远程 Agent 经现有 Argo 通道使用 `argo mac` / Mac MCP。电脑操作只走 AX 语义动作和按进程/窗口投递，不激活 App、不置前窗口、不移动系统光标、不通过剪贴板粘贴。原来的 L3 接管和“保存后恢复现场”已移除，`--allow-foreground` 明确报错。显式 `clip set` 和授权的 Mac 工具属于各自能力，不受电脑操作的执行器约束。

操作前检查用户最近一秒是否在用键盘或鼠标；目标 App 在前台时也暂停。后台键盘只使用当前桌面上、未最小化且已核验的准确窗口/元素原有焦点，不主动设 `AXFocused`、`AXMain` 或 `AXRaise`。密码框保护保持开启。按下一半的键/鼠标按钮总会释放，随后暂停剩余动作；已经投递的动作不能自动重试。

`mac open --in` 会调用共享的前台打开器，Agent/CLI 入口明确拒绝；页面上由用户点击“在 Mac 上打开”保留原行为。

`open <App>` 对已运行 App 直接返回 `pid`、`alreadyRunning:true`，不再触发 reopen。未运行时请求后台启动。打开 URL/文件和第三方 App 对输入的处理可能自行显示新窗口；要求与宿主完全隔离的任务应放在独立 macOS VM 中。虚拟显示器仍共用宿主光标和焦点。

## 后台像素单击（实验）

在 Mac 能力设置中开启“后台像素点击（实验）”，只持续到本次 Argo 退出。默认关闭；Mac 能力和辅助功能授权仍需开启。

- 只支持有准确 CGWindowID 的、在当前桌面上的后台窗口内左键单击；遮挡可用。最小化、其他 Space、右键/双击/拖拽暂不开放。macOS 26及以前，窗口覆盖屏幕坐标(-1,-1)时也拒绝，避免初始化事件误点内容。
- `click --win <id> x,y` 中的坐标是窗口内的点。截图坐标先除以截图结果的 `scale`；不用全屏坐标猜目标。
- 按 Cua Driver 的 MIT 配方生成 5 个按 pid/window 定址的事件。全部符号 `SLEventPostToPid`、`SLEventSetIntegerValueField`、`CGEventSetWindowLocation` 动态加载成功才投递。缺失返回 `unavailable`，没有 HID 或 public PID 回退。
- 本批移植事件投递层。Cua 的完整点击还会用私有 focus record 让目标窗口成为 AppKit key window，其源码记录过向用户窗口发 defocus 会导致键盘输入丢失。Argo 省略这些焦点准备和恢复步骤，AppKit 等窗口的接受范围需真机确认。
- 系统不确认 App 是否消费事件。成功结果 `feedback.status=dispatched, verified=false, retrySafe=false`，先按需读取 tree 或单窗口截图；不要重试点击来“确认”。此执行器尚待真实 Mac 上逐 App 验收。

## 减少观察开销

先 `windows --app <name>`，再 `tree <window> --max-nodes 200 --depth 8` 拿 ref；树默认最多200个节点，上限1200。截图始终限定一个窗口，默认长边最多1280像素；文字太小才 `--max-size 2560`，范围256–2560。CLI 用 `--json`、MCP 图片旁的文本返回实际 width/height/scale，不需要移动窗口到前台。

动作返回 `execution`（level/via/note）和 `feedback`。`setvalue` 读回完整文本并准确比较空格；相同值标记 `observed/verified:true`。其余输入标记已投递，未声称业务效果成功。不自动附加截图；已知执行结果先读反馈，需要观察才再请求树或图片。后续可参考 browser 的 interactive/root/diff，但本批不修改浏览器行为或加入截图基线协议。

Mac/手机菜单栏和页面 Agent 徽标在最后一次命令后继续显示30秒，覆盖 Agent 的推理间隔。活动命令期间一直显示；Mac和手机的页面徽标各自到期，互不续期。这只延长指示显示，不延长设备控制权或保活。`MacCapIndicator` 的短暂窗口描边是另一项视觉反馈；Dock 激活策略不随命令变化。

## 调研来源与覆盖

| 方案 | 核实到的能力与边界 | 许可/要求 |
| --- | --- | --- |
| [Cua Driver](https://github.com/trycua/cua/tree/c60458d9e2f75e2bdd7a5c167b7cb44123f7cad1/libs/cua-driver) | [mouse.rs](https://github.com/trycua/cua/blob/c60458d9e2f75e2bdd7a5c167b7cb44123f7cad1/libs/cua-driver/rust/crates/platform-macos/src/input/mouse.rs)、[skylight.rs](https://github.com/trycua/cua/blob/c60458d9e2f75e2bdd7a5c167b7cb44123f7cad1/libs/cua-driver/rust/crates/platform-macos/src/input/skylight.rs) 有按pid/window后台投递；显式desktop/foreground另走HID/warp。官方[台账](https://github.com/trycua/cua/blob/c60458d9e2f75e2bdd7a5c167b7cb44123f7cad1/libs/cua-driver/docs/action-support.md)列AppKit、Electron、Tauri、WKWebView的部分覆盖；SwiftUI、Catalyst、跨Space和最小化各有边界，游戏/HID-only不推广。 | Driver MIT；不引入AGPL perception或FSL Spaces/Bench。辅助功能/录屏；SCK路径macOS14+，私有ABI可能改变，27起坐标戳有变化。 |
| [Peekaboo](https://github.com/openclaw/Peekaboo/blob/69764083b16397845dc68b5c0ddb4f674290ae70/docs/automation.md) | 当前版本也有后台窗口投递与明确拒绝，foreground另行选择；paste有剪贴板事务。[AX动作分类](https://github.com/openclaw/Peekaboo/blob/69764083b16397845dc68b5c0ddb4f674290ae70/Core/PeekabooFoundation/Sources/PeekabooFoundation/AccessibilityActionPolicy.swift)说明AXPress也可能让App显示UI，AX不提供任意App的全局焦点保证。 | MIT；发行App/CLI macOS15+、Swift6.2+；辅助功能/录屏/发送事件权限。 |
| [OpenAI Codex/ChatGPT](https://developers.openai.com/codex/computer-use) | 官方明确macOS可在用户工作时执行后台任务；公开文档没有底层实现及完整App/窗口矩阵。API由调用方提供[driver](https://developers.openai.com/api/docs/guides/tools-computer-use/)，建议隔离环境。 | 闭源驱动不复制；Mac辅助功能/录屏。 |
| [Anthropic](https://platform.claude.com/docs/en/agents-and-tools/tool-use/computer-use-tool) | [参考实现](https://github.com/anthropics/anthropic-quickstarts/blob/4a4224bdf0e9cfb3332167b69c90457403813625/computer-use-demo/computer_use_demo/tools/computer.py)用xdotool控制Linux X11/Xvfb桌面；不是Mac后台驱动。 | quickstarts MIT；隔离Docker桌面不影响宿主。 |
| Orca | `native/computer-use-macos` 在 `recoverWindow` 激活/AXRaise，输入走cghidEventTap，paste写系统剪贴板；仅参考既有AX读树/SCK设计。 | MIT、macOS14+；Argo没有Orca依赖。 |
| [macOS-use](https://github.com/browser-use/macOS-use/blob/7bb5003f4a60a24cda9cf55daf63e5b14d15ee3b/mlx_use/mac/actions.py) | AXPress/设值可语义执行；context的focus_window执行AXRaise，还有AppleScript工具，无通用后台像素覆盖。 | MIT、Python3.11+、辅助功能；未公布最低macOS。 |

原生像素效果、TCC、键盘兼容、最小化/Space、多显示器、App自行弹窗必须在真实Mac验证。Linux验证纯策略/事件计划/中断/截图尺寸、CLI/MCP协议、页面徽标和Swift三段编译；这些验证不代替原生App行为验收。
