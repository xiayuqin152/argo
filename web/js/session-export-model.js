// 导出会话 (FT17-02): one native conversation as a Markdown file for a
// colleague. Pure: built from GET /api/sessions/{id}/export (or
// /api/agents/{run}/export), whose text loomd already masked, and the
// FT17-01 summary. User messages are quoted, Agent messages keep their
// native Markdown, each run of tool calls is a list with one line per call.
import { fullText } from './time-text.js';
import { codeSpan, clipChars } from './worksummary-model.js';
import { autoLabel } from './agentrail-model.js';

export const RANGES = [
  { id: 'all', label: '全部' },
  { id: 'last', label: '最近 N 轮' },
  { id: 'since', label: '从某条起' },
];
export const DEFAULT_LAST = 5;

// stamp is the full "2026-11-06 09:30" a saved file keeps; '' for no time.
export const stamp = (at) => fullText(at, { seconds: false });

const oneLine = (s) => String(s || '').replace(/\s+/g, ' ').trim();
const prompted = (turns) => (turns || []).filter((t) => t.prompt || t.by === 'argo');

// turnChoices are the 「从某条起」 options: every prompt, numbered as in the
// export, by its record offset.
export function turnChoices(view) {
  return prompted(view?.turns).map((t, i) => ({ offset: t.offset, label: `第 ${i + 1} 轮 · ${t.by === 'argo' ? autoLabel(t) : clipChars(oneLine(t.prompt), 40)}` }));
}

// pickTurns applies the range: all; the last n prompts (with what followed);
// or from the prompt at offset on. A conversation's records before its first
// prompt go with 全部 only. first is the 1-based number of the first prompt
// kept, total the prompts in the export.
export function pickTurns(view, range = { id: 'all' }) {
  const turns = view?.turns || [];
  const total = prompted(turns).length;
  const lead = turns.filter((t) => !t.prompt && t.by !== 'argo');
  const asked = prompted(turns);
  if (range.id === 'last') {
    const n = Math.max(1, Math.floor(Number(range.n) || DEFAULT_LAST));
    const kept = asked.slice(-n);
    return { turns: kept, first: total - kept.length + 1, total };
  }
  if (range.id === 'since') {
    const at = asked.findIndex((t) => t.offset === Number(range.offset));
    if (at < 0) return { turns: [], first: 0, total };
    return { turns: asked.slice(at), first: at + 1, total };
  }
  return { turns: [...lead, ...asked], first: total ? 1 : 0, total };
}

function toolLine(it) {
  const result = it.failed ? '失败' : it.ended ? '成功' : '';
  return `- ${oneLine(it.text)}${it.command ? ' ' + codeSpan(oneLine(it.command)) : ''}${result ? ` — ${result}` : ''}`;
}

const quote = (text) => String(text || '').split('\n').map((l) => ('> ' + l).trimEnd()).join('\n');

// summaryBody puts the FT17-01 summary under the export's own title: its
// title line goes, its sections move one level down.
function summaryBody(summary) {
  const lines = String(summary || '').trim().split('\n');
  if (/^# /.test(lines[0] || '')) lines.shift();
  return lines.map((l) => (/^#{1,5} /.test(l) ? '#' + l : l)).join('\n').trim();
}

const ENGINE = { claude: 'Claude', codex: 'Codex' };

// exportMarkdown is the file. now dates it; summary is the masked FT17-01
// Markdown or ''.
export function exportMarkdown({ title, view, range, summary = '', now = new Date() }) {
  const { turns, first, total } = pickTurns(view, range);
  const out = [`# ${oneLine(title) || '会话'}`, ''];
  const scope = !total ? '没有用户消息' : turns.length && first ? `第 ${first}–${first + prompted(turns).length - 1} 轮，共 ${total} 轮` : `共 ${total} 轮`;
  const meta = [`导出于 ${stamp(now)}`, ENGINE[view?.engine] || view?.engine || '', scope].filter(Boolean);
  out.push('> ' + meta.join(' · '));
  if (view?.earlier) out.push(`> 会话太长，更早的 ${view.earlier} 轮没有包含在这份导出里`);
  if (view?.skipped) out.push(`> 有 ${view.skipped} 条记录超过 8 MiB，没有读取`);
  const sum = summaryBody(summary);
  if (sum) out.push('', '## 工作摘要', '', sum);
  let n = first - 1;
  let unknown = false;
  for (const t of turns) {
    const own = t.prompt || t.by === 'argo';
    if (own) n++;
    out.push('', '---', '', own ? `## 第 ${n} 轮${t.at ? ` · ${stamp(t.at)}` : ''}` : '## 第一条消息之前');
    if (t.by === 'argo') out.push('', `**${autoLabel(t)}**：${oneLine(t.prompt)}`);
    else if (t.prompt) out.push('', '**你**：', '', quote(t.prompt));
    let tools = false;
    for (const it of t.items || []) {
      if (it.tool) {
        if (!tools) out.push('');
        out.push(toolLine(it));
        tools = true;
        if (!it.ended) unknown = true;
        continue;
      }
      tools = false;
      const who = it.role === 'assistant' ? 'Agent' : it.role === 'user' ? '你' : oneLine(it.role);
      out.push('', `**${who}**：`, '', it.role === 'user' ? quote(it.text) : String(it.text || '').trim());
    }
  }
  if (unknown) out.push('', '---', '', '（没写成败的工具调用：还在运行，或这个 CLI 不记录结果）');
  return out.join('\n') + '\n';
}

// exportFilename is 「<标题> 会话 2026-11-06.md」.
export function exportFilename(title, now = new Date()) {
  const name = clipChars(oneLine(String(title || '').replace(/[/\\:*?"<>|]+/g, ' ')), 60).replace(/…$/, '');
  return `${name ? name + ' ' : ''}会话 ${stamp(now).slice(0, 10)}.md`;
}
