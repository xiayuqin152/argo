# Argo

Argo 是连接 Mac 和 Linux 开发机的开发工作台，提供代码编辑、终端、Agent 团队与浏览器。

## 下载与安装

需要 macOS 14 或更新版本。安装包按 CPU 架构分成两个，**必须选对**：Apple Silicon（M 系列）用 `Argo-macos-arm64`，Intel Mac 用 `Argo-macos-amd64`。在「关于本机」里可以看到芯片类型；选错架构的包无法启动。不再提供 universal 包。

- 版本安装包：[GitHub Releases](https://github.com/xiayuqin152/argo/releases)（由固定签名证书签名的正式发布包，支持应用内直接检查与更新）。
- 手动验证构建：[mac Actions](https://github.com/xiayuqin152/argo/actions/workflows/mac.yml) → `Run workflow` → 选择要构建的分支并确认 → 进入该次成功的运行 → 下载与你的 Mac 架构匹配的 `Argo-macos-arm64` 或 `Argo-macos-amd64` artifact。

每个发布包包含同架构的 `Argo-macos-<arch>.dmg` 和 `.zip`；打开 DMG 把 Argo 拖入「应用程序」，也可解压 ZIP。

**日常使用请安装 [GitHub Releases](https://github.com/xiayuqin152/argo/releases) 发布的签名包（或本地 `LOOM_SIGNING=local` 签名包），不要用手动 ad-hoc 验证包。** `mac.yml` 手动触发产出的 artifact 采用临时签名（ad-hoc），仅用于验证构建：

- 装上后**不能应用内更新**（菜单栏显示「更新不可用：当前 Argo 是临时签名（ad-hoc）…」），每次都要手动换包；
- 每次手动换包，macOS 都可能要求重新授权辅助功能、屏幕录制等隐私权限；
- 首次启动被拦截时，在「系统设置 → 隐私与安全性」里选「仍要打开」。

「关于 Argo」里的「签名」一行写明当前装的是哪一种。GitHub Releases（`release.yml`）与本地 `mac/build.sh`（默认 `LOOM_SIGNING=local`）使用同一张固定签名证书签发，同一证书签出的各版本之间可以直接通过 GitHub Releases 或已配对远程进行应用内更新。

## 连接开发机

Mac 包里已经带了 Linux amd64/arm64 的 Argo，开发机上不需要 Go、源码或 GitHub 权限。在 Argo 里点「添加开发机」，填开发机的 SSH 地址，点「复制安装命令」，在 Mac 的终端粘贴执行。命令会按开发机架构把包里的 Argo 拷过去并运行 `argo setup`，不含任何密钥。也可以手动执行（Apple Silicon 与 Intel 的 Mac 包里都有两种架构，按开发机的 `uname -m` 选 `linux-amd64` 或 `linux-arm64`）：

```sh
scp /Applications/Argo.app/Contents/Resources/remote/linux-amd64/argo <开发机>:argo-setup
ssh -t <开发机> './argo-setup setup; rm -f argo-setup'
```

`argo setup` 只做三件事：安装 Argo（`~/.local/bin/argo`）、开机自启、打印一次性配对码。rg 和内置 VS Code（约 75 MB）由 Argo 在后台下载安装，下载慢或失败都不影响配对，进度和重试在编辑器页。开发机没有外网时，用 `--rg-tarball`/`--vscode-tarball` 指定离线包。

在 Argo 的「添加开发机」里粘贴配对码。配对码有效期为 10 分钟，后续可用 `argo pair` 生成新码。

开发者从源码安装（需要 Go 1.24.2 或更新版本和 python3；构建 Tailcat 时会通过 Go 工具链自动下载固定的 Go 1.27.1，需能访问 Go 模块代理，也可设置 `TAILCAT_GO` 指向本地的 Go 1.27.1）：

```sh
git clone https://github.com/xiayuqin152/argo.git
cd argo
make install
~/.local/bin/argo setup
```

源码构建的 build 号是 0，连上后 Mac 会把自带的 Argo 推上去替换它。

## 从 A 升级到 A2

A 没有应用内更新，所以**先手动换 Mac 上的 Argo，再让新版 Argo 把 Argo 推到开发机**。不要反过来先手动换开发机上的 Argo。

1. 退出旧版 Argo，手动安装 A2 的 Mac 包：按架构选 `Argo-macos-arm64` 或 `Argo-macos-amd64`，直接覆盖 `/Applications/Argo.app`。
2. 打开新版 Argo，连接开发机并打开一个窗口。窗口状态栏会显示「正在升级开发机上的 Argo…」；新版 Argo 用网关把自带的 Argo 推上去，serve 重启一次，页面重载一次。终端和 Agent 由 ptyd 保持，不受影响，也不会弹确认（ptyd 协议相同）。
3. 确认：在开发机上运行 `argo version --json`，`commit` 等于 A2 包里的 commit，`build` 等于 A2 包的 `CFBundleVersion`；菜单栏出现「检查更新…」。
4. 之后 A2→A3 走应用内更新：`mac/build.sh` 成功构建本地签名包后自动归档发布。也可用 `argo app publish <Argo-macos-<arch>.zip> --notes 更新说明.txt` 发布现有包。更新说明是给用户看的中文（每行一条，最多 30 行、每行 80 字），显示在更新确认框和「关于 Argo」里；不写就只显示版本号。

### 没人在你的开发机上发布更新包时

应用内更新从已配对的远程取包，复用 Argo 的加密网关连接，不另配 SSH 凭据。Mac 的「设置 → 关于 → 检查更新」可向当前远程检查一次；菜单栏仍可检查已允许提供更新的远程。构建机尚未生成或发布过安装包时，会提示尚无更新包。

1. 向发包的人要新版 `Argo-macos-<arch>.zip`，自己在开发机上 `argo app publish` 它，或者直接覆盖 `/Applications/Argo.app`。
2. 已经装了更新版本（本地签名）的 Mac 可以把自己发布到开发机：手动「检查更新…」发现开发机上没有更新的包时，提示里有「发布到开发机」。确认后 Argo 把自己打包上传（`POST /api/app/publish`，与 `argo app publish` 同样的检查，只接受比已发布更大的 build）。之后连这台开发机、签名相同的其它 Mac（你的另一台 Mac、共用这台开发机的同事）就能应用内更新。开发机上已有别的证书签名的包（例如 LD 发布的）时不提供这个按钮，开发机也拒绝替换；LD 用 `argo app publish` 发布时不受同事上传的包的 build 号影响。
3. 直接通过 GitHub Releases 自动检查更新：Argo 启动和手动「检查更新…」时会自动并发检查 GitHub Releases 与已配对远程，选择 build 号更高的签名版本。

注意事项：

- 在所有 Mac 都换成 A2 之前，不要让还装着 A 的 Mac（笔记本、旧设备）连接这台开发机。A 壳会把自带的旧 Argo 推回来；A2 的 Argo 会**拒绝降级**并在连接提示里说明「开发机上运行的是较新的 Argo（build N）…请把这台 Mac 上的 Argo 升级到新版本」。
- 多台 Mac 共用一台开发机时，先把每台都升级到 A2 再连接；否则各台会互相试图覆盖 Argo。A2 之间 build 更高按正常升级处理；build 相同但 commit 不同时（不同分支的包），开发机会拒绝自动替换，状态栏显示「Argo 来自另一个提交」，确实要换时点「替换…」确认。
- 推上去的 Argo 启动失败会被 supervisor 回滚，开发机记住这个版本（sha256）：之后同一个包不会再推，状态栏显示「这个版本已回滚」和原因。排除原因后在开发机执行 `argo rollbacks clear`，再重新连接。
- 不要在 A 的 Mac 还连着的时候手动换开发机上的 Argo：页面会立刻变成 A2 页面而壳仍是 A，⌘F 查找、⌘= / ⌘- / ⌘0 缩放和「清除浏览历史」等入口会没有反应（新页面在旧壳里会禁用这些入口并提示升级 Mac 上的 Argo）。
- 保持主机的「自动升级开发机上的 Argo」开关为开（默认开）。关掉后 Argo 不推送 Argo，版本不一致时状态栏写明开关已关，以及在「Argo → 管理开发机… → 编辑…」里重新打开它。
- 升级前先只读检查开发机 `~/.config/loom/config.json`：A2 **不再读取或迁移顶层 `"proxy"` 字段**，依赖下载和浏览器出网会按 `network` 或环境变量直连。需要代理时在「设置 → 网络」里配置，或先执行 `argo setup --proxy <URL>` 写入 `network`。
- A 接受过的定时任务里如果有已启用、但 5 年内不会触发的表达式（例如 `0 0 31 2 *`），A2 不会因此起不来：它会在设置 ›「定时任务」里把该条标为无效并说明原因，同时通过通知提醒一次。修正或删除即可，状态文件不会被改写。
- 旧页面配新 Argo 时，同题比较里删除含 `.gitignore` 忽略文件的工作树会返回 `ignored_files`，旧页面只能显示「确认删除请加 --force」，没有对应操作；「一键清理安全工作树」也会静默跳过这些工作树。遇到这种情况先升级 Mac 上的 Argo，再到新页面操作。

走错顺序时的现象：

| 错误顺序 | 用户会看到 |
|-|-|
| 先换开发机上的 Argo，A 的 Mac 仍在线 | 页面重载成 A2 页面、壳仍是 A：查找、缩放、清除浏览历史无反应；A 的 Mac 一旦重连会把 Argo 推回 A，A2 若在运行则会拒绝降级 |
| 先装 A2 的 Mac，但关了自动升级或推送失败 | 旧 Argo 没有 `app.update` 能力：检查更新提示「这台开发机的 Argo 不支持应用内更新，升级 Argo 后重试」；新版页面在旧 Argo 上缺少部分接口 |
| 多台 A/A2 的 Mac 轮流连同一台开发机 | 旧 Mac 的降级请求被拒绝，开发机不再来回翻转 |

## 后台程序改名为 argo

Argo 1.0.9 及更早版本里，开发机上的后台程序叫 `loomd`，现在叫 `argo`（`argo-cli` 仍可用）。升级不需要手动处理：

- Mac 连上旧开发机后把新版推上去，新的 `argo` 接管；终端和 Agent 留在 ptyd 里，不受影响。推上去之后 `argo` 和 `argo-cli` 马上可用：旧的看护进程只认 `loomd` 这条链接，在它管着守护进程期间它们是 `loomd` 的别名，升级失败回滚时三个名字一起回到上一个版本；守护进程重启（换上新的看护进程）后，`argo` 才成为独立链接，旧的 `loomd` 链接和 `loomd.service` 随后清理。
- 在开发机上手动 `argo install`（或 `argo setup`）也会把 `~/.local/bin/loomd` 换成 `~/.local/bin/argo`，自启动的 `loomd.service` 换成 `argo.service`。`~/.local/bin/loomd` 如果不是 Argo 装的链接，会保留并提示。
- 升级前启动的 Agent 的钩子写死了旧路径：旧链接 `~/.local/bin/loomd` 暂时保留（已指向新版），这些 Agent 结束后自动清理；它们所在的 ptyd 进程在 `ps` 里仍叫 `loomd`，直到最后一个终端结束。
- 状态目录 `~/.local/state/loom`、`LOOM_*` 环境变量和 Mac 的数据目录都不变。
- 开发机还没升级时，要在上面输入的命令是 `loomd pair`、`loomd serve --daemon`；Argo 的提示会同时写出新旧两种。

## 回退到旧版本

A2 回退到 A 时，已有文件格式都没有变化，不会崩溃或丢数据，但会留下三处残留：

1. **已启动的 Agent 会话**：A2 启动的 Claude/Codex 会话带 `argo_phone` MCP。Argo 回到 A 后，这些会话里调用 `phone.action` 会得到未知方法错误；Claude 重启该 MCP 时，A 的 `argo phone mcp` 会报用法错误。都是明确的工具失败提示，重启会话即可。
2. **Mac 本机的浏览历史和缩放设置**：A2 按主机写进 UserDefaults 的地址历史和缩放，A 不认识；在 A 里删除主机时不会清掉这些键（A2 会清）。浏览历史内容是 URL 列表。
3. **开发机的更新包目录**：`~/.local/state/loom/app-updates/` 里留着已发布的 zip，A 不读也不删除；确认不再需要时可以手动清理。

手动回退时，先退出新版 Argo，把旧版 `Argo.app` 覆盖回 `/Applications`，再连接开发机。旧壳会试图把自带的旧 Argo 推上去；A2 的 Argo 会拒绝降级并在连接提示里说明。确实要同时回退开发机上的 Argo 时，先临时用 A2 的 Argo 在确认框里同意降级（新版 Mac 会发送 `allowDowngrade:true`），或按 `argo version --json` 记录的版本目录手动替换二进制并重启 serve。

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

也可用 `argo cli …` 调用相同命令。CLI 与界面共用配置存储、校验和后台任务权限；浏览器使用 Argo 已连接的 Mac，Agent 操作默认显示在其终端右侧。文件树、文件搜索与 `ui open` 在 Argo 标签中打开文件，VS Code 保留为显式编辑入口。

## 代码导航的范围

内嵌编辑器里的跳转定义、符号搜索和文件大纲来自 Argo 自己的名字索引（开发机上不装 gopls、clangd，也不装需要它们的第三方 VS Code 扩展）。所以：

- 跳转定义按名字找，候选按同文件 > 同目录 > 同仓库 > 其他仓库排序，重名时可能要在候选里选；
- 没有「查找引用」「调用层级」「类型层级」和重命名重构，C++ 的虚函数、模板实例化也不能精确跳转；需要这些时用本地 IDE；
- 被 gitignore 的生成代码（kitex_gen 等）默认不进索引，可在 `~/.config/loom/config.json` 里用 `"index": {"include": ["kitex_gen"]}` 加进来（见 docs/api.md 的符号索引一节）。
## 旧版看护进程

从 A 升级上来的开发机，看护进程（`argo _supervise`）还是升级前启动的那个：看护进程不会替换自己，旧版也不写身份记录（`~/.local/state/loom/supervise/supervisor.start`、`supervisor.exec`）。这时 `argo stop` 拒绝给它发信号，并给出它的 PID 和下面的步骤：

```sh
argo status                          # 看护进程: 运行中（pid N）
ps -o pid,lstart,args -p N            # 确认是 argo _supervise
kill N                                # 旧看护进程停掉它的 serve 后退出；ptyd 和终端不受影响
argo serve --daemon                  # 新版启动看护进程和 serve，写好身份记录
```

之后 `argo stop`、`argo status` 正常工作。Mac 会自动重连。

## 磁盘满

- Argo 推送 Argo 时，开发机先检查 `~/.local/share/loom/bin` 所在分区能放下上传和安装两份（约 2 倍包大小），不够就拒绝并在状态栏说明剩余多少、需要多少，继续使用现有版本。
- 内置 VS Code、rg 后台安装时磁盘满，编辑器页显示「开发机磁盘空间不足：<目录> 所在分区只剩 N MB」，清理后点「重试」。

## 卸载开发机上的 Argo

```sh
argo uninstall --dry-run   # 只列出：要停止的进程、仍在运行的终端、要删除的目录和大小、保留的东西
argo uninstall             # 同样列出后要求输入 yes 才执行
argo uninstall --delete-worktrees   # 连 Argo 目录里的 git 工作树一起删（还要再输入 delete-worktrees）
```

只删除 Argo 自己的东西：`~/.local/share/loom`、`~/.local/state/loom`、`~/.config/loom`、`~/.cache/loom`、`$XDG_RUNTIME_DIR/loom`、指向 `~/.local/share/loom` 的 `~/.local/bin/argo` 链接和 socket 短路径链接，并关闭自启动。保留 `~/.local/bin/rg`（可能是你自己装的）、Argo 目录以外的代码仓库和工作树、`~/.claude`/`~/.codex` 等 CLI 自己的数据。

**这些目录里的 git 工作树默认保留。** 没有配置 `tasks.worktreeRoot` 时，`argo task --worktree` 和同题比较的工作树建在 `~/.local/share/loom/worktrees/` 里。卸载清单会逐个列出这些工作树（以及这些目录里的独立仓库）：分支、未提交的改动数、被 .gitignore 忽略的文件（如 .env、构建产物）、不在任何远程上的提交数、分离 HEAD 上不在任何分支的提交数，会丢东西的标红。默认只删 Argo 自己的数据，工作树原样留下，主仓库的 `git worktree list` 也不变；不再需要时自己 `git worktree remove`。确实要一起删时加 `--delete-worktrees`，确认 yes 之后还要再输入 `delete-worktrees`；删除前会再扫一遍，和你确认时的清单不一致就停下、什么都不删。数据目录本身是符号链接时只删链接。

会先停止 serve、看护进程和 ptyd（终端和其中的 Agent 随之结束）；任一步失败就不删文件，修好后重新执行即可。还有别的进程在运行这些目录里的程序（例如内置 VS Code）时，在停止任何进程之前就拒绝并列出它们。要在 Argo 之外的 SSH 终端里执行（在 Argo 的终端或内置 VS Code 的终端里执行会被拒绝，因为卸载会结束这个终端）。卸载后在 Mac 的「管理开发机…」里删除这台开发机。

## 本地构建

Mac 需要完整 Xcode 和 Go；构建会同时打包 Linux amd64/arm64 的 Argo。产物按单架构生成，不再有 universal 包：

```sh
mac/build.sh                     # Mac 上构建当前架构；Linux 默认 Apple Silicon arm64
LOOM_ARCH=arm64 mac/build.sh     # Linux 上交叉构建 arm64
LOOM_ARCH=amd64 mac/build.sh     # Linux 上交叉构建 amd64
```

产物为 `dist/Argo-macos-<arch>.zip`，Mac 原生构建另有 DMG。Linux 默认使用 Swift 6.2.4 和 macOS SDK 26.2。应用版本按该架构已发布版本的末位自动加一，例如 `1.0.1 → 1.0.2 → 1.0.3`；尚未发布时从 `1.0.1` 开始，切换主版本时可用 `LOOM_VERSION=1.1.0` 明确指定。失败的构建不会推进已发布版本。

内部 build 号取仓库提交数与已发布 build 的下一号中的较大值，同一提交重新编译也能识别为新版本；可用 `LOOM_BUILD=<正整数>` 指定。该值同时写进 Mac 包的 `CFBundleVersion`、包内 Argo 和 manifest，应用版本同时写进 `CFBundleShortVersionString` 及本地、远程 Argo。固定签名证书、bundle id 与原地安装路径保持连续。

成功的本地签名构建会自动归档到 `argo app dir` 输出的专用目录（默认 `~/.local/state/loom/app-updates/`）。每个版本保存带架构、build 和摘要的 ZIP 与 JSON；`Argo-macos-arm64.json` 指向最新 Apple Silicon 包，旧版本保留。Mac 点击「检查更新」后下载、校验并原地安装，不会自动强制安装。`LOOM_UPDATE_NOTES_FILE=<文件>` 提供本次更新说明；只编译而不发布时用 `LOOM_PUBLISH_UPDATE=0`。临时签名包 `LOOM_SIGNING=adhoc` 不自动发布。

发布后、交付前运行 `argo app verify --arch <arch> --serve`：命令只读核对更新索引、ZIP 实际大小/SHA-256 和全条目 CRC，并探测运行中 serve 的 latest 元数据及 Range 206 响应；不加 `--serve` 时只检查磁盘，加 `--json` 可取得机器可读结果。任何不一致都会非零退出，不会修复或重写已发布文件。

正式签名发布由 `.github/workflows/release.yml` 在 push 到 `master`/`main`、`v*` tag 或手动触发时自动构建、签名并原子发布到 GitHub Releases；`.github/workflows/mac.yml` 仅支持手动触发，用于双架构 ad-hoc 验证构建。

协议与详细功能见 [docs/api.md](docs/api.md)。

## 项目与工作区

添加 Project 时手选默认目录，可使用普通文件夹。每个项目可以创建多个 Workspace；即使目录相同，终端、Agent 会话、标签和拆分布局也各自独立。项目名称/默认目录与 Workspace 名称可分别编辑。项目目录变更只影响之后新建的 Workspace。

主侧栏显示 Project → Workspace；旧仓库和任务通过「选择工作目录」或 Cmd+K 到达。旧数据自动原子迁移，保留全部目录与终端/布局身份；container 自动发现和 rescan 已停用。接口与隔离验收方式见 [API 文档](docs/api.md#project--workspace共享目录独立需求会话u0832026-11-01)。
