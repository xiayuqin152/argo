// Pure rules of 「引用」 (U158, B-05): a piece of an Agent's terminal output or
// of a web page goes into an Agent's composer as one reference chip and is
// sent as plain text with where it came from. No DOM access, so it runs
// under `node --test`.
import { whenText, clockText } from './time-text.js';
import { redactText } from './redact.js';

export const QUOTE_MAX = 64 << 10; // one quote; a message carries up to 5 references
export const QUOTE_FOLD = 12;      // lines the chip's preview shows before folding
export const MAX_INLINE_COMMENTS = 10; // Persona-style inline selection comments per message

// tidyQuote makes the text safe and plain: ANSI sequences and other control
// characters go (a TUI never leaves them in the buffer, a web selection
// might carry them), CRLF folds, the common indentation of a TUI block
// (Claude's 2-column gutter) and blank edge lines are removed.
export function tidyQuote(text) {
  const plain = String(text ?? '')
    .replace(/\x1b\[[0-?]*[ -/]*[@-~]/g, '')
    .replace(/\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)/g, '')
    .replace(/\r\n?/g, '\n')
    .replace(/[\u0000-\u0008\u000b-\u001f\u007f-\u009f]/g, '')
    .replace(/\u00a0/g, ' ');
  const lines = plain.split('\n').map((s) => s.replace(/[ \t]+$/u, ''));
  let start = 0, end = lines.length;
  while (start < end && !lines[start].trim()) start++;
  while (end > start && !lines[end - 1].trim()) end--;
  let cut = Infinity;
  for (let i = start; i < end; i++) {
    if (!lines[i].trim()) continue;
    const indent = lines[i].match(/^[ \t]*/)[0].length;
    if (indent < cut) cut = indent;
  }
  if (cut === Infinity) cut = 0;
  return lines.slice(start, end).map((s) => s.slice(Math.min(cut, s.match(/^[ \t]*/)[0].length))).join('\n');
}


// turnOf is the user turn whose prompt row is the last one at or above row:
// the turn that output belongs to. rows: Map(nativeId → buffer row) from
// locateTurns; turns: the rail's list, oldest first. → {n (1-based), at} | null
export function turnOf(turns, rows, row) {
  let best = null;
  (Array.isArray(turns) ? turns : []).forEach((t, i) => {
    const r = rows?.get?.(t?.nativeId);
    if (!Number.isInteger(r) || r > row) return;
    if (!best || r >= best.row) best = { n: i + 1, at: t.at || '', row: r };
  });
  return best ? { n: best.n, at: best.at } : null;
}

// quoteSource names where a terminal quote came from: the Agent, and the
// turn it answered (with that prompt's time) or, when the prompt is no longer
// on screen, when it was quoted.
export function quoteSource({ agent = 'Agent', turn = null, now = Date.now() } = {}) {
  agent = redactText(agent);
  if (turn?.n) {
    const t = whenText(turn.at, new Date(now));
    return { long: `${agent} · 第 ${turn.n} 轮${t ? `（${t}）` : ''}`, short: `第 ${turn.n} 轮` };
  }
  const t = clockText(now); // picked just now: the clock alone
  return { long: `${agent} · 选取于 ${t}`, short: t };
}

// The fence is longer than any backtick run in the text, so the quote cannot
// close it early.
const fenceFor = (text) => '`'.repeat(Math.max(3, ...[...String(text).matchAll(/`+/g)].map((m) => m[0].length + 1)));

// quoteBlock is what the Agent receives: one line saying where it came from,
// then the full text, fenced.
export function quoteBlock(intro, text) {
  const fence = fenceFor(text);
  return `${intro}\n${fence}text\n${text}\n${fence}`;
}

const lineCount = (text) => (text ? String(text).split('\n').length : 0);

// Preview limits are UTF-16 code-unit counts; never leave half an emoji at
// the clipping boundary. The payload itself is never clipped.
const previewPrefix = (text, limit) => {
  let end = Math.min(limit, text.length);
  if (end > 0 && end < text.length) {
    const last = text.charCodeAt(end - 1), next = text.charCodeAt(end);
    if (last >= 0xd800 && last <= 0xdbff && next >= 0xdc00 && next <= 0xdfff) end--;
  }
  return text.slice(0, end);
};

// The stored quote and the rendered attachment chip share these exact labels.
// Callers pass already-cleaned/redacted text; old restored drafts use the same
// defaults without changing their payload or metadata.
export function commentPreviewParts(excerpt, comment = '') {
  const excerptOneLine = String(excerpt ?? '').replace(/\s+/g, ' ').trim();
  const excerptSnippet = excerptOneLine.length > 80 ? previewPrefix(excerptOneLine, 79) + '…' : excerptOneLine;
  const noteOneLine = String(comment ?? '').replace(/\s+/g, ' ').trim();
  const noteSnippet = noteOneLine.length > 60 ? previewPrefix(noteOneLine, 59) + '…' : noteOneLine;
  return { excerptSnippet, noteSnippet, label: noteSnippet || excerptSnippet };
}

// quotePreview is the folded view: the first QUOTE_FOLD lines, then how much
// more goes out.
export function quotePreview(text, fold = QUOTE_FOLD) {
  const lines = String(text ?? '').split('\n');
  if (lines.length <= fold) return lines.join('\n');
  return lines.slice(0, fold).join('\n') + `\n…（共 ${lines.length} 行，折叠显示，发送全文）`;
}

// terminalQuote builds the quote of a terminal selection. → {quote} | {error}
export function terminalQuote(raw, { agent, turn = null, now = Date.now() } = {}) {
  let text = tidyQuote(raw);
  if (!text.trim()) return { error: '没有选中文字' };
  if (new TextEncoder().encode(text).length > QUOTE_MAX) return { error: '选中内容超过 64 KiB，请缩小选区' };
  text = redactText(text); // before the preview folds or the payload is fenced
  const src = quoteSource({ agent, turn, now });
  return { quote: {
    kind: 'terminal', label: `引用 ${src.short} · ${lineCount(text)} 行`, title: `${src.long}\n\n${quotePreview(text)}`,
    text: quoteBlock(`以下引用自 ${src.long} 的输出：`, text),
  } };
}

// A historic Chat message names its speaker without claiming it is the
// Agent's latest answer. Bound previews even for one long line.
export function messageQuote(raw, { speaker = 'Agent', selected = false } = {}) {
  let text = tidyQuote(raw);
  if (!text.trim()) return { error: '这条消息没有可引用的正文' };
  if (new TextEncoder().encode(text).length > QUOTE_MAX) return { error: '引用内容超过 64 KiB，请选中较短片段' };
  text = redactText(text);
  speaker = redactText(speaker);
  const source = speaker === '你' ? '你的聊天消息' : `${speaker} 的聊天消息`;
  const part = selected ? '选中片段' : '全文', preview = quotePreview(text);
  return { quote: {
    kind: 'message', label: `引用 ${speaker} · ${part}`,
    title: `${source}（${part}）\n\n${preview.length > 1000 ? previewPrefix(preview, 1000) + '\n…（预览截短，发送全文）' : preview}`,
    text: quoteBlock(`以下引用自${source}（${part}）：`, text),
  } };
}

// Persona-style inline selection comment attached to a Chat composer draft.
// `comment` is optional: an empty note produces an excerpt-only comment.
export function messageComment(raw, { speaker = 'Agent', comment = '', messageId = '', offset = null } = {}) {
  let excerpt = tidyQuote(raw);
  if (!excerpt.trim()) return { error: '没有选中可评论的正文' };
  let note = tidyQuote(comment);
  const enc = new TextEncoder();
  const excerptBytes = enc.encode(excerpt).length;
  const noteBytes = note ? enc.encode(note).length : 0;
  if (excerptBytes > QUOTE_MAX || excerptBytes + (note ? noteBytes + 1 : 0) > QUOTE_MAX) {
    return { error: '评论或选中内容超过 64 KiB，请缩小选区' };
  }
  excerpt = redactText(excerpt);
  note = note ? redactText(note) : '';
  speaker = redactText(speaker || 'Agent');
  const source = speaker === '你' ? '你的聊天消息' : `${speaker} 的聊天消息`;
  const { label } = commentPreviewParts(excerpt, note);
  const preview = quotePreview(excerpt);
  const boundedPreview = preview.length > 1000 ? previewPrefix(preview, 1000) + '\n…（预览截短，发送全文）' : preview;
  const boundedNote = note.length > 400 ? previewPrefix(note, 400) + '…' : note;
  const title = note
    ? `${source}（划词评论）\n评论：${boundedNote}\n\n${boundedPreview}`
    : `${source}（划词引用）\n\n${boundedPreview}`;
  const block = quoteBlock(`以下引用自${source}（选中片段）：`, excerpt);
  const text = note ? `${block}\n评论：${note}` : block;
  return {
    quote: {
      kind: 'comment',
      speaker,
      excerpt,
      comment: note,
      ...(typeof messageId === 'string' && messageId ? { messageId } : {}),
      ...(Number.isInteger(offset) && offset >= 0 ? { offset } : {}),
      label,
      title,
      text,
    },
  };
}

// Serializes composer draft text + attachments for AgentChat.send().
// With 0 or 1 inline comments, keeps the exact `[draft, ...attachments].join('\n')`
// wire format. With 2+ inline comments, emits a clean 1..N numbered section.
export function formatChatPayload(draft, attachments = []) {
  const draftText = String(draft ?? '').trim();
  const list = Array.isArray(attachments) ? attachments.filter(Boolean) : [];
  const comments = list.filter((a) => a?.kind === 'comment');
  if (comments.length <= 1) {
    return [draftText, ...list.map((a) => a.text)].filter(Boolean).join('\n');
  }
  const others = list.filter((a) => a?.kind !== 'comment');
  const numbered = comments.map((c, i) => {
    const idx = i + 1;
    if (typeof c.excerpt === 'string' && c.excerpt) {
      const sp = c.speaker || 'Agent';
      const src = sp === '你' ? '你的聊天消息' : `${sp} 的聊天消息`;
      const fenced = quoteBlock(`${idx}. 以下引用自${src}（选中片段）：`, c.excerpt);
      return c.comment ? `${fenced}\n评论：${c.comment}` : fenced;
    }
    return `${idx}. ${c.text || ''}`;
  });
  const commentSection = `以下是我对前面消息的 ${comments.length} 条划词评论：\n\n${numbered.join('\n\n')}`;
  const othersSection = others.map((a) => a.text).filter(Boolean).join('\n');
  return [draftText, othersSection, commentSection].filter(Boolean).join('\n\n');
}

// webQuote builds the quote of a web page selection (kind 'selection') or of
// the page itself (kind 'page': title, URL and the Argo tab id the Agent can
// drive with `loomd browser --tab`). tab/ws stay on the quote object, never in
// the text: a chip moved to another Agent grants that Agent the page too.
// → {quote} | {error}
export function webQuote({ kind, text = '', title = '', url = '', tab = '', ws = '' } = {}) {
  title = redactText(title).replace(/[\r\n\t]+/g, ' ').trim().slice(0, 200);
  url = redactText(url).replace(/[\r\n\t]+/g, '').trim();
  const name = title ? `「${title}」` : '';
  const where = [url, tab ? `Argo 浏览器标签 ${tab}` : ''].filter(Boolean).join('，');
  if (kind === 'page') {
    if (!url) return { error: '这个标签没有网页地址' };
    const body = `引用此页：${name}${url}${tab ? `（Argo 浏览器标签 ${tab}，可以用 \`argo browser --tab ${tab}\` 操作它）` : ''}`;
    return { quote: { kind: 'page', label: `此页 ${title || url}`, title: `${title}\n${url}`.trim(), text: body, tab, ws } };
  }
  let clean = tidyQuote(text);
  if (!clean.trim()) return { error: '网页里没有选中文字' };
  if (new TextEncoder().encode(clean).length > QUOTE_MAX) return { error: '选中内容超过 64 KiB，请缩小选区' };
  clean = redactText(clean);
  return { quote: {
    kind: 'web', label: `网页引用 · ${lineCount(clean)} 行`, title: `网页${name} ${url}\n\n${quotePreview(clean)}`,
    text: quoteBlock(`以下引用自网页${name}${where ? `（${where}）` : ''}：`, clean), tab, ws,
  } };
}

const tooBig = (text) => new TextEncoder().encode(text).length > QUOTE_MAX;

// answerQuote is FT2-03 「转给其他 Agent…」: Agent A's latest answer as its
// native Markdown (GET /answer, FT2-02), from 「〈A 的标题〉· 最后回答」; turn
// names an earlier turn the answer layer was showing.
export function answerQuote({ source = 'Agent', text = '', turn = 0 } = {}) {
  source = redactText(source);
  let body = String(text ?? '').replace(/\r\n?/g, '\n').trim();
  if (!body) return { error: '这个 Agent 还没有回答' };
  if (tooBig(body)) return { error: '回答超过 64 KiB；打开「查看本轮回答」选中一段再转发' };
  body = redactText(body);
  const which = turn ? `第 ${turn} 轮回答` : '最后回答';
  return { quote: {
    kind: 'answer', label: `回答 · ${source}`, title: `「${source}」· ${which}\n\n${quotePreview(body)}`,
    text: quoteBlock(`以下引用自「${source}」· ${which}：`, body),
  } };
}

// pathQuote is FT131-01 「引用给 Agent…」 on a path link: path:line and the
// code peek's lines (no line-number column), from the Agent whose reply named it.
export function pathQuote({ path = '', line = 0, lines = [], agent = '' } = {}) {
  path = redactText(path);
  agent = redactText(agent);
  if (!path) return { error: '没有文件路径' };
  const at = line ? `${path}:${line}` : path;
  let code = (Array.isArray(lines) ? lines : []).join('\n');
  // BG362-01: the peek reads up to 1 MiB and a minified file is one line.
  if (tooBig(code)) return { error: '这几行超过 64 KiB，可能是压缩过的文件；去编辑器里选一段再引用' };
  code = redactText(code);
  const name = path.split('/').pop();
  return { quote: {
    kind: 'path', label: `${name}${line ? ':' + line : ''} · ${lines.length} 行`, title: `${at}\n\n${quotePreview(code)}`,
    text: quoteBlock(`以下引用自 ${agent ? agent + ' 的回复' : '终端输出'} 提到的 ${at}：`, code),
  } };
}

// requirementsQuote is FT36-01 「重新发给它」: the user's own earlier words the
// user ticked after a compaction, oldest first, numbered.
export function requirementsQuote(texts) {
  const list = (Array.isArray(texts) ? texts : []).map((t) => redactText(String(t ?? '').trim())).filter(Boolean);
  if (!list.length) return { error: '先勾选要重新发的要求' };
  const body = list.map((t, i) => `${i + 1}. ` + t.replace(/\r\n?/g, '\n').split('\n').join('\n   ')).join('\n');
  if (tooBig(body)) return { error: '勾选的要求超过 64 KiB，少选几条' };
  return { quote: {
    kind: 'requirements', label: `我的要求 · ${list.length} 条`, title: quotePreview(body),
    text: `以下是我之前提过的要求，压缩后再发一遍，请继续遵守：\n${body}`,
  } };
}

// The workspace's terminals for the quote menu, most recent first: order
// (contextTerminals of the source's context), then every other terminal pane
// of workspace ws. panes: [{id, kind, ws, isAgentPane, info: {alive}}]; a
// hand-started CLI counts as an Agent like a managed one.
export function workspaceTerminals(order, panes, ws) {
  const out = [...order];
  for (const p of panes) {
    if (p.kind === 'terminal' && p.ws === ws && !out.some((t) => t.id === p.id)) out.push({ id: p.id, agent: !!p.isAgentPane, alive: p.info.alive });
  }
  return out;
}

// quoteTargetOrder lists the Agents a quote may go to, the default first:
// the preferred terminal when it is a live Agent (FT131-01: the path's own),
// else the context's most recently focused live Agent other than the source
// (cmdblocks agentTarget's rule), then the others in focus order. order is
// contextTerminals' most-recent-first [{id, agent, alive}].
export function quoteTargetOrder(order, { exclude = '', prefer = '' } = {}) {
  const live = (Array.isArray(order) ? order : []).filter((t) => t.agent && t.alive !== false && t.id !== exclude);
  const first = live.find((t) => t.id === prefer);
  return first ? [first, ...live.filter((t) => t !== first)] : live;
}
