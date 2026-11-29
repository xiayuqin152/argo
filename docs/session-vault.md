# 历史会话 / AI Vault

历史会话复用 `internal/sessions.Index`：扫描本机 Claude `projects/*/*.jsonl`
和 Codex `sessions/**/*.jsonl`，并加入 CLI 环境目录及 profile 的 `native_home`。
普通终端和 wrapper 使用同一索引；无法确定原 wrapper 时，恢复前选择 CLI。
不读取 Orca 数据，不需要 Orca 运行。

索引持久化文件偏移、大小与 mtime，未变化文件不重新读取。增量扫描同时保存首条
助手回复的可见文本摘要（跳过思考和工具调用，脱敏后截为一行）；没有回复的会话
仍回退显示最近提示或工作目录。扫描在后台进行，列表读取已发布快照；首次扫描显示进度。
30 秒内重开复用快照，刷新检查新文件和追加内容。页面隐藏时暂停轮询。按所有工作区中
最深的根目录归属，识别根目录的软链写法；归属不到任何工作区的记录放在“其他”。

列表按最近更新排序，按项目分组，每页 100 条；API 最大 200 条。支持 Agent、
项目、工作区、来源和空会话过滤，标题/首条与最近提示/工作目录/ID 搜索，以及
独立的对话正文搜索。任务上下文及其 worktree 保留“当前任务”筛选，限定到当前
工作区中该任务的所有仓库；先筛选再分页和搜索正文。正文搜索复用 ripgrep，最多同时运行 2 个、每次 3 秒，
返回 `truncated` 表示达到本次预算，结果支持分页。

选中会话后读取详情，包含首条/最近提示、创建和更新时间、日志路径、工作区，
及最近 6 条对话（每条最多 2,000 字符）。提示原文保留换行，超过 16,384 字符时
明确标记为预览，完整内容从日志查看。原始日志在 Argo 自己的只读文件 tab 中
按范围读取，不通过 VS Code。日志位置和未归属会话的工作目录可在目录窗口查看，
每个目录最多列出 200 项。

“在新 tab 恢复”使用当前工作区；“在原 worktree 恢复”先切换到原工作区，使用原 cwd。
右侧栏和整页会话行都可拖到窗格边缘分栏续接，拖到标签栏或窗格中区则新开标签；
落点复用标签拖拽的高亮，远程会话只接受所属主机的窗格。触屏不启用拖拽，保留续接按钮。
恢复命令保持原生 home 和已确定/手选的 profile。所有
home 与目录归属比较统一使用 `internal/paths.SameDir`：软链别名算同一目录，
路径不存在时解析最近存在的祖先并拼回缺失后缀。

同一 engine 和原生 ID 在不同 native home 或 transcript 下分别保留一行，以现有
`SessionSource` 标识物理来源；同一 home 的软链别名只扫描一次。列表行及正文搜索
返回不透明的 `source`，详情、日志、transcript、导出、恢复和原生分叉传递同一来源。
显式 `source` 优先；未指定时，显式 `profile` 的 canonical native home 可以消歧。
仍有多个来源则返回 409 `session_ambiguous` 和 `sources:[{source,engine,id,home,logPath}]`，
提示选择来源。更新时间仅用于排序，不再自动选择副本；唯一来源行为保持。
`source` 只与索引中的标识比较，不接受任意文件路径。恢复与原生分叉继续检查 profile
目录、工作区和占用；handoff fork 的 profile 是目标 CLI，多来源时须用 source 选择源。
同一 canonical home＋engine＋ID 内有多份 transcript 时，原生 CLI 只按目录和 ID
寻址，恢复、原生分叉、复制恢复命令及预检返回 409 `session_native_ambiguous`。
详情仍读取所选 source，resumeError 解释该限制，resumeCommand 为空；只读、导出和
交接继续按所选 transcript 工作。不同 home 内各自唯一的来源保持原生操作可用。

profile 声明的绝对 `native_home` 优先；未声明时，Claude/Codex wrapper 与标准
CLI 一样使用现有引擎默认解析（`CLAUDE_CONFIG_DIR` / `CODEX_HOME`，未设置则
`~/.claude` / `~/.codex`）。声明或默认目录与会话不一致时，恢复和原生分叉都会
拒绝。只有 `engine=other` 等无法确定默认目录的引擎才要求显式声明，错误提示
「该 CLI 配置的引擎无法确定默认会话目录」并指向「设置 → CLI 配置」。
设置中的每个 CLI 配置显示实际目录以及「默认 / 已声明」；wrapper 改了
`CLAUDE_CONFIG_DIR` / `CODEX_HOME` 时应填写 `native_home`（例如 wrapper
把会话写到 `~/.my-claude`，就填 `~/.my-claude`）。详情页的 CLI 选择器把目录不同的 CLI 标为「会话目录不同」。
会话占用检查对未知目录的已有记录按可能占用处理，不放行第二个写入者。
复制出的恢复命令显式设置同一个 home，按钮与命令接受同一批 CLI。
活跃会话提供“跳到原窗格”，按终端当前工作区导航，继续防止并发写同一会话。
分叉、换 CLI 接着做、导出和异常结束 Agent 的“全部续接”复用现有能力。

删除在详情面板内联显示原日志路径并二次确认，不使用居中模态框。服务端要求
`engine`、所确认详情的 `source` 和 `confirm:true`；缺少来源返回 400，来源变化返回 409，必须刷新后重新确认。来源在 scan gate 内复核，不作为路径使用。只允许唯一索引到已知 native home 的本机常规文件，
拒绝软链、硬链、内容变化或仍被 CLI/Agent 占用的记录。确认后只把该 transcript
移入 Argo 私有回收站并立即更新索引，默认保留 7 天；Toast 的“撤销”按 token
恢复原路径并重建索引，过期后才真正删除。恢复时重新检查 native home 和父目录，
不覆盖新文件、不跟随被替换的软链。目录、sidecar、配置和任务记录不受影响。
Agent 经 `argo-cli session remove` 请求删除时只生成待用户确认 id；页面通知卡片
确认后才移入回收站，拒绝和执行结果可通过该 id 查询。页面用户直接删除不需审批，
但使用同一个回收站与撤销契约。

## CLI 定向查找

先显式指定工作区、引擎、非空白搜索词和小页。`session list --q` 查标题、首条/最近
提示、cwd 和 ID 等元信息；`session search --q` 搜对话正文。用 jq 只保留选择、命中
和分页状态，省去每页的全局项目/工作区选项和无关提示预览：

```sh
argo-cli session search --workspace WORKSPACE_ID --engine claude --q 'request cache' --limit 5 --offset 0 |
  jq -c '{total,nextOffset,scan,truncated,sessions:[.sessions[]|{engine,id,source,title,ws,updated,matches}]}'
```

续页时保持同一命令、全部过滤条件及 limit，只把 `--offset` 换为返回的 `nextOffset`；
`nextOffset=0` 表示末页。`limit` 只限制会话行数，项目/工作区选项仍是全局集合。
选中后将该行的 engine、id 和 source 原值传给
`argo-cli session show ID --engine ENGINE --source SOURCE_FROM_LIST`，不要从预览猜来源；
仍有歧义时按上面的 source/profile 规则选择。
managed 调用默认当前工作区，无 run/terminal 身份的外部调用默认全局，显式工作区可避免范围变化。
Vault 的 offset 是会话行偏移；`session transcript` 的 `--before`、`--after`、`--around`
是日志字节游标，不能互换。

## HTTP

- `GET /api/sessions/vault?engine=&project=&ws=&task=&who=&hideEmpty=&q=&body=&limit=&offset=&refresh=`
  返回 `{sessions,total,offset,nextOffset,scan,projects,workspaces,truncated}`。
  `nextOffset=0` 表示末页，`scan={scanning,scanned,total,updated,error?}`。
  原生目录或日志读取失败时仍返回可读部分，`scan.error` 提示失败，
  `scan.sourceErrors=[{engine,home,path,error}]` 标明实际读取失败的来源和路径。
  失败范围保留上次有效索引；正文搜索跳过这些暂不可读的记录。恢复后普通扫描清除诊断；不存在的默认目录正常为空。
  每行的 `resumeProfiles` 是能原生恢复/分叉该会话的 CLI 名单（会话 home 一致），
  页面据此标记其余 CLI。
  `hideEmpty=0` 显示空会话，`project=other` 查未归属记录，`who=mine` 查手动会话，
  `task=名称` 需要 `ws`，限定该任务各 worktree 的会话；
  `body=1` 搜正文，`refresh=1` 请求增量扫描。查询最多 2,048 字节。
- `GET /api/sessions/{id}/details?engine=&profile=&source=` 返回会话字段（含 `source`）及
  `firstPromptTruncated/recentPromptTruncated/latestTurns/logPath/logBytes/terminal/
  terminalWS/deletable/deleteBlockedReason/resumeCommand/resumeError/previewTruncated`。
- `GET /api/sessions/{id}/log?engine=&profile=&source=` 支持 HTTP Range，只读取索引确认的日志；
  客户端传入的文件路径不参与解析。超过 1 MiB 的日志要求 Range。
- `GET /api/sessions/{id}/location?engine=&profile=&source=&kind=log|cwd` 返回限定目录的条目。
- `GET /api/sessions/{id}/transcript|export|handoff|resume-command|resume-check`
  接收 `source` 和 `profile` 查询参数，其余工作区和分页参数沿用各接口。
- `POST /api/sessions/{id}/resume|fork` 接收可选 `source`；resume 的 `newTab:true` 在请求 `ws` 的目录恢复。
- `DELETE /api/sessions/{id}` 接收 `{engine,source,confirm:true}`，返回
  `{deleted:true,trash,expiresAt}`。
  即使指定 source，同 engine＋ID 的多物理来源记录仍拒绝删除；详情将其标为不可删除。
- `POST /api/sessions/trash/{token}/restore` 在过期前撤销删除，返回
  `{restored:true,id,engine}`。

现有 `/api/sessions`、原生 transcript 的字节游标分页、handoff、fork 和
export API 保留。CLI 的 `session show` 返回详情；原字节分页改用
`session transcript`。CLI 命令示例见内置 `argo-cli` 技能的
`references/sessions.md`。

## 定向验收

```sh
go test ./internal/sessions -run '^Test(Vault|CodexMetaIDBounds)' -count=1
go test ./internal/server -run '^Test(Vault|SessionVault)' -count=1
go test ./cmd/loomd -run '^TestArgoCLI(SessionVault|SettingsAndResources)$' -count=1
node --test web/dev/test/session-vault.test.mjs web/dev/test/sessions.test.mjs web/dev/test/images.test.mjs
source /tmp/mac_perf-wk/wk-env.sh
node web/dev/e2e-session-vault.mjs --shots /tmp/argo-verify-1110/session-vault
python3 scripts/test-session-vault-mutations.py
```

E2E 使用私有 HOME/XDG、随机端口和私有 daemon。Claude/Codex fixtures 包含
51 MiB 单条工具记录、空会话、手动会话、wrapper 及跨工作区恢复。Chromium 和
WebKit 执行同一场景。测试结束仅清理带本次私有 XDG 标记的进程。
