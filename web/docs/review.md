# 审阅与评论：网页侧入口（docs/api.md v1.9、v1.11、v1.12）

审阅视图、评论、MR 都在 loom-bridge 扩展里；网页只负责入口和「问 Agent」的目标选择与写入。
本文件列出网页用到、但 api.md 没写死的格式，集成时与 Argo（f-review-core）和扩展对齐。
格式在代码里只定义在 `web/js/review-format.js` 一处；mock 实现在 `web/dev/mock-review.mjs`。

## 页面 → Argo（窗口事件连接的 `bridge` 订阅，`/api/events`；消息放在 `data` 里）

### `review`：打开审阅视图（新消息类型）

```json
{"type":"review","context":"root:/…/svc-api/main","repo":"/…/svc-api/main","mode":"worktree"}
```

| 字段 | 说明 |
|-|-|
| `context` | 上下文 key（`root:<path>` / `task:<name>`），Argo 按它转发给该上下文的 VS Code 窗口，与 `open`/`diff` 相同 |
| `repo?` | 仓库根目录的绝对路径（工作区根目录之一）。**省略**＝整个上下文：任务上下文按仓库分组看全任务（v1.12）；MR 模式下由 Argo 按 git remote 匹配 |
| `mode` | `worktree`（未提交改动）、`branch`（当前分支相对基准）、`refs`（任意两个引用）、`agent`（某个 Agent 的改动）、`mr` |
| `base?` | `branch`、`refs` 才带；`branch` 省略时用默认基准（origin/HEAD 指向的分支） |
| `head?` | 只有 `refs` 带（必填）；`branch` 的 head 永远是当前检出 |
| `run?` | `agent` 必填 |
| `mr?` | `mr` 必填：规范化后的 `https://code.example.com/<仓库>/merge_requests/<n>`（或 code-alt.example.com），或 `<仓库>!<n>` |

- 引用校验同 v1.1：`^[A-Za-z0-9._/@^~-]{1,100}$`、不以 `-` 开头，另外拒绝 `..`。Argo 仍须自己再校验。
- MR 链接：由 ext 模块注册的解析器校验（只接受两个 Codebase 域名；拒绝带账号/端口的 URL、编号 ≤ 0；`/-/merge_requests/`、尾部 `/diffs`、query、hash 都规范化掉）。没有注册解析器时 `mode:"mr"` 被拒绝。
- 发送前页面先切到该上下文、展开右侧；窗口不在线时排队，收到 `windows` 后重发（复用 vsbridge 的 open/diff 排队与 `error` 重试逻辑）。
- Argo 不认识的字段组合按 `{type:"error", error}` 回应（同 v1.5）。

### `pickedAgent`：回复 `pickAgent`

```json
{"type":"pickedAgent","requestId":"rq-1","target":{"terminal":"<终端 id>"}}
```

`target` 恰好是下面之一，或 `null`（用户取消，或被新的 `pickAgent` 替换）：

- `{terminal}`：当前上下文最近聚焦的 Agent 终端（页面在选择时解析成终端 id）
- `{run}`：用户指定的 Agent
- `{newTask: {cli}}`：新开只读解答，`cli` 是 `/api/agents/profiles` 的 `name`；由 Argo `argo task start` 起只读任务，页面不参与写入
- `{skip: true}`：只用于 `purpose:"handoff"`，用户跳过这个仓库的评论

### `sendNoteResult`：回复带 `id` 的 `sendNote`

```json
{"type":"sendNoteResult","id":"n-1","result":{"terminal":"<终端 id>"}}
{"type":"sendNoteResult","id":"n-2","error":"目标终端不在当前工作区"}
```

没有 `id` 的 `sendNote` 不回复。

## Argo → 页面（同一条 bridge socket）

- `{type:"pickAgent", requestId, context?, purpose?, repo?, target?}`：弹出「问 Agent」目标选择对话框。
  `target` 是讨论串上次的目标（RV-04，`{run?, terminal?, cli?, name?}`）：对话框预选它并说明；`purpose:"followup"`（用户在发过的讨论串里追问）时，
  它还在（run 的终端活着，或同一个终端活着，或只读解答的 CLI）就不弹框直接回 `pickedAgent`。回答的 `target` 带 `name`（用户看到的名字）。`requestId` 1~128 字符，否则忽略；
  `context` 缺省或不存在时用页面当前上下文。同时只开一个对话框，新请求到来时旧的回 `target:null`。
  `repo` 是评论所在仓库的 git 根目录（WF-07）：cwd 在它之下、终端还活着的 Agent 排在下拉最前，默认选中其中最近活跃的
  （运行中/等待中优先，其次按状态最近变化的时间），对话框写明「已按评论所在仓库 … 预选」。Agent 归属 cwd 外最近的一层仓库（RP-N）：
  cwd 落在 `repo` 里某个嵌套的工作区 git 根目录下的 Agent 不算 `repo` 的；Argo 另带 `repoAliases`（`repo` 通过软链接的工作区根目录得到的其它名字），
  按字面前缀比较，通配符字符不特殊。「交给 Agent」（purpose:"handoff"）用同一规则；该仓库没有 Agent 时默认「新开一个只读解答」
  （`purpose:"fix"` 不能新开，保持原默认），不会默认给别的仓库的 Agent。用户都可以改选。
- `{type:"sendNote", id?, context?, target, text}`：把 `text` 写入目标终端。
  - `target` 同上：`{terminal}` 必须是当前工作区的终端；`{run}` 解析成该 Agent 的终端；`{newTask}` 返回错误（Argo 自己处理）。
  - 写入规则（v1.10）：Agent 终端一律 bracketed paste（`ESC[200~ … ESC[201~`），普通 shell 只在开了 2004 时包裹；不回车；写完焦点切到该终端。
  - 页面先清洗 `text`：CRLF/CR → LF，删除除 `\n`、`\t` 外的所有 C0/C1 控制字符（防止 `ESC[201~` 提前结束粘贴、`^C` 之类被当成按键），上限 64 KiB。
  - 文本内容（`File:`/`Lines:`/`Code:`/`Question:`、回复方式说明）由扩展或 Argo 拼好，页面不改写。
- `pickAgent` 的 `purpose:"handoff"`（RV-02，「把未解决评论交给 Agent」的一个仓库）：对话框「交给 Agent · <仓库>」只列 `repo` 里的存活 Agent，默认选最近活跃的；
  `repo` 里没有 Agent 时列出其它 Agent 但不预选，用户必须明确指定，或点「跳过这个仓库」回 `{skip:true}`。没有新开只读解答。

## 界面

- 右键菜单（有 git 根目录的上下文）：「审阅未提交改动」「对比分支…」。键盘：行上 Shift+F10 / ContextMenu 键。
  「打开 MR…」只认内部域名，属于字节内部适配（docs/api.md v1.16），入口与链接校验在 `web/js/ext`（见 ext.md），它通过 `setMrParser` 打开 `mode:"mr"`。
- VS Code 审阅视图（v1.28）只列四个对象：未提交改动 / 本分支 / Agent 改动 / MR；不再在扩展里提供「任意两个引用」和手选 base/head 的主入口（网页「对比分支…」和 `/api/review` 仍支持 `refs`）。视图首行显示对象、比较两端和文件数，文件 tab 标题同样重复。MR 自动匹配本地仓库与 base/head；缺本地提交只显示「拉取并打开」，没有本地检出时可「选择本地仓库…」。
- 「对比分支…」对话框：当前分支相对基准 / 任意两个引用；任务上下文可选单个仓库或全部；记住上次的方式和引用（`localStorage loom.review.last`）。
- Agent 抽屉「跟随」旁的「审阅改动」：`mode:"agent"`，`repo` 取该 Agent 终端启动目录所属的根目录。
- 「问 Agent」对话框：三个选项（最近聚焦 / 指定 / 新开只读解答 + CLI），不可用的置灰；默认 CLI 记在 `localStorage loom.review.cli`。带 `repo` 时按上面的仓库规则预选。
- 命令（`window.loom.command` 可调，命令面板「审阅」分类）：`reviewChanges`、`compareBranches`、`reviewAgent`（`openMr` 在 ext 模块里，开关开着时才有）。
- 图片 diff（png/jpg/jpeg/gif/webp/svg）：审阅视图的图片文件（含新增、修改、删除）和网页「对比 HEAD」打开同一个对比标签，不是原生二进制 diff。标签里是并排（同步滚动与缩放）、叠加滑块、差异高亮三种方式；差异高亮第一次切过去时才按有界预览分辨率分块计算像素，大图用缩放和适合窗口，不阻塞页面。两侧图片由扩展经 VS Code 的 `git:`/`file:` 资源读出后以 base64 送进 webview；其它二进制仍是原来的原生 diff。
- 检查点恢复确认页的单文件 diff 同样识别图片：检查点一侧由 `GET /api/checkpoints/{id}/image?...&side=before` 读取，工作区一侧复用 `/api/image`，三种对比直接在文件行下方展开（不弹模态框）；二进制非图片仍显示「二进制文件，不显示差异」。

## 集成时要对齐的点

1. `review.repo` 省略的语义（整个上下文）与扩展是否支持「任务按仓库分组」。
2. `sendNote` 回复类型名 `sendNoteResult`、`pickedAgent` 取消时 `target:null`。
3. `pickAgent.context` 由 Argo 按窗口反查后带上（同 v1.5 的 `send`）。


## 对抗审阅

在作者的会话操作菜单选择「对抗审阅…」，确认可编辑的决策简报后，
只读审阅方在右侧真实终端复核，作者在左侧直接修改。标签顶部可查看轮次、token、
争议与汇总，支持暂停/继续、结束、逐条裁决。停止参数默认最多 3 轮、连续 1 轮
无新阻塞即停、建议不往返、不设 token 预算；设置 → 自动化可保存全局默认。
托管 run 和 Argo 内手动启动的 Claude/Codex 会话均可发起，Argo 外会话不支持。
