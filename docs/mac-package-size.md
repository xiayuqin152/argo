# Mac 安装包体积、资源布局与签名合同

## 当前发布布局

Mac 安装包按架构发布，只包含本机 Darwin 运行时、对应架构的 Tailcat 和应用资源（D39 已移除内嵌 IDE，`fe18717` 已移除包内两份 Linux 远程服务与 SSH 安装器）。构建后运行 `scripts/verify-mac-bundle.py` 检查架构、资源及无 `Resources/remote` 残留，再验证代码签名和更新清单。Linux 双架构服务、安装器和版本清单由 `scripts/build-linux-release.sh` 与 `.github/workflows/release.yml` 单独发布，客户端配对与重连不传输安装程序。

以下数据保留历次实测，用于比较资源占用。旧版目录、打包命令和体积目标仅适用于当时的版本。

## 0. D39 实测（2026-11-03，历史快照）

- 命令：`LOOM_ARCH=arm64 bash mac/build.sh`（Linux 交叉构建，签名/ bundle seal 由构建脚本的固定流程完成）。
- App：逻辑 121,263,236 B（115.65 MiB），磁盘分配 121,425,920 B；ZIP：45,698,086 B。
- `Resources/editor` 不存在；该快照顶层为 `AppIcon.icns`、`browser`、`local`、`remote`、`tailcat`。
- 该快照当时仍包含两份 Linux remote Argo、一份 Darwin local Argo、Tailcat helper 和 App 资源，不包含 code-server、language-pack.vsix 或 editor manifest；`Resources/remote` 随后已由 `fe18717` 移除，现行包布局见上方「当前发布布局」。
- 旧 D11/编辑器章节仅保留为历史调研，均以 D39 与 `fe18717` 后的现行布局为准。

## 1. 结论

1. **build18 基线**：App 逻辑大小 114,442,608 B（109.14 MiB），ZIP 43,079,216 B，DMG 49,371,191 B。ZIP 中 Linux 两份 Argo 占 65.0%，Darwin 两份 Tailcat 占 28.2%，universal Argo 占 6.0%。
2. **Apple Silicon / Intel 分包是确定收益**：实测同内容单 Darwin 架构 ZIP 模型为 arm64 35,180,215 B、amd64 35,829,655 B，比 universal 43,079,216 B 分别减少 18.3% / 16.8%。Linux 两份 daemon 与 Mac CPU 无关，必须继续同时保留。
3. **本地 Darwin Argo 不嵌 Tailcat**：`serve --local` 不创建 gateway/Tailcat；Darwin 本地 Argo 应使用普通 `go build`（无 `tailcatbundle`），arm64 21,546,738 B、amd64 22,748,144 B（standalone WIP 测量，来源见 §3）。标准 `scripts/build-argo.sh` 会强制内嵌 helper，给 Darwin 增加约 15.0/16.1 MB，且 `bundle.go` 只接受 ELF magic，Mach-O helper 即使嵌进去也会在运行时报 “invalid bundled Tailcat helper”。远程 Linux 继续内嵌，保持原子升级与自动安装。
4. **Mac 自身 Tailcat 已按架构选择**：`mac/Sources/LoomKit/TailcatForward.swift` 用 `#if arch(arm64)` 选择 `tailcat/darwin-arm64` 或 `darwin-amd64`。单架构包只需保留对应一份，无需改 Swift。
5. **D39 已删除本地内嵌编辑器**（取代 D11）：不再需要 code-server、trim 或 editor 签名。最新 arm64 App/ZIP 见第 0 节；下方旧编辑器体积模型仅作历史记录。
6. **不能靠删除功能省体积**：不通过首次使用下载编辑器、去中文、删远程自动安装、UPX 或破坏签名来达标。体积应来自单架构拆分、去掉重复 Darwin 内容和官方发行物裁剪。

## 2. build18 实测基线

来源：`/tmp/argo-final-delivery-20261101/build18/Argo.zip`、`Argo.dmg`、`build18-verification.json`。App 用 `scripts/package-size-report.py` 实测。

| 指标 | 数值 |
|-|-|
| App 逻辑大小 | 114,442,608 B（109.14 MiB），52 个文件 |
| App 磁盘占用（Linux ext4，4 KiB 块） | 114,589,696 B（109.28 MiB） |
| ZIP | 43,079,216 B（41.08 MiB） |
| ZIP 条目压缩和 | 43,053,546 B；ZIP 结构开销 25,670 B |
| DMG | 49,371,191 B（47.08 MiB），`mac/build.sh` 使用 `-format UDZO` |

组件明细（ZIP 压缩大小来自 build18 ZIP 中央目录）：

| 组件 | 文件数 | 逻辑字节 | ZIP 压缩字节 | 占 ZIP 条目 |
|-|-:|-:|-:|-:|
| `remote/linux-amd64/argo` | 1 | 38,224,032 | 14,629,382 | 33.98% |
| `remote/linux-arm64/argo` | 1 | 35,848,352 | 13,371,718 | 31.06% |
| `tailcat/darwin-amd64/argo-tailcat` | 1 | 16,229,648 | 6,372,568 | 14.80% |
| `tailcat/darwin-arm64/argo-tailcat` | 1 | 15,061,600 | 5,783,084 | 13.43% |
| `Contents/MacOS/Argo`（universal） | 1 | 8,657,376 | 2,598,260 | 6.03% |
| `AppIcon.icns` | 1 | 273,926 | 242,561 | 0.56% |
| `tailcat/licenses/**` | 42 | 126,979 | 51,144 | 0.12% |
| `_CodeSignature/CodeResources` | 1 | 17,872 | 3,655 | 0.01% |
| `Info.plist` + 两份 manifest | 3 | 2,823 | 1,174 | 0.00% |

Universal Argo 的 fat 切片：x86_64 4,373,760 B，arm64 4,266,464 B。单架构包可去掉另一半约 4.27–4.37 MB 逻辑字节。

## 3. Tailcat 与本地 Argo 的真实构建实测

用 pinned Go 1.27.1（`/home/dev/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.27.1.linux-amd64/bin/go`）在 Linux 上交叉构建，输出在 `/tmp/argo-package-size-20261102/bin/`。Linux 目标从本 worktree（base `29867d2`，clean）构建；Darwin 目标读取的是活动 `feat-standalone-mac` worktree：HEAD `252d21a` 加未提交 WIP（`serve.go`、`paths.go`、`supervise.go` 等 15 个修改 + 4 个新文件），构建使用 `-buildvcs=false`。因此 **Darwin 数字是 WIP 测量，不是 frozen `252d21a` archive 的精确复现**；本次按 root 指示不重建整套固定数值，只把来源标清。未修改该 worktree。

| 目标 | 无内嵌 helper | 内嵌 helper | 差值 |
|-|-:|-:|-:|
| linux/amd64 | 22,343,840 | 38,596,768 | 16,252,928 |
| linux/arm64 | 20,971,680 | 36,176,032 | 15,204,352 |
| darwin/arm64 | 21,546,738 | 36,726,658 | 15,179,920 |
| darwin/amd64 | 22,748,144 | 38,842,576 | 16,094,432 |

独立 helper 大小：linux-amd64 16,248,956、linux-arm64 15,204,476、darwin-arm64 15,043,442、darwin-amd64 16,085,680。内嵌差值基本等于 helper 本身，证明 `build-argo.sh` 的 overlay 没有额外结构性开销。

证据链：

- `cmd/loomd/serve.go`（standalone WIP，HEAD `252d21a` + 未提交改动）：`if !o.local { feats.startGateway(...) }`，注释明确“Local mode must not open 0.0.0.0:6779 or start the relay at all”。`tailtransport.New` 只在 `startTailcat` 中调用，因此 `--local` 下 `f.tailcat == nil`。
- `internal/tailtransport/bundle.go`：`Helper` 首先要求 `helper[:4] == 0x7f 'E' 'L' 'F'`。Darwin helper 是 Mach-O（`cf fa ed fe`），内嵌后必然被拒绝。
- `scripts/build-argo.sh`：无条件先构建当前 `$os/$arch` 的 helper，再以 `-tags tailcatbundle` 构建 Argo。Darwin 本地 runtime 不能走这个脚本。
- `scripts/build-tailcat.sh`：锁 go1.27.1，`CGO_ENABLED=0`、`-mod=readonly -trimpath -ldflags '-s -w -buildid='`，四目标均可构建。
- `mac/Sources/LoomKit/TailcatForward.swift:156`：按编译架构选择 `darwin-arm64` / `darwin-amd64` 的 helper，并用 `tailcat/manifest.json` 校验 size/SHA256。
- `mac/Sources/LoomKit/RemoteBundle.swift`：远程 Linux 始终按 `uname -m` 选择 `remote/linux-<arch>/argo`，manifest 记录两份；这与 Mac 自身架构无关。

结论：**本地 Darwin Argo 不嵌 helper，远程 Linux Argo 继续内嵌；Mac 自身的 Tailcat 继续使用 App 内单独签名的一份匹配架构 helper。** 不需要也不应该在本地 helper 路径上做兼容/回退。

## 4. [D39 已取代] 编辑器 payload 历史实测（只读，不下载）

编辑器作者已在 `/tmp/loom-editor-trim/` 解包官方 code-server 4.144.0 macOS 包。本文只读取这些文件做打包/签名分析，不复制其裁剪实验，不重新下载。

| 指标 | arm64 | amd64 |
|-|-:|-:|
| 官方 tar.gz | 209,899,249 | 228,586,897 |
| 解包后逻辑字节 | 627,389,115（5,932 文件） | 682,684,064（5,934 文件） |
| Mach-O 文件 | 34 个 / 368,677,056 B | 36 个 / 423,967,640 B |
| 同树 Deflate 模型 | 212,515,522 | 231,217,452 |
| 其中 `lib/node` | 122,545,856 | 125,715,808 |
| Copilot `runtime.node` 两份 | 102,573,600 + 82,857,728 | 125,289,552 + 99,521,120 |
| `libOneAuthInterop.dylib` | 12,082,944 | 12,359,616 |
| msalruntime dylib + node runtime | 6,796,528 + 3,359,456 | 7,063,248 + 3,381,441 |
| 重复 `tgrep`（字节相同） | 2 × 4,709,648 | 2 × 4,931,320 |
| 重复 `rg`（字节相同） | 2 × 4,528,512 | 2 × 4,742,676 |
| mermaid 重复块（≥1 MB 组） | 15,208,562 | 15,208,562 |
| 树内另一 Darwin 架构文件 | 无 | 2 个 / 10,856,128（`darwin-arm64` 的 `tgrep` + `rg`） |
| 树内 win32 文件 | 2 个 / 466,944 | 2 个 / 466,944 |

要点：

- arm64 官方包已基本只含 arm64；amd64 包额外含 10.86 MB 的 `darwin-arm64` `rg`/`tgrep`，单架构包可确认后移除。
- 两个 Copilot `runtime.node` **不是字节相同**，不能按 hash 去重；是否只保留一份属于编辑器作者的功能裁剪判断。
- `rg`/`tgrep`、mermaid 资源存在字节相同的重复，是否合并/硬链也要由编辑器作者确认；硬链在 ZIP 中不一定保留，优先删重复副本或 symlink 需实测。
- 上述均为逻辑字节；Deflate 后节省小于逻辑值，最终以打包实测为准。

### 4.1 本次打包采用 conservative trim（实现合同）

`mac/editor.sh` 使用编辑器作者已审查的 conservative 配方：删除内置 `lib/vscode/extensions/copilot/` 与 `**/*.map`，**保留核心 `lib/vscode/node_modules/@github` SDK**（`agentHostMain.js` 静态依赖它），保留 extension host、git、TypeScript/JavaScript、搜索、终端、Markdown、主题、中文语言包和 loom-bridge。不删 core SDK，不采用 aggressive profile。

现有 conservative 解包树（`/tmp/loom-editor-trim/{arm64,amd64}-trim/`）实测：

| 指标 | arm64 | amd64 |
|-|-:|-:|
| 裁剪后逻辑 | 476,073,992（5,424 文件） | 514,018,233（5,426 文件） |
| 裁剪后磁盘（Linux ext4） | 490,754,048 | 528,699,392 |
| 同树 Deflate 模型（level 6） | 161,845,543 | 175,323,203 |
| 官方 tar.gz（未裁） | 209,899,249 | 228,586,897 |

该裁剪由 `scripts/local-editor-trim` 的 `-mode trim` 执行；脚本合入前 `mac/editor.sh` 明确失败（exit 78），不会回退到未裁剪树。裁剪 manifest 只写到 `mac/build/editor-<arch>-trim-manifest.json` 供审计，**不放进 App**，也不做 5000 文件启动全量 hash。`LICENSE`、`ThirdPartyNotices.txt` 和 `LICENSES/removed-copilot/LICENSE.txt` 必须保留。

## 5. 单架构体积模型

模型方法：从 build18 App 中删除另一 Darwin Tailcat、把 universal Argo 换成对应 fat slice，保持 Linux 两份 daemon、图标、签名占位不变；再用 Deflate level 9 生成 ZIP 模型。加入本地 Argo 与编辑器后为逐文件相加；编辑器压缩大小为上述同树 Deflate 模型。模型不包含最终重新签名、CodeResources 变化和 Mac CI 的 `ditto` 差异，因此只用于容量决策，不作为验收数字。

| 包 | ZIP 字节 | 相对 build18 | 说明 |
|-|-:|-:|-|
| build18 universal | 43,079,216 | — | 两份 Darwin Tailcat + universal Argo |
| arm64 基础模型 | 35,180,215 | −7,899,001（−18.3%） | 一份 arm64 Tailcat + arm64 Argo |
| amd64 基础模型 | 35,829,655 | −7,249,561（−16.8%） | 一份 amd64 Tailcat + amd64 Argo |
| arm64 + 本地 runtime | 43,181,265 | +102,049 | 加 `local/darwin-arm64/argo`（无 helper） |
| amd64 + 本地 runtime | 44,280,392 | +1,201,176 | 加 `local/darwin-amd64/argo`（无 helper） |
| arm64 + 本地 runtime + 未裁编辑器 | 255,696,787 | — | 243.85 MiB（参考） |
| amd64 + 本地 runtime + 未裁编辑器 | 275,497,844 | — | 262.73 MiB（参考） |
| arm64 + 本地 runtime + conservative 编辑器 | ≈205,713,000 | — | 含 language-pack.vsix；≈196.2 MiB |
| amd64 + 本地 runtime + conservative 编辑器 | ≈220,290,000 | — | 含 language-pack.vsix；≈210.1 MiB |

DMG 预估：沿用 build18 的 DMG/ZIP ≈ 1.146 比例，conservative arm64 约 236 MB、amd64 约 252 MB；这是估算。UDZO 可能不是最优，Mac CI 应对 `UDZO` / `UDBZ` / `ULMO` 做 A/B 后固定；不要把估算写成已签名实测。

关键判断：**本地 runtime 与单架构拆分后，基础 App 仍约 43–44 MB ZIP；conservative 编辑器压缩 payload 约 162–175 MB，是当前最大项。** 未裁编辑器只作为对照，不是发布路径。

## 6. App 资源布局合同

单架构 App（arm64 或 amd64）目标布局：

```
Argo.app/Contents/
  MacOS/Argo                                  # thin，只含本包架构
  Info.plist
  _CodeSignature/CodeResources
  Resources/
    AppIcon.icns
    remote/
      manifest.json                           # 两份 Linux Argo 的 version/commit/ptyd/sha256/size
      linux-amd64/argo                       # 远程 daemon，内嵌 Linux Tailcat
      linux-arm64/argo                       # 远程 daemon，内嵌 Linux Tailcat
    tailcat/
      manifest.json                           # 只含本包 Darwin 架构的 helper
      darwin-<arch>/argo-tailcat              # Mac 自身远程 transport，单独签名
      licenses/**                             # Tailcat 依赖许可证，不得删除
    local/
      manifest.json                           # 本包 Darwin Argo 的 version/commit/ptyd/sha256/size（签名后计算）
      darwin-<arch>/argo                     # 本地 runtime；无 tailcatbundle
    editor/
      bundle.json                             # schema1 固定身份，见下
      language-pack.vsix                      # 官方中文包 1.131.2026090407
      code-server-4.144.0-macos-<arch>/...    # conservative 裁剪树，Core SDK 保留
```

`editor/bundle.json` 固定值（不是通用 vendor 框架）：

```json
{
  "schema": 1,
  "id": "code-server-4.144.0-argo2",
  "version": "4.144.0",
  "arch": "arm64 | amd64",
  "directory": "code-server-4.144.0-macos-<arch>",
  "languagePack": "language-pack.vsix",
  "languagePackVersion": "1.131.2026090407"
}
```

`argo2` 随带 workbench 并发初始化修正（经现有 trim 阶段作用于副本，不新增运行时下载）；版本化安装目录/`bundle.json` id 保证后续安装使用新内容、不会复用 `argo1`。AI 移除仍走官方默认配置。

规则：

1. 每包只放一个 Darwin 架构的 `Argo`、`tailcat`、`local/argo`、`editor`；不放另一 Darwin 架构的 App/运行时。编辑器树是官方 per-arch 包，conservative 配方不额外删其它架构的 vendor helper。
2. `remote/linux-amd64` 与 `remote/linux-arm64` **两个都保留**，与 Mac 架构无关；这是远程自动安装/升级能力，不得删除。
3. `local/argo` 不得带 `tailcatbundle`；`tailcat/darwin-<arch>/argo-tailcat` 是 Mac 自己的 transport，不是本地 Argo 的 helper。
4. `local/manifest.json` 在签名后计算；`editor/bundle.json` 只做版本/身份，不做 5000 文件全量 hash。App 签名保护内容，安装器复用 signed bundle + 稳定版本目录；如需额外有界 artifact identity，由 editor/native/root 在接线前定。
5. 许可证保留：Tailcat licenses、code-server `LICENSE`/`ThirdPartyNotices.txt`、`LICENSES/removed-copilot/LICENSE.txt`。不得 UPX、不得删许可证。
6. 不做可扩展 vendor 框架；`argoN` 只在 payload recipe/content 变化时更新。

## 7. [D39 与 `fe18717` 已取代] 打包与签名执行方案（历史记录）

> **状态：已完成并被后续演进取代。** D39 已退役内嵌 IDE（`mac/editor.sh`、`Resources/editor` 及编辑器 Mach-O 签名步骤均已删除）；`fe18717` 已退役 Mac 包内嵌远程 Linux payload 与 SSH 安装器（`mac/remote.sh` 与 `Resources/remote` 已删除，Linux 双架构服务改为独立发布）。本节仅保留历史合同记录；现行发布流程见顶部「当前发布布局」、`mac/build.sh`、`scripts/verify-mac-bundle.py` 与 `.github/workflows/release.yml`。

### 7.1 CI 矩阵

推荐两个原生 runner，分别产出 thin 包：

```yaml
matrix:
  include:
    - arch: arm64
      runner: macos-15          # Apple Silicon
    - arch: amd64
      runner: macos-15-intel    # 当前支持的 x86_64 标签；不可用就明确失败
```

只使用 GitHub 当前支持的 macOS runner 标签。目标 runner 不可用时 job 明确失败，**不回退**到已退役标签或另一架构；不要用 `macos-13` 之类历史标签做静默兜底。

每个 job（`.github/workflows/mac.yml` 已实现）：

1. `swift test --package-path mac`。
2. `LOOM_ARCH=<arch> mac/build.sh`：`swift build -c release --arch <swift_arch>` 得到本机 thin `Argo`；不再支持 `LOOM_UNIVERSAL=1`，跨架构构建直接失败。
3. `mac/build.sh` 只构建本包架构的 Darwin Tailcat helper。
4. `mac/local.sh` 用普通 `go build` 构建 `local/darwin-<arch>/argo`，**不调用** `scripts/build-argo.sh`；签名后再写 `local/manifest.json`。
5. `mac/remote.sh` 继续构建两份 Linux Argo（`linux-amd64` + `linux-arm64`），行为不变。
6. `mac/editor.sh stage` 下载并校验官方 code-server 4.144.0 macOS 包与中文语言包，调用 conservative `scripts/local-editor-trim`，写入固定 `Resources/editor` 布局；`mac/editor.sh sign` 逐个签名编辑器 Mach-O。
7. `mac/build.sh` 最后签 App 并生成 `dist/Argo-macos-<arch>.{zip,dmg}`。
8. `.github/workflows/mac.yml` 校验 manifest/architecture/signature/bundle 后，运行 native 的真实 Darwin 集成测试：
   `ARGO_LOCAL_LOOMD=<signed local Argo> ARGO_LOCAL_EDITOR_BUNDLE=<Resources/editor> swift test --package-path mac --filter LocalRuntimeDarwinIntegrationTests`。
   路径按 matrix arch 精确展开；缺文件/不可执行/无 `bundle.json` 直接失败。用 `--xunit-output` 解析，要求至少 2 个实际 testcase 且无 skipped；zero-test green 不算通过。
9. 单独调用编辑器作者的真实 product probe `scripts/local-editor-product/run.sh`（尚未合入，缺失即失败；不保留本地 smoke 替代）。
10. 生成 size report，上传两个架构的完整 installer；另有 `if: always()` 的小体积 evidence artifact，只允许 integration log/xunit 和 product 目录下 `*.json/*.log/*.png/*.xml`，避免上传 token/HOME/PTY 历史/巨大 vendor 树。完整 installer 上传只在所有检查通过且 size JSON 已生成后执行。

命令即脚本，不再需要手工写本地 Argo 构建命令：

```bash
LOOM_ARCH=arm64 LOOM_SIGNING=adhoc mac/build.sh
```

依赖状态（必须 root 先合入）：

- `mac/editor.sh` 需要 `scripts/local-editor-trim`。当前分支没有该脚本，因此 `stage` 以 exit 78 明确失败，不会回退到未裁剪树。
- 真实 product probe `scripts/local-editor-product/run.sh` 由编辑器作者后续提供。workflow 只接线：
  `--loomd <local Argo> --editor <Resources/editor> --out "$RUNNER_TEMP/argo-local-product"`。
  缺失时明确 `BLOCKED:` 失败，不创建 stub/mock、不 skip。该 probe 负责 Darwin 真实网络阻断与负向 probe、loopback、真实 product 编辑/中文/Git/bridge/PTY/lifecycle 和精确 cleanup；在它合入并通过前，不宣称离线性或本地产品验收。
- product probe 的 CI 运行时：workflow 安装 Node 22 与 Playwright `1.64.1`（modules 在 `$RUNNER_TEMP/pw/node_modules`，browsers 在 `$PLAYWRIGHT_BROWSERS_PATH`），并设置 `NODE_PATH`。run.sh 的 contract 必须写清它如何消费这些路径；本 workflow 不传未经验证的 run.sh 参数。若需要不同 Node/Playwright 版本，由编辑器作者更新 contract 后 root 调整。
- 浏览器资源复制保留 master `85acb31` 的 5 行功能：`mac/Resources/browser/*.js`、`playwright-*.txt`、`PLAYWRIGHT_VERSION` 复制到 App `Resources/browser`；本分支资源文件由 native 合入，缺失时构建会失败，不静默跳过。
- 在这些依赖合入前，本 workflow 的 package 检查可跑到 editor stage 之前；不能宣称完整 CI 通过。

体积按实际 delta 记录，不把临时大小数字写成产品硬断言。若后续需要门禁，由 root 明确授权后再定阈值。

### 7.2 签名顺序（已实现）

1. `mac/editor.sh sign` 遍历编辑器树，用 `file` 判定 Mach-O，逐个签名并 `codesign --verify --strict`；排除 `*.o`。覆盖 `lib/node`、`*.node`、`*.dylib`、`spawn-helper`、`rg`、`tgrep` 等。
2. `mac/local.sh` 签 `local/darwin-<arch>/argo` 后才写 `local/manifest.json`。
3. `mac/build.sh` 签本包 Tailcat helper 后才写 `tailcat/manifest.json`；`remote` manifest 来自 Linux 构建，不签 Linux ELF。
4. 最后签 `Argo.app` 一次。**不要用 `codesign --deep` 签名**；workflow 用 `codesign --verify --strict` 逐个验证 `editor.sh` 签过的 Mach-O（跳过 `.o`），再验证外层 App。
5. 任何内层文件在签名后被改动，必须重新签该文件；`local/manifest.json` 必须在签名后重算。
6. 本地/adhoc 构建用现有 `Loom Local Signing` 或 `-`；`--timestamp=none` 避免 CI 网络依赖。Developer ID/公证是另一条发布路径，当前未配置也未验证。

编辑器签名由脚本执行，核心逻辑：

```bash
find "$editor" -type f -print0 |
while IFS= read -r -d '' f; do
  case "$f" in *.o) continue;; esac
  file -b "$f" | grep -q 'Mach-O' || continue
  codesign --force --sign "$identity" --timestamp=none "$f"
  codesign --verify --strict "$f"
done
```

Apple Silicon 上 node 可能需要 JIT entitlements。若启用 hardened runtime，先读 `codesign -d --entitlements :- <file>` 保留上游已有 entitlements；不要给 App 或 helper 添加与功能无关的宽泛权限。当前自签/adhoc 路径不启用 hardened runtime，两者不要混用。

### 7.3 校验与体积记录（已接入 mac.yml）

```bash
codesign --verify --strict "$app/Contents/MacOS/Argo"
codesign --verify --strict "$app/Contents/Resources/tailcat/darwin-$arch/argo-tailcat"
codesign --verify --strict "$app/Contents/Resources/local/darwin-$arch/argo"
codesign --verify --strict "$app"              # 外层 App；嵌套 Mach-O 由下面的循环验证
# 逐个验证 editor.sh 签过的 Mach-O（跳过 .o）
find "$app/Contents/Resources/editor" -type f -print0 |
while IFS= read -r -d '' f; do
  case "$f" in *.o) continue;; esac
  kind="$(file -b "$f")"
  case "$kind" in *Mach-O*) codesign --verify --strict "$f";; esac
done
hdiutil verify dist/Argo-macos-$arch.dmg

python3 scripts/package-size-report.py mac/build/Argo.app --top 20
python3 scripts/package-size-report.py "dist/Argo-macos-$arch.zip" \
    --json --out "size-$arch.json"
python3 scripts/package-size-report.py "dist/Argo-macos-$arch.dmg" --top 5
```

workflow 检查：

- `tailcat/` 只有本包一个 Darwin 架构；
- `local/` 只有本包一个 Darwin 架构，`local/manifest.json` hash 与签名后文件一致，且 `go version -m` 无 `tailcatbundle`；
- `remote/` 同时有 `linux-amd64` 与 `linux-arm64`；
- `editor/bundle.json` 字段固定，树内 core SDK 保留、copilot 扩展移除、licenses 存在，`lib/node` 是 Mach-O 目标架构；
- 每个声明的签名文件都能通过 `codesign --verify --strict`；外层 App 单独验证，不用 `--deep` 签名；
- **记录** App/ZIP/DMG 实际字节数与组件表，报告 delta 和增长原因。不设任意硬体积阈值；如未来需要门禁，由 root 明确授权并单独定义。
- 真实 product probe 入口未合入时明确失败，不 skip、不伪造离线/编辑器/PTY 结果。

### 7.4 当前签名状态

build18 是自签/adhoc，未公证；物理安装首开未测。离线“安装即用”指编辑器 payload 已随 App 提供、断网可用，**不等同于 notarization**。Developer ID/公证是另一条发布路径，当前未配置也未验证；本文不新增发布审批或限制，按用户授权范围执行。

## 8. 安装、稳定位置与升级

### 8.1 [已完成] 本地 argo

> **状态：已完成并随正式版发布。** standalone `serve --local`、`XDG_CONFIG_HOME` 与私有 `--link` 均已合入主线并完成 native 接线；D39 已移除内嵌编辑器、`fe18717` 已移除 Mac 包内的远程 Linux 服务 payload（远程主机改由独立 Linux 发布与 `argo update` 维护）。以下记录本地 `argo` 的运行路径与升级合同。

- App 内 `local/darwin-<arch>/argo` 已签名；首次本地启动用 `argo install --link <私有路径>` 复制到版本化目录：
  `$XDG_DATA_HOME/loom/bin/<version>-<sha8>/argo`，再原子切换私有 symlink。
- 给本地 Argo 设置 App 私有 XDG：
  - `XDG_DATA_HOME=$HOME/Library/Application Support/Argo/data`
  - `XDG_STATE_HOME=$HOME/Library/Application Support/Argo/state`
  - `XDG_CACHE_HOME=$HOME/Library/Application Support/Argo/cache`
- `--link` 指向 `$HOME/Library/Application Support/Argo/bin/argo`，**不要**指向 `~/.local/bin/argo`。这样 `argo install` 的版本目录与 symlink 都不会覆盖用户自己的 CLI。
- ConfigDir/私有 link：`internal/paths/paths.go` 已全平台支持 `XDG_CONFIG_HOME`（Darwin 不再只认 `os.UserConfigDir`），`cmd/loomd/supervise.go` / `argv.go` 已合入 `--link` 私有传递与 native 接线，避免覆盖用户独立 CLI。
- 启动：`argo serve --local --daemon --port <free>`；用 `argo status --json` 验证 `serve.verified && serve.mode=="local" && serve.port==P`；只从 0600 token 文件读 token，不打印、不进 argv。
- 升级：`argo install` 新版本 → 仅停止已验证的本地 serve → 启动新 serve。ptyd 是独立进程，不随 serve 退出；终端按同一 id/pid 重新接回。App 退出不得调用 `argo stop`、不得 signal ptyd。

### 8.2 [D39 已取代] 原生编辑器

- App 内 `Resources/editor` 已按固定布局提供：`bundle.json`、`language-pack.vsix`、`code-server-4.144.0-macos-<arch>/`；安装路径不需要网络。
- 计划中的后端 import API：`argo vscode install --bundle <Resources/editor>`，只用于 local Darwin；复制到私有版本化数据目录（staging + atomic rename），保留用户 settings/extensions 和数据。该 API 尚未合入；真实 product probe 负责通过产品路径验证它，workflow 只接线 probe 入口。
- 复制/安装不能改动字节；优先 APFS clone（`clonefile`/`copyfile(COPYFILE_CLONE)`），不可用时普通 copy，但保留签名与权限。
- 安装身份优先复用 signed bundle + 稳定版本目录 + `bundle.json` 的 `id`/`version`/`arch`/`directory`；**不在每次启动对约 5000 个文件做全量 hash**。`argoN` 只在 payload recipe/content 变化时更新。
- 用户数据目录（`vscode-data/user`、`extensions`）与安装目录分离；升级只切换版本目录，不覆盖用户设置/扩展，不删除用户数据。
- 离线首开：编辑器、中文语言包、bridge 全部来自 App 内，不触发下载；普通终端启动不得被编辑器安装阻塞。
- 上游 tar.gz 的 size/SHA256 只在构建输入阶段校验；签名会改变已安装树，不能拿上游 SHA 再校验签名后的文件。
- 远程模式保持现状：远程 openvscode-server/rg 下载与自动安装不删；本地方案不改变远程行为。

## 9. Size reporter

新增 `scripts/package-size-report.py`（stdlib only）。支持：

- `.app` 目录：逻辑字节、`st_blocks*512` 磁盘占用、最大资源、组件汇总、fat Mach-O 切片、Darwin 架构重复。
- `.zip`：逻辑/压缩字节、最大资源、组件汇总、fat 切片、架构标记；磁盘占用不可得，报告归档本身。
- `.dmg`：macOS 上用 `hdiutil` 只读挂载后按 App 目录分析。`hdiutil` 存在但 `attach`/`detach`/读取失败时保留 stderr 原因并返回非零，**不会**把失败降级成 opaque 成功；`detach` 失败不删除仍挂载的路径，并明确报告 cleanup 失败。只有无 `hdiutil` 的非 macOS 才允许只报告文件大小（opaque）；macOS 缺工具也失败。`imageinfo` 失败只提示 warning，仍继续只读 attach。超时为 imageinfo 20 秒、attach 60 秒、detach 30 秒，挂载/卸载前向 stderr 提示，避免无反馈长时间阻塞。
- 目录扫描和 ZIP 条目读取失败会带路径/条目名返回非零，不会静默少计；只有成功读到文件头后，未知头才归类为 `data`。

```bash
python3 scripts/package-size-report.py mac/build/Argo.app --top 30
python3 scripts/package-size-report.py dist/Argo-macos-arm64.zip --json --out size-arm64.json
python3 scripts/package-size-report.py dist/Argo-macos-arm64.dmg --top 5
```

脚本已接入 `.github/workflows/mac.yml`；每个 arch job 记录 App/ZIP/DMG 与 `size-<arch>.json`。

## 10. [已完成 / D39 与 `fe18717` 已取代] 历史实现状态、未测与验收

> **状态：本节为 2026-11-02 阶段的开发过程记录，均已完成或被后续演进取代。**
> - 下文「依赖未合入」中的浏览器资源、standalone `serve --local`、`XDG_CONFIG_HOME`、私有 `--link` 与 native 集成测试均已合入主线并随正式版发布。
> - 内嵌编辑器相关条目（`mac/editor.sh`、`scripts/local-editor-trim`、`scripts/local-editor-product/run.sh`、`argo vscode install --bundle`）已随 **D39** 内嵌 IDE 退役而删除。
> - 远程双架构 Linux payload（`mac/remote.sh`、`Resources/remote/linux-{amd64,arm64}`）已随 **`fe18717`** 退役，改为 Linux 独立发布与配对。
> - 现行发布由 `.github/workflows/release.yml` 在 GitHub Actions 上执行签名构建与测试；物理 Mac 实体机上的 Gatekeeper/quarantine 首开、原生安装与应用内替换等硬件边界项仍留待实体 Mac 人工复核（见 [联调测试方案](TESTPLAN.md) 第 10、15 节）。

本次实现（2026-11-02 历史记录）：

- `mac/build.sh`：thin architecture、`LOOM_ARCH`、拒绝 `LOOM_UNIVERSAL`、只打本架构 Tailcat；调用 `mac/local.sh`、`mac/editor.sh`、`mac/remote.sh`；保留 master `85acb31` 的 browser vendor/resource 复制 5 行功能；输出 `dist/Argo-macos-<arch>.{zip,dmg}`。
- `mac/local.sh`：普通 `go build` 本地 Darwin Argo，无 `tailcatbundle`；签名后写 `local/manifest.json`。
- `mac/editor.sh`：构建时下载并校验官方 code-server 4.144.0 macOS 包与中文包；执行 conservative trim；写固定 `editor/bundle.json`；逐个签名 Mach-O。
- `.github/workflows/mac.yml`：`macos-15` / `macos-15-intel` 原生矩阵；package 检查、native `LocalRuntimeDarwinIntegrationTests`、真实 product probe 接线、size report、按 arch 上传 installer 与独立 always() evidence artifact。
- 未改 `mac/Sources`、`mac/Tests`、`mac/Resources`、`mac/Package.swift`、`internal/**`；未合入/复制其他 worktree 的产品代码。

依赖未合入（workflow 明确失败，不静默通过；SHA 为本次观察，root 以 accepted commit 为准）：

1. Browser vendor/resources：master `85acb31` 的 `mac/Resources/browser` 不在 base `73f147b`；`mac/build.sh` 缺失时明确失败，不打包缺页面的 App。由 native 合入。
2. `scripts/local-editor-trim`：本分支缺失；`mac/editor.sh stage` exit 78，绝不发布未裁剪树。`feat-local-editor` 的 `2888526`（conservative trim + fresh-download VSIX fix）已包含该脚本，当前 HEAD `8e19ab3` 仍在其上。
3. standalone `serve --local`、`XDG_CONFIG_HOME`、私有 `--link`：本分支缺失；product probe 无法通过。`feat-standalone-mac` HEAD `2419bf4` 已包含这些能力，但 worktree 有未提交改动；root 需用 accepted commit，不能把脏 tree 当最终 SHA。
4. native 测试入口 `mac/Tests/LoomKitTests/LocalRuntimeDarwinIntegrationTests.swift`：本分支缺失。workflow 用 matrix arch 的 packaged path 设置 `ARGO_LOCAL_LOOMD` / `ARGO_LOCAL_EDITOR_BUNDLE`，缺文件/无 `bundle.json` 直接失败；`--xunit-output` 要求至少 2 个实际 testcase 且无 skipped。native repair 可在同 filter 下增加 monitor case；少于 2 不算通过。
5. 真实 product probe 入口 `scripts/local-editor-product/run.sh`：本分支和当前编辑器 worktree 尚未提供；workflow 以 `BLOCKED:` 失败，不创建替代 smoke。它负责 Darwin 真实网络阻断/负向 probe、loopback、product 编辑/中文/Git/bridge/PTY/lifecycle 和精确 cleanup。CI 提供 Node 22 + Playwright 1.64.1 modules/browsers；run.sh contract 必须写清如何消费，workflow 不传未经验证的参数。
6. 编辑器产品 import `argo vscode install --bundle`：本分支和当前 `feat-local-editor` HEAD 都还没有该 CLI；由上述 probe 通过产品路径验证后，root 再决定接线。

本地已验证：

- `bash -n` 三个脚本通过。
- `actionlint 1.7.7` 校验 `.github/workflows/mac.yml` 通过；仅忽略其内置 runner 标签表过期导致的 `macos-15-intel` unknown。该标签已由 `actions/runner-images` README 确认是当前 macOS 15 x64 标签；无其他 actionlint 错误。`shellcheck` 不可用，未执行其集成。
- `mac/local.sh` 用 fake `go`/`codesign`/`lipo` fixture 跑通 arm64/amd64 两架构，manifest hash/size 正确；这不是平台签名或真实编译证据。
- `mac/editor.sh stage` 用既有官方 macOS 缓存 + WIP `local-editor-trim` fixture 跑通 arm64 conservative 树，`bundle.json` 与布局正确；`mac/editor.sh sign` 用 stub `codesign` 遍历并签名 22 个 Mach-O。stub 不能证明真实平台签名。
- `editor.sh stage` 在 trim 缺失时 exit 78；`package-size-report.py` 的 macOS DMG 错误路径用 monkeypatch fixture 验证。
- 未运行 `LocalRuntimeDarwinIntegrationTests`：本分支没有该 native 测试文件；workflow 会因 env/文件或 xunit 计数失败，不会 zero-test green。

未测：

- 没有 Mac：未执行真实 Swift thin build、codesign/notarization/hdiutil、APFS 磁盘占用、Gatekeeper/quarantine 首开、DMG `UDZO`/`UDBZ`/`ULMO` 对比、最终签名 ZIP/DMG 大小、真实 Mac CI；真实签名尺寸待 CI。
- Darwin `argo` 真实执行、本地 `serve --local`、PTY 重连、编辑器 Darwin 执行/中文/IME/bridge/扩展、WKWebView 全链路未跑。
- native LocalRuntime 集成测试、真实 product probe 及其 xunit/log/screenshot evidence 未产生；依赖未合入前不伪造通过。

建议验收：

1. Mac CI 产出 `Argo-macos-arm64.{zip,dmg}` 与 `Argo-macos-amd64.{zip,dmg}`；每包 thin，外层 App 与每个已签编辑器 Mach-O 都通过 `codesign --verify --strict`。
2. arm64 包使用 arm64 Argo/Tailcat/local Argo；amd64 反之；两包都含 Linux amd64+arm64 Argo。
3. 本地 Argo `go version -m` 无 `tailcatbundle`，大小约 21–23 MB；远程 Linux Argo 仍内嵌 helper，自动升级/安装通过。
4. 断网首次打开：普通终端可用；编辑器从 App 内启动，中文 UI/中英路径编辑保存/bridge/review 通过；无编辑器下载。
5. 本地 runtime 与编辑器安装在 App 私有目录；用户 `~/.local/bin/argo` 未被覆盖；升级后 PTY 同一 PID 接回，用户设置/扩展保留。
6. App 退出后本地 serve/ptyd 仍在；重开接回；不自动重提旧 Agent 任务。
7. 用 `package-size-report.py` 记录每包逻辑/压缩/磁盘/组件/架构重复；单架构包无另一 Darwin 架构项。只记录实际 delta；体积门禁如需要，由 root 授权后另定。
8. `LocalRuntimeDarwinIntegrationTests` 在 packaged paths 下至少执行 2 个实际 case、无 skipped；`argo-local-integration.xunit.xml/log` 作为 always() evidence 上传。真实 product probe 的 report/log/png/xunit 也按 allowlist 上传；完整 installer 只在所有检查和 size report 通过后上传。

## 11. 实际 Mac CI 失败修复（2026-11-02）

实际 Mac CI `41337038494` 的 arm64 job `124938947195` 在 `mac/editor.sh stage` 失败：

- 官方 code-server arm64 209,899,249 B 下载/校验通过。
- Marketplace 语言包下载显示 653 KiB，随后 `mac/editor.sh:64: out�: unbound variable`。
- 根因 1：Marketplace vspackage 返回 `Content-Encoding: gzip`。未加 `--compressed` 时 curl 保存的是传输层压缩字节（本次 Linux 复现 669,244 B），与产品 pin 686,413 B / SHA256 不符；pin 本身正确，不解压就会校验失败。
- 根因 2：checksum 失败分支的错误文本在 bash 3.2 下写成 `$out（...` / `$want_size，...`，中文标点紧邻变量名被当作变量名的一部分，触发 unbound variable，掩盖了真正的 size/SHA 错误。
- 根因 3（实际现象）：日志显示 `editor.sh stage` 中止后，build 仍尝试 `sign` 不存在的目录。现在 `fetch` 返回非零、`stage` 对两次 fetch 显式 `exit 1`、`build.sh` 对 stage/sign 显式 `|| exit 1`，三层保证失败即停止。

修复：

- `fetch` 的 curl 增加 `--compressed`，仍按原官方 size/SHA 校验；不更新 pin、不关闭校验。
- 所有中文标点紧邻变量改为 `${var}` 边界（`editor.sh`、`local.sh`、`build.sh`）；本地 grep 确认无 `$var` 直接接非 ASCII 字节。
- `fetch` 下载/校验失败清理 `.part`/目标文件并返回 1；`stage` 对两次 fetch 显式 `|| { error; exit 1; }`；`build.sh` 对 `editor.sh stage`/`sign` 显式失败退出，不会继续签名缺失目录。

同 pin 定向验证（Linux，非 Mac 假成功）：

- `curl --compressed` 下载语言包：686,413 B，SHA256 `0b97f2b719b0c7988bdaff8f3e023c3422feeff0db56379abfaf0c31fe17ef83`，与 pin 一致。
- 实际 `mac/editor.sh stage` 使用官方 code-server 缓存、删除语言包缓存后重下，conservative 裁剪及 `bundle.json` 正常。
- 强制 curl 失败：`stage` exit 1，无目标目录、无 `.part`，未进入签名。
- 本地 HTTP 返回错误 VSIX：命中 checksum 分支，输出完整 `${out}（size 17/686413，sha256 ...）`，exit 1，无目标目录/partial，无 unbound variable。

真实 Darwin 构建/签名/离线 product probe 仍需 root 重新跑 Mac CI；未用 fake 结果声称通过。

## 12. 实际 Mac CI 测试结果采集修复（2026-11-02）

实际组合 `82e0c9b` 的 CI `41338960460`、arm64 job `124944681146`：App 构建、code-server 下载/trim、全部内层/外层签名和 manifest 均通过；两个真实 `LocalRuntimeDarwinIntegrationTests` 通过（3.443s）。随后 workflow 因 `swift test did not produce ...xunit.xml` 失败。

原因：SwiftPM/Xcode 16.4 中 `--xunit-output` 只在 XCTest 的 **parallel** 分支生成。未加 `--parallel` 时走串行 `runTestProducts`，已经真实执行 XCTest 并打印 `Executed 2 tests`，但不会写 xUnit；尾部 swift-testing “0 tests”也不是 XCTest 结果。

修复：

- 命令改为 `swift test --package-path mac --parallel --num-workers 1 --filter LocalRuntimeDarwinIntegrationTests --xunit-output <path>`。`--num-workers 1` 保持单 worker，避免测试互相干扰；`--parallel` 走 XCTest parallel runner 并生成 xUnit。
- 验收仍要求两个具体命名用例存在且成功：
  `testBundledEditorImportWhenDependencyAvailable`、`testProductionStartTerminalReattachAndRestart`。
- xUnit 校验：至少 2 个 `LocalRuntimeDarwinIntegrationTests` testcase、预期名称齐全、无 `<failure>`、无 `<skipped>`；另外扫描 XCTest log 的 `' skipped` 行，防止 Swift 6.1 xUnit 不写 skipped 时把 skip 当成功。
- 0 tests、缺 xUnit、失败、skip 都失败；尾部 swift-testing 0 tests 不影响 XCTest 验收。
- 证据仍上传 `argo-local-integration.xunit.xml` + `argo-local-integration.log`。

真实 Mac CI 重跑与产物需 root 执行；未在本机伪造 Swift 结果。

## 13. Size 与 Darwin hostres 验收顺序补全（2026-11-02）

实际双 arch CI `41357738343` 已让 native 测试/xUnit 成功，但 product browser 失败；原 workflow 的 Size report 放在 product 验收之后，导致已真实生成的大包没有体积数据。现调整为：

1. Build + signature/payload checks。
2. **Size report**：仍使用原 `scripts/package-size-report.py` 对真实 App/ZIP/DMG 生成数据，不使用模型数值。
3. **Darwin host resources tests**：
   `CGO_ENABLED=0 go test ./internal/hostres -count=1 -v -run '^TestDarwin'`，
   在 native arch runner 执行；要求至少一个 `--- PASS: TestDarwin...`，无 `SKIP: TestDarwin`。0 测试、缺 backend `9f87c30` 测试、skip、失败均显式失败，不用 skip 通绿。
4. native LocalRuntime integration + real editor product probe。
5. always() evidence artifact：在原有 integration log/xunit、product allowlist 之外，增加纯 `size-<arch>.json`、`editor-<arch>-trim-manifest.json` 和 `hostres-darwin-tests.log`；不上传失败安装包。
6. 完整 installer artifact/release 仍只在全部检查成功、size JSON 已生成后上传。

该步骤只运行自己的 Go test 子进程，不作用于用户环境。product 失败仍会使 job 失败，同时保留已生成的 size/hostres evidence。产品代码未改。

## 14. Linux 本地构建（D15）

`mac/build.sh` 现在同时支持 Darwin 和 Linux：

- Linux 使用稳定工具链：
  `~/.local/share/argo-build/swift-6.0.3-RELEASE-debian12`、
  `~/.local/share/argo-build/MacOSX15.2.sdk`、
  `~/.local/share/argo-build/swift-resource`；可用
  `ARGO_DARWIN_TOOLCHAIN` / `ARGO_MACOS_SDK` / `ARGO_SWIFT_RESOURCE` 覆盖。缺失明确失败，不读取 `/tmp`。
- `swiftc` 直接驱动真源码：`LoomKit` 生成 module+object，`Argo` 生成 object 后链接成 arm64 或 x86_64 release Mach-O；linker 为 `ld64.lld`，`-platform_version macos 14.0 15.2`，并禁用 `SwiftUICore` 自动链接。ld64.lld 仍会因 `SwiftUI.tbd` re-export 写出强 `LC_LOAD_DYLIB`。
  - 采用方案 B（无可用 MacOSX14 SDK）：把该 load command 改为正确的 `LC_LOAD_WEAK_DYLIB = 0x80000018`（不是 `LC_ID_DYLIB 0xD`），保持 dyld 库序号不变；再把唯一仍绑定到 SwiftUICore 的 `_$s7SwiftUI16_FixedSizeLayoutVAA12ViewModifierAAWP` 的 bind ordinal 从 SwiftUICore 改为 SwiftUI（同长度 ULEB 编码）。
  - 独立检查解析 load commands 与 dyld_info 的 bind/lazy_bind/weak_bind，断言序号在范围内、`$s7SwiftUI` 符号只绑定 SwiftUI、且除目标符号外补丁前后符号映射完全一致；变异测试把 `0x80000018` 改回 `0xD` 会让检查失败。
  - 对象 autolink 不请求 `libswiftCompatibility*`。该符号在 macOS 14 SwiftUI 的导出仍未用真实 14 SDK 证明，作为剩余风险记录。
- 签名：rcodesign `0.29.0` 固定版本/SHA 下载到 `~/.local/share/argo-build/bin/`；自签身份在 `signing/loom-local-signing.pem`（目录 0700、私钥 0600，复用同一证书）。先签 inner Mach-O，再算 manifest，最后以 `--exclude '**'` 只签外层 App，避免重签内层。`LOOM_SIGNING=adhoc` 也支持；rcodesign 0.29.0 的 `verify` 对 ad-hoc 有已知误报，脚本用 `print-signature-info` 的 ADHOC 标记确认。
- 编辑器在 conservative trim 后做一次**按包架构规范化**：删除 7 个 code-server 自带 `.o` 链接器中间对象、删除另一架构的 vendor helper，把 universal `kerberos.node` 提取为目标架构薄片；记录在 `mac/build/editor-<arch>-arch.json`。删除后不再存在未签名 Mach-O。这是打包阶段，不修改 trim recipe 或源码。
- Linux 只产出 `dist/Argo-macos-<arch>.zip`（保留符号链接和权限）；不创建 DMG。Darwin 路径仍产出 ZIP+DMG。
- 为停止付费 macOS runner，`mac.yml`、`darwin-runtime.yml`、`mac-http-diagnostic.yml` 仅保留 `workflow_dispatch`；已删除的编辑器专用 workflow 不再存在；`tailcat.yml`（ubuntu）不变。

## 15. 发布包不带测试代码（package hygiene，2026-11-03）

本节记录 arm64 包（commit `e1430515`，Linux 交叉构建）的实测结果；构建方式同第 14 节，产物在私有 worktree 与私有 `TMPDIR` 中生成。

### 15.1 网页资源只嵌入发布文件

- `assets.go` 从 `//go:embed all:web` 改为显式清单：
  `web/index.html web/favicon.svg web/css web/js web/vendor web/docs`。
  `web/dev/` 下的 mock、e2e 脚本、测试夹具和 node 测试不再进入任何 Argo。
- 原 `web/js/browser-reasons.test.mjs` 已移到 `web/dev/test/browser-reasons.test.mjs`，导入路径改为 `../../js/browser-reasons.js`；`node --test web/dev/test/*.test.mjs` 仍会执行它。
- `internal/server/static.go` 的 `loadStatic` 删除了 `dev` 与 `node_modules` 的跳过分支。发布集合由 `go:embed` 清单唯一决定，服务层不再有第二份过滤规则。
- `assets_test.go` 遍历 `loom.Web`，命中任何 `dev/`、`fixtures/`、`node_modules/`、`*.test.*`、`*_test.*` 或 `*.map` 都失败；同时要求 `index.html`、`favicon.svg`、`css/`、`js/`、`vendor/`、`docs/` 确实存在。把清单改回 `all:web` 后测试实测失败（`non-release directory embedded: web/dev`）。
- 实测内嵌发布文件 180 个，`web/dev` 条目 0 个。`strings Argo` 仍可能出现 `web/dev/...` 字样，但只来自发布 JS 的注释和 `web/docs` 的说明文字，不是被嵌入的文件；`web/dev/ws.mjs`、e2e 脚本、mock 和测试文件本身均不存在。

### 15.2 `Argo.app/Contents` 审计（arm64，62 个文件）

| 路径 | 逻辑字节 | 用途 |
|-|-:|-|
| `Resources/remote/linux-amd64/argo` | 38,633,632 | 远程开发机 daemon（内嵌 Linux Tailcat） |
| `Resources/remote/linux-arm64/argo` | 35,979,424 | 远程开发机 daemon（内嵌 Linux Tailcat） |
| `Resources/local/darwin-arm64/argo` | 18,123,504 | 本地 runtime（无 Tailcat helper） |
| `Resources/tailcat/darwin-arm64/argo-tailcat` | 15,048,544 | Mac 侧 Tailcat transport |
| `MacOS/Argo` | 6,327,104 | Swift App 主程序（保留本地符号，见 15.3） |
| `Resources/browser/` | 407,552 | 浏览器自动化运行时脚本与许可证，共 9 个文件 |
| `Resources/AppIcon.icns` | 135,337 | 图标 |
| `Resources/tailcat/licenses/` | 126,979 | Tailcat 依赖许可证，42 个文件，不得删除 |
| `_CodeSignature/CodeResources` | 20,388 | 签名资源清单 |
| `Info.plist` | 2,204 | App 元数据 |
| 三份 `manifest.json` | 728 | local / remote / tailcat 的版本、大小与 SHA256 |

审计结论：

- 包内只有运行时文件；没有 sourcemap、`.map`、README、测试页、fixtures、示例或测试二进制。
- `Resources/browser/loom-demo.js` 是 v1.48「用户演示」功能的运行时脚本（`BrowserTabs` 在演示期间注入），不是测试/演示页，保留。
- `Resources/browser/` 的 `playwright-injected.js`、`loom-agent.js`、`loom-observe.js`、`loom-frame.js`、`netidle.js` 都由 `BrowserTabs` 在运行时读取；`playwright-LICENSE.txt`、`playwright-NOTICE.txt`、`PLAYWRIGHT_VERSION` 一并保留。
- `tailcat/licenses/**` 是许可证义务，不按体积裁剪。

### 15.3 strip、trimpath 与链接参数

| 二进制 | 构建参数 | 实测 |
|-|-|-|
| `remote/linux-{amd64,arm64}/argo` | `scripts/build-argo.sh` → `CGO_ENABLED=0`、`-trimpath`、`-ldflags '-s -w …'` | ELF `stripped`；`strings` 中 build 路径 0 处 |
| `local/darwin-arm64/argo` | `mac/local.sh` → `-buildvcs=false -trimpath`、`-ldflags '-s -w …'` | Mach-O 仅 156 个外部符号，无本地符号/DWARF；build 路径 0 处 |
| `tailcat/darwin-arm64/argo-tailcat` | `scripts/build-tailcat.sh` → `-trimpath`、`-ldflags '-s -w -buildid='` | Mach-O 仅 119 个外部符号，无本地符号/DWARF |
| `MacOS/Argo` | `mac/build.sh` 默认 release 链接，不加 `-Xlinker -x` | 保留本地符号，崩溃报告可直接符号化 |

曾评估在 Swift 链接阶段加 `-Xlinker -x`：App 再减 2,118,496 B、ZIP 再减 324,324 B，但崩溃报告会失去本地函数名，而发布流程没有单独保存 dSYM。为这 0.3 MB 的 ZIP 收益不值得放弃崩溃定位，所以不采用。

### 15.4 体积对比

同一 Linux 交叉构建环境、同一 `mac/build.sh`，arm64：

| 包 | App 逻辑字节 | ZIP 字节 |
|-|-:|-:|
| 基线 `6db58a1c` | 122,091,972（116.44 MiB） | 45,938,566 |
| 网页 embed 修复 `e1430515` | 114,805,396（109.49 MiB） | 43,753,897 |

相对基线：App 减少 7,286,576 B（5.97%），ZIP 减少 2,184,669 B（4.76%），全部来自 `web/dev` 不再嵌入两份 Argo。数值由 `scripts/package-size-report.py` 与 `ls -l` 实测，不设体积门禁。
