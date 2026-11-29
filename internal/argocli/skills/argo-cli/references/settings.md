# Argo settings, LD and workers


Read the current values, modify the requested fields and inspect the returned
saved values. Settings use the same validation and storage as Argo's UI.
The LD and concurrency updates use revision checks and report concurrent edits.

```sh
argo-cli settings list
argo-cli ld get
argo-cli ld set --file /absolute/lead.md
argo-cli ld reset
argo-cli worker list
argo-cli worker add --command codex --name Codex --engine codex --args '["--model","MODEL"]'
argo-cli worker set --command codex --name "My Codex"
argo-cli worker set --command codex --args '[]'
argo-cli worker hide --command some-cli
argo-cli worker show --command some-cli
argo-cli worker fallback --command claude --fallback-models '["sonnet","haiku"]'
argo-cli settings get roles
argo-cli settings set roles --data @roles.json
argo-cli settings get limits
argo-cli settings set limits --data '{"limit":8,"limits":{"codex":4,"claude":4}}'
argo-cli settings set continue --data '{"plan":true,"planLimit":3,"errors":true}'
argo-cli settings set browser --data '{"agentTools":true}'
argo-cli settings set automation --data '{"reviewHandoff":true}'
```

`worker set` changes only supplied `name`, `engine` and `args` fields of an
existing configured or detected command. Omitted fields, Hidden, NativeHome and
Alias stay intact. An explicit `--args '[]'` clears launch arguments.
`worker add` requires `--command`, `--name` and `--engine`; invalid input returns
HTTP 400. `settings set limits` preserves omitted top-level
fields; `limits` is the complete per-CLI table, so include all entries to retain.
`ld set` accepts raw text with `--text` or `--file`; it reads the current revision
unless `--revision` is supplied. Existing Leaders retain their startup prompt;
new Leaders receive the saved prompt. `settings reset ld|roles` restores built-in
defaults and returns the backup location. Other settings include `capacity`,
`phone`, `ui`, `network`, `device-tools` and `worktree`; inspect `settings --help`
for their schema. Device and Mac OS permissions retain their own authorization.


`settings get worktree --repo /absolute/repository` reads initialization settings.
Use `settings set worktree --repo /absolute/repository --data JSON` to update them.
The repository path is required for both commands.

`errors` 默认关闭，适用于本主机的托管 Agent 和在 Argo 终端里手动启动的 Claude / Codex。
未托管会话只在原生记录确认上游错误时退避续跑，连续最多 3 次；429 初次等 60 秒，网关/断流初次等 30 秒，后续翻倍（最多 5 分钟），同主机错开发送。
卡片可取消或立即继续；草稿、对话框、新回合或原生会话更换会停止该条续跑并保留原因。等待本身不阻止主机休眠。

```sh
# 仅管理调用者自己的终端；从 terminal list 读取 terminal id 和 continue.id
argo-cli api GET /api/terminals/<terminal>/continue
argo-cli api POST /api/terminals/<terminal>/wakes/<continue.id>/continue
argo-cli api DELETE /api/terminals/<terminal>/wakes/<continue.id>
```

## CLI settings env (`$PATH` is not expanded)

Claude Code copies `env` strings of a settings file as they are, and Codex does the same with
`shell_environment_policy.set` in `config.toml`: `"PATH": "/a:$PATH"` makes the PATH literally
that, and `go`, `gofmt` and other tools vanish from the CLI's shell commands.

```sh
argo-cli api GET /api/doctor/cli-env                       # files (tool: claude|codex), key names, tools the PATH loses (no values)
argo-cli api POST /api/doctor/cli-env/preview --data '{"file":"/abs/home/.claude/settings.json"}'
argo-cli api POST /api/doctor/cli-env/fix --data '{"file":"/abs/home/.claude/settings.json","revision":"REVISION"}'
```

`fix` rewrites the user's own settings.json or `~/.codex/config.toml` (only the PATH string
— `env.PATH`, or `shell_environment_policy.set.PATH` — old file kept as `.bak`), so it
is write-global: it returns a pending approval and writes nothing until the user confirms.
Use the `revision` of the preview; a changed file answers 409. Project files are never fixed.
