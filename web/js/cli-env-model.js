// 设置 › Agent › 「CLI 设置里的环境变量」: the wording of GET /api/doctor/cli-env
// (internal/clienv). The report holds file paths, key names and tool names
// only; no value of any env key reaches the page except the PATH the user is
// asked to confirm in the preview.
export const SCOPE_TEXT = { user: '用户设置', project: '项目设置' };

// What each CLI does with the keys: a `$VAR` or `~` is never expanded. `runs`
// is what runs with the PATH, `pathKey` the key the fix rewrites. A report from
// a host older than Codex support has no `tool`: those files are Claude Code's.
export const CLI_TEXT = {
  claude: { name: 'Claude Code', file: 'settings.json', pathKey: 'env.PATH', runs: 'Claude 的 Bash 里', effect: '按字面值设置进程环境' },
  codex: { name: 'Codex', file: 'config.toml', pathKey: 'shell_environment_policy.set.PATH', runs: 'Codex 的命令里', effect: '按字面值设置命令的环境变量' },
};
export const cliText = (item) => CLI_TEXT[item?.tool] || CLI_TEXT.claude;

export const hasFindings = (report) => !!report && ((report.files || []).length > 0 || (report.unread || []).length > 0);

// The CLIs the report's files and unreadable files belong to, once each.
export const reportCLIs = (report) => [...new Set([...(report?.files || []), ...(report?.unread || [])].map((x) => cliText(x).name))];

// The group's lead line.
export const introText = (report) => `这台主机上 ${reportCLIs(report).join('、')} 的设置文件里，环境变量的值写了 $变量 或 ~。它们不会展开，原样当作环境变量的值；PATH 这样写会让 CLI 的命令找不到登录 shell 里的工具。`;

// What the CLI does with the keys of one file.
export const keysText = (f) => `${(f.keys || []).join('、')} 写成了 $变量 或 ~，${cliText(f).name} 不会展开，${cliText(f).effect}`;

// What a replaced PATH loses against the login shell's, or '' when it loses
// nothing we looked for (or the login shell could not be read).
export function lossText(f) {
  const loss = f.pathLoss;
  if (!loss || !(loss.tools || []).length) return '';
  return `PATH 被整体替换：登录 shell 的 PATH 里 ${(loss.missing || []).join('、')} 不在其中，${loss.tools.join('、')} 在 ${cliText(f).runs}找不到`;
}

// What the preview dialog tells the user about the write.
export const fixNoteText = (plan) => `只改 ${cliText(plan).pathKey} 这一个字符串，其余内容和格式不动；写入前把现在的文件备份为 ${cliText(plan).file}.bak。PATH 被固定为现在登录 shell 里的值，之后改了 rc 里的 PATH 要再修复一次。`;

// The line under a file that has no 「修复预览」 button.
export function manualText(f) {
  if (f.fixable) return '';
  if (f.scope === 'project') return '项目里的设置不自动改（文件可能提交在仓库里，登录 shell 的路径因机器而异）；请手动改成绝对路径';
  return f.whyNot ? `不能自动修复：${f.whyNot}` : '这些键请手动改成绝对路径';
}

export const unreadText = (u) => `${u.path}：${u.reason}`;
export const omittedText = (report) => (report.omitted > 0 ? `另有 ${report.omitted} 个项目文件有同类问题，未逐个列出` : '');
