# 团队模式的模型档位

团队/LD 模式下，Lead 自动拆分待办、按难度选择模型、等待并收割结果。用户无需指定 worker 数量或反复要求派发。普通 Agent 保持原行为；自定义 `lead.md` 仍完整替换内置提示，可加入 `{{model_tiers}}` 获取当前表。

「设置 → Agent → 模型档位」按 CLI profile 和模型展示可编辑的档位 ID、能力（1 强、2 工程、3 快速、0 未知）、账户额度、速度、擅长、短板和适用任务。展开即可修改，也可添加/删除；恢复默认会将 `model-tiers.json` 改名备份，15 秒内可撤销。默认预览只读。新任务使用当前配置；运行中的 Lead 保留启动时的表，页面可显式发送更新说明。

独立配置文件 `~/.config/loom/model-tiers.json`（statefile v1）示例：

```json
{"version":1,"tiers":[{"id":"engineering","cli":"Codex","model":"gpt-6.1-sol","rank":2,"quota":"unknown","speed":"medium","strengths":"编码与工程执行","weaknesses":"复杂决策需提高推理投入或升档","suitable":"有边界的实现和冷读评审"}]}
```

`roles.json` 的格式和职责/权限语义保持不变。额度为 `limited/unlimited/unknown`，速度为 `fast/medium/slow/unknown`。账户额度默认未知，由用户设置。只对 `limited` 考虑额度，其余按能力和速度调度；`unknown` 保留未知标注，不臆设额度门槛。Argo 不为推导表调用模型或做付费探测。

## 默认值与来源（2026-11-12）

默认使用已安装、未隐藏的 Claude/Codex 引擎 profile：从 `args` 的明确模型参数和 `models` 的完整名称识别家族；通配符仅用于用量归属，不作为可派发模型。原生 `claude`/`codex` 无模型声明时提供公开模型候选。无法识别的 wrapper 显示 CLI 默认、能力/速度未知。profile 名和 wrapper 名不参与能力判断。候选的账户可用性由 CLI 执行时确认，失败沿用任务协议。

| 能力档 | 初始模型/家族 | 速度建议 | 适用 |
|---|---|---|---|
| 1 强 | Claude Opus、GPT-6 Astra、Gemini 4 Carbon | 慢 | 模糊子目标、架构、困难修复、复杂评审 |
| 2 工程 | GPT-6.1 Sol、Claude Sonnet | 中 | 有边界的编码、分析、集成 |
| 2 工程 | GPT-6.1 Terra | 快 | 明确规格、视觉理解、工具操作 |
| 2 工程 | Kimi、Gemini Pro/Argon | Kimi 慢，其余中 | 长上下文调研、有规格的执行 |
| 3 快速 | DeepSeek、Claude Haiku、Gemini Flash、GPT-6 Luna | 快 | 检索、日志、机械改动、批量探测 |
| 0 未知 | 无法解析的模型 | 未知 | 确认模型或用小任务评估 |

同组由 Lead 综合任务、版本、推理投入与速度选择。公开证据：

- [Artificial Analysis](https://artificialanalysis.ai/leaderboards/models)：同日 Intelligence Index / 每任务时间（分钟）为 Gemini 4 Carbon high **60 / 26.1**、Opus 5.5 max **59 / 25.0**、GPT-6 Astra max **57 / 23.0**、GPT-6.1 Sol max **55 / 20.4**、Sonnet 5.5 max **55 / 32.7**、Terra max **51 / 13.5**、Gemini 4 Argon high **50 / 29.6**、Kimi K3.1 Pro **46 / 37.3**、Haiku 5.5 max **36 / 14.8**、DeepSeek V4.1 Flash 1017 max **33 / 16.3**。Luna low **0.6**、Terra low **1.1** 分钟偏快速。这是含思考的任务时间，与输出 token/s 是不同口径；不同 effort 不作为严格同条件名次。
- [OpenAI Models](https://developers.openai.com/codex/models/)（跳转至官方 ChatGPT Learn）：Astra 面向最难任务，Sol 接近 Astra 且成本较低，Terra 偏快速高效，Luna 适合聚焦、可重复任务；支持 `codex --model`、`codex exec -m`。提高 effort 会增加耗时与 token。
- [Anthropic models overview](https://platform.claude.com/docs/en/about-claude/models/overview)：Opus 5.5 面向长程 agentic coding，Sonnet 5.5 结合速度与能力，Haiku 5.5 面向高量、低延迟任务；比较延迟分别为 moderate、fast、fastest。该页也列出面向更高需求的 Fable 5.2；未声明该模型的 profile 不据此自动增加一个家族。
- [Google 模型目录](https://ai.google.dev/gemini-api/docs/models)、[DeepSeek 文档](https://api-docs.deepseek.com/)、[Kimi quickstart](https://platform.moonshot.ai/docs/guide/kimi-k2-quickstart)核对家族和版本。Kimi 将 K3.1 Pro Highspeed 描述为同能力、约 2–3 倍速度的变体，可按实际端点体验改为快。
- [SWE-bench](https://www.swebench.com/)区分 Verified、Bash Only 和 agent 环境；本次未采用页面未直接返回的动态分数。[LMArena](https://lmarena.ai/leaderboard)返回 JS/cookie 挑战，本次没有引用其分数。

这些来源用于初始分工建议。旧版本、托管端点和 effort 的实测可更新表；默认不从价格推断账户额度，也不假设公共 API 不限量。

## 派发与决策

```sh
argo task start --role coder --tier 'Codex/gpt-6.1-sol' -w /repo --worktree feat/part -f /tmp/part.md
argo task start --role reviewer --cli Codex --model gpt-6-astra -w /repo -f /tmp/review.md
argo task wait <id…> --any --timeout 540 --json
```

`--tier <ID>` 选 profile/model，`--role` 提供职责与 autonomy，两者可组合。`--cli` 与 `--tier` 同用必须指向同一 profile，`--model` 与 `--tier` 互斥。显式模型覆盖 profile 原生模型参数，Claude 传 `--model`，Codex 传 `-m`。send/answer/自动续跑保留模型，即使表被改过；`--again` 未换 role/CLI/tier/model 时沿用。选择记录在 task-meta v2，旧版只读保留。

L0 对齐方向、原则、规则、授权并最终验收；子 leader 接子目标拆分调度；worker 执行，reviewer 冷读，scout 检索，最多 L3。职责不绑定模型；卡住/不达标先上报，上级查明现场后升档，已拆清的部分降档。派发首行给角色/层级/上级，正文自包含目标、范围与可改文件、约束、授权、完成证据、上报条件与汇报格式。下级报告结果、证据、阻塞与未验证项。

上级先用证据决策、查信息或派 scout；可逆选择带标注假设推进。只有方向/规则冲突或未覆盖且影响方向、越权、不可逆且代价高三类继续上报，带已排除选项和推荐理由。L0 自定实现细节，用户沟通聚焦结果、关键决策与需要决定的方向/授权。调度留在可展开团队面板。

有可派待办时持续使用适配难度的不限量档位，受 `--after`、机器容量与单写者约束；共仓并行写必须独立 `--worktree`。继续使用 ledger、wait --any、events/ack/answer；wait 退出码、收件/验收含义保持原协议。外部动作只在明确预授权内执行，范围外上报；线上变更、发布和配置修改不外派。
