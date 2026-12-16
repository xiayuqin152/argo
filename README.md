# Argo

Argo 是一款 Mac 开发工作台。可以直接使用本机的项目、终端、Agent 和浏览器，也可以连接独立运行的 Linux 服务。

## 下载与安装

系统要求为 macOS 14 或更高版本。Apple Silicon 用户从 [GitHub Releases](https://github.com/xiayuqin152/argo/releases/latest) 下载 `Argo-macos-arm64.dmg`，打开后把 Argo 拖入「应用程序」。也可以解压同架构的 ZIP。首次启动如被系统拦截，在「系统设置 → 隐私与安全性」中选择「仍要打开」。

正式包使用固定证书签名，支持从应用菜单检查并安装更新。「关于 Argo」可以查看签名类型。Intel Mac 使用 `amd64` 构建，当前正式发布流程只生成 Apple Silicon 包。两个架构都可以[本地构建](#本地构建)或使用 [mac Actions](https://github.com/xiayuqin152/argo/actions/workflows/mac.yml) 的手动验证包。验证包使用临时签名，只能手动换包，macOS 可能要求重新授权。

## 从本地开始

选择「本地」，添加项目时指定一次目录。首个工作区名为 `default`。选中工作区后，侧栏的铅笔按钮会沿用它当前的目录。已有的工作区名、终端和分栏保留原样。

| 工作方式 | 适合的场景 | 主要操作 |
| --- | --- | --- |
| 会话 | 连续提问，读长回答，跟进并行任务 | 本人消息靠右，助手回复和工具过程靠左。展开工具摘要看细节，点侧栏任务看执行记录。 |
| 终端 | 直接操作 CLI，调试命令，使用交互式程序 | 保持原始终端输入。历史里的代码改动默认折叠，可以展开或在设置中关闭折叠。 |

默认打开终端模式。侧栏顶部可以切换工作方式。在会话模式下按 ⌘F，留空可以浏览自己问过的问题，输入关键词可以搜索双方的消息。切换时保留会话进程和分栏。新会话草稿按主机、工作区和目录保存。「新建终端」和启动菜单仍可单独使用。Agent 操作浏览器时，可以在旁边的小窗观察，按需展开或接管。

本轮子任务默认在回答下方合为一行。展开可看各项进度。同一轮追发给同一个子代理只计一次，派发记录分别保留。终端模式下，侧栏只显示数量。

新会话支持粘贴、拖入或选择图片，可以只发图片。发送前可放大预览或移除。按发送后，Argo 先确认目标主机支持带图启动，再将图文作为一条消息投递。

### Linux 单机使用

已安装 `argo` 时，可以只在 Linux 本机运行。下面的命令仅在回环地址提供页面，网关和 Tailcat 保持关闭。

```sh
argo serve --local --daemon --port 3430
argo status --json
```

在这台机器的浏览器中打开 `http://127.0.0.1:3430/`。需要登录时，用同一用户执行 `argo token`，把 `http://127.0.0.1:3430/?t=<口令>` 中的占位符换成输出的口令后打开。如果启动时指定了 `--token-file PATH`，取口令时也传入相同参数。`argo stop` 停止页面服务，已有终端继续由 ptyd 持有。需要连接 Mac 时，先停掉单机服务，再按下文配对。

## 连接远程

Mac 包只携带本机使用的运行时。每台 Linux 主机独立安装、配对和更新。多台 Mac 可连接同一台主机，连接或重连不会替换主机上的服务。

### 已安装服务

在远程终端执行 `argo pair`。如果还没有运行中的服务，该命令会按默认模式启动服务。只需要文本码时可加 `--no-qr`。在 Mac 的「添加远程」里粘贴一次性配对码，也可以从剪贴板读取二维码截图。配对码 10 分钟内有效，请保密。已有配对继续使用原凭据。

无法直连时执行 `argo pair --transport tailcat`，在 Mac 上选择 Tailcat。已配对的主机可执行 `argo tailcat code`，在编辑主机时切换连接方式。两条命令都会启用 Tailcat。详见 [Tailcat](docs/tailcat.md)。

### 首次安装 Linux 服务

使用运行服务的普通用户在 Linux 主机上执行。安装器根据架构选择同一版本的 `argo-linux-amd64` 或 `argo-linux-arm64`，用脚本内的 SHA-256 校验后运行 `setup`。

```sh
curl -fLsS --proto '=https' --proto-redir '=https' -o argo-install.sh \
  https://github.com/xiayuqin152/argo/releases/latest/download/argo-install.sh
sh argo-install.sh
```

首次安装建立 `~/.local/bin/argo` 和 `argo-cli` 链接、启用用户级自启动并打印配对码。若命令不在 PATH 中，直接使用 `~/.local/bin/argo`。需要中继时执行 `sh argo-install.sh --transport tailcat`。`sh argo-install.sh --proxy URL` 会用该代理下载程序，并把代理保存到这台 Linux 主机的 Argo 配置。安装脚本本身的下载使用当前 shell 的网络设置。`sh argo-install.sh --help` 可以离线查看所有参数。

离线安装请从同一条 Release 取得安装脚本和对应架构的文件。以下示例适用于 x86_64，aarch64 使用 `argo-linux-arm64`。

```sh
sh argo-install.sh --binary ./argo-linux-amd64
```

如果主机上缺少 ripgrep（`rg`），Linux 服务启动后会在后台下载安装，不影响配对。离线时可在上面的命令后加 `--rg-tarball PATH`，指定与主机架构匹配的官方 musl 压缩包。固定版本和 SHA-256 见 [rgdist](internal/rgdist/rgdist.go)。

自启动优先使用已开启 lingering 的 systemd 用户服务，其次使用 crontab。两者都不可用时，安装会在配对前停下。如果安装链接已经建立，修复问题后执行 `~/.local/bin/argo setup`，重新传入原来的代理、连接方式、主机地址和离线依赖参数，省略 `--binary` 及其路径。

### 更新与回退

从 1.0.95 及更早的 Linux 服务升级时，如果用过内嵌编辑器，请先保存其中的文件，在旧版本仍可用时执行 `argo vscode stop`，再更新服务。已经升级的主机可用 `argo doctor` 检查旧编辑器是否仍在运行。若有提示，确认所有窗口都已保存后，使用保留的旧版可执行文件运行 `vscode stop`。这一步只涉及原先的编辑器，独立的终端继续运行。

在 Linux 主机上执行更新。在线检查使用 Release 的 `argo-linux.json`，安装前核对对应架构的摘要、版本、build 和提交号。

```sh
argo update --check
argo update
argo status
```

离线更新先对照同一版本清单中的 `sha256.amd64` 或 `sha256.arm64` 核实文件来源及摘要，再执行下列命令。`--binary` 会在本机运行所给程序，请只使用可信文件。

```sh
sha256sum argo-linux-amd64
chmod +x argo-linux-amd64
argo update --check --binary ./argo-linux-amd64
argo update --binary ./argo-linux-amd64
```

自定义安装在检查和更新时都可传 `--link PATH` 指定原安装入口。运行时，这个路径须与看护进程的回滚入口一致。服务停用时，使用同一参数可以选中原来的安装，避免改动其他安装。

运行中的服务在切换前检查版本、数据格式和现有终端能否接管。遇到不兼容的终端，先保存工作并按提示处理。受看护的服务通过重启切换，客户端会短暂重连。新版本启动失败时看护进程会尝试恢复原版本。使用 `argo logs --component supervise` 检查原因，确认问题已解决后可用 `argo rollbacks clear` 解除对失败版本的拦截。

### 从 1.0.89 等旧服务迁移

安装脚本会拒绝覆盖已有实例。旧版没有 `update` 命令时，从 Release 下载并校验对应架构的 Linux 程序，给予执行权限。先记录 `argo status`、原服务的启动用户、启动参数、环境和链接路径。可以用新程序在切换前执行预检。

```sh
./argo-linux-amd64 update --check --binary ./argo-linux-amd64
```

使用旧版默认看护进程和默认安装路径时，预检通过后在同一台 Linux 主机执行以下步骤。`stop` 停止服务和看护进程，终端仍由原来的 ptyd 持有。

```sh
argo stop
./argo-linux-amd64 install --link "$HOME/.local/bin/argo"
"$HOME/.local/bin/argo" serve --daemon
"$HOME/.local/bin/argo" status
```

原实例若使用 `--link`，请在安装、启动和核对时沿用同一路径。由其他服务管理器托管时，使用原管理器和原参数停启。旧的 `loomd` 安装沿用原状态目录及 `LOOM_*` 环境变量，保留运行中 Agent 钩子需要的旧入口。不要再运行旧 Mac 生成的复制安装命令。

## 内置 Argo CLI

`argo-cli` 随 App 与本地/远程 runtime 一起更新，无需单独下载。安装 runtime 时自动建立命令链接；Argo 托管的 Agent 会话也会把它放进 PATH，并提供 `ARGO_CLI_COMMAND` 绝对路径。普通任务只带一句入口提示；命令、指南和分主题参考均按需读取。

```sh
argo-cli --help
argo-cli settings --help
argo-cli ld set --file /absolute/lead.md
argo-cli worker list
argo-cli settings get limits
argo-cli skills get argo-cli references/browser.md
```

也可用 `argo cli …` 调用相同命令。CLI 与界面共用配置存储、校验和后台任务权限；浏览器使用 Argo 已连接的 Mac，Agent 操作默认显示在其终端右侧。文件树、搜索结果和 `ui open` 共用当前上下文的代码区。

## 代码区

在当前工作区直接打开文件或搜索仓库。代码区首次打开源码时加载随应用提供的 CodeMirror，不需要额外安装编辑器。单击文件复用预览，双击或开始编辑即可保留。文件有独立的标签行，会话顺序保持不变。

点击「代码」回到上个会话，再点一次返回文件。旁边的关闭按钮可以一次关闭整个代码区，有多份草稿时可以全部保存。关闭页面前请先保存草稿。

| 操作 | macOS | Linux / Windows |
| --- | --- | --- |
| 文件树、快速打开 | ⇧⌘E、⌘P | Ctrl+Shift+E、Ctrl+P |
| 搜索仓库、查找当前文件 | ⇧⌘F、⌘F | Ctrl+Shift+F、Ctrl+F |
| 文件大纲、仓库符号 | ⇧⌘O、⌘T | Ctrl+Shift+O、Ctrl+T |
| 转到定义、查找引用 | F12、⇧F12 | F12、Shift+F12 |
| 跳行、后退、前进 | ⌃G、⌃-、⌃⇧- | Ctrl+G、Alt+←、Alt+→ |
| 引用到会话、查看改动 | ⌘L、⇧⌘G | Ctrl+L、Ctrl+Shift+G |
| 保存、关闭当前文件 | ⌘S、⌘W | Ctrl+S、Ctrl+W |

以上按键在代码区内使用。快速打开支持 `文件名:行:列`。仓库新建或删除文件后可点「刷新」，输入关键词时在本地筛选。多仓任务按仓库名区分同名文件，切换文件树的范围会单独记住，不会改变下次启动终端的目录。

超出编辑上限的源码文件可只读浏览前 1 MiB。长文件支持在这段范围内跳行、查找和复制，关闭语法解析以保持滚动流畅。重新读取变小的文件后即可编辑。

查找引用按完整标识符匹配，也会列出注释里的同名词。连接暂不支持符号导航的旧服务端时，可以继续使用文件树、正文搜索和编辑保存。

### 索引范围

Argo 自带工作区代码索引。用 `argo index def <name>` 按名称查找定义，用 `argo index symbols <query>` 模糊搜索符号。

被 Git 忽略的生成代码默认不进索引。要包含 `kitex_gen` 目录，可在 `~/.config/loom/config.json` 里设置 `"index": {"include": ["kitex_gen"]}`（见 docs/api.md 的符号索引一节）。

## 旧版看护进程

部分早期版本的开发机上，看护进程（`argo _supervise`）还是升级前启动的那个：看护进程不会替换自己，旧版也不写身份记录（`~/.local/state/loom/supervise/supervisor.start`、`supervisor.exec`）。这时 `argo stop` 拒绝给它发信号，并给出它的 PID 和下面的步骤：

```sh
argo status                          # 看护进程: 运行中（pid N）
ps -o pid,lstart,args -p N            # 确认是 argo _supervise
kill N                                # 旧看护进程停掉它的 serve 后退出；ptyd 和终端不受影响
argo serve --daemon                  # 新版启动看护进程和 serve，写好身份记录
```

之后 `argo stop`、`argo status` 正常工作。Mac 会自动重连。

## 磁盘满

- Linux 更新会在版本目录中暂存下载文件。若空间不足，请先清理无关文件，保留当前运行版本和回退所需的版本。
- 若 `rg` 后台安装因磁盘空间不足而失败，清理空间后运行 `argo rg install` 重试，再用 `argo rg status` 核对安装路径。离线重试用 `argo rg install --tarball PATH`。

## 卸载开发机上的 Argo

```sh
argo uninstall --dry-run   # 只列出：要停止的进程、仍在运行的终端、要删除的目录和大小、保留的东西
argo uninstall             # 同样列出后要求输入 yes 才执行
argo uninstall --delete-worktrees   # 连 Argo 目录里的 git 工作树一起删（还要再输入 delete-worktrees）
```

只删除 Argo 自己的东西：`~/.local/share/loom`、`~/.local/state/loom`、`~/.config/loom`、`~/.cache/loom`、`$XDG_RUNTIME_DIR/loom`、指向 `~/.local/share/loom` 的 `~/.local/bin/argo` 链接和 socket 短路径链接，并关闭自启动。保留 `~/.local/bin/rg`（可能是你自己装的）、Argo 目录以外的代码仓库和工作树、`~/.claude`/`~/.codex` 等 CLI 自己的数据。

**这些目录里的 git 工作树默认保留。** 没有配置 `tasks.worktreeRoot` 时，`argo task --worktree` 和同题比较的工作树建在 `~/.local/share/loom/worktrees/` 里。卸载清单会逐个列出这些工作树（以及这些目录里的独立仓库）：分支、未提交的改动数、被 .gitignore 忽略的文件（如 .env、构建产物）、不在任何远程上的提交数、分离 HEAD 上不在任何分支的提交数，会丢东西的标红。默认只删 Argo 自己的数据，工作树原样留下，主仓库的 `git worktree list` 也不变；不再需要时自己 `git worktree remove`。确实要一起删时加 `--delete-worktrees`，确认 yes 之后还要再输入 `delete-worktrees`；删除前会再扫一遍，和你确认时的清单不一致就停下、什么都不删。数据目录本身是符号链接时只删链接。

请在 Argo 之外的 SSH 终端里执行卸载。Argo 会拒绝从它托管的终端或由其目录下的程序启动的终端卸载。若有其他进程在运行这些目录里的程序，卸载命令会先列出它们并退出。检查通过后，命令会停止 serve、看护进程和 ptyd，终端及其中的 Agent 随之结束。停止失败时不会删除文件，修好后可重试。卸载后可在 Mac 上移除这台主机的配对。

## 本地构建

Mac 原生构建需要完整 Xcode 和 Go。每次生成一个架构的 Mac 客户端及本机运行时。

```sh
mac/build.sh                     # Mac 上构建当前架构；Linux 默认 Apple Silicon arm64
LOOM_ARCH=arm64 mac/build.sh     # Linux 上交叉构建 arm64
LOOM_ARCH=amd64 mac/build.sh     # Linux 上交叉构建 amd64
```

产物为 `dist/Argo-macos-<arch>.zip`，Mac 原生构建另有 DMG。Linux 默认使用 Swift 6.2.4 和 macOS SDK 26.2。应用版本按该架构已发布版本的末位自动加一，例如 `1.0.1 → 1.0.2 → 1.0.3`；尚未发布时从 `1.0.1` 开始，切换主版本时可用 `LOOM_VERSION=1.1.0` 明确指定。失败的构建不会推进已发布版本。

内部 build 号取仓库提交数与已发布 build 的下一号中的较大值，同一提交重新编译也能识别为新版本；可用 `LOOM_BUILD=<正整数>` 指定。该值同时写进 Mac 包的 `CFBundleVersion`、包内 Argo 和 manifest，应用版本同时写进 `CFBundleShortVersionString` 及本地 Argo。固定签名证书、bundle id 与原地安装路径保持连续。

成功的本地签名构建会自动归档到 `argo app dir` 输出的专用目录（默认 `~/.local/state/loom/app-updates/`）。每个版本保存带架构、build 和摘要的 ZIP 与 JSON；`Argo-macos-arm64.json` 指向最新 Apple Silicon 包，旧版本保留。Mac 点击「检查更新」后下载、校验并原地安装，不会自动强制安装。`LOOM_UPDATE_NOTES_FILE=<文件>` 提供本次更新说明；只编译而不发布时用 `LOOM_PUBLISH_UPDATE=0`。临时签名包 `LOOM_SIGNING=adhoc` 不自动发布。

发布后、交付前运行 `argo app verify --arch <arch> --serve`：命令只读核对更新索引、ZIP 实际大小/SHA-256 和全条目 CRC，并探测运行中 serve 的 latest 元数据及 Range 206 响应；不加 `--serve` 时只检查磁盘，加 `--json` 可取得机器可读结果。任何不一致都会非零退出，不会修复或重写已发布文件。

正式签名发布由 `.github/workflows/release.yml` 在 push 到 `master`/`main`、`v*` tag 或手动触发时自动构建、签名并原子发布到 GitHub Releases；`.github/workflows/mac.yml` 仅支持手动触发，用于双架构 ad-hoc 验证构建。

Linux 服务端在独立的目录中构建。`scripts/build-linux-release.sh OUTPUT_DIR VERSION BUILD COMMIT` 生成两个架构的二进制、校验清单和版本固定的安装脚本。`VERSION` 使用 `vX.Y.Z`，`BUILD` 使用正整数，`COMMIT` 使用 40 位提交号。开发时也可以在 Linux 上运行 `make install` 后执行 `~/.local/bin/argo setup`。主模块需要 Go 1.24.2 或更高版本，Tailcat 构建使用 Go 1.27.1，可通过 `TAILCAT_GO` 指定工具链。

协议与详细功能见 [docs/api.md](docs/api.md)。

## 项目与工作区

添加 Project 时手选默认目录，可使用普通文件夹。每个项目可以创建多个 Workspace；即使目录相同，终端、Agent 会话、标签和拆分布局也各自独立。项目名称/默认目录与 Workspace 名称可分别编辑。项目目录变更只影响之后新建的 Workspace。

主侧栏显示 Project → Workspace；旧仓库和任务通过「选择工作目录」或 Cmd+K 到达。旧数据自动原子迁移，保留全部目录与终端/布局身份；container 自动发现和 rescan 已停用。接口与隔离验收方式见 [API 文档](docs/api.md#project--workspace共享目录独立需求会话u0832026-11-01)。
