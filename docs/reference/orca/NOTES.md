# Orca 界面参考

- 版本：Orca v1.4.240（本机 `/srv/data/orca/releases/v1.4.240/squashfs-root/resources/app.asar`，package.json `homepage: https://github.com/stablyai/orca`）。
- 官网：https://onorca.dev ；仓库：https://github.com/stablyai/orca
- 设计变量与组件样式摘录：`tokens.css`（来源文件路径见其文件头）。
- 插件机制、固定源码证据及设备工具取舍：[R13 调研](plugins.md)。

## 许可证与复用

- Orca：MIT，`Copyright (c) 2026 Lovecast Inc.`（asar 根目录 `LICENSE`，README 徽章同为 MIT）。
- 可以复用代码和样式值：MIT 允许复制、修改、再分发，条件是在复制的文件或 NOTICE 里保留上面的版权声明和 MIT 许可文本。Loom 摘抄 CSS 或组件逻辑时，在文件头写「源自 stablyai/orca v1.4.240，MIT，Copyright (c) 2026 Lovecast Inc.」。
- 字体 Geist（`Geist-Variable-*.woff2`，Orca 打包内置）是 Vercel 的字体，许可证是 SIL OFL 1.1，可以随 Loom 一起分发，要附带 OFL 文本。Loom 需要时从 vercel/geist-font 官方发行包取，不从 Orca 包里抠。
- Orca 的 logo、图标和产品名属于商标范畴，Loom 不用。
- 本目录截图来自 Orca 官方仓库（README 与 onboarding feature wall），只作设计参考，不进 Loom 产品。

## 截图

| 文件 | 来源（raw.githubusercontent.com/stablyai/orca/main/…） | 内容 |
|---|---|---|
| `readme-hero-dark.jpg` | `docs/assets/readme-hero.jpg` | 深色主界面全貌，最有参考价值（右侧手机为移动端伴侣 app，可忽略） |
| `terminal-splits.jpg` | `resources/onboarding/feature-wall/tile-02.poster.jpg` | 终端分屏（⌘⇧D）与左侧工作区列表 |
| `tab-split-light.jpg` | `docs/site/public/docs/posters/tab-split.jpg` | 浅色标签栏特写：标签、末尾 ＋、分组标题行 |
| `tasks-board.jpg` | `.../tile-03.poster.jpg` | GitHub/Linear 任务表与侧栏里的 Agent 摘要 |
| `remote-ssh.jpg` | `.../tile-06.poster.jpg` | SSH 远程 worktree |
| `diff-annotate.jpg` | `.../tile-08.poster.jpg` | diff 审阅与批注 |

自己静态渲染尝试：把 `out/renderer/index.html` 在断网的 headless Chromium 里打开（所有请求指向黑洞代理，没有连接任何 Orca 实例），渲染器缺少 Electron preload 的 `window.api`，只显示「Orca hit a renderer error」，所以没有本地截图。官方截图已覆盖需要的界面。

## 布局结构（深色，自左向右）

```
┌ titlebar（红绿灯 + Orca + 侧栏开关 + ←→）┬──────────── 标签栏 36px ────────────┬ 右侧面板头 36px（图标页签）┐
│ 左栏 280px  bg #2a2a2a                  │ [⚹ Claude Co… ×][+]   ▶dev ⌄ ···   │ 资源管理器/搜索/Git/检查      │
│  Tasks / Automations / Mobile / Search  ├─────────────────┬──────────────────┤ 350px  bg #171717           │
│  WORKSPACES  ⚙ 📁 ＋                     │ 终端 pane        │ 第二个标签组       │ 文件树 22px 行                │
│  📌 Pinned 3                            │ （xterm）        │ 有自己的标签栏     │                              │
│  ● main  [primary]                      │                 ├──────────────────┤                              │
│  ◌ In progress 17                       │                 │ 下拆分 pane       │                              │
│   ┌ ● improve-readme ───────────┐       │                 │                  │                              │
│   │  ■orca  Jinwoo-H/improve-…  │ 选中卡片 │                 │                  │                              │
│   │  ⊙ ∧ · 𝕏 ✳  agent 图标行      │       │                 │                  │                              │
│   └─────────────────────────────┘       │                 │                  │                              │
│  ? ………………………………… ⊙ ⫼                  │                 │                  │                              │
└─ 状态栏 24px：各 Agent 账户用量条 · 刷新 ───────────────────────────────────────────────────────────────────────┘
```

- 工作区（worktree）列表在最左栏。顶部是全局入口（Tasks、Automations、Mobile、Search），下面「Workspaces」标题行右侧有筛选、添加文件夹和 ＋（新建工作区）。列表默认按 repo 分组（`groupBy: 'repo'`、`sortBy: 'recent'`），也可按状态分组（Pinned / In progress / In review / Completed，各带计数胶囊）。
- 工作区卡片：第一行是状态点 + 标题（任务名或分支名）；第二行是 repo 彩色徽标（方块 + 名称，8 种 repo 色）+ 分支名 + PR/检查状态图标；第三行可选：最近一条 Agent 消息摘要和相对时间（如「continue - Done. PR #5225 is green… 4h」），或一排 Agent 图标。当前卡片用 `foreground 10%` 底色 + 细描边，不用强调色。
- 顶部标签栏：每个工作区独立一套标签。标签固定宽 180px（≥1280px 时 220px），左侧是 Agent 图标或状态指示，标题截断，悬停出现 ×。末尾 ＋ 是 28×28 圆角按钮，点开是 288px 宽的菜单，直接列出可启动的 Agent（Claude、Codex……）和默认终端。标签栏右端是运行脚本（▶ dev ⌄）和 ··· 菜单。
- 终端分屏：一个标签内任意横竖拆分（⌘⇧D 等）；也可以把标签拖到另一组上，出现蓝色半透明落点框（`#3b82f633` 填充、`#3b82f680` 2px 描边）形成并排的「标签组」，每组有自己的标签栏。分隔条视觉 4px，可拖区域上下各延伸 5px，颜色 `#3f3f46`，悬停加亮。两个以上 pane 时，pane 顶部悬停出现 12px 拖拽把手「···」。非焦点 pane 整体降到 0.9 不透明度（140ms 过渡）。
- Agent 状态的呈现：
  - 标签上：工作中是黄色旋转圆环（`--agent-working` #edb200），等你回答是橙色问号（`--agent-question` 深色 #fe6e00），完成是绿色对勾（emerald-500 #00bb7f），失败/阻塞是红点（#fb2c36），空闲是 40% 灰点。后台完成但你没看过时，整个标签铺一层 `amber-500/10` 底色并显示琥珀色铃铛。
  - 左栏卡片：状态点 + 卡片内 Agent 图标行；卡片悬停弹出详情卡（分支、PR、端口等）。
  - 有进度时显示 16px 进度环（working 黄、attention 橙）。
- 右侧面板：默认打开，350px，`rightSidebarTab: 'explorer'`。顶部 36px 图标页签（文件、搜索、源代码管理、检查等），下面是文件树（根目录名 + 搜索/折叠/刷新/··· 工具按钮）。另有一种 40px 竖向活动栏（`w-10 bg-sidebar border-l`）。
- 底部状态栏：24px，`--card` 底色，上边框，12px 文字，放各 Agent 账户用量条（5h / 周）。

## 交互习惯（从源码类名与事件确认）

- 单击标签激活，双击标签重命名，中键关闭（固定的标签不关），拖动排序或拖到另一组拆分。
- 标签悬停出现悬停卡：标题、cwd、正在运行的程序（状态图标的 tooltip 延迟 200ms）。
- 标签过多时横向滚动，滚动条隐藏，两端 1.5rem 渐隐遮罩，并出现左右滚动按钮（24×20）。
- ＋ 菜单打开后直接列 Agent，选中即在当前工作区目录启动。
- 侧栏行和按钮的悬停态只换底色（`accent/50` 或 `worktree-sidebar-accent`），不加阴影、不位移。
- 动效统一 150ms、`cubic-bezier(.4,0,.2,1)`；尊重 `prefers-reduced-motion`（spinner 停转、进度环无过渡）。
- 默认主题跟随系统（`theme: 'system'`），深浅两套都有；用户日常是深色。

## 配色角色分工（深色）

| 角色 | 变量 | 值 | 用在 |
|---|---|---|---|
| 最底层背景 | `--background` | `#0a0a0a` | 窗口底、终端外围 |
| 栏/卡片 | `--card` | `#171717` | 标签栏、状态栏、标题栏 |
| 右侧面板 | `--sidebar` | `#171717` | 资源管理器等 |
| 左侧工作区栏 | `--worktree-sidebar` | `#2a2a2a` | 最左栏（比其他层更亮，是唯一「浮起」的栏） |
| 左栏悬停/选中 | `--worktree-sidebar-accent` | `#353535` | 行悬停、计数胶囊 |
| 编辑器 | `--editor-surface` | `#1e1e1e` | Monaco 区域 |
| 次级填充 | `--secondary` / `--muted` | `#262626` | 输入框、次按钮 |
| 强调底 | `--accent` | `#404040` | 菜单项悬停（多用 50%） |
| 边框 | `--border` | `#ffffff12`（白 7%） | 所有分隔线，1px |
| 输入框边框 | `--input` | `#ffffff26`（白 15%） | |
| 焦点环 | `--ring` | `#737373` | |
| 主文字 | `--foreground` | `#fafafa` | 激活标签、标题 |
| 次文字 | `--muted-foreground` | `#a1a1a1` | 未激活标签、元信息 |
| 主按钮 | `--primary` | `#e5e5e5` 底 / `#171717` 字 | 反色主按钮（不是蓝色） |
| 品牌/选中强调 | `--sidebar-primary` | `#1447e6` | 少量选中态 |
| 定位/链接蓝 | `--terminal-pane-locate` | `#54a2ff` | 定位 pane、链接 |
| AI 操作 | `--ai-action-accent` | `#a685ff` | AI 相关按钮 |
| 运行中 | `--agent-working` | `#edb200` | spinner、进度环 |
| 等待回答 | `--agent-question` / `-text` | `#fe6e00` / `#ffb96d` | 问号图标、提示文字 |
| 完成 | emerald-500 | `#00bb7f`（成功文字 `--status-success` `#86efac`） | 对勾 |
| 错误/阻塞 | red-500 / `--destructive` | `#fb2c36` / `#ff6568` | 红点、危险操作 |
| 未读完成 | amber-500 | `#f99c00`（10% 铺底） | 标签底色 + 铃铛 |

整体是 shadcn neutral 灰阶：界面几乎无彩色，颜色只留给状态（黄/橙/绿/红）、repo 徽标和少量链接蓝。

## Loom 应照搬的视觉规则

1. 灰阶分层，四层就够：窗口底 `#0a0a0a`，栏 `#171717`（标签栏、状态栏、右侧面板），左侧工作区栏 `#2a2a2a`（全界面最亮的一栏），编辑器 `#1e1e1e`。不用蓝灰、不用渐变。
2. 所有分隔线 1px `rgba(255,255,255,.07)`；输入框描边 `rgba(255,255,255,.15)`；圆角基准 10px，按钮和行 8px，小徽标 4px，胶囊 9999px。
3. 字体：界面 Geist（回退 -apple-system），正文 13px、标签/元信息 12px、徽标 10 到 11px，`letter-spacing: .01em`；分组标题 11px、600、大写、`letter-spacing: .05em`、次文字色。终端 14px，macOS 用 SF Mono。
4. 标签栏高 36px、`#171717` 底、下边框；标签固定宽 180px（≥1280px 时 220px，最小 72px）、内边距 6px、12px 字，标签之间只有 1px 右边框，不做圆角胶囊。
5. 激活标签：底色 `color-mix(in srgb, #fafafa 6%, #171717)`（约 `#242424`）+ 文字转白 + 底部 2px 白色下划线；未激活标签次文字色，悬停只变文字色。
6. 标签栏末尾 ＋：左外边距 8px、28×28、8px 圆角、次文字色，悬停 `#404040` 50% 底；点开直接列可启动的 Agent。
7. Agent 状态色固定：运行中黄 `#edb200` 旋转圆环（2px 描边、顶部透明、1 圈/秒），等待回答橙 `#fe6e00` 问号，完成绿 `#00bb7f` 对勾，错误红 `#fb2c36` 实心点，空闲 `#737373` 40% 小点。标签上 12px，侧栏 10px。
8. 后台完成未查看：该标签铺 `rgba(249,156,0,.10)` 底色 + 琥珀铃铛，看过即清除；不弹 toast。
9. 左栏宽 280px，右侧面板宽 350px，面板头 36px，状态栏 24px，侧栏行高 28px（紧凑 26px）、8px 圆角、悬停 `#353535`。当前工作区卡片：`rgba(250,250,250,.10)` 底 + 描边 `color-mix(#fafafa 18%, border)`，不用强调色描边。
10. 终端分隔条视觉 4px、颜色 `#3f3f46`、悬停加亮，可拖热区上下各多 5px；非焦点 pane 不透明度 0.9（140ms）；拖动拆分时落点显示 `#3b82f633` 填充 + 2px `#3b82f680` 描边、4px 圆角。
11. 主按钮用反色（`#e5e5e5` 底、`#171717` 字），不用品牌蓝；蓝色只用于链接和「定位到 pane」（`#54a2ff`）。
12. 滚动条细：12px 轨道、3px 透明边框、拇指为次文字色 28%，无圆角；标签栏滚动条完全隐藏，用两端 1.5rem 渐隐遮罩提示还有内容。

## 没有拿到的

- 本机静态渲染的界面截图（原因见上）。
- 标题栏、左栏卡片内部的精确像素间距只拿到了 Tailwind 类名级别（gap 6px、状态槽宽 20px 等），没有逐像素量过。
- 右侧面板每个页签的图标与顺序以 hero 截图为准，源码里没逐个核对。
