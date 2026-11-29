# herdr 界面参考

## 是哪个项目、最近版本是什么样

herdr 官方组织是 GitHub `herdrdev`，官网 https://herdr.dev 。2026-10 起分成三个仓库：

| 仓库 | 是什么 | 最新版本（2026-10-31 查） | 许可证 |
|---|---|---|---|
| https://github.com/herdrdev/herdr-app | 桌面 GUI app「Herdr」：Rust + GPUI 原生窗口（Linux 需要 Vulkan），不是 Electron，也不是网页 | v0.1.10（2026-10-30） | Apache-2.0 |
| https://github.com/herdrdev/herdr-core | 后台运行终端的守护进程，命令 `hc`；关窗口、断 SSH 终端都不停 | v0.1.15 | Apache-2.0 |
| https://github.com/herdrdev/herdr | 原来的 TUI 版（现在官网叫「Herdr TUI」，https://herdr.dev/tui/ ） | v0.9.5（2026-10-14） | Apache-2.0 |

本机 `~/.local/bin/herdr` 是 0.9.0（TUI），`herdr-core` 是 `hc 0.1.14`。

最近的变化：主力产品从 TUI 转为原生桌面 app（官网首页 App 页签即 herdr-app，TUI 降为外链）。app 的界面全部由 layout（JSON，决定窗口里放什么）和 mod（JavaScript，绘制侧栏、标签栏、菜单等）组成，内置 layout 有 Herdr（默认）、Terminals、Herdr 98；官网演示里另有 Code（VS Code 式）、Board、Pasture 等「让 Agent 改出来」的外观。

非官方的同名项目不要混淆：penso/herdr-gpui（第三方原生客户端）、devswha/ovis（第三方网页客户端，原名 herdr web UI）、missuo/herdrm 等。

## 截图

| 文件 | 来源 | 内容 |
|---|---|---|
| `app-layout-herdr.png` | https://herdr.dev/ 首页 live 演示，look=`herdr` | 默认 layout：左侧 Spaces + Agents，顶部标签，卡片式 pane |
| `app-layout-terminals.png` | 同上，look=`terminals` | Terminals layout：无侧栏，顶部胶囊标签 |
| `app-layout-code.png` | 同上，look=`code` | VS Code 式：活动栏 + 资源管理器 + 编辑器，下方面板放 Agent 终端 |
| `tui-mock.png` | https://herdr.dev/tui/ 的 TUI 演示区 | TUI 版：spaces / agents 两段侧栏，顶部标签，pane 带标题框 |

官网的 live 演示是 HTML/CSS 复刻（`https://herdr.dev/live/herdr-look.css`、`herdr-look.js`），尺寸与 herdr-app 的 `defaults/layouts/main.json` 一致（侧栏 268px、品牌行 46px、标签栏 42px、pane 头 30px、pane 圆角 10px、内边距/间距 8px），可作为 app 真实界面的代理。截图在 1600×1000 headless Chromium 中渲染后裁剪，1x 像素。没有运行 herdr-app 本体（本机未安装，且需要桌面会话）。

## 布局（默认 Herdr layout，来自 `defaults/layouts/main.json` + mods）

```
┌ 侧栏 268px  chrome #101114 ───────────┬ 标签栏 42px  chrome，下边框 ─────────────────────────┐
│ ●●● [logo] Herdr            🔍 ⊟       │ [⚹ pricing page ◌ ×] [og tags ◌] [blog pass] [docs •] │ + Files Changes
│ Spaces                           +     │───────────────────────────────────────────────────────│
│ ▭ This computer          + ● ⌄         │ canvas #131518，padding 8，gap 8                       │
│ [W] website   main •  [Needs you]  选中 │ ┌ pane（bg #17191d，1px 边框，圆角 10）┐ ┌ pane ───────┐ │
│ [C] core      master • ◌               │ │ 头 30px：图标 名称 ~/cwd        ◌    │ │ 焦点 pane 边框│ │
│ ▭ macbook                + ● ⌄         │ │ 终端，JetBrains Mono 13.75/21.5      │ │ = accent    │ │
│ [E] extensions  main •                 │ │ padding 12×14                        │ │             │ │
├ Agents（上边框）               ≋        │ └──────────────────────────────────────┘ └─────────────┘ │
│ website                                │                                                       │
│ ⚹ pricing page        <1m ◌            │                                                       │
│ ⚹ docs nav       <1m [Needs you]       │                                                       │
├ 页脚 69px：Settings 等                  │                                                       │
└────────────────────────────────────────┴───────────────────────────────────────────────────────┘
```

- 侧栏上下两段：Spaces（按机器分组：This computer、macbook、vps，每组有 ＋ 新建 space 和连接状态点）和 Agents（汇总所有 space 的 Agent，按 space 分组）。两段默认各占一半（`weight: 1`，最小 90px）。
- space 行：18px 彩色方块头像（首字母、白字、5px 圆角）+ 名称 + 分支名 + 状态点/spinner，需要你时显示「Needs you」徽标。
- Agent 行：14px Agent 图标 + 标题 + 相对时间（`<1m`、`4m`）+ 状态。排序权重 blocked > done > working > idle；看过的 done 变 idle，但停留在 Done 分组直到你离开。
- 标签：圆角 7px 的「软胶囊」，激活时 raised 底 + 1px 边框，标签上也带状态 spinner/点。
- pane 是卡片：每个 pane 独立圆角边框，焦点 pane 边框换成 accent，pane 头显示 Agent 图标、名称、cwd 和状态。右上 Files / Changes 两个按钮打开右侧面板（默认隐藏）。
- 状态栏 28px（演示里有，main.json 默认不显示）。

Terminals layout：没有侧栏，顶部 48px 一行放 space 胶囊（`#1a1b1e`、16px 圆角）和整排圆角 15px 的标签胶囊（标签内 22px 图标底块 + 右上 7px 状态点）。Code layout：VS Code 配色 `#181818/#1f1f1f`、44px 活动栏、236px 资源管理器、35px 编辑器标签、`#0078d4` 激活条，下半部分是 Agent 终端面板。

## 配色（herdr-app 默认 graphite 主题，`src/settings.rs`）

app 只定义终端调色板，界面色由背景推导（`resolve()`）：

| 角色 | key | 值 | 推导 |
|---|---|---|---|
| pane / 终端背景 | `background` / `surface` | `#17191d` | 调色板 |
| pane 外的画布 | `canvas` | `#131518` | bg 混黑 16% |
| 侧栏、标签栏、状态栏 | `chrome` | `#101114` | bg 混黑 32% |
| 弹层 | `popover` | `#25272b` | bg 混白 6% |
| 激活标签、浮起块 | `raised` | `#2c2e31` | bg 混白 9% |
| 悬停 | `hover` | `#ffffff0e`（演示 css 为 `.055`） | |
| 选中行 | `selected` | `#ffffff17`（演示 `.09`） | |
| 边框 | `border` | `#ffffff18`（约 9.4%） | |
| 输入框 | `input` | `#ffffff24` | |
| 主文字 | `foreground` | `#eeeeef` | |
| 终端文字 | `terminal_foreground` | `#d2d4d9` | |
| 次文字 | `muted` | `#98999b` | bg→fg 60% |
| 弱文字 | `dim` | `#696a6d` | bg→fg 38% |
| 强调 / 焦点边框 | `accent` | `#96b2d7`（= ansi 蓝） | |
| 焦点环 | `ring` | `#aeaeb0` | |
| 选区 | `selection` | `#394454` | |
| 运行中 | `working` | `#e5c07b`（黄） | |
| 等你回答 | `blocked` | `#f0705f`（红橙） | |
| 完成 | `done` | `#76a8ff`（蓝） | |
| 空闲 | `idle` | `#696a6d`（灰） | |

ANSI（graphite）：`#45484f #dc8c95 #a6bd91 #d8be87 #96b2d7 #b5a2ce #8cbdc3 #d2d4d9 / #818793 #f0a5ad #bad5a2 #ead2a1 #b0cbef #cbb7e6 #a4d5db #f0f0f2`。其他预设：ink（bg `#111720`）、moss（`#151c19`）、paper（白底，状态色 `#9a6700/#c93c2c/#2f6fe4`）。

注意：官网演示 CSS 的状态色是另一套（working `#76a8ff` 蓝、blocked `#f2a33c` 橙、done `#4cc48c` 绿），和 app 源码不一致；以 app 源码为准，但 Loom 选状态色时可以参考演示那套更符合直觉的「蓝=运行、橙=等你、绿=完成」。

字体：界面 Geist 13px（标签 12.8px、侧栏分组标题 11 到 11.5px），终端 JetBrains Mono 13.75px / 行高 21.5px，关闭连字。

状态图标（`defaults/mods/agents/main.js`）：working 是 12px spinner（900ms 一圈，working 色）；blocked 是「Needs you」徽标（高 18px、5px 圆角、blocked 色 15% 底 + blocked 色 10.5px 600 字），紧凑处缩成 14px 方块「!」；done 是 7px 实心点；idle 是 7px 空心圆环（1.5px 描边）。

TUI 版（herdr.dev/tui 的 `/css/style.css`，`data-palette="herdr"`）：`--term-bg #0c0c0b`、侧栏 `#131312`、激活行 `#191918`、边框 `#252522`、文字 `#dedad0`、弱文字 `#5c5c55`、强调 `#4a9eff`、绿 `#52c97a`、黄 `#e6b84a`、红 `#e05a5a`；激活标签是实心强调色块配黑字。该页面默认用 catppuccin 调色（`#11111b` 底、`#313244` 边框），`tui-mock.png` 就是这套。TUI 的视觉语言是 1px 线框、无圆角、实心色块标签，和 app 的圆角卡片差别很大，Loom 只借它的信息结构。

## Loom 可借鉴的规则

1. 「先看谁需要你」：Agent 列表按 blocked > done > working > idle 排序，blocked 用文字徽标「等你回答」而不只是一个点；看过的 done 降为 idle 但不立即移位，避免列表跳动。
2. 状态图形四种形状各不相同（spinner / 徽标 / 实心点 / 空心环），色盲也能区分；Loom 的四态（运行/等待/完成/错误）同样一态一形状。
3. 画布比 pane 暗一档、侧栏和标签栏再暗一档（`#17191d` → `#131518` → `#101114`），pane 作为卡片浮在画布上：8px 内边距、8px 间距、10px 圆角、1px `rgba(255,255,255,.094)` 边框，焦点 pane 只换边框色。
4. 每个 pane 有 30px 头：Agent 图标 + 名称 + cwd（弱文字色）+ 右侧状态，比 Orca 的无头 pane 更容易分清哪个终端是哪个 Agent。
5. space 用 18px 彩色首字母方块区分，侧栏里一眼能认出工作区；Loom 的工作区栏可以照用。
6. 界面色由一个背景色推导（混黑 16%/32%、混白 6%/9%、文字按 60%/38% 插值），换主题只改一个底色和 ANSI 表。
7. 远程机器在侧栏作为分组标题出现（名称 + 连接状态点 + ＋），和本机工作区并列，与 Loom 的多主机需求一致。
8. 关窗口不结束终端，结束只来自关 pane/标签；这与 Loom v1.1 的 ptyd 设计相同，界面上不需要「后台运行」提示。

## 没有拿到的

- herdr-app 本体的真实截图（没装，需要桌面会话和 Vulkan）；用官网 HTML 复刻代替。
- GitHub releases API 被限流，版本号来自 `git ls-remote --tags` 和 CHANGELOG。
- TUI 截图是官网演示区，不是本机终端里运行的 herdr。
