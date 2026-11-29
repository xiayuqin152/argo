// FT29-03: the Agent pane head's 「最近一次测试 / 构建」 mark, from the
// card's lastCheck (internal/server lastCheckView: providers.CheckLabel over
// the native transcript). Pure so node --test covers it without a DOM.
import { relText } from './time-text.js';
import { matchText, matchKey, MATCH_PREFIX } from './agentrail-model.js';

// { text, tone, title } for the chip, or null when the agent ran no check:
// no chip at all, never 「未测试」.
export function checkChip(c, now = Date.now()) {
  if (!c?.label) return null;
  const edits = c.editsAfter > 0 ? c.editsAfter : 0;
  const tone = !c.ok ? 'bad' : edits ? 'warn' : 'ok';
  const text = `${c.ok ? '✓' : '✗'} ${c.label} · ${edits ? `之后又改了 ${edits} 个文件` : relText(c.at, now)}`;
  const title = [
    c.command,
    `${c.ok ? '成功' : '失败'}${c.exitCode != null ? `（退出码 ${c.exitCode}）` : ''} · ${relText(c.at, now)}`,
    edits ? `之后改过：${(c.edited || []).map((p) => p.split('/').pop()).join('、')}${edits > (c.edited || []).length ? ` 等 ${edits} 个文件` : ''}` : '',
    '点击跳到终端里的这条命令',
  ].filter(Boolean).join('\n');
  return { text, tone, title };
}

// The TUI's own line for a shell call, measured on the real CLIs
// (web/dev/test/fixtures/tui-check-lines.json): Claude Code `● Bash(<cmd>)`
// (`⏺` in older builds), Codex `• Ran <cmd>` or `• Failed (exit N) <cmd>`.
const CALL_LINE = /^ ?(?:[●⏺] Bash\((.*?)\)?$|• (?:Ran|Failed \(exit \d+\)) (.*))$/u;

// The row of the latest call line showing `command` in the normal buffer's
// logical lines (agentrail-model logicalLines), or null. The rail's key rule
// applies: the first line of the command, normalized; a short key must equal
// the shown text, a full-length key starts it (a long command is cut).
export function locateCommandRow(lines, command, { prefixLen = MATCH_PREFIX } = {}) {
  const key = matchKey(command, prefixLen);
  if (!key) return null;
  for (let i = (lines || []).length - 1; i >= 0; i--) {
    const m = CALL_LINE.exec(String(lines[i]?.text ?? '').trimEnd());
    if (!m) continue;
    const shown = matchText(m[1] ?? m[2]);
    if (shown === key || [...key].length >= prefixLen && shown.startsWith(key)) return lines[i].row;
  }
  return null;
}
