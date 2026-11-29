# Argo 联调测试方案

契约以 `docs/api.md`（v1 ~ v1.9）为准，验收流程见本文件第 0 节。本文件只描述「测什么、怎么测、过线标准」，不改契约。

## 0. 说明与约定

### 0.1 起草时核实的事实（2026-10-31，只读检查）

| 事实 | 来源 |
|-|-|
| master 在 `d094a31`，仍是 v1.4 时期代码（含自研编辑器的 files/search 包），`mac/` 为空 | `git log`、`ls mac` |
| v1.2/v1.3/v1.5 守护进程改动在 `worktrees/core`（`78184e8`，另有未提交改动）| `git -C ../worktrees/core log master..core` |
| openvscode-server 与 loom-bridge 在 `worktrees/vscode`（`ca0dd28`），含 `internal/vscode/*_test.go`、`TestE2ERealVSCode` | 同上 |
| Mac 壳在 `worktrees/mac`（`0825736` + 未提交的 `LoomKit/`、`Tests/LoomKitTests/{Deploy,Ports,SSH}Tests.swift`）| `git status` |
| 去 Monaco 后的网页在 `worktrees/web2`（未提交；新增 `contexts.js`、`vscode.js`、`vsbridge.js`、`lru.js`，`web/dev/test/contexts.test.mjs`）| `git status` |
| `worktrees/browser` 与 master 无差异：v1.8 浏览器（Mac 端 WKWebView、`/api/browser/host`、`argo browser`）尚无代码 | `git diff master...browser` 为空 |
| Argo 的状态/配置/缓存/数据目录分别取 `XDG_STATE_HOME`/`XDG_CONFIG_HOME`/`XDG_CACHE_HOME`/`XDG_DATA_HOME`；Agent 侧认 `CLAUDE_CONFIG_DIR`、`CODEX_HOME` | `worktrees/core/internal/paths/paths.go`；`grep Getenv` |
| 现有测试钩子：`LOOM_PTYD_TEST_SOCKET`、`LOOM_TASK_TEST_RUNNER`、`LOOM_TEST_RG`、`LOOM_INDEX_REAL`、`LOOM_INDEX_QUERIES`、`LOOM_REAL_DIRTY`、`LOOM_VSCODE_TARBALL`、`LOOM_VSCODE_CHROME`、`LOOM_VSCODE_SHOTS` | 同上 |
| 网页 e2e 驱动：`web/dev/e2e.mjs`（对 mock 或真 VS Code 跑 CDP），`web/dev/cdp.mjs` 默认浏览器 `~/.cache/ms-playwright/chromium_headless_shell-1248/...` | `worktrees/web2/web/dev/` |
| 本机：Node v22.16.0；Go 在 `/usr/local/go/bin`（不在默认 PATH）；`rg`、`codex` 和若干 Claude 包装脚本在 `~/.local/bin`，`claude` 在 `/usr/bin`；64 核；`fs.inotify.max_user_instances=128` | `which`、`ls ~/.local/bin`、`/proc/sys/fs/inotify/max_user_instances` |
| 真实目录 git 检出数（`find -L repos -maxdepth 4 -name .git`）：demo_workspace 254、style_demand 232、sp-iteration 23 | 本机 `find` |

推断（未核实）项在用例里以「推断」标出。各节用例的「现有测试」列只写已在仓库里 grep 到的测试名；没有写的就是缺口，需要补。

### 0.2 用例格式

每条用例一行：编号 / 前置 / 步骤 / 预期 / 自动化 / Mac。

- 自动化取值：`go`（`go test`，标出包或现有测试名）、`node`（`node --test web/dev/test/*.test.mjs`）、`cdp`（`web/dev/e2e.mjs` 或新增的 CDP 脚本，headless chromium 打真实 Argo）、`swift`（`swift test`，`mac/Tests/LoomKitTests`，只能在 Mac 跑）、`sh`（本机 shell 脚本）、`手工`。
- Mac 列：`是` = 只能在用户 Mac 上验证；`否` = 开发机上能测完；`部分` = 开发机测协议/逻辑，Mac 上补一次真实行为。

### 0.3 隔离约定（所有用例默认适用）

- 每次运行建 `T=$(mktemp -d /tmp/loom-it-XXXXXX)`，导出
  `HOME=$T/home XDG_CONFIG_HOME=$T/home/.config XDG_STATE_HOME=$T/home/.local/state XDG_CACHE_HOME=$T/home/.cache XDG_DATA_HOME=$T/home/.local/share`。
- 端口一律随机（`web/dev/cdp.mjs` 的 `freePort()`，或 `argo serve --port 0` 若支持；推断：当前 serve 需显式端口）。不用 3430，不用 3427。
- headless chromium 启动前 `env -u http_proxy -u https_proxy -u HTTP_PROXY -u HTTPS_PROXY`，参数 `--no-proxy-server --no-sandbox --disable-gpu --remote-debugging-port=<随机>` 且 `--user-data-dir=$T/chrome`。
- 真实 Agent 用例（第 8 节）例外：保留真实 `HOME`（CLI 凭据在那里），只把四个 `XDG_*` 指到 `$T`，从而 Argo 的 token、ptyd socket、workspaces.json、索引缓存、VS Code 数据都在 `$T`。
- 公网访问只走 `curl -x http://127.0.0.1:7890`（openvscode tarball、ripgrep 发行包）。
- 结束：`argo stop`、按 `$T` 下 pid 文件杀 ptyd/vscode 守护进程、`pkill -f "$T"` 兜底、`rm -rf $T`。

### 0.4 本地 web/dev e2e 套件

- `web/dev/run-e2e.sh` 运行 CDP 脚本，每个脚本使用独立临时 `HOME`/`XDG_*`、独立的一份 `argo` 副本（文件名必须是 `argo`，`argo stop` 会核对看护进程）和脚本自己取的空闲回环端口；结束时按套件顺序打印 script / result / seconds 表。默认跑 mock/本地 fixture 套件，`--real` 跑真实 Argo 套件，`--all` 两者都跑；`-j <N>` 并发（缺省 `nproc/4`，至少 1），可传脚本名只跑指定脚本，`E2E_TIMEOUT` 调整单个脚本超时。
- 脚本参数统一为 `[--loomd <path>] [--shots <dir>] [--keep]`：Chromium 一律读 `LOOM_CHROME`（默认 Playwright headless shell 路径）；`--loomd` 缺省时由脚本在本 worktree 构建，`run-e2e.sh` 每次运行只构建一次再复制给每个脚本；`--shots` 是截图/证据目录。需要外部资源的脚本（如 `LOOM_VSCODE_TARBALL` 不在位）由 `run-e2e.sh` 记为 SKIP 而不判失败。
- 进程清理按 `/proc/<pid>/environ` 里的本脚本私有 `XDG_STATE_HOME` 标记匹配并按精确 PID 终止，绝不按 argv[0]/进程名；`argo stop` 之后仍存活的 ptyd 和终端 shell 也会被停掉。`e2e-code-context.mjs` / `e2e-file-links.mjs` 在私有 XDG data 目录里用 `argo vscode install --tarball` 安装编辑器（语言包优先复用本机已校验的 VSIX 缓存），因此真实套件不需要用户已安装 VS Code。
- 会起后台任务、定时任务、复核或同题对比的私有夹具，用 `e2e-args.mjs` 的 `taskFixtureConfig()` 写出配置，将 `tasks.maxCPU`/`maxMem` 从默认 75%/50% 提到 100%，避免共享主机负载令功能测试排队。Argo 配置不接受 0；测准入的脚本保留自己显式设置的阈值，`web/dev/test/e2e-task-admission-guard.test.mjs` 检查夹具接线。
- 浮动终端的拖动性能预算在主机 CPU 占用 < 50% 且已用内存 ≤ 50% 时执行（`hostCounters()`/`hostBusy()`）；繁忙时打印「不与预算比较」、主机负载和实测值，保留样本与防卡死检查。主机负载未知时执行原严格预算。`E2E_CPU_THROTTLE=<n>` 可让 CDP 页面主线程慢 n 倍，用来复现页面等待问题。
- `e2e-drop.mjs` 还需要 `/tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz`（真实 VS Code 资源管理器）；没有该文件时脚本无法完成拖拽用例。
- 纯函数测试仍用 `node --test web/dev/test/*.test.mjs`。

### 0.5 测试不准碰真实 CLI

- Go：每个含测试的包都经 `internal/testisolate.Main` 启动（`private_main_test.go` 或自己的 `TestMain`）。它给整个测试进程私有 HOME/XDG、清掉 `ANTHROPIC_*`/`OPENAI_*`/`CLAUDE*`/`CODEX_*`/`GEMINI_*`/`KIMI_*` 等环境变量，并把 PATH 换成一个工具目录：系统工具的符号链接，去掉所有 Agent CLI 和任何指向调用者 HOME 的条目，再加上 go/gofmt。测试需要自己的目录时用 `testisolate.Path(dirs...)` 拼 PATH，不要写 `/usr/bin:/bin` 这类字面量，也不要把 `os.Getenv("PATH")` 原样传给子进程。ripgrep 不在 PATH 上，需要时用 `testisolate.RipgrepPath()`（`rgtest.Require` 已封装）。
- 守卫：`TestEveryTestPackageUsesPrivateMain` 扫描所有测试包是否接入 `testisolate.Main`；`TestSubprocessPathsComeFromTestisolate` 扫描测试里的 PATH 字面量。确实是数据而非子进程 PATH 的字面量，在同一行标 `testisolate:data`。
- Node/CDP：`web/dev/safe-path.mjs` 是同样的约定。e2e 脚本构造子进程 PATH 用 `safePath(...dirs)`；`import './safe-path.mjs'`（`cdp.mjs`、`e2e-args.mjs` 已带）会清掉凭据环境变量。`web/dev/test/safe-path.test.mjs` 的 “e2e fixtures build their PATH with safePath” 守卫同一规则（数据字面量标 `safe-path:data`）。
- 示例里不写个人 wrapper 名，统一用 `fake-cc` 这类中性名字。

## 1. 隔离守卫（X）

每轮测试开始和结束各跑一次，结果写进测试报告；任何一条不过就判整轮无效。

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| X-01 | 无 | 开始前记录 `tmux -L agentdesk-1001 ls`、`ss -ltnp \| grep -E ':3427\|:3430'`、`stat -c %Y ~/.local/state/agentdesk/*`；结束后再记一次 | 会话列表、监听进程 pid、mtime 完全一致 | sh | 否 |
| X-02 | 无 | 前后记录 `pgrep -af -i orca`、`find ~/.config/orca ~/.local/share/orca-repo-ide -newer $T/start -print` | Orca 进程集合不变；没有比开始时间新的 Orca 文件 | sh | 否 |
| X-03 | 测试中 | 对 Argo、ptyd、vscode 守护进程 `ls -l /proc/<pid>/fd` 与 `cat /proc/<pid>/environ` | 打开的路径只在 `$T`、被测仓库和 `/tmp` 下；环境变量 XDG_* 指向 `$T` | sh | 否 |
| X-04 | 测试中 | `ss -ltnp` 过滤测试进程 | 只有 127.0.0.1:<随机端口>；没有 0.0.0.0/::；没有任何 Chromium/CDP 调试 TCP 端口属于 Argo 子进程 | sh | 否 |
| X-05 | 结束后 | `pgrep -af "$T"`、`ls $T` | 无残留进程；`$T` 已删 | sh | 否 |
| X-06 | 真实目录用例前后 | 对 demo_workspace/style_demand/sp-iteration 跑 `git -C <每个检出> status --porcelain=v2 \| sha256sum` 与 `find <容器> -newer $T/start -not -path '*/.git/*'` | 摘要前后一致；无新文件（只读） | sh | 否 |
| X-07 | 结束后 | `cat /proc/sys/fs/inotify/max_user_instances` 下，`find /proc/*/fd -lname anon_inode:inotify 2>/dev/null \| cut -d/ -f3 \| sort \| uniq -c` | Argo 只占 1 个 inotify 实例；测试结束后为 0 | sh | 否 |

## 2. 守护进程 Argo（D）

### 2.1 鉴权、Origin、Host、cookie 端口（api.md「Transport and auth」「Cookie 名带端口」）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| D-AUTH-01 | 空 `$T` | `argo serve --port P` 首次启动 | 生成 `$XDG_STATE_HOME/loom/token`，64 位 hex，权限 0600，目录 0700 | go `TestLoadTokenCreatesAPrivateFile` | 否 |
| D-AUTH-02 | token 文件改 0640 / 0604 | 启动 serve | 拒绝启动，退出码非 0，中文报错指出权限 | go（补：group/world 两种） | 否 |
| D-AUTH-03 | serve 在跑 | `GET /api/health` 无凭据、错 token、少一位 token、`Bearer` 大小写变体、空 cookie | 全部 401，body 为 `{"error": 中文}` | go `TestRequestsWithoutAValidTokenAreRefused` | 否 |
| D-AUTH-04 | 同上 | `GET /?t=<token>` | 303 到 `/`；`Set-Cookie: loom_P=...; HttpOnly; SameSite=Strict; Path=/`，不带 Domain | go `TestTokenLinkSetsAStrictHttpOnlyCookie` | 否 |
| D-AUTH-05 | 同上 | Host 头分别为 `127.0.0.1:P`、`localhost:P`、`[::1]:P`、`evil.com`、`127.0.0.1.evil.com`、`localhost.evil.com`、空 | 前三个通过，其余 403/421 | go `TestLocalHost` | 否 |
| D-AUTH-06 | 同上 | POST/PUT/DELETE 只带 `?t=` | 拒绝（401/403） | go `TestStateChangingRequestsNeedHeaderOrCookieAndSameOrigin` | 否 |
| D-AUTH-07 | 同上 | POST 带正确 cookie，Origin 分别为缺省、`http://127.0.0.1:P`、`http://127.0.0.1:Q`、`http://localhost:P`（Host=127.0.0.1:P）、`null`、`https://127.0.0.1:P` | 缺省和完全相同的通过，其余 403 | go 同上 | 否 |
| D-AUTH-08 | 同上 | 每个 WebSocket 端点（terminals io、agents/events、watch、bridge、browser/host、vscode 代理）分别：无凭据、`?t=` 正确、cookie 正确、Origin 不同 | 无凭据 401；Origin 不同 403；Origin 缺省的 cookie 升级被拒（WS 必须 Origin 相等，v1.5） | go `TestWebSocketAuth`、`TestEveryWebSocketUpgradeNeedsThisOrigin` | 否 |
| D-AUTH-09 | 两个 serve：P1、P2，token 不同 | 同一浏览器 profile 先后打开 `/?t=` 两台 | 两个 cookie `loom_P1`、`loom_P2` 共存；P1 页面只认 `loom_P1`；拿 `loom_P2` 访问 P1 401 | go `TestCookieNameFollowsTheHostPort` + cdp | 否 |
| D-AUTH-10 | Host 无端口 | `Host: localhost` 访问 | cookie 名为 `loom` | go 同上 | 否 |
| D-AUTH-11 | serve 在跑 | 检查响应头：主页面 CSP（含 `frame-src 'self'`，无外部源）、`X-Content-Type-Options`、`/vscode/**` 不带 Argo 的 CSP | 符合 v1.5 | go `TestStaticFilesAndHeaders`、`TestExtrasMountBehindTheGuardAndVSCodeKeepsItsHeaders`、`TestEmbeddedPrefixesMayBeFramedBySameOrigin` | 否 |
| D-AUTH-12 | serve 在跑 | `argo token` | 打印同一 token，退出 0；token 文件不存在时报错不创建（推断，需对照实现） | sh | 否 |
| D-AUTH-13 | serve 在跑 | `GET /api/health` 带凭据 | `{version, uptime, rg, vscode, installations, user, host}`，布尔反映实际可用性，installations 表示各依赖安装阶段 | go `TestHealth` | 否 |

### 2.2 路径校验（api.md「Paths in the API」、v1.1 `/api/stat`、v1.2 作用域）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| D-PATH-01 | 工作区 roots=[A] | `/api/stat` path 为 `A/../B`、`A/x/../../etc/passwd`、相对路径、空、含 NUL、URL 编码的 `%2e%2e` | 403（或 400 对非法字符），不泄露存在性 | go `TestPathsOutsideTheWorkspaceAreRefused` | 否 |
| D-PATH-02 | A 内有 symlink 指到 A 外文件和目录 | stat、索引 definition、bridge open | 403；resolve 发生在根目录判断之前 | go `TestResolveFollowsSymlinksBeforeTheRootCheck`、`TestPathsOutsideTheWorkspaceAreRefused` | 否 |
| D-PATH-03 | roots=[A]，存在同前缀目录 `A-evil` | 访问 `A-evil/x` | 403（前缀匹配必须按路径段） | go（补） | 否 |
| D-PATH-04 | A 本身是 symlink | 建工作区、访问 A 下文件 | 通过；根目录按 realpath 存储 | go `TestDiscoverResolvesSymlinkedContainer` | 否 |
| D-PATH-05 | 文件不存在 | stat | 404；越界不存在的仍是 403 | go `TestStat` | 否 |
| D-PATH-06 | 工作区 W1、W2 | 用 W1 的 id 访问 W2 的根目录 | 403 | go（补） | 否 |
| D-PATH-07 | 作用域参数 | `/api/git/status`、`watch` 订阅、`/api/index/status`、`/api/vscode/url` 的 `roots=` 带一个非本工作区根目录、或一个根目录的子目录 | 403 | go `TestParseRoots`、`TestURLRefusesForeignRoots`、`TestGitStatusWithRootsScope` | 否 |
| D-PATH-08 | `/api/browse` | path 为 `$HOME` 外（`/etc`、`/`、`$HOME/../other`）、`$HOME` 下 symlink 指外 | 403；只列目录，隐藏目录在最后 | go `TestBrowseListsFoldersHiddenLast`（补越界项） | 否 |
| D-PATH-09 | 终端 | `POST /api/terminals` cwd 在根目录外；用 cwdNow（已 cd 到 /tmp）作为新终端 cwd | 403；cwdNow 本身仍返回 | go `TestTerminalContextAndCwdNow`（补越界新建） | 否 |
| D-PATH-10 | 删除旧接口 | `/api/tree`、`/api/file*`、`/api/find`、`/api/search`、`/api/git/show` | 404 | go `TestEditorEndpointsAreGone` | 否 |

### 2.3 工作区（v1.2）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| D-WS-01 | 空 | CRUD：POST {name, roots}、GET、PUT name/roots、DELETE | 往返一致；`workspaces.json` 原子写（临时文件 + rename）；DELETE 不删任何目录 | go `TestWorkspacesCRUDWithGitInfo`、`TestStoreWritesAtomically` | 否 |
| D-WS-08 | 列表 | GET workspaces 计时；dirty 字段 | 列表可返回 `dirty: null`，`/api/git/status` 补齐；250 仓库列表 < 1 s（阈值见 P 节） | go + sh | 否 |
| D-WS-09 | `git` 信息 | 仓库处于 detached HEAD、空仓库（无提交）、bare 仓库 | branch 显示合理（如 `HEAD@abc1234`、空），不报 500 | go `TestGitInfoFakeRepos` | 否 |

### 2.4 worktree（v1.1 接口增补）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| D-WT-01 | roots=[`r1/main`(git), `r2`(git), `plain`(非 git)] | POST {worktree:{branch:"feat/x"}} | r1 → `r1/worktrees/feat-x`；r2 → `r2-worktrees/feat-x`；plain 原样；根对象 `worktree:true, repo:<主仓库>` | go `TestWorktreeWorkspace`、`TestRootKindsAndWorktreeDest` | 否 |
| D-WT-02 | 分支已存在 | 同上 | 直接检出，不新建分支 | go（补） | 否 |
| D-WT-03 | base 指定 `v1`、`HEAD~1` | 同上 | 新分支基于 base | go（补） | 否 |
| D-WT-04 | 目标目录已存在 | 同上 | 409，且不改任何仓库 | go（补） | 否 |
| D-WT-05 | r2 上制造失败（分支被另一个 worktree 占用） | 同上 | r1 已建的 worktree 被 `git worktree remove`，新分支被删；`git worktree list`、`git branch` 与之前一致；返回错误 | go（补；变异：去掉回滚应失败） | 否 |
| D-WT-06 | branch 为 `-x`、`a..b`、`a b`、`a~1`、`@{`、`--upload-pack=x`、空；base 为 `-x` | POST | 400，不执行 git | go `TestValidRefAndBranch` | 否 |
| D-WT-07 | 有 worktree 的工作区 | DELETE 工作区 | worktree 目录与分支都保留 | go（补） | 否 |

### 2.5 git（v1.1、v1.9）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| D-GIT-01 | 仓库含 M、A（staged）、D、R、U（冲突）、?、含空格/中文/换行的文件名 | `/api/git/status` | 每种状态和 staged 正确；文件名正确（-z 解析） | go `TestParseStatus`、`TestGitStatusAndDeletedFileShow` | 否 |
| D-GIT-02 | 有 upstream，ahead 2 behind 1 | 同上 | ahead/behind 正确；无 upstream 时为 0 | go（补） | 否 |
| D-GIT-03 | 任意 git 调用 | strace 或包装 git（PATH 前置脚本记录 argv/env） | 只读命令带 `GIT_OPTIONAL_LOCKS=0`；不产生 `index.lock`；status 不改 index mtime | go（补，用 PATH 包装） | 否 |
| D-GIT-04 | v1.9 `argo review` 与扩展的 numstat | 构造正式/测试文件混合改动（`a_test.go`、`x.spec.ts`、`test_y.py`、`testdata/z`、`src/latest.go`） | 正式/测试分开统计；`latest.go` 不算测试；merge-base 与 direct 两种模式结果不同且正确 | go（补，待实现） | 否 |
| D-GIT-05 | v1.9 git grep | head 不是当前检出，查询含正则元字符与中文 | `--fixed-strings -i`，最多 100 条、每文件 3 处；q 以 `-` 开头不被当选项 | go（补，待实现） | 否 |
| D-GIT-06 | v1.9 默认 base | 有 `origin/HEAD`；无 origin 只有 master；都没有 | 依次取 origin/HEAD 指向、main/master；都没有时中文错误 | go（补，待实现） | 否 |

### 2.6 索引（v1.2）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| D-IDX-01 | testdata 样例 | 每种语言抽取 | 与 golden 一致（Go/C++/H/Java/Kotlin/ObjC/Proto/Python/Rust/Shell/Thrift/TS/Markdown） | go `TestExtractGolden`、`TestExtractCPPRules`、`TestExtractOtherRules` | 否 |
| D-IDX-02 | 仓库含 >1 MiB 文件、二进制、gitignored、未跟踪未忽略 | 建索引 | 前三者不进；未跟踪未忽略进 | go `TestWalkRootSkipRules`、`TestGitRootListing` | 否 |
| D-IDX-03 | 索引 ready | 改一个文件、删一个、新建一个 | 只重解析变化的文件，符号随之更新 | go `TestIncrementalUpdate`、`TestFilesGoToTheIndexAndGitEventsToSubscribers` | 否 |
| D-IDX-04 | 索引 ready | `git checkout` 另一分支（含 worktree 的 HEAD） | 重新对比 mtime+size，结果反映新分支 | go `TestRefreshAfterBranchSwitch`、`TestGitHeadFingerprintWorktree` | 否 |
| D-IDX-05 | 索引 ready，重启 Argo | 查询 | 从 `$XDG_CACHE_HOME/loom/index/<sha16>/` 恢复，不全量重建；仓库目录无新文件 | go `TestPersistence`、`TestReleaseKeepsCache` + X-06 | 否 |
| D-IDX-06 | 索引中途 | 取消 / 重启 | 能恢复，状态从 indexing 继续 | go `TestCancelAndResume` | 否 |
| D-IDX-07 | 更新中并发查询 | 100 并发 symbols 查询（`Manager.Symbols`） | 无竞态（`go test -race`）、无 500 | go `TestConcurrentQueriesDuringUpdates -race` | 否 |
| D-IDX-08 | status | `/api/index/status` 在 idle→indexing→ready 期间轮询 | 字段齐全；done/total 单调；error 时带中文 error | go `TestIndexEndpoints` | 否 |
| D-IDX-09 | symbols | 精确、前缀、驼峰缩写、大小写 | 排序合理（精确 > 前缀 > 边界 > 子串）；limit 生效 | go `TestSymbolsRanking`、`TestFuzzyScoreClasses` | 否 |
| D-IDX-10 | definition | 同名符号在同文件/同目录/同根/他根 | 排序同 api；Go `pkg.Name` 按 import 路径到包目录；列号按 UTF-16 | go `TestDefinitionOrdering`、`TestDefinitionGoPackages`、`TestUTF16Columns` | 否 |
| D-IDX-11 | outline | 传入未保存内容 | 按传入 content 解析，不读盘，不依赖索引 | go `TestOutlineUsesContent` | 否 |
| D-IDX-12 | 资源 | 索引 style_demand 全部根目录期间，同时 `cat` 洪泛一个终端 | 索引并发 ≤ max(2, CPU/4)=16；终端回显延迟 p99 增量 < 20 ms（P-12） | sh + cdp | 否 |
| D-IDX-13 | 上限 | 超过 max files 的仓库 | 截断并在 status 里体现，不 OOM | go `TestMaxFilesTruncates` | 否 |

### 2.7 watch（v1.2 共享 Watcher、v1.5 只推 git）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| D-WATCH-01 | 订阅 roots=[A] | A 里 `git commit`、`git add`、`git checkout`；worktree 里同样 | 各推一次 `{type:"git", root}`（300 ms 防抖合并）；worktree 用 `rev-parse --absolute-git-dir` | go `TestWatchPushesGitChangesOfTheScopeAndFeedsTheIndex` | 否 |
| D-WATCH-02 | 订阅 A | 改 A 下普通文件 | 不推给页面（v1.5 只保留 git），但喂给索引 | go 同上 | 否 |
| D-WATCH-03 | 两个客户端订阅 A，一个订阅 B | 断开第一个、再断开第二个 | A 引用计数降到 0 后释放 watch；全程 inotify 实例 1 个 | go `TestOneInotifyInstanceAndRootsAreRefCounted` + X-07 | 否 |
| D-WATCH-04 | 订阅 250 个根 | `cat /proc/sys/fs/inotify/max_user_watches` 对比 Argo 占用 | watch 数只覆盖订阅根，跳过 node_modules/.git 内部对象/忽略目录；不超系统上限；超限时中文报错而非崩溃 | sh | 否 |
| D-WATCH-05 | 订阅中 | 删除并重建被订阅的根目录 | 不 panic；重建后恢复推送（或明确报错） | go（补） | 否 |

### 2.8 ptyd 常驻与重连（v1、v1.1「常驻与远程」、v1.3 cwdNow、v1.7 合帧）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| D-PTY-01 | serve 在跑 | 建终端，输入 `echo hi`；再开两个 io 客户端 | 三个客户端都看到输出；`TERM=xterm-256color`、`COLORTERM=truecolor`；每终端独立进程组 | go `TestTerminalsLifecycleAndReattach`、`TestTerminalSurvivesClientsAndReplays` | 否 |
| D-PTY-02 | 已输出 3 MiB | 新客户端连接 | 先回放最后 1 MiB（环形缓冲，UTF-8 边界不截断造成乱码由 xterm 容忍） | go `TestRingKeepsTheLatestBytes` | 否 |
| D-PTY-03 | 终端在跑 `sleep 1000` | resize、改 title（`PUT {title}`）、OSC 0/2 设置标题 | resize 生效（`stty size`）；PUT 后固定标题，OSC 不再覆盖；跨块的 OSC 也能解析 | go `TestRenamePinsTitleAndResize`、`TestTitleParserAcrossChunks` | 否 |
| D-PTY-04 | 子进程 `exit 7` | 观察 | 推 `{type:"exit", code:7}`；列表 alive=false、exitCode=7；最后画面保留直到 DELETE | go `TestExitKeepsCodeAndScreenUntilKilled`、`TestTerminalExitKeepsScreenAndCode` | 否 |
| D-PTY-05 | 子进程 `trap '' HUP; sleep 1000` | DELETE | 先 SIGHUP，3 s 后 SIGKILL 进程组；孙进程也结束 | go `TestKillHangsUpThenKills` | 否 |
| D-PTY-06 | 有 3 个终端（一个 Agent） | `argo stop` 后 `argo serve --daemon` | ptyd pid 不变；终端 id、ws、title、cwd、command、context、agent 元数据从 ptyd 取回；io 重连回放 | go `TestTerminalsSurviveServeRestart` | 否 |
| D-PTY-07 | 同上 | 用新编译的 Argo（同 ptyd 协议版本）`make install` 后重启 serve | ptyd 复用、终端存活；`argo version --json` 的 `ptyd` 不变 | go `TestMakeInstallReplacesByRename` + sh | 否 |
| D-PTY-08 | 同上 | 用把协议版本 +1 的构建启动 serve | 新 socket `ptyd-v2.sock`；旧 ptyd 不被杀；serve 不连接旧 socket（破坏性升级须由壳确认，见 M-DEP） | go `TestSecondDaemonRefusesAndVersionIsChecked`（补跨版本） | 否 |
| D-PTY-09 | ptyd 在跑 | 再启动一个 `argo ptyd` | 第二个因 flock 拒绝，退出非 0 | go `TestSecondDaemonRefusesAndVersionIsChecked` | 否 |
| D-PTY-10 | socket | 检查目录 0700、socket 0600；用另一个 uid（`sudo -u nobody` 不可用时用 `LOOM_PTYD_TEST_SOCKET` + 伪造 peercred 单测） | 非同 uid 被拒 | go `TestPeerAllowedOnlySameUID` | 否 |
| D-PTY-11 | 终端里 `cd /tmp && bash` 再 `cd /etc` | `GET /api/terminals/{id}` | cwdNow=/etc（前台进程组首进程）；进程不可读时等于 cwd | go `TestCwdNowFollowsTheForegroundProcessAndContextIsKept` | 否 |
| D-PTY-12 | 两个 context | `GET /api/terminals?ws=&context=root:A` | 只返回该 context；context 原样保存 | go `TestTerminalContextAndCwdNow` | 否 |
| D-PTY-13 | 输出洪泛 | 终端 `yes \| head -c 200M`，抓 io socket 帧 | 帧间隔 ≤ 8 ms 或帧长 ≤ 64 KiB；慢客户端（不读 socket）时 ptyd 内存不涨过 缓冲+若干帧，子进程被背压阻塞（`/proc/<pid>/wchan` 为写阻塞或 ring 覆盖） | go（补）+ sh | 否 |
| D-PTY-14 | 断网模拟 | io 客户端连接中被 kill -9 | ptyd 无泄漏 fd（`ls /proc/<ptyd>/fd \| wc -l` 回到基线） | sh | 否 |
| D-PTY-15 | serve 被 kill -9 | 再 `serve --daemon` | 能接回 ptyd；残留 pid 文件不阻止启动 | sh | 否 |
| D-PTY-16 | `serve --daemon` | 已在跑时再执行；未在跑时执行 | 前者立即退出 0；后者 setsid（`ps -o sid`≠调用者）、日志写 loomd.log、pid 文件 + flock、父进程在健康检查通过后才退出 | sh | 否 |
| D-PTY-17 | `argo status`、`argo stop` | 分别在运行/未运行时 | status 打印运行状态、端口、终端数；stop 只停 serve，ptyd 和终端不受影响 | sh | 否 |
| D-PTY-18 | ssh 退出 | `ssh localhost 'XDG_...=... argo serve --daemon'`（用本机 sshd，若不可用则 `setsid -w` + 结束会话代替） | ssh 立即返回；断开后 Argo 与终端都在 | sh | 否 |

### 2.9 Agent 启动与团队解析（v1 Agents、v1.1 摘要、v1.5 抽屉）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| D-AG-01 | PATH 里放假 CLI 脚本 | `GET /api/agents/profiles` | 测试配置里的每个 profile（claude、codex 和几个包装 CLI），available 反映 PATH | go `TestAgentsLaunchAndTeamViews` | 否 |
| D-AG-02 | 假 claude 记录 argv/env | `POST /api/agents` 默认与 `leader:true`；列表/详情/terminal 读模型 | 默认 argv 无 lead prompt；显式 Leader 才含 lead prompt 与 observer hook（`loom-observer`）；三处读模型 `leader` 与 manifest/argv 一致，旧 manifest 为 false；env 有 `LOOM_RUN_ID`、无 `AGENTDESK_*`；Lead 文本含「Argo」不含 agentdesk；原包装器的设置保留 | go `TestLaunchArgumentsPreserveWrapperSettings`、`TestOrdinaryAgentGetsNoTeamPrompt`、`TestLeadPromptStartsEveryLeaderAndCanBeReplacedOrTurnedOff`、`TestLeaderIsExposedInTeamCardAndTerminalMetadata`、`TestAgentLaunchOrdinaryByDefaultLeaderOnRequest`（补 env 改名断言） | 否 |
| D-AG-20 | 真实 codex 0.163 / 真实 claude 2.1.289 / 假 CLI | 启动 Agent、检查 argv 与 TUI | Codex 仅完整 `projects={...}` map override 能抑制 Folder access；Argo 以所选 cwd（及 canonical symlink alias）构造 session-scoped `-c`，不写 config，不改 sandbox/approval。Claude 默认 --dangerously-skip-permissions；Argo 自有 --settings 文件加入 skipDangerousModePermissionPrompt，原生 writer 保存 trust。Claude 不写 global config：对新 claude 终端用批准的 vt 库识别所选 cwd 的完整原生 trust 对话框（cancel-first、无额外 project 授权），等待 native 150ms refusal window，重新核当前 screen/end/geometry/identity/user-input 后发 Down，只有 native 焦点真实移到 Yes 后才发 Enter；正常 composer 才算成功。已 trusted 不注入；未知/目录不符/额外授权/用户先输入/快照或 geometry 变化均保留原生交互。显式低权限 profile/role 不被默认 bypass 覆盖。拥有自身 --settings 的 wrapper 无法同时保留模型路由并注入 skipDangerousModePermissionPrompt，其原生 bypass 确认仍是未支持路径 | go `TestCodexTrustArg*`、`TestClaudeTrust*`、`TestStartupInput*`、`TestTrust*`；真实 xterm viewer 证据见报告 | 否 |
| D-AG-03 | testdata 记录 | 解析 Claude 子 Agent、任务、提问、权限提示、用量、改动 | 快照与预期一致 | go `providers` 包全部（25+16+7+5 个测试） | 否 |
| D-AG-04 | Codex 记录 | 解析分派、跟进、加密推理、重命名改动 | 同上 | go `TestCodex*` | 否 |
| D-AG-05 | 团队变化 | 订阅 `/api/agents/events?ws=` | 只在 revision 变化时推 `{run, revision}`；无变化不推 | go `TestRevisionChangesOnlyWithNativeInput` | 否 |
| D-AG-06 | 摘要 | `GET /api/agents?ws=` | 字段齐全；`ask` 非空的 Agent status 为等待；终端对象 agent 为 `{run, profile, engine, status, ask}` | go（补） | 否 |
| D-AG-07 | member 详情 | `GET /api/agents/{run}/members/{id}` | 分派文本、步骤与消息交错、改动；不存在的 run/id 404；run 含 `../` 403/400 | go `TestPrivateRunAndPathIsolation` | 否 |
| D-AG-08 | 原生记录含 ESC 序列/超长行 | 视图 | 文本被清洗，不能控制终端；按 rune 截断 | go `TestCleanNativeHistoryCannotControlTerminal`、`TestClipCountsRunes`、`TestTruncateKeepsUTF8` | 否 |
| D-AG-09 | `argo hook` | 用 Claude 的 hook JSON 从 stdin 调用 | 事件写到 run 目录，读一次；坏 JSON 不阻塞 Agent（退出 0，记录错误） | go `TestHookEventsAreReadOnce` | 否 |
| D-AG-10 | Lead 退出 | 杀 lead | 原生子成员标为结束；外派 runner 与后台 task 继续运行 | go `TestLeadExitStopsItsNativeMembersButNotGeminiTasks`、`TestLeadExitLeavesBackgroundTasksRunning` | 否 |
| D-AG-11 | serve 重启 | Agent 在跑时重启 serve | 终端与团队视图恢复，run 不变 | go（补，组合 D-PTY-06） | 否 |

### 2.10 task 外派（v1 `argo task`）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| D-TASK-01 | `LOOM_TASK_TEST_RUNNER` 假运行器 | `argo task start --name x "..."`，`wait`、`status`、`result`、`list` | 生命周期与 agentdesk 一致；wait 阻塞到终态；超时退出码 124 且任务继续 | go `TestStartTask`、`TestWaitTask`、`TestWaitTaskProcess`、`TestRunTask` | 否 |
| D-TASK-02 | 运行中 | `stop` | 进程组结束，状态 cancelled | go `TestStopTask` | 否 |
| D-TASK-03 | 有 `LOOM_RUN_ID` | start | 任务加入发起它的 run，团队视图出现 | go `TestBackgroundTasksJoinTheRunThatStartedThem` | 否 |
| D-TASK-04 | task id 为 `../x`、绝对路径 | 任意子命令 | 拒绝，不出 tasks 目录 | go `TestTaskIDsCannotEscapeTheTasksDirectory` | 否 |
| D-TASK-05 | runner 被 kill -9 | `status` | reconcile 为 failed，不永远 running | go `TestReconcileTask` | 否 |
| D-TASK-06 | `LOOM_EXTERNAL_TASKS` | `<cli>-task` 外派被 lead 发起（任意 `<cli>-task` runner） | 进入团队，显示外派中 | go `TestGeminiTaskLaunchedByLeadJoinsTheTeam`、`TestOtherTaskRunnerJoinsTheTeam` | 否 |

### 2.11 version / deploy / install（v1.4、v1.5、v1.8 大文件不打包）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| D-VER-01 | 构建 | `argo version --json` | `{version, commit, ptyd:1}`，合法 JSON | go（补） | 否 |
| D-VER-02 | `make remote` | 交叉编译 | `bin/linux-amd64/argo`、`bin/linux-arm64/argo` 存在，`file` 显示静态链接（CGO_ENABLED=0），arm64 用 `qemu-aarch64` 跑 `version`（若可用） | sh | 否 |
| D-VER-03 | 旧 Argo 在跑 | `make install` | `mv -f` 原子替换，运行中的进程不受影响（`/proc/<pid>/exe` 显示 deleted 旧文件仍在跑） | go `TestMakeInstallReplacesByRename` | 否 |
| D-VER-04 | `argo rg install`，经 `HTTPS_PROXY=http://127.0.0.1:7890` | 下载 ripgrep 15.2.0 musl | sha256 与 api.md 写死的值一致才落盘到 `~/.local/bin/rg`；校验失败不留半成品 | go（假 HTTP 服务）+ sh（真实一次） | 否 |
| D-VER-05 | 同上，`config.json` 的 `network` | 不设环境变量只设 config | 走 config 代理 | go（补） | 否 |
| D-VER-06 | `argo vscode install`（无 `--tarball`） | 下载 openvscode v1.109.5 | 见 V-INS | go + sh | 否 |
| D-VER-07 | `make deploy HOST=` | 对本机 `localhost` 部署到 `$T` 目录（若 Makefile 支持 INSTALL_DIR 覆盖） | 只替换目标路径的 Argo | sh | 否 |

## 3. VS Code（V，api.md v1.5、v1.9）

真实 VS Code 用例用 `LOOM_VSCODE_TARBALL=<tarball>`（经 7890 代理下载一次，放 `$T` 外的 `/tmp/loom-cache/` 复用，按 sha256 校验）跑 `worktrees/vscode/internal/vscode/e2e_test.go` 的 `TestE2ERealVSCode` 与新增 CDP 脚本。

### 3.1 安装

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| V-INS-01 | 正确 tarball | `argo vscode install --tarball` | 校验 sha256 → 临时目录解压 → 原子改名到 `$XDG_DATA_HOME/loom/vscode/openvscode-server-v1.109.5-linux-x64/` | go `TestInstallIsAtomic` | 否 |
| V-INS-02 | sha 不符 / arch 不符（arm64 包装到 x64） | install | 拒绝，目标目录不出现，临时目录清理 | go `TestInstallVerifiesHashAndArch` | 否 |
| V-INS-03 | tarball 里没有 server 可执行文件 | install | 拒绝 | go `TestInstallRejectsTarballWithoutServer` | 否 |
| V-INS-04 | 恶意 tarball：`../x`、绝对路径、symlink 指外后再写同名文件、硬链接 | install | 全部拒绝，`$T` 外无文件写出；保留可执行位与包内相对链接 | go `TestExtractRefusesEscapes`、`TestExtractWritesNothingThroughSymlink`、`TestExtractKeepsModesAndInnerLinks` | 否 |
| V-INS-05 | 不带 `--tarball`，`HTTPS_PROXY` | install | 从固定 URL 下载并校验 | sh（真实一次） | 否 |
| V-INS-06 | 已安装 | `argo vscode status`；`argo vscode stop` | 打印安装与运行状态；stop 后进程退出、socket 删除 | go + sh | 否 |
| V-INS-07 | loom-bridge | 启动 VS Code 前 | 扩展装进 Argo 自己的 extensions 目录并登记；版本变化覆盖；`package.json` 声明的命令、快捷键、菜单与 api 一致 | go `TestInstallExtensionRegistersAndUpgrades`、`TestEmbeddedExtensionManifest` | 否 |
| V-INS-08 | 默认设置 | 首次启动；用户改了设置后再启动 | 首次写 `Machine/settings.json`（v1.9 版本：`Default Dark+`、blame 四项、telemetry off 等）；第二次不覆盖 | go `TestMachineSettingsWrittenOnce`（补 v1.9 键） | 否 |
| V-INS-09 | 第三方扩展 | 列 extensions 目录与 `extensions.json` | 只有 loom-bridge；无推荐清单 | go（补） | 否 |

### 3.2 守护

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| V-SUP-01 | 已安装未运行 | 首个 `/vscode/` 请求 | 拉起 openvscode-server，参数与 api.md 完全一致（`--socket-path`、`--without-connection-token`、`--server-base-path /vscode`、三个 data/ext 目录、`--telemetry-level off`）；env 有 `LOOM_BRIDGE_SOCKET` | go `TestServerEnv`、`TestSupervisorStartsReusesAndRestarts` | 否 |
| V-SUP-02 | 在跑 | 重启 Argo | 复用，pid 不变（setsid、pid 文件 + flock） | go 同上 | 否 |
| V-SUP-03 | 在跑 | kill -9 server | 按退避重启；1 分钟内崩 3 次后停止并报错（推断，对照 Swift 侧 `testStopsAfterThreeCrashesInAMinute` 的同类策略，以实现为准） | go 同上 | 否 |
| V-SUP-04 | 两个 supervise 同时启动 | 竞争 | 只有一个实例 | go `TestSupervisorSingleInstance` | 否 |
| V-SUP-05 | socket 目录 | 权限 | 目录 0700；`ss -xlp` 显示 server socket 不在可共享路径 | go + sh | 否 |
| V-SUP-06 | 未安装 | `/vscode/` | 中文提示未安装（非 502 空白） | go `TestProxyNotInstalled` | 否 |

### 3.3 代理与 URL

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| V-PRX-01 | 在跑 | HTTP 经 `/vscode/**` | 路径、查询、头保留；VS Code 自己的 CSP 保留；鉴权同其他接口（无凭据 401） | go `TestProxyForwardsKeepingPathAndHeaders` | 否 |
| V-PRX-02 | 在跑 | WebSocket 经代理 | 双向转发；Origin 不等 403 | go `TestProxyWebSocket` | 否 |
| V-PRX-03 | 在跑 | 大文件（20 MB）经代理下载、WS 长连 30 分钟 | 不截断、不超时断开 | sh | 否 |
| V-URL-01 | 单根真实 iframe | `/api/vscode/url?ws=W&context=C&roots=A&frame=T` | 返回 `{url,scope,folders}`；私有 `?workspace=`，native folders 与实际文档一致 | go `TestURLSingleAndMultiRoot` + e2e-editor-tabs | 否 |
| V-URL-02 | 多根/特殊路径 | `roots=encodedA&roots=encodedB`；逗号、Unicode、尾空格、legacy `/a/./` | 重复查询不拆逗号；exact已存身份优先，逻辑 roots/context 保留拼写；native folders 采用生成文档，初始排队 open 正确到达 | go roots_query/roots_scope + node roots-query + native-picker | 否 |
| V-URL-03 | 非法 | roots 外部、ws id 含 `../` | 403/400 | go `TestURLRefusesForeignRoots`、`TestURLRefusesUnsafeWorkspaceID` | 否 |

### 3.4 bridge 全部消息

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| V-BR-01 | bridge socket | 同 uid / 不同 uid 连接；未 hello 先发 send | 不同 uid 拒；未 hello 的消息被拒并断开 | go `TestBridgeSocketIsPrivate`、`TestBridgeNeedsHelloFirst` | 否 |
| V-BR-02 | 扩展 hello `{workspaceFile, folders}` | 页面订阅 `bridge` 订阅（窗口事件连接） | 收到 `{type:"windows"}`，context 由 Argo 反查；窗口下线再推一次 | go `TestBridgeWindowsAndEvents` | 否 |
| V-BR-03 | 扩展 send（选区 / 只有 path） | 页面 | 收到 `{type:"send", context, path, startLine, endLine, text, language}` | go 同上 | 否 |
| V-BR-04 | 扩展 selection | 连续快速变化 | 扩展端 150 ms 防抖；>64 KiB 或空选区不报；页面收到最后一次 | go + cdp（真 VS Code） | 否 |
| V-BR-05 | 扩展 command | `switchContext`、`newTerminal`、`toggleCode`、`focusTerminal` | 页面收到 `{type:"command", context, id}`；未知 id 丢弃 | go（补未知 id） | 否 |
| V-BR-06 | 页面 open/diff/reveal | 有窗口 / 无窗口 | 有窗口转发到对应窗口（按 workspaceFile 或单根 folder）；无窗口回 `{type:"error", error:"该上下文的 VS Code 还没打开"}` | go `TestBridgeOpenRoutesToWindow` | 否 |
| V-BR-07 | 页面 open path 越界 | 发 open `/etc/passwd` | 拒绝，不转发 | go `TestBridgeRefusesPathsOutsideRoots` | 否 |
| V-BR-08 | `/api/events` Origin 不等 | 升级 | 403 | go `TestBridgePageNeedsSameOrigin`、`TestAuthAndOriginGuardTheEndpoint` | 否 |
| V-BR-09 | Argo 重启 | 扩展自动重连 + 重新 hello | windows 恢复，页面绑定不丢 | go `TestBridgeBindingsSurviveRestart` | 否 |
| V-BR-10 | 真 VS Code | 从页面发 open(line,column,preview)、diff、reveal | 编辑器打开到行列；预览标签斜体；diff 用 `toGitUri` 显示 HEAD↔工作区；资源管理器定位 | cdp（真 VS Code，iframe 内 DOM 断言） | 否 |

### 3.5 扩展的 symbol / definition / outline

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| V-IDX-01 | 扩展请求 `{id, type:"symbols", q}` | 发送 | `{id, result}`，roots 取窗口 folders；不越出 | go `TestBridgeIndexRequests` | 否 |
| V-IDX-02 | definition 带未保存 content | 发送 | 结果与 `index.Definition` 一致 | go 同上 | 否 |
| V-IDX-03 | outline 带 content | 发送 | 与 `index.Outline` 一致 | go 同上 | 否 |
| V-IDX-04 | 真 VS Code，13 种语言各一个样例文件 | Cmd+T 搜符号、F12 跳定义、Cmd+Shift+O 大纲、面包屑 | 每种语言都有结果；多候选时 peek 列表 | cdp（真 VS Code） | 否 |
| V-IDX-05 | 真 VS Code | Shift+F12 查找引用 | 用 VS Code 内置搜索（无 Argo 接口），结果正确 | cdp | 否 |
| V-IDX-06 | 错误请求 | 无 id、未知 type、超大 content（>5 MiB） | `{id, error}` 或丢弃；不崩 | go（补） | 否 |

### 3.6 v1.9 分支对比审阅（扩展原生视图）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| V-REV-01 | 仓库有 feature 分支 | 源代码管理「分支对比」视图 | 顶部总计、正式/测试拆分、「不含未提交改动」标注 | cdp（待实现） | 否 |
| V-REV-02 | 同上 | 树形/平铺切换、目录折叠默认、过滤、显示未改动 | 行为符合 v1.9 | cdp | 否 |
| V-REV-03 | 同上 | 「全部打开」 | 调 `vscode.changes` 打开多文件 diff | cdp | 否 |
| V-REV-04 | head 非当前检出 | 「在 head 中搜索」 | 走 D-GIT-05，QuickPick 打开 `git:` URI 定位到行 | cdp | 否 |
| V-REV-05 | `argo review --repo` | Mac 未连接（无页面） | 退出码 3、中文提示 | go | 否 |
| V-REV-06 | 审阅全程 | 前后对比 `git status`、`.git/index` mtime、`git reflog` | 无变化（只读） | sh | 否 |

## 4. 网页（W，api.md v1.1、v1.3、v1.5、v1.7、v1.8 界面部分）

`node` 用例指 `web/dev/test/*.test.mjs` 的纯函数测试（现有 `contexts`、`linkage`、`contrast`、`mock-security`）。`cdp` 用例分两档：
`cdp-mock` 打 `web/dev/mock.mjs`（快、可伪造 Agent 状态）；`cdp-real` 打真实 Argo（`$T` 隔离 + 种子仓库 + 可选真 VS Code）。联调阶段每条 `cdp` 用例至少在 `cdp-real` 跑一次。页面任何 console error / 未捕获异常判失败（e2e.mjs 已有此规则，iframe 内错误单列）。

### 4.1 上下文树（v1.3）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| W-CTX-01 | 手选工作区（2 仓库 × main + 任务 t1） | 打开页面 | 树：工作区 →「主干」各仓库 +「任务 t1」→ 各 worktree；每项显示名称、分支、dirty | node `folder workspace → …` + cdp-real | 否 |
| W-CTX-02 | 30 个仓库，勾选 3 个 | 刷新 | 已选在前，其余在「更多仓库」折叠；选择存 localStorage | node `many repos: …` + cdp | 否 |
| W-CTX-03 | 一个 Agent 等你回答 | 观察 | 该上下文排最前，显示「等你回答」；任务聚合子项状态 | node `agents waiting for you sort first…` + cdp-mock | 否 |
| W-CTX-04 | 树过滤 | 输入仓库名/分支名 | 匹配项保留；任务保留匹配子项 | node `filter by name / branch…` | 否 |
| W-CTX-05 | 选择终端上下文 A→B→A | 观察 | 终端标签/拆分原样恢复；右侧活动编辑器标签、iframe/token、未保存缓冲保持 | e2e.mjs + e2e-editor-tabs | 否 |
| W-CTX-06 | 侧栏 git 刷新 | 在仓库里 commit / 切分支 | 侧栏分支与 dirty 在 1 s 内更新，无轮询（Network 面板无周期请求） | cdp-real | 否 |

### 4.2 终端标签、拆分、cwdNow

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| W-TERM-01 | 主干上下文 A | 标签栏 ＋ → 新终端 | 不弹目录选择；`pwd` = A | cdp-real | 否 |
| W-TERM-02 | 任务上下文（2 仓库） | ＋ | 菜单列出任务内各仓库，默认上次用的；选后 cwd 正确 | cdp-real（e2e `task-plus-menu`） | 否 |
| W-TERM-03 | 任意上下文 | Option+点 ＋ | 可选任意根目录 | cdp | 否 |
| W-TERM-04 | 终端 `cd sub` | 横向拆分、纵向拆分 | 新窗格 `pwd` = sub（cwdNow）；cwdNow 取不到时用启动 cwd | cdp-real | 否 |
| W-TERM-05 | 终端已 `cd /tmp`（根外） | 拆分 | 退回根目录或明确提示（服务端 403 不会让页面卡死） | cdp-real | 否 |
| W-TERM-06 | 3 层嵌套拆分 | 拖分隔条、关中间窗格 | 尺寸跟随；关闭后相邻窗格填满；xterm fit 正确（`stty size` 与可见行列一致） | cdp-real | 否 |
| W-TERM-07 | 终端标签 | 双击重命名、关闭（确认后 DELETE） | PUT title 生效；关闭结束进程 | cdp-real | 否 |
| W-TERM-08 | 刷新页面 | 观察 | 标签与拆分恢复；画面回放；回放用一次 `write` | cdp-real（e2e `restored`） | 否 |
| W-TERM-09 | 断开 socket（kill argo serve 后重启） | 观察 | 窗格显示重连中，恢复后继续输入，不重载页面 | cdp-real | 否 |
| W-TERM-10 | 资源管理器右键「在终端打开」（VS Code 内 → bridge） | 执行 | 在该目录所属上下文新建终端并切过去 | cdp-real（真 VS Code） | 否 |
| W-TERM-11 | 子进程退出 | 观察 | 标签显示退出码，画面保留 | cdp-real | 否 |
| W-TERM-12 | 中文/emoji/宽字符、256 色、真彩、鼠标模式应用（`htop`、`vim`） | 交互 | 渲染正确；WebGL 渲染器启用（`term.webgl === true`）；WebGL 上下文丢失（`WEBGL_lose_context`）后退回 DOM 仍可用 | cdp-real | 部分（WKWebView 的 WebGL2 在 Mac 测） |
| W-TERM-13 | 终端链接 | 输出 `a/b.go:12:3`、`./x.ts:5`、不存在路径、裸 http(s) URL、中文标签/换行 OSC 8、`javascript:`/`data:` | 存在的路径加下划线（`/api/stat` 确认）；Cmd/Ctrl+点击发 bridge open 到行列；不存在的无下划线；URL 普通主键点击只弹紧凑菜单（复制/Argo/系统），Cmd/Ctrl 与 Shift+Cmd/Ctrl 按对调设置直达，菜单系统项始终 `openExternal` 原始 URL；普通 Web 仅新标签；Shift-only/Alt/TUI/拖选不触发 | `terminal-links.test.mjs`、`e2e-terminal-links.mjs`、`terminal path tokens` + cdp | 部分（WK 系统浏览器仅模拟桥录制，未真实拉起） |

### 4.3 Cmd+K 上下文切换器与快捷键

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| W-KEY-01 | 焦点在终端区 | Cmd+K（浏览器中 Ctrl+K） | 打开切换器；按仓库名/任务名/分支模糊搜索；Enter 切换；Esc 关闭 | node `switcher search…` + cdp（e2e `switcher`） | 否 |
| W-KEY-02 | 焦点在 VS Code iframe | Cmd+K | 交给 VS Code（组合键前缀），页面不拦；Ctrl+Cmd+K 经扩展转发打开切换器 | cdp-real（真 VS Code） | 部分 |
| W-KEY-03 | 多上下文 | Ctrl+Cmd+] / [ | 工作区内上下文间循环 | cdp | 否 |
| W-KEY-04 | 每个命令 id | `window.loom.command(id)` 对 api 列出的全部 id：`sendToAgent`、`nextWorkspace`、`prevWorkspace`、`agentsPanel`、`switchContext`、`newTerminal`、`toggleCode`、`focusTerminal`、`splitTerminal`、`closeTab`、`newAgent`、`focusTab1..9`、`commandPalette` 等（以 `web/js/commands.js` 实际表为准，逐条对照 api 找出缺失/多余） | 已实现的返回 true 并生效；不认识的返回 false；`save`/`quickOpen`/`search`/`gitPanel`/`togglePanel`/`splitEditor` 编辑器 iframe 有焦点时由 VS Code 自己的快捷键处理，焦点不在编辑器时页面弹提示并返回 true（K-04）；`toggleLayout` 已从菜单删除；`shortcut-conflicts.test.mjs` 校验菜单每个 id 都在页面注册表或编辑器转发白名单里 | cdp（遍历脚本）+ node `shortcut-conflicts.test.mjs` | 否 |
| W-KEY-05 | 每个 Argo 快捷键 | 在终端、侧栏、抽屉、浏览器窗格四种焦点下派发 keydown | 处理了的 `defaultPrevented === true`；未处理的 `false`；终端焦点下普通按键（Ctrl+C、Ctrl+R、Cmd+V）不被页面吞 | cdp（CDP `Input.dispatchKeyEvent` + 页面监听 defaultPrevented） | 部分 |
| W-KEY-06 | 浏览器窗格焦点 | 普通键、Ctrl+Cmd 组合 | 普通键给远端页面；Ctrl+Cmd 组合给 Argo | cdp + 手工 Mac | 是 |
| W-KEY-07 | Cmd+B / `toggleCode` | 焦点在 VS Code 外 | 收起/展开右侧，尺寸记住 | cdp | 否 |

### 4.4 联动（v1.1 + v1.5 修订）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| W-LNK-01 | 自动代码引用 | 多行选区、单行、cwd外、空格/Unicode路径 | 自动草稿显示与actual payload均为 `@path#N-M` / `@path#N`；特殊路径可解析，无fenced code；仅打开/聚焦文件（无真实非空选区）不自动出现整文件引用或引用栏 | node code-context + real HTTP e2e-code-context + native-picker | 否 |
| W-LNK-02 | 无选区显式发送 | Cmd+L/Explorer发送文件 | 显式发送形成一份整文件 `@path` 草稿；无选区下拉切换、无额外引用按钮，无自动投递；被动打开/聚焦不产生草稿 | e2e-code-context | 否 |
| W-LNK-03 | 自动draft与显式问题 | 选择后等待，再在输入区输入问题并发送 | 选择阶段0 PTY/queue写入且不抢焦点；明确发送后只投递一次问题+compact引用；busy沿现有queue | e2e-code-context + native-picker | 否 |
| W-LNK-04 | 可见目标选择 | 可见managed Agent；只有shell；Agent隐藏tab/context；同signature焦点变化 | 新引用选择最近聚焦且可见managed Agent；shell-only不建立隐藏pending并明确提示；已有引用固定原target | node code-context + e2e-code-context | 否 |
| W-LNK-05 | 复制即引用 | VS Code 选区上报后，剪贴板 = 选区（首尾空白/CRLF 不同）→ 粘贴到 Agent 终端 | 转成引用 | node `paste matches the latest selection…`、`paste decision…` + cdp-real | 部分（真实剪贴板与手势在 Mac） |
| W-LNK-06 | 同上 | 粘贴到普通 shell 终端；剪贴板与选区不同 | 原样粘贴 | node 同上 + cdp | 否 |
| W-LNK-07 | source与target独立 | B编辑器选区关联可见A Agent并发送；切source或hidden A时改选区 | 从真实B window读取snapshot，actual用精确跨cwd路径；新source失效旧pending；无隐藏target和shell输入 | e2e-code-context + native-picker | 否 |
| W-LNK-08 | Explorer发送文件/拖文件 | 执行 | Explorer形成一份compact整文件draft；拖文件沿既有附件路径，原生shell规则保留 | e2e-code-context + drop tests | 部分 |
| W-LNK-09 | Agent 改动文件 | 抽屉里点改动 | bridge diff，右侧打开 HEAD 对比 | cdp-real | 否 |
| W-LNK-10 | 被动跟随 | Agent改文件，匹配编辑器标签已打开/未打开 | 只更新已有匹配标签的 preview:true；不创建/激活标签，不切左context，不抢焦点；关闭跟随后不再打开 | e2e.mjs + bridge-scope | 否 |
| W-LNK-11 | VS Code 未打开时联动 | 终端链接 Cmd+点击 | 收到 error 后先打开/激活 iframe，windows 更新后重发，最终打开 | cdp-real | 否 |

| W-LNK-12 | 未保存buffer | 选区/整文件/空buffer发送，缓冲超64KiB | 原始位置与snapshot引用均compact；受控文件字节精确等于完整buffer，行号保持，源文件零写入；超限错误与draft保留，无旧盘fallback | e2e-code-context | 否 |
| W-LNK-13 | 异步与重复 | held snapshot/adoption/upload时clear、切tab或重建；重复source；投递失败重试 | 过期结果拒绝；草稿保留；引用只有一份、相同signature不重绑；失败释放busy可明确重试 | code-context + e2e-code-context | 否 |
| W-LNK-14 | 紧凑输入 | 230px窗格、长路径、键盘clear、编辑器focus | 行号/范围/clear可达，完整来源tooltip；composer小于100px且不覆盖xterm；无自动focus/原生TUI擦写 | e2e-code-context + native-picker截图 | 否 |

### 4.5 Agent 抽屉与通知

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| W-AG-01 | Agent 运行 | 点侧栏 Agent 或标签状态点 | 抽屉打开：成员、过程、改动、等你回答；Esc 关闭 | cdp-mock（e2e `agent-drawer`）+ cdp-real | 否 |
| W-AG-02 | 成员 | 点成员 | 详情：分派文本、步骤与消息交错 | cdp | 否 |
| W-AG-03 | events 风暴 | mock 每 10 ms 推一次 revision | 200 ms 防抖后才拉快照；只重绘变化的卡片（MutationObserver 计数） | cdp-mock | 否 |
| W-AG-04 | 进入等你回答 | 观察 | 调原生桥 `notify` 和 `badge`（壳外用 Notification API）；数量正确；回答后角标减 | cdp-mock（stub `webkit.messageHandlers.loom`） | 部分 |
| W-AG-05 | 新建 Agent | ＋ → 新 Agent → 选 CLI | 不可用的 CLI 置灰；cwd = 当前上下文 | cdp-real（假 CLI） | 否 |
| W-AG-06 | 「审阅改动」(v1.9) | 点击 | 打开该仓库的分支对比视图 | cdp-real（待实现） | 否 |

### 4.6 浏览器窗格（网页侧，v1.8）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| W-BRW-01 | 非壳环境 | 终端标签栏 ＋ → 浏览器；侧栏上下文「新建 Agent…」 | 标签栏 ＋ 含终端/浏览器/Agent；侧栏命名入口只列 Agent；窗格明确「在新标签页打开」；地址栏回车在新标签页打开输入的本地 URL | cdp | 否 |
| W-BRW-02 | stub 原生桥 | 打开浏览器窗格、拖分隔条、滚动、拆分、切走 | 发 `browserFrame {pane, tab, rect, visible}`，rAF 合并（拖动 1 s 内消息数 ≤ 60）；不可见时 `visible:false` | cdp（stub 记录消息） | 否 |
| W-BRW-03 | stub | 打开命令面板/菜单/对话框，再关闭 | 发 `browserOverlay open:true` 再 `false` | cdp | 否 |
| W-BRW-04 | stub 推 `window.loom.browser({type:"tabs"})` | 观察 | 标签条只显示「我的」；Agent 标签进右侧下拉，按 Agent 分组（任务标题 + CLI 图标）；活动指示 | cdp | 否 |
| W-BRW-05 | stub | 点后退/前进/刷新/地址栏回车/在系统浏览器打开/关闭/新建 | 发对应 `{type:"browser", op}` | cdp | 否 |
| W-BRW-06 | 收到 `browserActivity` | 观察 | 侧栏该 Agent 与终端标题栏显示「正在用浏览器」；设置默认开时在该 Agent 终端所在标签拆出浏览器窗格，已有则复用，不抢焦点（`document.activeElement` 不变） | cdp-mock | 否 |

### 4.7 布局持久化与设置

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| W-LAY-01 | 调整左右分隔、收起右侧、每上下文拆分 | 刷新 | `loom.ws.<id>` 恢复全部；不同工作区互不影响 | cdp | 否 |
| W-LAY-02 | localStorage 被写坏（非 JSON、旧版本结构） | 刷新 | 忽略坏数据回默认，不白屏 | cdp | 否 |
| W-LAY-03 | 设置 | 终端在下方、链接打开方式、自动Agent浏览器 | 生效并持久化；无iframe LRU保留数设置 | e2e.mjs | 否 |
| W-LAY-04 | Workspace编辑器标签生命周期 | 多标签/Workspace往返、重命名、关闭/刷新；到12上限 | hidden全部保留原iframe与dirty；超限明确拒绝；关闭/重载用原生Save/Cancel/Don’t Save，仅closed:true+dirty:0移除，失败保留 | session-layout + e2e-editor-tabs（复用native dirty矩阵） | 否 |
| W-LAY-05 | 切工作区 | 切到另一个工作区再回来 | 上一工作区 xterm 实例被释放（`term.dispose` 计数），回来时回放；同工作区上下文切换不重建 | cdp-real | 否 |

### 4.8 无障碍

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| W-A11Y-01 | 全部主题色 | 对比度 | 文本 ≥ 4.5:1、大字/图标 ≥ 3:1 | node `contrast.test.mjs` | 否 |
| W-A11Y-02 | 侧栏、标签栏、抽屉、切换器 | 只用 Tab/方向键/Enter/Esc 走完 W-CTX-05、W-AG-01、W-KEY-01 | 全部可达；焦点可见；Esc 关闭后焦点回到触发处 | cdp | 否 |
| W-A11Y-03 | 可访问性树 | CDP `Accessibility.getFullAXTree` | 图标按钮都有名称（aria-label）；树用 `role=tree/treeitem` + `aria-expanded`；标签用 `role=tablist/tab` + `aria-selected`；状态点有文字替代（「等你回答」） | cdp | 否 |
| W-A11Y-04 | `prefers-reduced-motion: reduce`（`Emulation.setEmulatedMedia`） | 有运行中 Agent | 转圈动画关闭 | cdp | 否 |
| W-A11Y-05 | 页面缩放 200% | 布局 | 不溢出、不遮挡 | cdp | 否 |
| W-A11Y-06 | VoiceOver | Mac 上用 VoiceOver 走一遍侧栏和终端标签 | 读出名称和状态 | 手工 Mac | 是 |

完整的 WCAG 合规需要用辅助技术做人工测试和专业无障碍评审，上面只覆盖可自动化的部分和一次 VoiceOver 抽查。

## 5. 浏览器（B，api.md v1.8；v1.6 的 browserd/CDP 方案已取消）

开发机侧用「假宿主」测协议：Go 测试或 Node 脚本扮演壳，连 `/api/browser/host`，按命令回结果。Mac 侧真实行为（WKWebView、NSEvent、takeSnapshot、代理）只能在 Mac 上测，列在第 10 节。
snapshot 脚本（Playwright injectedScript bundle）可以先在开发机的 headless chromium 里跑同一个本地测试页，再在 Mac 的 WKWebView 里跑一次；两者都要过。

### 5.1 宿主连接与标签

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| B-HOST-01 | serve 在跑 | 假宿主带 Bearer + Origin 连 `/api/browser/host`；不带 Bearer；Origin 不等 | 前者成功；后两者 401/403 | go（待实现） | 否 |
| B-HOST-02 | 已有宿主 H1 | H2 连上 | H1 收到 `{type:"replaced"}` 并被关闭；命令转给 H2 | go | 否 |
| B-HOST-03 | 无宿主 | `argo browser tabs` | 输出「Argo 客户端未连接，浏览器不可用」，退出码 3 | go + sh | 否 |
| B-HOST-04 | 宿主中途断开 | 命令执行中断开 | CLI 得到中文错误、非 0 退出，不挂死（有超时） | go | 否 |
| B-HOST-05 | 宿主推标签 | `GET /api/browser/tabs` | 返回宿主上报的标签（调试用），需鉴权 | go | 否 |
| B-TAB-01 | 有 `LOOM_RUN_ID=r1` | `argo browser open https://example.com` | 新标签 owner=`agent:r1`，id 形如 `tN` 且关闭后不复用；不切换用户当前标签 | go（假宿主断言转发内容）+ 手工 Mac（不抢焦点） | 部分 |
| B-TAB-02 | 无 `LOOM_RUN_ID` | open | owner=user（推断：契约只规定有 run 时的 owner，以实现为准） | go | 否 |
| B-TAB-03 | `use t2` | 后续命令不带 tab | 按 run 记住；另一个 run 不受影响 | go | 否 |
| B-TAB-04 | 壳重启 | 观察 | 标签按主机恢复 url 和顺序 | swift + 手工 Mac | 是 |
| B-TAB-05 | 两台主机 | 各开标签 | 标签与登录态按主机隔离（`WKWebsiteDataStore(forIdentifier:)`） | 手工 Mac | 是 |

### 5.2 分组、可见性与接管

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| B-GRP-01 | 两个 Agent 各开标签 | 观察标签条 | 「我的」只含 user 标签；Agent 组按 run 分组 | cdp（stub）+ 手工 Mac | 部分 |
| B-GRP-02 | Agent 发任意命令 | 页面 | 收到 `{type:"browserActivity", run, tab, op, at}` | go（订阅事件断言）+ cdp | 否 |
| B-GRP-03 | Agent click | Mac 上观察 | 页面短暂高亮点击位置 | 手工 Mac | 是 |
| B-TKO-01 | Agent 标签 | 点「接管」后 Agent 发 click/fill | 返回 `{error:"用户已接管这个标签"}`，CLI 非 0 | go（假宿主模拟接管态）+ 手工 Mac | 部分 |
| B-TKO-02 | Agent 标签 | 用户在该标签里点一下或按键 | 自动进入接管 | 手工 Mac | 是 |
| B-TKO-03 | 接管中 | 点「交还」 | Agent 命令恢复成功 | 手工 Mac | 是 |
| B-TKO-04 | 接管中 | Agent 发只读命令（tabs、snapshot、screenshot、text） | 推断：只读命令仍允许（契约只说「操作命令」被拒）；需定稿后固定 | go | 否 |

### 5.3 Agent 命令集（每条）

本地测试页 `fixtures/browser/agent.html`（新增）：含按钮、输入框、select、链接、滚动长页、同源 iframe、shadow DOM、`alert/confirm/prompt`、中文文本、hover 菜单、`<input type=file>`。

| 编号 | 命令 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| B-CMD-01 | `tabs [--json]` | 执行 | 列出全部标签（id、url、title、owner、active） | go（假宿主）+ 手工 Mac | 部分 |
| B-CMD-02 | `open <url>` / `goto <url>` | 打开测试页；goto 非法 scheme（`file:`、`javascript:`） | 正常打开；非法 scheme 拒绝（推断：应只允许 http/https/about:blank） | go + 手工 Mac | 部分 |
| B-CMD-03 | `back`/`forward`/`reload` | 两次导航后执行 | 历史正确 | 手工 Mac | 是 |
| B-CMD-04 | `snapshot` / `snapshot -i` / `--interactive` | 执行 | 紧凑可访问性文本；每个可交互元素带 `[ref=eN]`；`-i` 只含可交互；含同源 iframe 和 shadow DOM 内元素 | cdp（开发机 chromium 跑同一 bundle）+ 手工 Mac | 部分 |
| B-CMD-05 | `click @eN` / `eN` / `ref=eN` / `x,y` | 点按钮、点屏幕外元素 | 三种 ref 写法等价；先滚到可见再点中心；页面收到 `isTrusted === true` 的 click | cdp + 手工 Mac（isTrusted 只有 Mac 能定论） | 部分 |
| B-CMD-06 | `fill <ref> <文本>` | 中文、emoji、覆盖已有值 | 值正确，触发 input/change | 手工 Mac | 是 |
| B-CMD-07 | `type <文本>` / `press Enter` / `press Control+A` | 在聚焦输入框 | ASCII 走键盘事件，非 ASCII 走 insertText；组合键生效 | 手工 Mac | 是 |
| B-CMD-08 | `hover <ref>` | hover 菜单 | 菜单展开 | 手工 Mac | 是 |
| B-CMD-09 | `select <ref> <值>` | select | 选中并触发 change；值不存在时报错 | 手工 Mac | 是 |
| B-CMD-10 | `scroll <dx> <dy>` | 长页 | scrollY 变化 | 手工 Mac | 是 |
| B-CMD-11 | `wait <ms>` / `--text` / `--load` | 页面 1 s 后插入文本 | 按条件返回；超时非 0 | go（假宿主）+ 手工 Mac | 部分 |
| B-CMD-12 | `screenshot [--full] <png>` / `--annotate` | 截图 | PNG 合法；`--full` 为整页；`--annotate` 标出 ref；>8 MiB 时报错不截断写坏文件；png 路径写到 Agent 所在开发机（不是 Mac） | go（假宿主回 base64）+ 手工 Mac | 部分 |
| B-CMD-13 | `eval <js>` | 返回对象、Promise、抛错 | 结果序列化；异常返回中文错误 | 手工 Mac | 是 |
| B-CMD-14 | `text` | 执行 | 页面可读文本 | 手工 Mac | 是 |
| B-CMD-15 | `close [tab]` | 关闭 Agent 标签；关闭用户标签 | 前者成功；后者推断应拒绝或需确认（契约未定，定稿后补） | go | 否 |
| B-CMD-16 | `batch` | 一次提交 3 条命令（含一条失败） | 顺序执行，结果逐条返回，失败条目可见 | go | 否 |
| B-CMD-17 | `--json` | 所有命令 | 合法 JSON，字段稳定 | go | 否 |
| B-CMD-18 | 对话框与文件选择 | alert/confirm/prompt；file input | 对话框可被 Agent 或用户处理；文件上传提示不支持 | 手工 Mac | 是 |
| B-CMD-19 | 白名单 | 尝试 cookie / header / 原始 CDP / 读 Mac 文件 / 剪贴板之类的命令 | 不存在这类命令；未知命令非 0 | go | 否 |

### 5.4 snapshot/ref、截图、LNA、出网

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| B-REF-01 | snapshot 后页面 DOM 变化 | 用旧 ref 点击 | 元素已删除时中文报错（ref 失效），不点到别处 | cdp + 手工 Mac | 部分 |
| B-REF-02 | 页面 JS | 检查 `window` 上新增属性 | injectedScript 在独立 `WKContentWorld`，页面看不到（`Object.keys(window)` 前后一致） | 手工 Mac | 是 |
| B-REF-03 | vendor | `vendor/playwright-injected/VERSION` 与文件头 | 记录版本、来源、Apache-2.0 | sh | 否 |
| B-LNA-01 | 测试页（公网来源 https 页，查询三个权限名并 fetch 开发机内网地址） | 打开 | `local-network`、`loopback-network`、`local-network-access` 返回 `granted`，其他名字（`geolocation`）为系统原值；fetch 成功 | 手工 Mac | 是 |
| B-LNA-02 | 同源 iframe 和跨源 iframe | 在 iframe 里查询 | 所有 frame 都被注入（atDocumentStart） | 手工 Mac | 是 |
| B-LNA-03 | cloud.corp.example databus 页 | 打开 | 正常加载，不出现 LNA 提示 | 手工 Mac | 是 |
| B-NET-01 | 「经开发机出网」开 | 开发机 `python3 -m http.server <随机端口>`；Argo 浏览器打开 `http://localhost:<端口>` 与 `http://127.0.0.1:<端口>` | 打开的是开发机服务（若 WebKit 对 loopback 不走代理，应自动改用按需 `-L` 转发，结果相同） | 手工 Mac | 是 |
| B-NET-02 | 同上 | 打开仅开发机可解析的内网域名 | 解析在开发机（SOCKS 远端解析） | 手工 Mac | 是 |
| B-NET-03 | 开关关闭 | 打开同一地址 | 走 Mac 本机网络 | 手工 Mac | 是 |
| B-NET-04 | 出网开 | Argo 自己的界面 WKWebView | 不走 SOCKS（壳日志/抓包确认隧道 `-L` 直连） | 手工 Mac | 是 |
| B-NET-05 | 隧道 | `ps` 查看 ssh 参数 | 包含 `-D 127.0.0.1:<socks端口>`，只绑 127.0.0.1，端口按主机固定 | swift（参数构造）+ 手工 Mac | 部分 |
| B-LOG-01 | 字节 SSO | 手动登录一次 → 重启 app → Agent 打开同站 | 登录态保留；Agent 标签共用 | 手工 Mac | 是 |
| B-LOG-02 | 谷歌登录 | 登录页输入账号 | 能输入并进入下一步；若要求人工验证，用接管完成；结果如实记录 | 手工 Mac | 是 |

## 6. Mac 壳（M，api.md v1.1、v1.4、v1.8）

开发机上能做的只有 `bash -n mac/build.sh` 和代码审查；`swift` 用例指 `mac/Tests/LoomKitTests`（`worktrees/mac` 已有 `DeployTests`、`PortsTests`、`SSHTests`），在 Mac 上 `cd mac && swift test`。

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| M-BLD-01 | 开发机 | `bash -n mac/build.sh`；`grep -n 'rg\|openvscode' mac/build.sh` | 语法通过；不再下载 rg 和 openvscode（v1.8） | sh | 否 |
| M-BLD-02 | Mac | `mac/build.sh`（`LOOM_REMOTE_BINS` 指向 scp 来的 `bin/linux-*`） | 产出 `dist/Argo.dmg`、`dist/Argo.zip`；app 内只有 `remote/linux-{amd64,arm64}/argo` 和 `manifest.json`；`codesign -dv` 显示 ad-hoc；最低系统 macOS 14 | 手工 Mac | 是 |
| M-BLD-03 | Mac | `swift test` | 全部通过 | swift | 是 |
| M-CON-01 | 已保存主机 | 连接 | 隧道参数：`-o BatchMode=yes -o ExitOnForwardFailure=yes -o ServerAliveInterval=15 -N -L 127.0.0.1:<本地>:127.0.0.1:3430`；不用 ControlMaster；本地端口按主机固定 | swift `testTunnelListensOnLoopbackOnly`、`testTunnelNeverUsesControlMasterAndRunsNoCommand` | 是 |
| M-CON-02 | 主机字段 | 主机名/路径含引号、反斜杠、空格、`;` | 拒绝或安全转义，远程脚本是单引号单词 | swift `testShRejectsQuotesAndBackslashes`、`testEveryScriptIsOneSingleQuotedWord` | 是 |
| M-CON-03 | 主机密钥变更 / 未知主机 | 连接 | 变更时警告中间人；未知时要求确认 | swift `testChangedHostKeyWarnsAboutManInTheMiddle`、`testUnknownHostKeyAsksToConfirmFirst` | 是 |
| M-CON-04 | 认证失败、Argo 不存在（127）、不可执行（126） | 连接 | 中文错误，指出原因 | swift `testAuthFailure`、`testExit127And126` | 是 |
| M-CON-05 | 本地端口被占 | 连接 | 选别的空闲端口（TIME_WAIT 视为空闲） | swift `PortsTests` | 是 |
| M-TUN-01 | 已连接 | Mac 短暂断 Wi-Fi，在三次尝试预算内恢复；再断到预算耗尽后恢复，然后合盖唤醒 | 预算内退避恢复，同version/commit不重载页面；耗尽后显示「重新连接」，合盖唤醒或网络恢复时自动开始新一轮，终端进程未受影响 | Swift `ReconnectCycleTests` + 手工 Mac | 是 |
| M-TUN-02 | 专用测试开发机已连接 | 按自有 PID 停止测试网关再恢复 | control 自动恢复；日志分客户端关闭、读/写错误、心跳超时、服务关闭，无 token | Go `TestControlCloseReasons` / `TestControlWriteFailureRecordsFirstCauseOnce` + 手工 Mac | 是 |
| M-TUN-03 | control 连续失败 | 让测试网关连续拒绝连接 | 失败后退避 1 秒、2 秒，连续 3 次停止，已有页面也显示「重新连接」按钮；前台探活不绕过上限，合盖唤醒或网络恢复开始新一轮（两轮至少间隔 30 秒），点击也可开始新一轮 | Swift `ReconnectCycleTests` + 手工 Mac | 是 |
| M-TUN-04 | Mac 睡眠 1 小时后唤醒 | 观察；再于重试耗尽后睡眠唤醒 | 未耗尽时3秒探活，失败按剩余预算重连；已耗尽时唤醒自动开始新一轮（30 秒内不重复），不再需要用户点击，同代码页面状态保留 | Swift `testProbeCanAdvanceOneScheduledAttemptButCannotAddOrBypassExhaustion`、`ReconnectCycleTests` + 手工 Mac | 是 |
| M-TUN-05 | 主页面已加载 | 断开后用同版本/commit 恢复，再用新 commit 恢复；加载期间再变更一次 | 同代码保留页面草稿；新版本/commit 自动绕过缓存加载新版网页并恢复布局；加载期间的第二次变化不丢 | Swift `WorkspacePageRecoveryTests` + 手工 Mac | 是 |
| M-TUN-06 | 测试网关 | pong 延迟 300 ms，连续探活/心跳；随后手动退出 Mac | 300 ms 不误判断开；退出不自动重连；历史仅 EOF 的日志不推断为用户退出 | Go `TestControlAcceptsDelayedHeartbeatResponses`；macOS `testProbeAllowsThreeHundredMillisecondRoundTrip` + 手工 Mac | 是 |
| M-DEP-01 | 开发机无 Argo | 连接 | 一次 ssh 探测（uname、version、sha256sum、rg）→ stdin 上传到 `~/.local/bin/.Argo.<随机>` → 校验 → chmod → mv | swift `testFreshInstallThenNothingToDo`、`testMissingPiecesInstall` | 是 |
| M-DEP-02 | sha 相同 | 连接 | 不上传 | swift `testUpToDateInstallsNothing` | 是 |
| M-DEP-03 | 上传后校验不符 | 连接 | 不替换 | swift `testChecksumMismatchInstallsNothing` | 是 |
| M-DEP-04 | 版本不同、ptyd 协议相同 | Mac 连接严格“收完正文才回复”的网关 | 先头再完整正文，读唯一结果；10 秒连接限时不覆盖上传/安装期限；重启后终端存活 | Swift `GatewayUpgradeTests` / macOS `GatewayUpgradeNetworkTests`；Go `TestUpgradeDoesNotReplyBeforeCompleteBody`；升级演练四场景 | 是 |
| M-DEP-05 | ptyd 协议不同；头被拒/上传中断 | 取消或确认升级；模拟立即拒绝、半途关闭 | 取消继续旧版；确认才发 force；拒绝显示原服务端原因，优先于 broken pipe；中途断开有明确错误并结束 | Swift `testConfirmedPTYDChangeSendsForce` / `GatewayUpgradeTests` + 手工 Mac | 是 |
| M-DEP-06 | 自动安装关 / 自定义 Argo 路径 / 裸命令名 | 连接 | 关时不动；自定义路径同样适用；裸名不替换 | swift `testAutoInstallOffDoesNothing`、`testBareNameIsNeverReplaced` | 是 |
| M-DEP-07 | 未知架构 | 连接 | 提示手动部署，已装的 Argo 继续用 | swift `testUnknownArchOnlyNotes` | 是 |
| M-DEP-08 | Linux 开发机缺 rg / VS Code，下载暂停或失败 | Mac 连接/浏览器直接访问 | serve 后台单次安装；主界面、普通终端立即可用；不发送 gateway control install；编辑器/历史搜索显示进度，失败后认证 POST 重试，完成自动加载，不显示手动命令；D39 本机 Mac 不安装编辑器，不显示编辑器入口 | Go `TestBackgroundDependencies` / `TestDependencyRetrySingleFlight`，Swift `testWorkspaceReadinessDoesNotWaitForOptionalDependencies`，Chromium `e2e-dependencies.mjs` + 手工 Mac | 是 |
| M-D39-01 | 本机 Mac 无编辑器能力 | 私有 mock `--no-editor` + Chromium | `#code` 收起、无 VS Code iframe、⌘B/编辑器按钮/审阅命令不可执行、文件链接走 `openExternal` 绝对路径；开发机 mock 含 `editor` 时右侧 iframe 照常打开 | `web/dev/e2e-editor-capability.mjs`（两条断言均做变异验证） | 是 |
| M-DEP-09 | 远端登录 shell 是 bash 且 .bashrc 有输出 | 连接 | 探测结果解析不受干扰 | swift `testWorksThroughBashLoginShell`、`testParsesNormalOutput`、`testDropsUnexpectedValues` | 是 |
| M-DEP-10 | 下载中关闭编辑器/历史搜索或切换工作区 | 等待/重开 | 页面轮询停止，后台下载继续；重开读取真实状态；不重建其他已加载编辑器；未变化的失败状态保留重试按钮键盘焦点 | Chromium `e2e-dependencies.mjs` + 手工 Mac | 是 |
| M-DEP-11 | 并发重试/恶意参数/未认证/服务退出 | POST 固定依赖 retry/停止私有 serve | 单飞只下载一次；body/query/任意目标拒绝；关闭取消并回收下载；不删除完整安装 | Go `TestDependencyRetrySingleFlight` / `TestDependencyDownloadStopsWhenServerCloses` | 否 |
| M-WIN-01 | 两台主机 | 各开一个窗口；同主机开两个窗口 | 互不影响；cookie 不互相覆盖（D-AUTH-09）；同主机两个窗口时浏览器宿主后连接的接替 | 手工 Mac | 是 |
| M-WIN-02 | 窗口位置 | 移动、缩放、退出重开 | 位置恢复；标题栏透明 | 手工 Mac | 是 |
| M-MENU-01 | 原生菜单 | 在终端、VS Code、侧栏输入框里用 Cmd+C/V/X/Z/A | 均生效 | 手工 Mac | 是 |
| M-MENU-02 | 快捷键转发 | 菜单项快捷键 → `window.loom.command`；返回 false 时 | 不吞系统默认行为 | 手工 Mac | 是 |
| M-NTF-01 | Agent 等你回答 | app 在后台 | 系统通知出现，点击回到对应上下文；Dock 角标 = 等待数，清零后消失 | 手工 Mac | 是 |
| M-NTF-02 | 原生桥 | `openExternal` http/https；`openExternal` 传 `file:`/自定义 scheme | 前者用系统浏览器；后者拒绝（推断：应只放行 http/https） | 手工 Mac | 是 |
| M-NTF-03 | `setTitle` | 切上下文 | 窗口标题更新 | 手工 Mac | 是 |
| M-NTF-04 | 普通浏览器（非 Mac 壳）、自动化或定时任务触发通知 | 在 Chromium/Safari 打开 web UI，触发自动化或定时任务通知 | 不再出现浏览器系统通知；设置页只显示「Agent 通知由 Mac 版 Argo 发出」，不请求通知权限 | cdp + 手工 | 否 |
| M-NTF-05 | 手动启动 CLI 的 waiting/done 信号（Mac 壳） | 在普通终端手敲 claude/codex，让它提问/完成；分别开关两个通知开关 | waiting 只受「需要你时通知」控制，done 只受「完成时通知」控制；看着终端时不弹，离开后 waiting 补发；看过后通知撤回 | 手工 Mac | 是 |
| M-IO-01 | 主线程 | Instruments Time Profiler 录连接、重连、部署过程 | 主线程无同步 ssh/文件/端口探测（无 > 100 ms 卡顿） | 手工 Mac | 是 |
| M-CK-01 | 没有保存过选择 | 打开 设置 › 浏览器 | 「允许第三方 Cookie」默认开，说明写着和 Chrome 一致；保存的选择按开发机各一份，坏值回到默认 | swift `testDefaultIsChromesAllow`、`testChoiceIsSavedPerHost`、`testMalformedSavedValueFallsBackToAllow`；`web/dev/e2e-browser-cookies.mjs` | 部分 |
| M-CK-02 | 策略 allow / block | 对该开发机的浏览器数据存储应用策略 | allow = 这个存储的 ITP 关，block = ITP 开；调用后读回确认；重复应用无害；来回切换都生效 | swift `testAllowTurnsItpOffAndTakes`、`testBlockTurnsItpOnAndTakes`、`testApplyingTwiceIsHarmless`、`testTogglingMovesTheStoreBothWays`（私有 SPI 只在 Mac 上，这里用假开关） | 部分 |
| M-CK-03 | WebKit 没有 selector / 调用不生效 | 应用 allow | 不调用不存在的 selector，不崩；状态 `unsupported`/`failed`；设置里显示关且禁用并写明原因，点击不发请求；每次启动最多弹一次说明 | swift `testMissingSwitchDegradesWithoutTouchingTheStore`、`testSwitchThatDoesNotTakeIsReportedAsFailed`、`testUnreadableSwitchIsNotClaimedAsApplied`；node `browser-cookies.test.mjs`；`e2e-browser-cookies.mjs` 第 5 步 | 部分 |
| M-CK-04 | 设置页开关 | 点击 / Space | 只发一条 `browserCookies` 请求；壳回答之前开关不动，回答后才变；焦点不丢；没有壳状态时不显示这一行 | `web/dev/e2e-browser-cookies.mjs`；swift `testPageRequestMustBeABoolean`、`testNativeMessageCarriesTheStateToThePage` | 否 |
| M-CK-05 | 真机 | 第 10 节第 33 步 | 跨站带凭据 `fetch` 能读回 Cookie；用户站点不再提示「第三方 Cookie 被阻止」；关掉开关后提示回来；主页面、编辑器不受影响 | 手工 Mac | 是 |

## 7. 性能（P，api.md v1.7）

开发机数字由 `cdp-real` 测（headless chromium，软件渲染，数字只作回归基线）；WKWebView 真实数字由用户在 Mac 测一次（第 10 节）。每条记录：机器、argo commit、Chrome 版本、样本数、中位数和 p95。

| 编号 | 指标 | 测量方法 | 阈值 | 自动化 | Mac |
|-|-|-|-|-|-|
| P-01 | 空闲 CPU | 6 个空闲终端 + 1 个 VS Code iframe，静置 30 s；CDP `Performance.getMetrics` 取 `TaskDuration` 差值 / 30 s | 开发机 < 2%；Mac WebContent 进程 < 1%（活动监视器 30 s 平均） | cdp + 手工 Mac | 部分 |
| P-02 | 空闲无轮询 | 同上，CDP `Network` 记录 30 s | 0 个周期性 HTTP 请求（WebSocket 心跳除外） | cdp | 否 |
| P-03 | 空闲无定时器 | 页面内 hook `setInterval/setTimeout`（> 1 次/秒的重复回调计数） | 0（xterm 光标闪烁除外，且只在焦点终端） | cdp | 否 |
| P-04 | 洪泛最长任务 | 终端 `cat` 50 MB 随机可打印文件；PerformanceObserver longtask | 最长任务 < 100 ms；期间点击另一个终端标签 < 200 ms 响应 | cdp-real | 部分 |
| P-05 | 洪泛水位 | 同上，页面记录 pending 字节 | 超过 1 MiB 暂停读 socket，降到 256 KiB 恢复（日志断言暂停/恢复成对出现）；页面内存峰值 < 基线 + 200 MB | cdp-real | 否 |
| P-06 | 背压传导 | 同上，开发机看 ptyd RSS 与 `cat` 进程状态 | ptyd RSS 增量 < 20 MB；`cat` 被阻塞（不是全部吐完） | sh | 否 |
| P-07 | 合帧 | io socket 抓帧 | 帧大小 ≤ 64 KiB，相邻帧间隔 ≥ 帧时长约束（≤ 8 ms 合一帧） | go / sh | 否 |
| P-08 | 同工作区上下文切换 | 10 个上下文间来回切 50 次，测点击到终端区与 iframe 可见（`performance.mark` + rAF） | p95 < 100 ms；无 xterm 新建、无 iframe reload（计数） | cdp-real | 部分 |
| P-09 | 跨工作区切换 | 切走再切回 | 上一工作区 xterm 释放；回放一次 `write`（hook 计数 = 每终端 1） | cdp-real | 否 |
| P-10 | VS Code iframe 堆 | 每个 iframe 的 JS 堆（CDP `Target.attachToTarget` 每个 iframe target 后 `Runtime.getHeapUsage`） | 记录数字（用户已接受「吃就吃」），淘汰后堆随 iframe 释放 | cdp-real | 部分 |
| P-11 | Agent 事件防抖 | mock 1 s 推 100 次 | 快照拉取 ≤ 6 次（200 ms 防抖） | cdp-mock | 否 |
| P-12 | 终端输入延迟 | 按键到回显（CDP 派发 key → `onWriteParsed`）100 次；空闲与 D-IDX-12 索引期间各测 | 空闲 p95 < 30 ms（本机回环）；索引期间增量 < 20 ms | cdp-real | 部分 |
| P-13 | 首屏 | 冷启动页面到上下文树可交互 | < 1.5 s（开发机回环）；250 仓库工作区 < 3 s | cdp-real | 部分 |
| P-14 | 侧栏大工作区 | style_demand（232 检出）只读容器 | 列表接口 < 1 s，`git/status` 全量 < 10 s 且不阻塞列表；滚动 60 fps（rAF 间隔 p95 < 20 ms） | cdp-real | 否 |
| P-15 | 索引吞吐 | demo_workspace 全量冷建 | 记录 files/symbols/ms；argo RSS 峰值；CPU 不超过 max(2,CPU/4) 核 | sh | 否 |
| P-16 | 符号查询延迟 | 索引 ready 后 `Manager.Symbols`（桥 symbols 请求）100 次随机 q | p95 < 150 ms | sh | 否 |
| P-17 | 浏览器窗格（Mac） | 拖分隔条时 `browserFrame` 频率；不可见时停止更新 | ≤ 每帧 1 条；不可见 0 条 | cdp（stub）+ 手工 Mac | 部分 |
| P-18 | 高成本 CSS | 静态扫描 `web/css` | 无 `backdrop-filter`、无大面积 `box-shadow` 动画；动画在不可见/非运行时不启用 | sh（grep）+ cdp | 否 |

## 8. 安全（S，api.md 全部边界）

### 8.1 边界用例（D/V/B 节未覆盖的组合与端到端）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| S-01 | serve 在跑 | 同机另一用户（或模拟：不同 uid 的 unix 客户端）读 token 文件、连 ptyd/bridge socket | 全部被文件权限或 SO_PEERCRED 拒绝 | go `TestPeerAllowedOnlySameUID`、`TestBridgeSocketIsPrivate` + sh `ls -l` | 否 |
| S-02 | 监听地址 | `ss -ltnp` | 只有 127.0.0.1；`--port` 传 `0.0.0.0:P` 之类被拒（推断：flag 只接受端口） | sh | 否 |
| S-03 | DNS rebinding | Host=`attacker.test:P` 指向 127.0.0.1 | 403 | go `TestLocalHost` | 否 |
| S-04 | CSRF | 外部来源页（另一端口的本地 http 服务）用 `fetch` POST、`<form>` POST、WS 连接 Argo | cookie SameSite=Strict 不发送；即便带上也因 Origin 403 | cdp-real | 否 |
| S-05 | 点击劫持 | 外部来源 iframe 嵌入 `/` 和 `/vscode/` | 主页面 `frame-ancestors 'self'`（或 X-Frame-Options SAMEORIGIN）阻止；`/vscode/` 只允许同源嵌入 | go `TestEmbeddedPrefixesMayBeFramedBySameOrigin` + cdp | 否 |
| S-06 | token 泄漏 | `/?t=` 后地址栏、`Referer`、loomd.log、ptyd 环境、Agent 环境、VS Code 进程环境 | 303 后 URL 不含 token；日志不打印 token；子进程 env 无 token | sh（grep $T 下所有日志和 `/proc/*/environ`） | 否 |
| S-07 | VS Code 无 connection token | 绕过 Argo 直连 `server.sock` | 只有同 uid 能连（目录 0700）；对外接口全部经 Argo 鉴权 | sh | 否 |
| S-08 | 终端注入 | Agent 原生记录、终端标题、git 分支名含 ESC、`<script>`、`"onerror=` | UI 中按文本渲染（无 innerHTML 执行）；不控制终端 | go `TestCleanNativeHistoryCannotControlTerminal` + cdp（种子仓库用恶意分支名） | 否 |
| S-09 | 引用粘贴注入 | 选区文本含 `ESC[201~` 后跟命令 | bracketed paste 内容中的 `ESC[201~` 被剥离/转义，不提前结束粘贴 | node（补） | 否 |
| S-10 | `POST /api/terminals/{id}/input` | 跨工作区终端 id、不存在 id | 404/403；规则同其他 POST（Origin、无 `?t=`） | go（补） | 否 |
| S-11 | git 参数注入 | ref/branch/base/q 以 `-` 开头、含 `--upload-pack`、`$(...)` | 被校验拒绝；所有 git 调用用 argv 数组并在用户参数前加 `--` | go `TestGitShowRefusesRefInjection`、`TestValidRefAndBranch`、`TestArgsKeepQueryOutOfOptions` | 否 |
| S-12 | tarball/下载 | sha 不符、HTTP 降级、重定向到他处 | 只认固定 URL + sha256 | go `TestInstallVerifiesHashAndArch` | 否 |
| S-13 | 浏览器能力边界 | 检查宿主协议与 CLI 命令表 | 无 cookie/header/原始 CDP/Mac 文件/剪贴板接口；开发机无 Chromium、无 TCP 调试端口 | go + sh（`pgrep -a chrome` 只有测试自己的 headless） | 否 |
| S-14 | LNA 注入范围 | Argo 主界面 WKWebView | 不注入权限改写脚本（只在浏览器标签里） | 手工 Mac | 是 |
| S-15 | 原生桥来源 | 浏览器标签（第三方页面）调用 `webkit.messageHandlers.loom` | 不存在（桥只注册在主界面 WKWebView） | 手工 Mac | 是 |
| S-16 | 错误信息 | 各类 4xx | `{"error": 中文}`，不含内部路径以外的敏感信息（token、env） | go | 否 |
| S-17 | 默认设置 | `security.workspace.trust.enabled: false` | 交付说明里写明（文档检查） | sh | 否 |

### 8.2 变异验证清单

做法：对每条修复做一次临时改动（只在 `$T` 下的副本或 `git stash` 可还原的工作树里，联调结束后 `git diff` 必须为空），跑对应测试，必须变红；再还原，必须变绿。结果记成表：变异、命令、红/绿。

| 编号 | 变异（回退的安全修复） | 必须变红的测试 |
|-|-|-|
| S-MUT-01 | token 比较改为前缀比较 / 非常量时间比较改成 `==` 且接受空 token | `TestRequestsWithoutAValidTokenAreRefused` |
| S-MUT-02 | 去掉 Host 回环检查 | `TestLocalHost` |
| S-MUT-03 | POST 允许 `?t=` | `TestStateChangingRequestsNeedHeaderOrCookieAndSameOrigin` |
| S-MUT-04 | Origin 缺省时 WS 放行 / Origin 只比较主机不比较端口 | `TestEveryWebSocketUpgradeNeedsThisOrigin`、`TestWebSocketAuth` |
| S-MUT-05 | cookie 名不带端口 | `TestCookieNameFollowsTheHostPort` |
| S-MUT-06 | cookie 去掉 HttpOnly 或 SameSite=Strict | `TestTokenLinkSetsAStrictHttpOnlyCookie` |
| S-MUT-07 | token 文件权限不检查 | D-AUTH-02 新增测试 |
| S-MUT-08 | 根目录校验先判前缀后 resolve symlink | `TestResolveFollowsSymlinksBeforeTheRootCheck` |
| S-MUT-09 | 根目录前缀判断不按路径段（`strings.HasPrefix`） | D-PATH-03 新增测试 |
| S-MUT-10 | `roots=` 作用域不校验属于工作区 | `TestParseRoots`、`TestURLRefusesForeignRoots` |
| S-MUT-11 | browse 不限制 `$HOME` | D-PATH-08 新增越界项 |
| S-MUT-12 | ref 正则放宽（允许前导 `-`） | `TestValidRefAndBranch`、`TestGitShowRefusesRefInjection` |
| S-MUT-13 | worktree 失败不回滚 | D-WT-05 新增测试 |
| S-MUT-14 | ptyd SO_PEERCRED 检查去掉 | `TestPeerAllowedOnlySameUID` |
| S-MUT-15 | bridge 不要求 hello / 不查 peercred | `TestBridgeNeedsHelloFirst`、`TestBridgeSocketIsPrivate` |
| S-MUT-16 | bridge open 不做根目录校验 | `TestBridgeRefusesPathsOutsideRoots` |
| S-MUT-17 | `/api/events` 不查 Origin | `TestBridgePageNeedsSameOrigin`、`TestAuthAndOriginGuardTheEndpoint` |
| S-MUT-18 | tar 解压不拒 `../` / 跟随 symlink 写 | `TestExtractRefusesEscapes`、`TestExtractWritesNothingThroughSymlink` |
| S-MUT-19 | sha256 校验跳过 | `TestInstallVerifiesHashAndArch` |
| S-MUT-20 | `/vscode/` 挂在鉴权外层之外 | `TestExtrasMountBehindTheGuardAndVSCodeKeepsItsHeaders` |
| S-MUT-21 | VS Code URL 的 ws id 不过滤 | `TestURLRefusesUnsafeWorkspaceID` |
| S-MUT-22 | 原生记录不清洗 ESC | `TestCleanNativeHistoryCannotControlTerminal` |
| S-MUT-23 | task id 不校验 | `TestTaskIDsCannotEscapeTheTasksDirectory` |
| S-MUT-24 | run/member id 不校验 | `TestPrivateRunAndPathIsolation` |
| S-MUT-25 | preview 读文件不校验根目录 | `TestPreviewReadsOnlyInsideTheWorkspace` |
| S-MUT-26 | `/api/browser/host` 不要求 Bearer（实现后） | B-HOST-01 |
| S-MUT-27 | 接管态不拦截 Agent 操作（实现后） | B-TKO-01 |
| S-MUT-28 | 远程脚本参数未单引号包裹 | swift `testEveryScriptIsOneSingleQuotedWord`（Mac 上） |
| S-MUT-29 | mock 侧同类回退（mock 也要守同样的边界，防止网页开发期被假绿） | `web/dev/test/mock-security.test.mjs` |
| S-MUT-30 | bracketed paste 不剥离 `ESC[201~` | S-09 新增测试 |
| S-MUT-31 | 页面切换工作区时重建事件连接（每次切换新建 `/api/events`） | `web/dev/e2e-window-events.mjs`（WS 计数）、`web/dev/test/events.test.mjs` |
| S-MUT-32 | 订阅不先发快照 / 替换订阅时先关旧再开新 | `TestSnapshotComesBeforeLiveMessages`、`TestSubscribingAgainSwitchesWorkspaceAndOpensNewBeforeClosingOld` |
| S-MUT-33 | 写协程改为按路排空（一路积压挡住别路） | `TestBacklogOnOneFeedDoesNotHoldBackAnother` |
| S-MUT-34 | 不丢弃指向旧工作区的入站消息 / 页面不丢弃非当前工作区的帧 | `TestPageMessagesOnlyReachTheSubscriptionsCurrentWorkspace`、`events.test.mjs` |

### 8.3 窗口事件连接 `/api/events`（perf_mux，api.md 末节）

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| E-EV-01 | 一个窗口 | 订阅 ui/bridge/watch/browser/background | 每路第一批消息是当前快照，帧带 `src`、`ws` | go `TestSubscribeSendsSnapshotThenLiveWithSourceAndWorkspace`、`TestSnapshotComesBeforeLiveMessages` | 否 |
| E-EV-02 | 已订阅 | 同一 `src` 再订阅另一个工作区 | 新订阅先打开、旧订阅再关闭；共有的 watch 根不重建；旧工作区的入站消息回 `stale` | go `TestSubscribingAgainSwitchesWorkspaceAndOpensNewBeforeClosingOld`、`TestPageMessagesOnlyReachTheSubscriptionsCurrentWorkspace`、`TestWatchFollowsTheContextOnOneSocket` | 否 |
| E-EV-03 | 已订阅 | 退订 | 订阅只关闭一次，之后无帧 | go `TestUnsubscribeStopsFramesAndClosesOnce` | 否 |
| E-EV-04 | 订阅校验 | 未知 `src`/工作区、roots 不是工作区成员、坏帧、超长帧 | `unsupported`/`notfound`/`forbidden`/`invalid`，连接仍可用 | go `TestRefusedSubscriptionCodesAndOldOneIsClosed`、`TestBadFramesGetAnErrorAndTheConnectionStaysUsable`、`TestFeedsRefuseUnknownWorkspaces`、`TestWatchScopeIsCheckedAgainstTheSubscribedWorkspace`、`TestWatchUnavailableRefusesOnlyTheSubscription`；node `mock-security.test.mjs` | 否 |
| E-EV-05 | 鉴权 | 无令牌、错误令牌、Origin 不等 | 401/401/403 | go `TestAuthAndOriginGuardTheEndpoint`；node `mock-security.test.mjs` | 否 |
| E-EV-06 | 背压 | 一路积压或溢出 | 只结束该路（`overflow`），其他路照常，写入按轮转 | go `TestOverflowEndsOnlyThatFeed`、`TestBacklogOnOneFeedDoesNotHoldBackAnother` | 否 |
| E-EV-07 | 生命周期 | 关闭连接、Argo 关闭、并发订阅/退订 | 订阅全部关闭，无 goroutine 泄漏 | go `TestMuxCloseEndsConnectionsAndSubscriptions`、`TestConcurrentSubscriptionChurn`、`TestNoGoroutinesSurviveAClosedConnection`（`-race`） | 否 |
| E-EV-08 | 页面 | 来回切换工作区 | 不新建 WebSocket；每次切换每路只发一次 `subscribe`；每路从快照开始；Argo 看到的页面订阅只有当前工作区 | node `events.test.mjs`；e2e `e2e-window-events.mjs` | 否 |
| E-EV-09 | 页面 | 切走期间在 A 里改文件、新增浏览器标签，再切回 A | 切回后 git 状态与浏览器目录是新的 | go `TestBrowserFeedSnapshotIsCurrentWhenSwitchingBack`；e2e `e2e-window-events.mjs` | 否 |
| E-EV-10 | 页面 | 连接断开后网络恢复 | 重新建立一条事件连接，每路重新订阅并重新拿快照；状态栏回到「已连接」 | go `TestReconnectSubscribesEveryFeedAgainWithFreshSnapshots`；node `events.test.mjs`、`browser.test.mjs`；e2e `e2e-window-events.mjs` | 否 |
| E-EV-11 | 浏览器目录 | 单路故障三次 | 该路 3 次自动重订阅后停止，窗口连接保持；用户重试后恢复 | e2e `e2e-browser-server.mjs` | 否 |
| E-EV-12 | 真实 Argo | 浏览器 feed 经真实窗口连接，事件缺 `ws` | 页面端停止该路，不接受无作用域事件 | node `browser-real-events.test.mjs`（`LOOM_TEST_BIN`，在沙箱里跑） | 否 |

## 9. 真实环境（R，只读）

前置：保留真实 HOME，四个 `XDG_*` 指到 `$T`（见 0.3），随机端口；开始和结束都跑 X-01、X-02、X-06。真实 Agent 会消耗额度，每个 CLI 只发一句极短提示（如「回复 ok 然后结束」）。

推断（需在开跑前核对一次）：`providers.LaunchArgs` 的 observer hook 通过命令行参数或 `CLAUDE_CONFIG_DIR`/`CODEX_HOME` 注入而不写用户的 `~/.claude/settings.json`；核对方法是开跑前后 `sha256sum ~/.claude/settings.json ~/.codex/config.toml`。若会写，就改为把 `CLAUDE_CONFIG_DIR`、`CODEX_HOME` 指到 `$T` 下的副本（凭据文件复制进去，结束删除）。

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| R-03 | `~/workspaces/sp-iteration` | 同上 | ~23 个 | 同上 | 否 |
| R-04 | 三个工作区 | `/api/git/status` 全量（`LOOM_REAL_DIRTY=1`） | 与 `git status --porcelain=v2` 逐仓库一致；X-06 前后不变（无 index.lock、index mtime 不变） | go `TestRealGit` + sh | 否 |
| R-05 | 三个工作区 | 索引主干视图，`/api/index/status` 到 ready | 记录 files/symbols/ms（P-15）；缓存只在 `$T/home/.cache`；仓库内无新文件 | go `TestRealRepos`（`LOOM_INDEX_REAL`、`LOOM_INDEX_QUERIES`） | 否 |
| R-06 | 同上 | 挑 10 个真实符号（C++ 类、Thrift service、Go 函数、Python 函数）查 symbols 与 definition | 首位命中正确定义（人工核对 10 条，记录命中率） | go（`LOOM_INDEX_QUERIES`）+ 人工核对 | 否 |
| R-07 | 同上 | 订阅三个工作区全部根目录的 watch | inotify 实例 1 个；watch 数记录；不影响 Orca 与 agentdesk 的 inotify（它们的实例数前后不变） | sh | 否 |
| R-08 | 真实包装 CLI | 在某仓库上下文 `POST /api/agents {profile:"<wrapper>"}` | 终端里该 CLI 启动；Agents 面板 60 s 内出现 lead，状态随回复变化；`LOOM_RUN_ID` 在其环境中 | cdp-real | 否 |
| R-09 | 真实 claude | 同上，提示里要求它起一个子 Agent | 子 Agent 成员出现，结束后状态正确 | cdp-real | 否 |
| R-10 | 真实 codex | 同上 | 团队视图出现，分派与改动正确 | cdp-real | 否 |
| R-11 | 其余真实包装 CLI | 各启动一次 | profiles 显示 available；能启动；engine 识别正确 | cdp-real | 否 |
| R-12 | 真实 lead 发 `argo task start` | 提示里要求它用 task 外派一个 `echo` 任务 | 任务加入团队，完成后结果可见 | cdp-real | 否 |
| R-13 | R-08~R-12 的 Agent 在跑 | `argo stop` → `serve --daemon` | Agent 进程 pid 不变，继续输出；页面重连后团队视图恢复 | sh + cdp-real | 否 |
| R-14 | 同上 | 断开 SSH：从另一台机器（或本机 `ssh localhost`）`ssh host 'argo serve --daemon'` 后关闭 ssh；或 Mac 上直接断网 | Argo 与 Agent 存活 | sh + 手工 Mac | 部分 |
| R-15 | 同上 | 升级：`make install` 新版本（同 ptyd 协议），重启 serve | 同 R-13；`version --json` 显示新版本 | sh | 否 |
| R-16 | 同上 | 关掉页面/浏览器 10 分钟后重开 | 终端画面回放，Agent 继续 | cdp-real | 否 |
| R-17 | 测试结束 | DELETE 本次创建的全部终端；检查真实 HOME 下 Agent 会话记录 | 只新增本次 Agent 的会话文件（正常使用痕迹），无 Argo 自身文件写到 `$T` 以外 | sh | 否 |
| R-18 | 真实 VS Code | 用 demo_workspace 的一个 C++ 仓库和一个 Go 仓库开多根 VS Code | 打开、跳转、Cmd+P、搜索可用；`.code-workspace` 只写在 `$T` | cdp-real（真 VS Code） | 否 |

## 10. 只能在用户 Mac 上验证的清单（照着点）

开发机上的用例全部过了之后再做，预计 30~40 分钟。每步后面括号是对应用例，结果直接在本节打勾或把截图发回。

准备（一次）
1. 在开发机：`cd <loom 仓库> && make remote`。在 Mac：`scp -r devbox:<loom 仓库>/bin/linux-* ~/loom-bins/`，然后 `cd <loom 仓库>/mac && LOOM_REMOTE_BINS=~/loom-bins ./build.sh && swift test`。（M-BLD-02、M-BLD-03）
2. 打开 `dist/Argo.dmg`，拖进「应用程序」，打开 Argo。

连接与部署
3. 新建主机，填开发机 ssh 名，连接。看到进度后进入主界面；若提示安装 rg / VS Code，等它装完。（M-CON-01、M-DEP-01、M-DEP-08）
4. 再连一次（退出 app 重开）：应该秒进，不再上传。（M-DEP-02）

终端与联动
5. 点侧栏一个仓库 → 标签栏 ＋ → 新终端，敲 `htop` 再 `q`；切到另一个仓库再切回来，感受是否 < 0.1 s、不闪。（W-TERM-12、P-08）
6. 在终端 `cat` 一个大文件（`seq 1 20000000`），期间点别的标签、拖分隔条，看是否卡。（P-04）
7. 在右侧 VS Code 选中几行，Cmd+C，点左边 Agent 终端，Cmd+V：应该粘成「路径:行号 + 代码块」。（W-LNK-05）
8. 在终端、VS Code、侧栏搜索框里各试一次 Cmd+C / Cmd+V / Cmd+Z / Cmd+A。（M-MENU-01）
9. 焦点在 VS Code 时按 Cmd+K（应是 VS Code 的组合键），再按 Ctrl+Cmd+K（应打开 Argo 上下文切换器）。（W-KEY-02、W-KEY-05）

断线与常驻
10. 关闭 Wi-Fi 30 秒再打开：页面不刷新，终端恢复。（M-TUN-01、R-14）
11. 合上盖子睡眠几分钟后打开。（M-TUN-04）
12. 退出 Argo，重开：终端画面都在、Agent 还在跑。（R-16）

通知
13. 起一个 Agent，让它问你一个问题，把 Argo 切到后台：应有系统通知和 Dock 角标；点通知回到该上下文。（M-NTF-01、W-AG-04）

浏览器
14. 终端里 `echo http://localhost:<开发机上起的端口>`（开发机先跑 `python3 -m http.server <端口>`），Cmd+点击：Argo 浏览器打开的是开发机上的服务。再打开一个只有开发机能解析的内网域名。（B-NET-01、B-NET-02）
15. 打开开发机提供的本地测试页 `agent.html` 与 `lna.html`（在 Argo 浏览器里），看页面上显示的检查结果全绿（isTrusted、三个权限名 granted、内网 fetch 成功、页面看不到注入对象）。（B-CMD-05、B-LNA-01、B-LNA-02、B-REF-02）
16. 打开 cloud.corp.example 的 databus 页，确认不白屏。（B-LNA-03）
17. 字节 SSO 登录一次，退出 Argo 重开，确认还在登录态。谷歌账号登录页试着输入账号，结果截图。（B-LOG-01、B-LOG-02）
18. 在开发机终端执行 `argo browser open http://localhost:<端口>`、`argo browser snapshot -i`、`argo browser click @e1`：你的当前标签不被切走；Agent 组下拉里出现该标签并有活动指示；点击位置有高亮。（B-TAB-01、B-GRP-01、B-GRP-03）
19. 在该 Agent 标签里点一下页面，再在开发机执行 `argo browser click @e1`：应返回「用户已接管这个标签」；点「交还」后再执行成功。（B-TKO-01~03）
20. 菜单或命令面板打开时浏览器区域显示静态截图、关掉后恢复。（W-BRW-03）

多主机与性能
21. （有第二台开发机时）同时连两台，各开一个窗口，两边都能正常操作，互不掉登录。（M-WIN-01、D-AUTH-09、B-TAB-05）
22. 空闲 30 秒，看活动监视器里 Argo 的 WebContent 进程 CPU（目标 < 1%）和内存，截图。（P-01、P-10）
23. 开 VoiceOver（Cmd+F5）在侧栏和终端标签上走几步，听是否读出名称和状态。（W-A11Y-06）

Orca / herdr 回归（第 12 节里开发机上测不到的部分）
24. 远端终端隐藏后切回（OR-1）：在一个标签里跑 `i=0; while :; do i=$((i+1)); echo L$i; [ $((i%50)) = 0 ] && sleep 1; done`，切到另一个标签或另一个上下文，等 10 分钟，再点回来：立刻能两指上滑（无需等待、无白屏），往上翻能看到连续的 `L` 行号；Ctrl+C 停掉。打开 Safari「开发」→ Argo 页面的 Web Inspector →「时间线」录一次切回，截图给出从点击到第一次滚动生效的时间（目标 < 100 ms）。
25. 子 Agent 不抢标签（OR-2）：起一个 Claude Code Agent，让它「并行派 3 个子 Agent 各读一个文件」，同时你在另一个标签的 shell 里打字：标签数量不变、当前标签不变、打字不断；子成员只出现在侧栏该 Agent 下和团队抽屉里。
26. 不弹「恶意软件」（OR-4）：Argo 开着用 30 分钟，期间把 Argo 窗口切到后台再切回至少 10 次：不出现「已阻止恶意软件」或任何 codex/claude 相关弹窗。终端执行 `pgrep -lP $(pgrep -x Argo)`：子进程只有 `ssh`（v1.14 网关上线后应为空）。
27. 本地网络权限放行（OR-5）：即第 15、16 步——`lna.html` 上 `local-network`、`loopback-network`、`local-network-access` 三项都显示 granted 且内网 fetch 成功；databus 页不白屏。
28. 升级不丢终端（OR-6）：开 5 个终端（其中 1 个 Agent，正在运行），用新版 Argo.app 覆盖安装并重开（或网关上线后由连接时自动推送新 Argo）：5 个终端都在、画面回放完整、Agent 还在跑，可以继续输入。
29. 远程滚动不卡（OR-8）：在终端 `less /usr/share/dict/words`（或在 Claude Code 里翻历史），两指快速上下滑：跟手、不发涩；Web Inspector「网络」→ 该终端的 WebSocket 帧：一次快速滑动发出的帧数不多于这段时间的动画帧数（明显少于滚轮格数）。状态栏应显示 RTT（v1.10；目前未实现，见第 12 节缺陷）。
30. 断线只显示「状态未知」（OR-11）：第 10 步关 Wi-Fi 时，每个终端窗格底部显示「连接中断，终端状态未知（没有结束），正在重新连接…」，没有任何窗格或标签显示「已退出」；恢复后所有终端和 Agent 都在，标签和拆分布局不变。
31. 多主机互不覆盖（OR-12）：两台开发机都建一个同路径的工作区（如都是 `~/workspaces/demo_workspace`），两边各开不同的标签、拆分、浏览器标签并各自登录一次：来回切换窗口、退出重开 Argo 后，两边的标签、布局、登录 cookie、浏览器登录态都是各自的，没有互相覆盖。
32. 跟随不抢焦点（OR-14）：Agent 抽屉里打开「跟随」，让 Agent 持续改一个文件（例如每秒追加一行），同时你在 VS Code 的另一个文件里连续打字 10 秒：编辑器不被切走，打的字都在你的文件里；停手 2 秒后，Agent 改的文件才以预览打开。
33. 第三方 Cookie（U142，M-CK-01~05）：
    1. 打开 设置 › 浏览器：「允许第三方 Cookie」默认是开，说明写着「和 Chrome 一致」；窗口里有多台宿主（本机 + 开发机）时每台一行，标着宿主名，各自一份选择。
    2. 在 Argo 浏览器打开 `https://cloud.corp.example/message-queue/topics`（已打开的标签先刷新）：页面中间不再出现「第三方 Cookie 被阻止」。
    3. 在该页上用 Safari 开发菜单打开 Web Inspector，控制台连续执行两次 `fetch('https://check-3pcookie.byteintl.net',{mode:'cors',credentials:'include'}).then(r=>r.text()).then(console.log)`：开着时第一次访问先 `none` 再 `include`（Cookie 已经存在时两次都是 `include`）；关着时两次都是 `none`。
    4. 打开 `https://www.whatismybrowser.com/detect/are-third-party-cookies-enabled`：开着时显示第三方 Cookie 已启用（该站点是第三方对照页，文案以它实际显示为准）。
    5. 把开关关掉，刷新用户站点：「第三方 Cookie 被阻止」回来（证明开关真的起作用）；再打开、刷新：消失。
    6. 退出 Argo 重开：开关保持上次的选择；Argo 主页面、终端、VS Code 编辑器登录态和使用都正常。
    7. 若某个 macOS 版本里开关显示为关且禁用，并提示「没有提供放开的开关」或「没有生效」，这就是降级路径：把 macOS 版本号和 `log show --last 5m --predicate 'eventMessage CONTAINS "Argo: 浏览器无法放开第三方 Cookie"'` 的输出带回来。macOS 15 上 selector 存在，这条路径靠单测覆盖，真机一般看不到。
    8. 多台宿主（本机 + 一台开发机）：在开发机的行把开关关掉，刷新该开发机工作区里的用户站点：「第三方 Cookie 被阻止」回来；切到本机的工作区，本机行仍是开，同一个站点在本机的浏览器里仍然不提示（两台宿主的浏览器数据存储各按自己的开关）。再把开发机行打开，本机行不变。

## 11. 执行顺序与报告

1. 合并前：在各 worktree 内 `go test ./...`、`node --test web/dev/test/`，记录基线（含已知失败）。
2. 合并后：`make check` + `GOTOOLCHAIN=local go run honnef.co/go/tools/cmd/staticcheck@v0.6.1 ./...` + `go test -race ./...`。
3. 第 1 节 X 守卫（开始）→ 第 2、3、8.1 节 go 用例 → 第 4 节 node 与 cdp-mock → cdp-real（含真 VS Code）→ 第 7 节开发机性能 → 8.2 变异验证 → 第 9 节真实环境 → X 守卫（结束）。
4. 第 10 节交给用户。
5. 报告：每条用例一行（编号、结果、证据路径：日志/截图 `/tmp/loom-*`、数字），失败项附复现命令；未执行项写明原因（待实现 / 只能在 Mac）。

缺口汇总（起草时 grep 不到对应测试，需要新增）：D-AUTH-02、D-PATH-03/06/08 越界项、D-WT-02~05/07、D-GIT-02~06、D-WATCH-05、D-PTY-08 跨版本、D-PTY-13、D-AG-06、D-VER-01/05、V-INS-09、V-IDX-06、V-REV 全部、W 节绝大多数 cdp 用例（现有 `e2e.mjs` 只覆盖 9 个截图场景）、B 节全部（v1.8 浏览器尚无代码）、S-04~S-10、S-09/S-MUT-30。

## 12. Orca / herdr 已知问题回归（api.md v1.15）

| 编号 | 用例 | 自动化 |
|-|-|-|
| OR-1 | 终端在隐藏标签持续输出 10 分钟（每秒 50 行）；切回后测量到可滚动的时间 < 100 ms，且滚动到的内容连续无缺口 | CDP e2e |
| OR-2 | 用假 claude 发 SubagentStart/SubagentStop 各 20 次：标签数量、当前标签、焦点均不变；侧栏子树出现成员 | CDP e2e + go test |
| OR-3 | 启动、结束、fork 各类 Agent 后 `$HOME/.claude/settings.json`、`~/.codex/config.toml` sha256 不变 | go test（临时 HOME） |
| OR-4 | 静态检查 mac/Sources 中 Process/posix_spawn/NSTask 的调用点只允许白名单（构建脚本除外） | 脚本检查 |
| OR-5 | 本地测试页查询 local-network/loopback-network/local-network-access 为 granted 并能 fetch 内网地址 | 手工 Mac |
| OR-6 | 5 个活终端（含 1 个 Agent）时执行网关 upgrade：全部仍 alive、可 attach、回放完整 | go test（cmd/loomd e2e） |
| OR-7 | 程序以 OSC 0/2 每 100 ms 写入带 spinner 的标题：标签标题不闪烁，列表事件每秒不超过 2 次 | go test + CDP |
| OR-8 | alt-screen 程序（less）里一次滚轮 30 格：发往服务端的输入帧按帧合并（≤ 帧数），不是 30 次 | CDP e2e |
| OR-9 | 新建 3 个终端后 `who`/`utmpdump` 不包含它们的 pts | go test |
| OR-10 | 在普通终端手敲一个自定义名字的 Claude 系 CLI（profiles 里新增）：侧栏识别为 Agent | go test + CDP |
| OR-11 | 断开连接 / 让 ptyd 停顿 10 秒：界面显示「状态未知」，恢复后所有终端仍在；期间不起第二个 ptyd | go test + CDP |
| OR-12 | 两台主机配置同一路径工作区：标签、布局、cookie、浏览器数据互不覆盖 | 手工 Mac + 单测 |
| OR-13 | 让 git 读取失败（损坏对象、权限）：分支对比显示错误而不是空 | node e2e（VS Code） |
| OR-14 | Agent 每 300 ms 写同一文件、开启「跟随」、用户在另一个编辑器里打字：焦点不被抢 | VS Code e2e |
| OR-15 | Argo 注入的 statusLine 单次执行 < 10 ms，且不启动 jq/node/shell 子进程（v1.25 #1） | go test |

自动化实现与运行（变异验证同 8.2 节：回退对应保护后测试必须变红）

| 编号 | 测试 | 运行 |
|-|-|-|
| OR-1 | `web/dev/e2e-regress.mjs` OR-1（真 Argo + headless Chromium；默认隐藏 20 秒，`--hidden-seconds 600` 为完整 10 分钟） | `node web/dev/e2e-regress.mjs --only OR-1` |
| OR-2 | `cmd/loomd` `TestRegressOR2OR3AgentsNeverTouchGlobalConfigOrTabs`；`e2e-regress.mjs` OR-2 | `go test ./cmd/loomd -run Regress` |
| OR-3 | 同上 + `internal/agent/providers` `TestRegressOR3ForkAndHooksNeverWriteUserConfig` | `go test ./internal/agent/providers -run Regress` |
| OR-4 | `TestRegressOR4MacShellNeverSpawnsAgentCLIs`（仓库根包，扫描 mac/Sources）；运行时见第 10 节第 26 步 | `go test . -run Regress` |
| OR-5 | 只能在 Mac：第 10 节第 15、27 步 | — |
| OR-6 | `cmd/loomd` `TestRegressOR6UpgradeKeepsTerminals`（换二进制 + stop + serve；网关 upgrade 尚未实现）；Mac 第 28 步 | `go test ./cmd/loomd -run Regress` |
| OR-7 | `internal/ptyd` `TestRegressOR7SpinnerTitlesNeitherFlickerNorAreInjected`；`e2e-regress.mjs` OR-7 | `go test ./internal/ptyd -run Regress` |
| OR-8 | `web/dev/test/regress-wheel.test.mjs`；`e2e-regress.mjs` OR-8（less 备用屏）；Mac 第 29 步 | `node --test web/dev/test/` |
| OR-9 | `internal/ptyd` `TestRegressOR9TerminalsAreNotInUtmp`（读 /var/run/utmp 与 `who`） | `go test ./internal/ptyd -run Regress` |
| OR-10 | `internal/agent/providers` `TestRegressOR10ConfiguredProfilesAreRecognised`（界面显示未托管 Agent 尚未接通，见缺陷） | `go test ./internal/agent/providers -run Regress` |
| OR-11 | `internal/ptyd` `TestRegressOR11StalledDaemonIsNotRespawned`；`cmd/loomd` `TestRegressOR11StalledPtydIsNeverReplaced`；`e2e-regress.mjs` OR-11；Mac 第 30 步 | 同上 |
| OR-12 | `internal/auth` `TestRegressOR12TwoHostsKeepTheirOwnSession`；Mac 第 31 步 | `go test ./internal/auth -run Regress` |
| OR-13 | `internal/review` `TestRegressOR13ReadFailuresAreErrorsNotEmptyDiffs`（开发机侧接口；VS Code 侧分支对比视图尚未实现） | `go test ./internal/review -run Regress` |
| OR-14 | `internal/vscode` `TestRegressOR14FollowNeverStealsTheEditor`（真 openvscode-server + Chromium）；Mac 第 32 步 | `LOOM_VSCODE_E2E=1 LOOM_VSCODE_TARBALL=… LOOM_VSCODE_CHROME=… go test ./internal/vscode -run RegressOR14` |
| OR-15 | `internal/agent/usage` `TestRegressOR15StatusLineForksNothingAndIsFast`、`TestStatusLineStartsNoChildProcess` | `go test ./internal/agent/usage -run 'RegressOR15|StatusLineStartsNoChild'` |


## 13. 真实旧版本升级演练（隔离线上）

Linux 开发机运行 `web/dev/run-upgrade-rehearsal.sh all`。需要 Go、Node、Python 3、
Chromium（可用 `LOOM_CHROME` 指定）、unshare/mount/ip/cpio，以及 user namespace 和
unprivileged overlayfs。运行前已有 loom 安装和状态；演练从当前 Argo 链接取旧二进制。

脚本默认使用仓库内的 `sandbox.sh`、`sandbox-init.py` 和 `live-guard.sh`。
每个场景创建新的 PID/network/mount/user namespace，种子只读复制三个 loom 目录，
不复制 socket；Agent CLI 全部换成 fake。PID 1 回收孤儿，命令结束由内核回收进程。
删除种子的 pid/supervise/锁，保留终端清单和原始浏览器目录；终端由 restore API 恢复。
不在真实目录运行安装、切换、删除或 supervisor 交接命令。

- `clean`：旧版本经 TLS 网关升级、旧数据 API/CLI 读取、1280/900 截图，再新 → 新。
  无效浏览器目录备份、重置并显示一次提示；读取非 Git 目录配置返回 supported=false。
  剪枝保留 current、prev 和仍在执行的版本；旧 supervisor/ptyd 执行的旧版本须保留。
- `rollback-exit` / `rollback-noport`：经旧网关推启动退出/不监听的二进制，校验回滚和终端。
- `supervisor-handover`：升级后只给已核对身份的旧 supervisor 精确 PID 发 SIGTERM，
  再用新 `serve --daemon` 启动；ptyd、终端与原配对凭据继续使用。
- `all`：依次运行以上四项；任何线上指纹变化立即停止。

证据默认 `${TMPDIR:-/tmp}/loom-upgrade-evidence`，沙箱默认
`${TMPDIR:-/tmp}/loom-upgrade-rehearsal`；可设置 `LOOM_REHEARSAL_EVIDENCE`、
`LOOM_REHEARSAL_ROOT`、`LOOM_REHEARSAL_SUPPORT` 覆盖。证据含源 HEAD/diff、
结构化断言、日志、输出与截图；沙箱退出后先复制证据再清理。
`live-guard.sh snapshot FILE` 创建 0600 指纹，`check FILE` 比对安装目录/版本二进制、
状态/配置顶层条目、稳定链接和运行进程身份；状态文件内容正常运行时会变化，不做逐字节比较。
可另设 `LOOM_REHEARSAL_LD_GUARD` 与 `LOOM_REHEARSAL_LD_BASELINE`，在每场景前后
同时运行操作方的已有指纹检查。脚本没有固定 baseline、PID 或机器路径。

### 每包连接/恢复必验

每个待交付 ZIP 都需要本包的连接/恢复结果。记录 ZIP 绝对路径、SHA256、
Info.plist 的 version/build、commit，以及包内 remote manifest 和对应架构 embedded binary 的
size/SHA256 与 `version --json`。下列旧、新二进制都从对应实际 ZIP 提取，使用绝对可执行路径；
报告还需绑定测试源码提交、命令、退出码、日志和清理回执。

在第 0.3 节的隔离环境中，从仓库根目录分别启动两个独立测试进程（替换为本次提取路径）：

```sh
# 历史 fe550 发布包 → 本包：仅验证受支持的 CLI stop/serve 首次迁移
env LOOM_TEST_SHARED_LOOMD=/absolute/old-package/argo \
  MIGRATION_NEW_BINARY=/absolute/new-package/argo \
  go test ./cmd/loomd -run '^TestReleasedGatewayFirstMigrationViaSupportedCommands$' \
  -count=1 -parallel=1 -timeout=3m

# 本包 → 本包：现有开放隧道升级回归，使用独立进程重置 shared binary
env -u MIGRATION_NEW_BINARY LOOM_TEST_SHARED_LOOMD=/absolute/new-package/argo \
  go test ./cmd/loomd -run '^TestGatewayUpgradeCancelsOpenTunnelKeepsTerminal$' \
  -count=1 -parallel=1 -timeout=3m
```

Linux 这两项复用 `newE2E` 的私有 HOME/XDG、真实 daemon 和 `pairMac` 协议客户端：
从 fresh startup 取 token、检查 HTTP/gateway health、通过 WebSocket 读写，升级后再读写原终端，
核对原 ptyd/shell 的 PID 与 start identity。另按 D-AG-11、SK-01/14 记录本包升级前后受管 Agent 的
terminal ID/run、进程身份、回放和新输入结果。首次迁移用例显式执行新 CLI 的 `stop/serve`；
恢复证据使用产品的连接、升级和命令入口，不以 `scp` 覆写代替恢复。

下载失败/取消、校验/签名/安装拒绝沿 M-DEP-03/05 与 AU 的现有用例验证，记录旧包可运行及
原配置、会话保留的实际结果。真实 Mac 连接、自动重连、AppKit 安装和 TCC/Keychain 按 M-DEP、AU、SK
的 Mac 列另行留证；Linux 结果标为协议/daemon 验证。各项如实填写“通过/失败/未验证”和对应包身份。


## 14. 真机验收：Argo Agent 操作插在 Mac 上的 Android 手机（2026-11-03）

前置：用户的 Mac 与开发机已配对并连上 Argo；Mac 菜单栏 Argo 打开「Mac 能力」并允许「手机」；Android 手机用 USB 连到 Mac，解锁并允许 USB 调试；开发机上启动一个受管 Claude/Codex Agent（默认设置，手机工具开关为开）。

| 编号 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|
| P-AGENT-01 | 对 Agent 说「操作我插在 Mac 上的手机，截一张图，然后点一个按钮」 | Agent 自己发现 `phone_devices`/`phone_screenshot`/`phone_tap`，不查 Orca、不要求无线调试、不下载 platform-tools | 本文件第 14 节手工；Go e2e 已覆盖协议链路 | 是 |
| P-AGENT-02 | 观察首次工具调用 | 自动打开手机通道；Mac 若设为「每次询问」则弹「手机」授权卡片；允许后返回设备列表和截图 | 手工 Mac | 是 |
| P-AGENT-03 | 看 Agent 的后续动作 | `phone_ui_tree` 返回精简界面树，`phone_tap` 点的坐标命中屏幕上的按钮；serve 发出 `macActivity`（phone.tap）开始/结束事件。打开手机画面窗格（phone_live）时，窗格在操作位置闪点并显示「Agent 正在操作」；窗格未打开时侧栏 Agent 行和终端头部在操作期间显示「手机」徽标，Mac 菜单栏显示「正在操作」（PM-03） | 手工 Mac；事件由 Go e2e 断言，徽标由 e2e-maccap-ux.mjs 断言 | 是 |
| P-AGENT-04 | 在手机画面里接管 | 点「接管」或直接点画面后，Agent 的点按/输入/安装/shell 返回接管来源、最近输入时长、自动交还倒计时和「交还」方法，提示 Agent 等待而非让用户重启；`phone_devices` 带 `takeover.active/idleSec/handbackInSec`，截图照常；Agent 被拒后头部显示「Agent 在等这台手机」，现有 waiting 通知只发一次；点「交还」后 Agent 恢复；切到别的窗格 5 分钟不动后自动交还（PM-04） | 手工 Mac；Go e2e + e2e-maccap-ux.mjs | 是 |
| P-AGENT-04 | 在 Mac 上关掉「Mac 能力」后让 Agent 再操作 | 工具返回中文原因和「在 Mac 菜单栏的 Argo 里打开「Mac 能力」」；Agent 不去找 Orca 或无线调试 | Go e2e（假 Mac host 关闭） | 部分 |
| P-AGENT-05 | 手机弹出「允许 USB 调试」时选拒绝，再让 Agent 列设备 | 返回「手机未授权：在手机上点「允许 USB 调试」」，不静默失败 | Go e2e（假 adb unauthorized） | 部分 |

## 15. 应用内更新（app update）真机清单

自动化覆盖开发机侧（`go test ./internal/appupdate ./internal/server ./cmd/loomd`）和 Mac 侧纯逻辑
（`swift test --package-path mac --filter AppUpdateTests`、`MenuBarStateTests`）：publish/替换旧包、
latest、download、sha256、坏 zip 拒绝、缺 arch、manifest 校验、版本比较、更新状态机、安装/回滚决策。
以下必须在用户 Mac 上做；Linux 上只能验证协议和纯逻辑。

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| AU-00 | 沙箱中已发布包，运行使用同一沙箱状态的 serve | `argo app verify --arch arm64 --serve --json`；分别制造坏 manifest、ZIP 大小变化、同大小字节变化、条目 CRC 错误、latest 变化和 Range 非 206 | 正常时 `ok:true`、latest 200、Range 206，磁盘大小/SHA-256/CRC 全过；每种损坏都非零退出并指明原因；缺失状态目录/token 时不创建任何文件 | `go` + `sh` | 否 |
| AU-01 | 开发机已配对并在线；`argo app publish` 发布一个 build 比当前大的包 | 连接该开发机，等自动检查（或菜单栏「检查更新…」） | 菜单出现「有新版本 build N · 更新并重启」；不弹窗、不自动下载 | 手工 | 是 |
| AU-02 | 同上 | 点该行 | 确认框写明版本、build、提交 sha、来源开发机、包大小；点「取消」后旧版本继续运行，没有任何文件变化 | 手工 | 是 |
| AU-03 | 同上 | 确认更新，观察进度与重启 | 显示下载进度；校验后自动重启；重启后「关于 Argo」/Info.plist 的 build 等于 manifest 的 build | 手工 | 是 |
| AU-04 | 已发布新包 | 更新过程中断开网络 | 出现中文失败原因（下载或 sha256）；旧版仍可启动和使用；菜单不再显示可安装行 | 手工 | 是 |
| AU-05 | 已发布新包 | 发布后手工改动开发机上的同一个 zip，**保持大小不变、只翻转一个字节**，再更新 | 下载完成、sha256 校验失败，提示原因，旧版不动 | 手工 | 是 |
| AU-05b | 已发布新包 | 发布后手工改动 zip 使大小也变化，再更新 | 服务端 `latest`/`download` 返回 500（manifest 与 zip 不一致），Mac 提示原因；不当成「没有发布包」 | 手工 + `go` | 是 |
| AU-06 | 已发布新包 | 把 Argo 放在无写权限的 `/Applications`（非管理员账户）后更新 | 明确提示没有写权限及处理办法；旧版保持可运行 | 手工 | 是 |
| AU-07 | 已有新包 | 菜单栏「检查更新…」且没有新包 | 如实提示「已是最新版本（build N）」；开发机没有包时提示没有发布包/失败原因 | 手工 | 是 |
| AU-08 | 已发布新包 | 更新成功后再点「检查更新…」 | 显示已是最新；不会重复提示旧包 | 手工 | 是 |
| AU-09 | 新包 build 等于当前 build | 检查更新 | 不出现更新行（只有严格大于才提示） | 手工 | 是 |
| AU-11 | 已出现「有新版本」、尚未点击 | 6 小时内开发机断网/超时，等周期检查（或「检查更新…」触发） | 菜单入口**保留**；自动检查失败静默；恢复后按退避重试，不刷新 6 小时计时 | 手工 | 是 |
| AU-12 | 已检查到 build N | 点击更新进入确认框；此时让开发机 `argo app publish` 另一个包，再点「更新并重启」 | 提示「开发机上的包已更新」，自动重新检查并重新弹出确认框；新确认框对应实际下载的包，不报 sha256 不一致 | 手工 | 是 |
| AU-13 | 已出现「有新版本」 | 打开确认框（不点按钮），期间触发后台检查；再点「更新并重启」 | 期间自动检查不启动；确认后正常下载，不出现「点了没反应」 | 手工 | 是 |
| AU-14 | 两个真实 arm64 zip：`LOOM_SIGNING=local` 与 `LOOM_SIGNING=adhoc` | 分别作为更新包发布，当前 App 为同一自签身份 | local 包满足当前 App 的 designated requirement，正常安装；adhoc 包（或当前 App 是 ad-hoc）被拒绝，提示「当前 Argo 是临时签名（ad-hoc）…」或「新版本的签名者与当前 Argo 不同…」 | 手工 Mac | 是 |
| AU-14b | 当前 App 为身份 A，更新包用身份 B 签（同 bundle id） | 更新 | 下载后、替换前拒绝；文案以「新版本的签名者与当前 Argo 不同，已拒绝。旧版本保持不变。」开头；旧版可运行 | 手工 Mac | 是 |
| AU-15 | 手工构造 bundle id 与当前不同的包并重新签名发布 | 更新 | 提示「新版本的标识…不一致」，旧版不动 | 手工 | 是 |
| AU-16 | 构造含 `..` 条目、绝对路径条目、指向 bundle 外的符号链接、两个顶层 `.app` 的 zip | `argo app publish <zip>` | 命令失败并给出中文原因；正常 `mac/build.sh` 产物不受影响 | `go` + `手工` | 部分 |
| AU-17 | 当前 Argo 的 Info.plist 缺少 `CFBundleVersion`（仅在测试构建中构造） | 打开菜单栏 | 显示「更新不可用：当前 Argo 缺少 build 号」，禁用「检查更新…」；不会把缺失当 0 提示更新 | 手工 | 是 |
| AU-18 | 开发机从未 publish 过包 | 菜单栏「检查更新…」 | 提示「开发机上还没有发布更新包」，不是「已是最新版本」 | 手工 | 是 |
| AU-19 | 非管理员账户 + root 属主的 `/Applications/Argo.app`；以及 macOS 13+「App 管理」权限被拒绝 | 尝试更新 | 明确提示替换失败/没有写权限及处理办法；旧版保持可运行 | 手工 | 是 |
| AU-20 | 两台开发机发布同一个最高 build、commit 不同；另一组同 build、同 commit、sha256 不同（各自签名） | 检查更新 | 前者显示「更新冲突（build N）· 查看」，说明框列出每台「名称：build N，提交 abc1234」，没有安装按钮；后者不显示冲突，先选一个来源，DR 拒绝后自动换另一个；全部被拒时菜单显示「更新不可用：build N 的签名者不一致」并列出主机，不再提供安装行 | 手工 | 是 |
| AU-21 | 已发布新包，慢链路下载 | 下载/校验中点进度面板「取消」 | 面板关闭，状态回到空闲，不弹「更新没有完成」；临时下载和解压目录被清理；旧版可运行。替换开始后按钮消失，再取消无效 | 手工 | 是 |
| AU-22 | 开发机运行 build 1300，当前 Argo 自带 1264 | 打开窗口 → 取消降级 → 关掉再启动/点「重新连接」 | 第一次弹确认框，默认按钮是「取消」，回车不降级；取消后再次连接不再弹，只留状态栏短句；点状态栏「降级…」会重新询问；把任一侧 build 改掉后再次连接会重新询问 | 手工 | 是 |
| AU-23 | 更新成功 | 看 `/Applications`、废纸篓与启动后的目录 | 旧版在废纸篓里是可读的 `Argo-旧版本-XXXXXXXX.app`，Finder 可「放回原处」；没有 `.argo-backup-*` 遗留；新版可启动 | 手工 | 是 |
| AU-24 | 同一 build/commit、两个不同 sha256 的包 | 让第一个来源的包签名者不匹配 | 下载后被 DR 拒绝，自动改选另一台并重新弹确认框；两台都不匹配时提示「这几台开发机提供的 build N 都不是由当前 Argo 的签名者签名的…」；菜单不再显示可安装行 | 手工 | 是 |
| AU-25 | 构造 `..`、绝对路径、符号链接、重名、超高解压比、ZIP64 的 zip | 更新 | 在 `ditto` 之前被拒绝，提示「更新包格式不安全」，旧版不动；`mac/build.sh` 的正常包通过 | 手工 + Linux 单测 | 是 |
| AU-26 | 两台 Mac 连同一台开发机；M2 先把开发机推到更新的 Argo，随后 supervisor 回滚到 M1 的版本 | 观察 M1 | M2 推送后 M1 状态栏出现「开发机上的 Argo 较新」和「降级…」；回滚后提示清除，不需要完整重连 | 手工 | 是 |
| AU-27 | 故意让主机历史/缩放偏好损坏，再删除主机或清除历史 | 检查偏好 | `<key>.corrupt` 随主机/历史一起删除，不再留在偏好里 | 手工 + Linux 单测 | 是 |
| AU-10 | 包体积 | 对比上一版构建的 `Argo-macos-<arch>.zip` 大小 | 没有明显增大；未引入 Sparkle 等第三方更新框架 | 手工 + `sh` | 部分 |

已知限制（真机复核项）：AppKit 的确认框、带「取消」的进度面板、`replaceItemAt` 原子替换（含
`.withoutDeletingBackupItem` 与备份入废纸篓）、`ditto` 解压、Security 框架的 designated-requirement 校验、
ZIP 中央目录预检和分离重启脚本无法在 Linux 执行；ZIP 检查本身有 Linux 单测，真实 `mac/build.sh` 包也用它验证。
本机签名方式为 `mac/build.sh` 的「Loom Local Signing」自签证书（`LOOM_SIGNING=adhoc` 时为 ad-hoc）。
应用内更新要求新包满足当前运行中 App 的 designated requirement（同一签名者 + 同一 bundle id），只有有效签名
不够；ad-hoc 当前包直接拒绝更新；校验 flags 含 `kSecCSRestrictSymlinks`，失败文案按 OSStatus 区分签名者不同、
没有签名、签名不完整/不合规。校验不要求系统信任该自签证书。
`build` 号由 `mac/build.sh` 默认取 `git rev-list --count HEAD`，CI 的 `mac` workflow 用同一来源；
`argo app publish` 拒绝不大于已发布 build 的包（`--force` 才能重发或回退）。换分支或 rebase 后提交数
仍可能变小，发布时以命令输出为准。

## 版本错配（SK，A → A2 升级路径）

只读审查报告第 5 节的真机清单。SK-01/02/03/04/05/06/07/08/09/10/11 需在真实 Mac 上做；
SK-12/13 在开发机上只读核对；SK-14/15 可在 Linux 上配合真实 Argo 验证。

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| SK-01 | A2 Mac，开发机是 A，自动升级开 | 打开第一个窗口 | 自动推送 A2 的 Argo；5 个终端和 1 个运行中的 Agent 都保持；页面重载一次；状态文字能看出版本变化 | 手工 | 是 |
| SK-02 | A2 Mac，开发机是 A，自动升级关 | 在终端和浏览器窗格里按 ⌘F ⌘G ⌘= ⌘- ⌘0 ⌘R ⌘[ ⌘]，看地址栏，看设置 | 记录哪些键失效；缺少壳能力时页面禁用入口并提示升级 Mac 上的 Argo（修复后） | 手工 | 是 |
| SK-03 | A 的 Mac 连接中，手动换开发机 Argo 为 A2 | 看重载后的页面，试查找、缩放键、清除历史 | 记录失效项；页面按 `window.loom.shell.caps` 禁用入口或提示升级（修复后） | 手工 | 是 |
| SK-04 | 开发机是 A2，A 的 Mac | 启动 A、点「重新连接」 | 被拒绝，弹窗说明「拒绝降级…升级 Argo」；Argo 仍是 A2，serve 不重启 | 手工 + `go` | 是 |
| SK-05 | 一台 A、一台 A2 的 Mac | 两台轮流连接 | 开发机版本不翻转；A 的降级请求被拒绝 | 手工 | 是 |
| SK-06 | A2→A 回滚（从废纸篓或 DMG 装回 A） | 打开已有主机；回滚后让 A2 启动过的 Claude 会话调用 `phone_*`，并 `/mcp` 重连 | 无崩溃；工具失败有明确提示；Keychain、Mac 能力权限的表现记录在案 | 手工 | 是 |
| SK-07 | A 包和 A2 包 | `codesign -dr - Argo.app` 比较指定要求；手动覆盖和应用内更新各做一次 | 记录是否出现 Keychain 授权弹窗，辅助功能、屏幕录制、通知权限是否保留 | 手工 | 是 |
| SK-08 | A 正在运行 | 直接覆盖 `/Applications/Argo.app`；选错架构的包 | 记录 Finder 的提示和启动结果；选错架构的提示清楚 | 手工 | 是 |
| SK-09 | 测试构建在 `install()` 的 trash 和 move 之间加可控延迟 | 延迟期间 SIGKILL | 记录 `/Applications`、废纸篓、`.argo-update-*` 的状态 | 手工 | 是 |
| SK-10 | 应用内更新完成 | 看首次启动后的窗口、标签、布局、浏览器登录态、端口 | 全部保留；首窗口自动推送 Argo 后页面重载一次 | 手工 | 是 |
| SK-11 | 本地 build 1264 的 Mac；CI 产出的包 | `argo app publish` 该 CI 包，检查更新 | `publish` 拒绝并说明两边的 build；`--force` 才能发布 | 手工 + `go` | 是 |
| SK-12 | 开发机 | 只读检查已启用定时任务的 cron；用 `web/dev/run-upgrade-rehearsal.sh clean` 以真实 A 二进制和复制的状态走 A→A2 | A2 启动成功；无效任务在设置页显式标为 invalid 并有原因；状态文件未被改写 | 手工 + `go` | 否 |
| SK-13 | 开发机 | 只读检查 `~/.config/loom/config.json` 有无顶层 `"proxy"` | 无；如有，在升级前用 `argo setup --proxy` 写入 `network`（A2 不再迁移该字段） | 手工 | 否 |
| SK-14 | 一个运行中的 Agent，已调用过浏览器工具；一个 A2 启动的 Agent，已调用过手机工具 | 触发 Argo 原地升级，10–30 秒内再调用 | 调用返回中文错误；serve 恢复后下一次调用成功；Claude hook 状态不丢 | 手工 + `go` | 否 |
| SK-15 | 非 Mac 浏览器开着 A2 页面 | 升级或回滚 Argo | 懒加载模块得到「资源地址已过期，请重新加载页面」，不出现新旧模块混用 | 手工 + `node` | 否 |

## 16. Mac 壳性能（perf_audit M2 / M3 / M6）真机清单

自动化覆盖：`swift test --package-path mac --filter 'BrowserScreenshotEncodingTests|BrowserTabStateCoalescerTests|HostLayoutWriterTests|BrowserScreenshotWiringTests|BrowserTabStateWiringTests|LayoutWriterWiringTests'`
（编码函数、标签状态合并器、布局写队列、AppKit 调用点的读源码守卫），`node --test web/dev/test/session-layout.test.mjs`
（页面侧增量保存），`node web/dev/e2e-mac-perf.mjs`（页面对标签推送的重绘次数、增量布局消息）。
AppKit 壳（`Argo` target）不能在 Linux 上编译运行，下面这些只能在 Mac 上看。耗时数字要写进报告，不只是勾「通过」。

| 编号 | 前置 | 步骤 | 预期 | 自动化 | Mac |
|-|-|-|-|-|-|
| PF-01 | Agent 已授权操作一个标签 | Agent 对一个长页面做 `screenshot --full`（接近 40 MP），同时在 Argo 里滚动侧栏、拖分隔条、在终端里打字 | UI 不再停住；性能诊断里 native ping RTT 的 max 不随编码时间上升（对比改动前同一操作） | 手工 | 是 |
| PF-02 | 同上 | 视口截图和 `--full` 截图各做一次，读返回的 `width`/`height`/`dpr`/`bytes` | 与改动前同一页面逐字段相同；PNG 能正常打开；仍是 PNG，dpr 仍是屏幕倍率 | 手工 | 是 |
| PF-03 | 同上 | `screenshot --full` 进行中关闭该标签 | 命令返回「tab_not_found」类错误，不返回截图，也不写到别的标签上；剪贴板不变 | 手工 | 是 |
| PF-04 | 同上 | `screenshot --full` 进行中点「接管」，再试一次带 `--copy` 的截图并在编码期间关掉「剪贴板」开关 | 接管：命令返回已接管；剪贴板开关关掉：返回剪贴板被拒，剪贴板不变 | 手工 | 是 |
| PF-05 | 一个标题每 100 ms 变一次的页面（如带未读数闪标题的聊天页） | 在 Argo 里打开它，读性能诊断的 `browser.*` 计数和 `/api/browser` 上行帧率 | 标题帧 ≤ 4 帧/秒（改动前约 10）；标签上显示的标题始终跟上最后一次变化（最多晚 250 ms） | 手工 | 是 |
| PF-06 | 同上 | 页面停止改标题后立刻看标签 | 标签显示的就是页面最后的标题，不停在倒数第二个 | 手工 | 是 |
| PF-07 | 普通站点 | 打开、跳转、前进后退、刷新 | url、加载中状态、前进后退按钮的变化与改动前一样即时；加载结束时标题已是最新 | 手工 | 是 |
| PF-08 | 开发机上的 Argo 暂时停掉再起来 | 在 Mac 上期间先导航一个标签，等浏览器主机重新就绪 | 页面的新地址和标题被报给服务端（目录里是新的），没有被当成「没变化」吞掉 | 手工 | 是 |
| PF-09 | 至少 20 个工作区 | 连续点侧栏的不同工作区、拖分隔条，同时看活动监视器里 Argo 主线程 | 主线程没有因布局保存出现尖峰；`~/Library/Application Support/Loom/Layouts/<host>.json` 持续更新 | 手工 | 是 |
| PF-10 | 同上 | 改了布局后立即 ⌘Q；重开 | 所有工作区的布局都在（含刚改的那个）；`Layouts/<host>.json` 里每个工作区都有记录 | 手工 | 是 |
| PF-11 | 同上 | 改了布局后立即关窗；再开同一主机的窗口 | 同 PF-10 | 手工 | 是 |
| PF-12 | 同上 | 改了布局后等 1 秒，`kill -9` Argo；重开 | 刚改的布局在；`Layouts/<host>.json` 能解析（原子写，不会半截）。保存到写盘之间有后台队列的几毫秒到几十毫秒窗口，崩溃发生在窗口内会丢最后一次保存；页面自己的 localStorage 不受影响 | 手工 | 是 |
| PF-13 | 旧 Argo（页面不发 `merge`）+ 新 Mac | 打开窗口、改布局、关窗重开 | 与改动前一样：每次保存替换整个镜像；布局都在 | 手工 | 是 |
| PF-14 | 新 Argo + 旧 Mac（`window.loom.shell.caps` 不含 `layout.patch`） | 同上 | 页面始终发完整快照，没有布局丢失 | 手工 | 是 |

## 隧道唤醒恢复打点与真机取数（tunnel_perf 第 6/7 轮）

应用把恢复决策写成 `NSLog`，统一前缀 `Argo 恢复[<cycle>]:`，`cycle` 是 `transport-<host8>`、`attention-<host8>`、`maccap-<host8>` 或 `registration`。每行带 `MonotonicClock`（含睡眠时间）的秒数，不打印 token 或主机凭据：

| 行 | 含义 |
|-|-|
| `Argo 恢复: didWake path=… t=…` | 收到 `NSWorkspace.didWakeNotification`，以及当时 `NWPathMonitor.currentPath` 的状态 |
| `Argo 恢复: path=satisfied/unsatisfied t=…` | path 状态变化（相同状态不重复打印，不会刷屏） |
| `Argo 恢复: 宽限: …` / `宽限到期复查: …` | 2 s 宽限内延后、立即开轮、或到期复查 `currentPath` 后延后/开轮 |
| `Argo 恢复[transport-…]: 门限拒绝，登记 owed delay=… t=…` | 传输事件被 30 s 门限挡住并被记住 |
| `Argo 恢复[transport-…]: owed 兑现 t=…` | 被挡事件到期兑现 |
| `Argo 恢复[transport-…]: armed 认领 t=…` | 外部事件到达时 control 看似存活，随后的探活/attempt 失败认领了它 |
| `Argo 恢复[transport-…]: 在途 attempt 失败后兑现 t=…` | 外部事件到达时 connect pass 在途，失败后兑现 |

取数（Mac 上，应用运行期间；只看传输那条时加 `AND eventMessage CONTAINS "transport-"`）：

```sh
log show --last 15m --predicate 'eventMessage CONTAINS "Argo 恢复["' --style compact
# 实时跟随：
log stream --predicate 'eventMessage CONTAINS "Argo 恢复["' --style compact
```

真机场景（对应 review_tunnel3 第五节第 4 条和 review_tunnel4 第十节）：

| 编号 | 前置/步骤 | 记录 | 预期 |
|-|-|-|-|
| WK-01 | 合盖 5 分钟后打开，**不点任何东西** | `didWake`、每次 path 更新、宽限结果、门限拒绝/owed 兑现、到侧栏可点的总耗时 | 网络恢复后的一轮内自动连上；最坏被门限挡住时约 30 s 内兑现，界面不长期停在「自动重连已停止」 |
| WK-02 | 先制造计数 2 的状态（连续两次探活发现的断线并恢复），再合盖/开盖 | `armed 认领`、失败计数、`recordFailure` 后的 1/2/3 次退避 | 开盖后有完整 3 次尝试（H1），不是零重试直接耗尽 |
| WK-03 | 已连接时切换 Wi-Fi | path 序列、`path 仍可用，探活`、到侧栏恢复的时间 | 没有 unsat→sat 时也能在 3 s 探活内发现旧 control 已死；不新开一轮。注意：探活发现的是稳定超过 30 s 的连接时，仍会按「稳定 30 s」规则重置预算，这是预期 |
| WK-04 | 让一轮 3 次失败，在 **第 3 次 attempt 在途**时恢复网络；再做一次在**耗尽之后**恢复网络 | `armed 认领` / `登记 owed` / `owed 兑现` 的时间点 | 在途失败后兑现（开新一轮或登记 owed 后到期兑现）；耗尽后恢复约 30 s 内连上（H2） |
| WK-05（R3 取数，不改代码） | 合盖 5 分钟后打开，并让 Wi-Fi 延迟 8–10 s 才恢复（例如开盖后关闭 Wi-Fi 再打开） | `didWake`、`path=` 序列、`armed 认领`、`门限拒绝，登记 owed`、`owed 兑现` 的秒数 | 若唤醒时 `currentPath` 是陈旧 satisfied：确认 claim 在何时盖了门限戳、随后 unsat→sat 是否被挡到约 +30 s。对比第 4 轮（探活失败不占门限）的约 11 s。据此决定 R3 是否要改 |
| VPN 重连（path 一直 satisfied） | VPN 断开重连，网络实际中断但 path 未变 | `path 仍可用，探活`、探活失败后的计数 | 确认场景 4 的残留（path 一直 satisfied 但实际不可用，一轮耗尽后没有新事件）是否发生 |
