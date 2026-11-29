// 复制摘要 (FT17-01): one Agent's work as Markdown for an MR description or
// a progress reply. Pure: built only from the run's detail (GET
// /api/agents/{run}, its commits included); nothing is sent anywhere and no
// model is asked.
import { shortSHA, actionTag, ownerNote } from './changes-model.js';

export const GOAL_CHARS = 200;
export const MAX_FILES = 20;

// clipChars keeps the first n code points, so a multi-byte character or an
// emoji is never cut in half.
export function clipChars(text, n) {
  const chars = Array.from(String(text || '').trim());
  return chars.length > n ? chars.slice(0, n).join('').trimEnd() + '…' : chars.join('');
}

// codeSpan quotes text as inline code whatever backticks it contains.
export function codeSpan(text) {
  const s = String(text);
  const run = Math.max(0, ...(s.match(/`+/g) || []).map((x) => x.length));
  const fence = '`'.repeat(run + 1);
  const pad = s.startsWith('`') || s.endsWith('`') ? ' ' : '';
  return fence + pad + s + pad + fence;
}

// The same build/test/lint command names loom-bridge's diagnostics collect
// (vscode-ext/loom-bridge/diagnostic-parser.js checkCommand). Steps loomd
// recognised are already described as 跑测试 / 编译 / 检查代码; the rest keep
// their command after "$ ".
const CHECK_COMMAND = /(?:^|[\s/;&|])(go\s+(?:build|test|vet|run)|g(?:cc|\+\+)|clang(?:\+\+)?|cc|c\+\+|golangci-lint|pytest|python[\d.]*\s+-m\s+pytest|eslint|make|ninja|cmake\s+--build|ctest|(?:npm|pnpm|yarn|bun)\s+(?:run\s+)?(?:build|test|lint|check))\b/;
export function checkStep(text) {
  const t = String(text || '');
  if (/^(?:跑测试|编译|检查代码)(?:\s|$)/.test(t)) return true;
  return t.startsWith('$ ') && CHECK_COMMAND.test(t.slice(2));
}

// verifySteps are the run's check steps in the order they first ran, equal
// ones counted, with the result of the latest one: 'pass', 'fail', or ''
// when its call is still running or the CLI reports none (FT7-03 step
// ended/failed). Process blocks hold every step; the recent-steps list
// (newest first, 8 groups, no results) is the fallback.
export function verifySteps(detail) {
  const steps = [];
  const blocks = (detail?.process || []).filter((p) => p.type === 'steps');
  if (blocks.length) for (const b of blocks) for (const s of b.steps || []) steps.push(s);
  else for (const s of [...(detail?.steps || [])].reverse()) for (let i = 0; i < (s.count || 1); i++) steps.push({ Text: s.text });
  const out = new Map();
  for (const s of steps) {
    if (!checkStep(s.Text)) continue;
    const key = String(s.Text).trim();
    const v = out.get(key) || { text: key, count: 0, failures: 0, result: '' };
    v.count++;
    if (s.ended && s.failed) v.failures++;
    v.result = s.ended ? (s.failed ? 'fail' : 'pass') : '';
    out.set(key, v);
  }
  return [...out.values()];
}

function checkLine(c) {
  const times = c.count > 1 ? ` ×${c.count}` : '';
  if (c.result === 'fail') return `- ${c.text}${times}：失败`;
  if (c.result === 'pass') return `- ${c.text}${times}：通过${c.failures ? `（之前失败 ${c.failures} 次）` : ''}`;
  return `- ${c.text}${times}：结果未记录`;
}

const oneLine = (s) => String(s || '').replace(/\s+/g, ' ').trim();

// summaryMarkdown: title, goal (first user message), plan, changed files,
// commits (detail.commits, FT87-01) and checks. Sections without data are
// left out.
export function summaryMarkdown({ title, detail, plan } = {}) {
  const out = [`# ${oneLine(title) || 'Agent 工作摘要'}`];
  const section = (head, lines) => { if (lines.length) out.push('', `## ${head}`, '', ...lines); };
  // Argo's own 「继续」 (by:"argo", FT50-01) is not what the user asked for.
  const goal = clipChars((detail?.userTurns || []).find((t) => t.by !== 'argo')?.text, GOAL_CHARS);
  section('目标', goal ? goal.split('\n').map((l) => ('> ' + l).trimEnd()) : []);
  const items = plan?.items || [];
  const done = items.filter((i) => i.status === 'done').length;
  section(items.length ? `计划（${done}/${items.length}）` : '计划',
    items.map((i) => `- ${i.status === 'done' ? '✓' : '✗'} ${oneLine(i.text)}${i.status === 'in_progress' ? '（进行中）' : ''}`));
  const changes = detail?.changes || [];
  const files = changes.slice(0, MAX_FILES).map((c) => `- ${codeSpan(c.rel || c.path)} +${c.added || 0} −${c.removed || 0}${c.kind === 'delete' ? '（删除）' : ''}`);
  if (changes.length > MAX_FILES) files.push(`- 另 ${changes.length - MAX_FILES} 个文件`);
  section(changes.length ? `改动文件（${changes.length}）` : '改动文件', files);
  const commits = detail?.commits;
  // FT175-01: a workspace-root lead's commits come per repository.
  const groups = commits?.groups?.length ? commits.groups : commits ? [commits] : [];
  const lines = [];
  for (const g of groups) {
    const where = commits.groups?.length ? `${oneLine(g.name || g.repo)}：` : '';
    for (const c of g.items || []) {
      const notes = [actionTag(c), ownerNote(c)].filter(Boolean);
      lines.push(`- ${where}${codeSpan(shortSHA(c.sha))} ${oneLine(c.subject)}${notes.length ? `（${notes.join('，')}）` : ''}`);
    }
    if (g.earlier) lines.push(`- ${where}更早的提交未计入：只读了最近 200 条 reflog`);
    if (g.error) lines.push(`- ${where}提交记录读取失败：${oneLine(g.error)}`);
  }
  section('提交', lines);
  const checks = verifySteps(detail);
  const unknown = checks.some((c) => !c.result);
  section('验证', checks.length ? [...checks.map(checkLine), ...(unknown ? ['', '（结果未记录：命令还在运行，或这个 CLI 不报告命令结果）'] : [])] : []);
  return out.join('\n') + '\n';
}
