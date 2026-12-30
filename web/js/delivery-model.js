// Pure helpers of the one delivery path into Agent terminals (docs/api.md
// v1.22 #6, delivery.js). No DOM access, so they run under `node --test`.
import { bracketed } from './linkage.js';
import { fmtBytes, mention } from './drop-format.js';
import { dayClock } from './usage.js';
import { PASTE_IMAGE_TYPES } from './clip-model.js';

export const TEXT_MAX = 256 << 10; // loomd queueMaxText

// Same rules and cases as loomd's cleanQueueText (FT59-05,
// internal/server/testdata/clean-text.json): terminal escape sequences go
// whole (string sequences ended by BEL/ST, 7- and 8-bit CSI, other ESC +
// intermediates + final), so no "[31m" is left; CRLF becomes LF; within a
// line a lone CR overwrites, so only the last non-empty part stays (a
// progress bar ends at its final state); every other C0/C1 control
// character and DEL is dropped (ESC[201~ cannot end the paste early).
const ESC_STRING = /(?:\x1b[\]PX^_]|[\x90\x98\x9d-\x9f])[^\x07\x1b\x9c]*(?:\x07|\x1b\\|\x9c)/g;
const ESC_CSI = /(?:\x1b\[|\x9b)[0-?]*[ -/]*[@-~]/g;
const ESC_OTHER = /\x1b[ -/]*[0-~]/g;
const CLEAN_NEEDED = /[\u0000-\u0008\u000b-\u001f\u007f-\u009f]/;
export function cleanText(text) {
  if (typeof text !== 'string') return '';
  if (!CLEAN_NEEDED.test(text)) return text;
  const lines = text.replace(ESC_STRING, '').replace(ESC_CSI, '').replace(ESC_OTHER, '').replace(/\r\n/g, '\n').split('\n');
  return lines.map((l) => (l.includes('\r') ? l.split('\r').filter(Boolean).pop() || '' : l)).join('\n')
    .replace(/[\u0000-\u0008\u000b-\u001f\u007f-\u009f]/g, '');
}

// FT59-02: how big the draft is, measured like loomd measures the queued
// text (bytes after cleanText). Empty is 0 lines.
const NON_ASCII = /[^\x00-\x7f]/;
function utf8ByteLength(s) {
  if (!NON_ASCII.test(s)) return s.length;
  let n = 0;
  for (let i = 0; i < s.length; i++) {
    const c = s.charCodeAt(i);
    if (c < 0x80) n += 1;
    else if (c < 0x800) n += 2;
    else if (c >= 0xd800 && c <= 0xdbff && i + 1 < s.length) {
      const next = s.charCodeAt(i + 1);
      if (next >= 0xdc00 && next <= 0xdfff) { n += 4; i++; }
      else n += 3;
    } else n += 3;
  }
  return n;
}
export function textSize(text) {
  const s = cleanText(text);
  if (!s) return { lines: 0, bytes: 0 };
  let lines = 1;
  for (let i = s.indexOf('\n'); i >= 0; i = s.indexOf('\n', i + 1)) lines++;
  return { lines, bytes: utf8ByteLength(s) };
}
// The button row's 「N 行 · X KiB」, only for drafts too big to see at a glance.
export const sizeLabel = ({ lines, bytes }) => (lines > 20 || bytes > 8 << 10 ? `${lines} 行 · ${fmtBytes(bytes)}` : '');
// The message that replaces a draft over TEXT_MAX once it was uploaded as a file.
export const attachmentNote = (path, size) =>
  `${mention(path)}\n（正文共 ${size.lines} 行 · ${fmtBytes(size.bytes)}，超过单条消息 ${fmtBytes(TEXT_MAX)} 的上限，已存为附件；请先读这个文件）`;

// FT59-04: Mod+Shift+V always pastes plain text into the composer.
export const plainPasteKey = (e, { isMac = false } = {}) => e.code === 'KeyV' && !!e.shiftKey && (isMac ? !!e.metaKey : !!e.ctrlKey);

// What to type into a plain (non-agent) terminal: bracketed only when it
// turned on mode 2004 (v1.5), Enter after the paste when submit. Agent
// terminals go through loomd's queue, which always pastes bracketed (v1.10).
export function directPayload(text, { agent = false, bracketedMode = false, submit = false } = {}) {
  const s = cleanText(text);
  if (!s.trim()) return '';
  return (agent || bracketedMode ? bracketed(s) : s) + (submit ? '\r' : '');
}

// editInput is what to type into a shell so text waits on its command line
// for the user to edit (FT40-04): never an Enter. Outside a bracketed paste
// a newline submits what is typed so far and a tab completes, so such text
// is only typed once the shell turned on mode 2004. → {data} | {error}
export function editInput(text, { bracketedMode = false } = {}) {
  // A lone CR typed into a shell submits the line, so here it is a newline
  // (refused or bracketed below), not the overwrite cleanText folds (FT59-05).
  const s = cleanText(typeof text === 'string' ? text.replace(/\r(?!\n)/g, '\n') : text).replace(/\n+$/, '');
  if (!s.trim()) return { error: '命令是空的' };
  if (bracketedMode) return { data: bracketed(s) };
  if (/[\n\t]/.test(s)) return { error: '这个 shell 没有开启括号粘贴：写进去的换行会直接执行、制表符会触发补全，所以没有写入；请复制命令原文自己粘贴' };
  return { data: s };
}

// Where a message goes. want: {terminal?, run?, ctx?}; env: {terms: Map(id →
// {agent?: {run}}), agents: Map(run → {terminal}), pick(ctx) → {id} | null}.
// → {terminal, run|null} | {error}
export function resolveTarget(want, { terms, agents, pick }) {
  if (!want || typeof want !== 'object') return { error: '缺少目标终端' };
  let terminal = null;
  if (typeof want.terminal === 'string' && want.terminal) {
    if (!terms.has(want.terminal)) return { error: '目标终端不在当前工作区' };
    terminal = want.terminal;
  } else if (typeof want.run === 'string' && want.run) {
    const a = agents.get(want.run);
    if (!a?.terminal || !terms.has(a.terminal)) return { error: '目标 Agent 不在当前工作区' };
    return { terminal: a.terminal, run: want.run };
  } else {
    const t = pick?.(want.ctx);
    if (!t) return { error: '当前上下文没有终端，先在 ＋ 里新建一个 Agent' };
    terminal = t.id;
  }
  const run = terms.get(terminal)?.agent?.run || null;
  return { terminal, run };
}

export const queueLabel = (n, history = 0, error = '') => [n > 0 ? `排队 ${n} 条` : '', history > 0 ? `交接 ${history} 条` : '', error ? '历史读取异常' : ''].filter(Boolean).join(' · ');
export const nativeLabel = (it) => it?.native?.state === 'accepted' ? 'Codex 已接收' : '接收结果未知';
export const UNKNOWN_DELIVERY_MESSAGE = '接收结果未知 · 请查看原会话';
// Normalize refusal copy from older daemons that phrased all /input guard errors
// as quick-command refusals when the caller was actually ChatUI or composer.
export function normalizeDeliveryError(message, source = '') {
  const s = typeof message === 'string' ? message : '';
  if (!s || !source || source === 'quick-command') return s;
  return s.replaceAll('常用命令没有发送', '消息没有发送');
}
// Both raw queue receipts and deliver() results use this classification.
// Native handoff receipts retain their own accepted/unknown semantics.
export const isDeliveryUnknown = (res) => !res?.item?.native && !!(res?.unknown || res?.item?.deliveryUnknown || res?.mayHaveBeenDelivered || res?.ok === false && !res.notSent);
export function queueCounts(v, source = false) {
  const history = source ? (v?.items?.length || 0) : (v?.items || []).filter(it => queuedActions(it).readonly).length;
  const earlier = (v?.nativeSources || []).reduce((n, source) => n + source.nativeHistory, 0);
  return { pending: (v?.items?.length || 0) - history + (v?.later?.length || 0), history: history + earlier };
}

// Structural key for the queue dialog's <ol.dq-list>: excludes header-only
// fields (state/hold/notice/ended/pastedOut) so background status ticks never
// tear down active edits, expanded previews, or pending confirmations.
export function queueListKey(v) {
  const items = v?.items || [], later = v?.later || [], nativeSources = v?.nativeSources || [];
  const laterError = v?.laterError || '', nativeSourcesError = v?.nativeSourcesError || '';
  const empty = !items.length && !later.length && !laterError && !nativeSources.length && !nativeSourcesError;
  return JSON.stringify({
    run: v?.run || '',
    ws: v?.ws || '',
    identity: v?.identity || null,
    items,
    later,
    laterError,
    nativeSources,
    nativeSourcesError,
    moved: empty ? (v?.moved || null) : null,
  });
}

// This is a view over the source run, never a queue item of its successor.
// Existing full-read guards still bind the row and the source's own reading.
export function nativeSourceView(view, source, ws) {
  if (view?.run !== source.sourceRun || view.identity?.run !== source.sourceRun || view.ws !== ws
    || source.target?.run !== source.sourceRun || !source.target.engine || !source.target.session) return null;
  const items = (view.items || []).filter(it => (it.native || it.deliveryUnknown) && queueIdentityMatches(it.target, source.target));
  return { ...view, items, later: [], nativeSources: [], pending: 0, nativeHistory: items.length,
    hold: '', notice: '', laterError: '', nativeSourcesError: '', pastedOut: null, moved: null, steers: [] };
}

// The toast after a queued delivery. The hold says why it waits (AG-14);
// 「正在工作」 only while the Agent works (or nothing is known): a CLI without
// hooks, or one with a dialog on screen, just does not take input (BG14-01).
export function queuedMessage(res, name = 'Agent') {
  if (res?.item?.native) return `${nativeLabel(res.item)}：${res.item.native.note || '请查看原会话'}`;
  if (isDeliveryUnknown(res)) return `${name}：${UNKNOWN_DELIVERY_MESSAGE}`;
  const n = (res?.queue?.items || []).filter(it => !queuedActions(it).readonly).length;
  const why = res?.queue?.hold ? `（${res.queue.hold}）` : '';
  const state = res?.queue?.state;
  const what = !state || state === 'working' ? '正在工作' : '现在不能写入';
  return `${name} ${what}，已排队，第 ${n} 条${why}`;
}

// Where a queued message came from, in the user's words (AG-13); an unknown
// source keeps its own label.
// Optional adapters add their own labels at load.
export const SOURCE_LABELS = { composer: '输入框', chat: '聊天', reference: '引用', note: '审阅评论', drop: '拖入', paste: '粘贴', fork: '分叉', automation: '自动化', consult: '只读会诊' };
export const sourceLabel = (source) => SOURCE_LABELS[source] || source || '';

// FT126-04: what an automation message says about itself: the switch and
// the attempt, why (the failure), where to see it (a command block's
// terminal, an MR) and the setting that turns this kind off.
// The switch names are the settings rows' (automation.js).
const ORIGIN_SWITCHES = new Map([['failureFeedback', '失败自动回传'], ['reviewHandoff', '审阅意见自动交给 coder']]);
function originJump(ref = '') {
  if (ref.startsWith('term:')) {
    const rest = ref.slice(5), i = rest.lastIndexOf(':');
    const seq = Number(rest.slice(i + 1));
    return i > 0 && Number.isInteger(seq) ? { kind: 'term', id: rest.slice(0, i), seq } : null;
  }
  const m = ref.match(/^mr:(.+)!(\d+)$/);
  return m ? { kind: 'mr', repo: m[1], number: Number(m[2]) } : null;
}
export function automationOrigin(it) {
  const o = it?.source === 'automation' ? it.origin : null;
  if (!o?.label) return null;
  const jump = originJump(o.ref);
  return { text: `Argo 自动化 · ${o.label}`, title: (o.why || '') + (jump ? '\n点击查看' : ''), jump, off: ORIGIN_SWITCHES.has(o.switch) ? { [o.switch]: false } : null, offName: ORIGIN_SWITCHES.get(o.switch) || '' };
}

// One line preview of a queued message.
export function preview(text, max = 80) {
  const one = String(text || '').replace(/\s+/g, ' ').trim();
  return one.length > max ? one.slice(0, max - 1) + '…' : one;
}

// The last sent message keeps its first one or two non-empty lines. Newlines
// become separators so the summary stays one compact row above the composer.
export function sentPreview(text, max = 120) {
  const lines = String(text || '').split('\n').map((s) => s.trim()).filter(Boolean).slice(0, 2);
  const one = lines.join(' / ').replace(/\s+/g, ' ');
  return one.length > max ? one.slice(0, max - 1) + '…' : one;
}

// Where the queued message sits in the queue (1-based), from the delivery
// receipt {item, queue}. 0 when the server returned no item.
export function queuedPosition(res) {
  if (isDeliveryUnknown(res)) return 0;
  const items = (res?.queue?.items || []).filter(it => !queuedActions(it).readonly);
  const id = res?.item?.id;
  const i = id ? items.findIndex((x) => x.id === id) : -1;
  return i >= 0 ? i + 1 : 0;
}

// ---------- composer ----------
// Keys of the composer textarea: Enter sends, Shift/Alt+Enter is a newline,
// Mod+Enter queues even when idle, Esc closes. IME composition is left alone.
export function composerKey(e, { isMac = false } = {}) {
  if (e.isComposing || e.keyCode === 229) return null;
  if (e.key === 'Escape') return 'close';
  if (e.key !== 'Enter') return null;
  // FT75-01: Mod+Shift+Enter is 「插话」; Shift+Enter alone stays a newline.
  if (e.shiftKey && !e.altKey && (isMac ? e.metaKey : e.ctrlKey)) return 'steer';
  if (e.shiftKey || e.altKey) return 'newline';
  if (isMac ? e.metaKey : e.ctrlKey) return 'queue';
  return 'send';
}

// The @token being typed before the caret: {start, q} (start is the @), or
// null. A token starts at the beginning, after whitespace, or right after
// Chinese text — a Han character, CJK punctuation or a full-width form
// (FT53-04: 「帮我看下@foo」); after an ASCII letter or digit it is an
// address (a@b.com), not a file.
export function atQuery(value, caret) {
  const before = value.slice(0, caret);
  const m = before.match(/(^|[\s\p{Script=Han}\u3000-\u303f\uff00-\uffef])@([^\s@]*)$/u);
  if (!m) return null;
  return { start: caret - m[2].length - 1, q: m[2] };
}

const quote = (p) => (/\s/.test(p) ? `"${p.replace(/"/g, '\\"')}"` : p);
// Replace the @token at start..caret with @path (directories keep a trailing
// slash so completion can go on); → {value, caret}.
export function applyCompletion(value, start, caret, { path, dir }) {
  const ins = '@' + quote(path) + (dir ? '/' : ' ');
  const v = value.slice(0, start) + ins + value.slice(caret);
  return { value: v, caret: start + ins.length };
}

// ---------- slash commands (FT118-01) ----------
// "/" as the message's first character completes the built-in commands of
// the Agent's CLI, from loomd's table (GET /api/slash-commands: the same one
// that keeps Codex commands out of `codex queue`, FT118-02). Only the
// command word is completed; a path like /tmp/a.log is not a command.
export function slashQuery(value, caret) {
  const m = value.slice(0, caret).match(/^\/([^\s/]*)$/);
  return m ? { start: 0, q: m[1] } : null;
}

// The commands whose name or an alias starts with q, in the table's order;
// via is the alias that matched.
export function slashMatches(table, q) {
  const out = [];
  for (const c of table || []) {
    if (c.name.startsWith(q)) out.push(c);
    else {
      const via = (c.aliases || []).find((a) => a.startsWith(q));
      if (via) out.push({ ...c, via });
    }
  }
  return out;
}

// Replace the command word before the caret with /name and a space.
export function applySlash(value, caret, { name }) {
  const ins = '/' + name + ' ';
  return { value: ins + value.slice(caret), caret: ins.length };
}

// The command a message is (null for plain text): its first word by name
// or alias; picker (a choice to make in the terminal) only without arguments.
export function slashOf(table, text) {
  const t = String(text || '').trim();
  const m = t.match(/^\/(\S+)(\s+[\s\S]*)?$/);
  if (!m) return null;
  const c = (table || []).find((x) => x.name === m[1] || (x.aliases || []).includes(m[1]));
  return c ? { ...c, picker: !!c.picker && !m[2]?.trim() } : null;
}

// FT121-01: /api/complete ends a list its cap cut with {note}; the entries
// to pick and that note, apart.
export function completionList(list) {
  const all = Array.isArray(list) ? list : [];
  return { items: all.filter((c) => !c.note), cut: all.find((c) => c.note)?.note || '' };
}

// ---------- @ sessions (FT177-01) ----------
// The 会话 group after the files: the workspace's recent sessions (GET
// /api/complete/sessions), then one row that unfolds the worker ones,
// folded unless open. A path query ("/" in it) completes files only.
export const sessionQuery = (q) => !String(q || '').includes('/');
export function sessionItems(list, open) {
  const all = Array.isArray(list) ? list : [];
  const mine = all.filter((s) => !s.worker).map((s) => ({ session: s }));
  const workers = all.filter((s) => s.worker);
  if (!workers.length) return mine;
  return [...mine, { fold: workers.length, open: !!open }, ...(open ? workers.map((s) => ({ session: s })) : [])];
}
// A picked session takes its @word out of the draft: the reference goes in
// as a chip (sessionQuote), which folds it and has its own ×.
export function dropAtWord(value, start, caret) {
  const before = value.slice(0, start);
  let rest = value.slice(caret);
  if ((before === '' || before.endsWith(' ')) && rest.startsWith(' ')) rest = rest.slice(1);
  return { value: before + rest, caret: start };
}
// ref is GET /api/complete/session-ref: {title, text}.
export function sessionQuote(ref) {
  const title = String(ref?.title || '').trim() || '会话';
  return { kind: 'session', label: '会话 ' + (title.length > 24 ? title.slice(0, 23) + '…' : title), title: ref?.text || '', text: ref?.text || '' };
}

// ---------- immediate writes while the Agent waits (AG-03, AG-06) ----------
// loomd refuses every explicit immediate write (「立即发送」, 「全部立即发送」,
// 「插话」, 「打断并发送」) with 409 while the Agent waits on a question: a paste
// plus Enter would pick the permission menu's default. The page disables them
// with the same words.
export const WAITING_REFUSAL = 'Agent 正在等你回答，请先回答或改为排队';
export const sendNowBlocked = (state) => (state === 'waiting' ? WAITING_REFUSAL : '');

// BG129-01: a queued message whose paste went in while a permission dialog
// held its Enter back stays first, 待确认: its send presses only that Enter,
// it cannot be edited, and withdrawing it leaves the text in the CLI's box.
export function queuedActions(it) {
  if (it?.native) return { mark: nativeLabel(it), editable: false, readonly: true, withdrawn: '已移除 Argo 交接记录；Codex 消息未撤回' };
  if (it?.deliveryUnknown) return { mark: '终端接收结果未知', editable: false, readonly: true, withdrawn: '已移除 Argo 记录；没有再次发送' };
  if (it?.parked && (it.target || it.pasted)) return {
    mark: '保留在原会话', detached: true, editable: false,
    withdrawn: it.pasted ? '已撤回排队消息，原终端中的草稿未更改' : '已撤回',
  };
  if (!it?.pasted) return { send: '立即发送', sendTitle: '不等 Agent 做完，现在就写进终端', editable: true, withdrawn: '已撤回' };
  return {
    mark: '待确认：已在输入框，未回车',
    send: '发送（回车）', sendTitle: '回答权限框后，在终端按一次回车发出输入框里的这段文字',
    editable: false, withdrawn: '已撤回；终端输入框里还留着这段文字，请在终端里清掉',
  };
}

// BG200-02: a 待确认 message the user sent from the terminal (edited there
// or not) leaves the queue; the dialog says so for a while.
export const PASTED_OUT_SHOWN_MS = 10 * 60 * 1000;
export function pastedOutNote(out, now) {
  if (!out?.at || now - Date.parse(out.at) > PASTED_OUT_SHOWN_MS) return '';
  return `「${preview(out.text, 40)}」已在终端里发出${out.edited ? '（发出前改过）' : ''}`;
}

// CLIs that take a message mid-turn (measured: composer report r6, r8).
const STEERS = new Set(['claude', 'codex']);

// The composer's placeholder: while Claude or Codex works, where Enter goes
// and how to steer instead (FT94-01).
export function composerPlaceholder(state, engine, name, mac) {
  if (state === 'working' && STEERS.has(engine)) return `发给 ${name}：Enter 排到这一轮之后 · ${mac ? '⌘⇧Enter' : 'Ctrl+Shift+Enter'} 现在插话`;
  return `发给 ${name}：Enter 发送，Shift+Enter 换行，@ 补全文件，Esc 收起（草稿保留）`;
}

// CLIs whose interrupt key was measured (loomd interruptKey: Esc).
const INTERRUPTS = new Set(['claude', 'codex']);

// The composer's two "while it works" actions (AG-06). They show only while
// the Agent is working, waiting or errored (nothing to interject into
// otherwise) and are enabled only while it works.
// → {show, now: {disabled, title}, interrupt: {disabled, title}}
export function interjectActions(state, engine) {
  const show = state === 'working' || state === 'waiting' || state === 'error';
  const why = state === 'waiting' ? WAITING_REFUSAL
    : state === 'error' ? 'Agent 出错停下了：用「发送」排队，或在排队消息里立即发送、续跑'
      : state === 'working' ? '' : 'Agent 没有在工作，直接「发送」即可';
  // FT75-01 / FT94-01: for Claude Code and Codex it is when "steer": loomd
  // writes only while it works, and both CLIs hand the text to the model
  // after the running tool, in the same turn. Other CLIs keep "now".
  const steer = STEERS.has(engine);
  const now = {
    disabled: !!why, when: steer ? 'steer' : 'now',
    title: why || (steer ? '工作中把这句插进当前回合：它在下一步（当前工具调用之后）就看到，不打断' : 'Agent 工作中立即写入，不打断当前回合'),
  };
  const unsupported = !INTERRUPTS.has(engine);
  const interrupt = {
    disabled: !!why || unsupported,
    title: why || (unsupported ? '这个 CLI 不支持「打断并发送」，可以用「插话」' : '先按 Esc 打断当前回合，等 Agent 回到输入框再发送这条消息'),
  };
  return { show, now, interrupt };
}

// ---------- 「只讨论」 (FT172-01) ----------
// The runs whose composer adds handoff.DiscussPrefix (loomd puts it in front
// of each message sent with readonly), kept per host like the drafts, until
// the user turns it off; the newest DISCUSS_MAX.
export const DISCUSS_PREFIX = '只读调查，不修改文件。只回答，不执行修改或会改变外部状态的命令。';
export const DISCUSS_KEY = 'loom.discuss';
export const DISCUSS_MAX = 200;
export const discussKey = (host) => (draftHost(host) ? `${DISCUSS_KEY}:${encodeURIComponent(host)}` : null);
export function loadDiscuss(storage, key) {
  if (!key) return new Set();
  try {
    const v = JSON.parse(storage?.getItem(key) || '[]');
    return new Set(Array.isArray(v) ? v.filter((r) => typeof r === 'string' && r) : []);
  } catch { return new Set(); }
}
export function setDiscuss(set, storage, key, run, on) {
  set.delete(run);
  if (on) set.add(run);
  while (set.size > DISCUSS_MAX) set.delete(set.values().next().value);
  if (key) try { storage?.setItem(key, JSON.stringify([...set])); } catch { /* storage full or off: kept for this page */ }
}

// ---------- composer drafts (AG-02, FT83-01) ----------
// One draft per Agent run: the text, the caret and the references already
// cut (label, title, text — never a live editor selection). Closing the
// composer (×, Esc) keeps it; it is kept in localStorage under the host's key
// (like the sent history, BG22-01), so a reload, reconnect or upgrade brings
// it back; only a successful send or an emptied box removes it. A stored
// entry is at most DRAFT_BYTES (the references are dropped first); a run
// that ended is forgotten DRAFT_KEEP_MS after the page first saw it gone.
export const DRAFTS_KEY = 'loom.drafts';
export const DRAFTS_MAX = 50;
export const DRAFT_BYTES = 20 << 10;
export const DRAFT_KEEP_MS = 7 * 24 * 3600e3;

const draftHost = (h) => typeof h === 'string' && h.length > 0 && h.length <= 200 && !/[\u0000-\u001f\u007f]/.test(h);
export const draftKey = (host) => (draftHost(host) ? `${DRAFTS_KEY}:${encodeURIComponent(host)}` : null);

const refOK = (r) => r && typeof r.label === 'string' && typeof r.text === 'string' && r.text;
function draftOK(e) {
  return e && typeof e.text === 'string' && Number.isFinite(e.at) && Number.isFinite(e.caret) && Array.isArray(e.refs) && e.refs.every(refOK);
}

// Per-storage in-memory cache (invalidated by raw-string mismatch or storage
// events) and per-entry storable cache so typing in one draft does not re-parse
// or re-UTF8-encode the other 49 stored drafts on every save.
const draftCache = new WeakMap(); // storage -> Map(key -> { raw, map })
const storableCache = new WeakMap(); // entry -> { text, refs, refsLen, storable }
if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
  window.addEventListener('storage', (e) => {
    const storages = [e?.storageArea];
    try { if (typeof localStorage !== 'undefined') storages.push(localStorage); } catch { /* blocked */ }
    for (const s of storages) {
      if (!s || typeof s !== 'object') continue;
      const byKey = draftCache.get(s);
      if (!byKey) continue;
      if (e?.key) byKey.delete(e.key);
      else byKey.clear();
    }
  });
}

function cloneDraftEntry(e) {
  const refs = Array.isArray(e.refs) ? e.refs.slice() : [];
  const copy = { ...e, refs };
  const cached = storableCache.get(e);
  if (cached && cached.text === e.text && cached.refs === e.refs && cached.refsLen === refs.length) {
    storableCache.set(copy, { text: copy.text, refs, refsLen: refs.length, storable: cached.storable === e ? copy : cached.storable });
  }
  return copy;
}

export function loadDrafts(storage, key) {
  if (!key) return new Map();
  try {
    const raw = storage?.getItem(key) || '';
    if (storage && typeof storage === 'object') {
      const hit = draftCache.get(storage)?.get(key);
      if (hit && hit.raw === raw) {
        const out = new Map();
        for (const [run, e] of hit.map) out.set(run, cloneDraftEntry(e));
        return out;
      }
    }
    const v = JSON.parse(raw || '{}');
    if (!v || typeof v !== 'object' || Array.isArray(v)) return new Map();
    const parsed = new Map(Object.entries(v).filter(([run, e]) => run && draftOK(e)));
    if (storage && typeof storage === 'object') {
      let byKey = draftCache.get(storage);
      if (!byKey) { byKey = new Map(); draftCache.set(storage, byKey); }
      const snap = new Map();
      for (const [run, e] of parsed) snap.set(run, cloneDraftEntry(e));
      byKey.set(key, { raw, map: snap });
    }
    return parsed;
  } catch { return new Map(); }
}

const DRAFT_NON_ASCII = /[^\x00-\x7f]/;
const bytes = (v) => {
  const json = JSON.stringify(v);
  if (!DRAFT_NON_ASCII.test(json)) return json.length;
  let n = 0;
  for (let i = 0; i < json.length; i++) {
    const c = json.charCodeAt(i);
    if (c < 0x80) n += 1;
    else if (c < 0x800) n += 2;
    else if (c >= 0xd800 && c <= 0xdbff && i + 1 < json.length) {
      const next = json.charCodeAt(i + 1);
      if (next >= 0xdc00 && next <= 0xdfff) { n += 4; i++; }
      else n += 3;
    } else n += 3;
  }
  return n;
};
// What of an entry fits into storage: all, the text without its references,
// or nothing.
function storable(e) {
  if (bytes(e) <= DRAFT_BYTES) return e;
  const bare = { ...e, refs: [] };
  return bytes(bare) <= DRAFT_BYTES ? bare : null;
}
function cachedStorable(e) {
  const refs = Array.isArray(e?.refs) ? e.refs : null;
  const refsLen = refs ? refs.length : 0;
  const hit = e && typeof e === 'object' ? storableCache.get(e) : null;
  if (hit && hit.text === e.text && hit.refs === refs && hit.refsLen === refsLen) return hit.storable;
  const s = storable(e);
  if (e && typeof e === 'object') storableCache.set(e, { text: e.text, refs, refsLen, storable: s });
  return s;
}

function writeDrafts(drafts, storage, key) {
  if (!key) return;
  const out = {};
  for (const [run, e] of drafts) {
    const s = cachedStorable(e);
    if (s) out[run] = s;
  }
  const json = JSON.stringify(out);
  try {
    storage?.setItem(key, json);
    if (storage && typeof storage === 'object') {
      let byKey = draftCache.get(storage);
      if (!byKey) { byKey = new Map(); draftCache.set(storage, byKey); }
      const snap = new Map();
      for (const [run, e] of Object.entries(out)) {
        const copy = cloneDraftEntry(e);
        storableCache.set(copy, { text: copy.text, refs: copy.refs, refsLen: copy.refs.length, storable: copy });
        snap.set(run, copy);
      }
      byKey.set(key, { raw: json, map: snap });
    }
  } catch { /* storage full or blocked: the draft still lives in memory */ }
}

// setDraft sets run's draft ({text, caret, refs}; an empty text without
// references removes it) and writes the store; the newest DRAFTS_MAX runs
// are kept.
export function setDraft(drafts, storage, key, run, draft, now = Date.now()) {
  drafts.delete(run);
  if (draft && (draft.text || draft.refs?.length)) {
    const entry = { at: now, text: draft.text, caret: draft.caret || 0, refs: Array.isArray(draft.refs) ? draft.refs.slice() : [], ...(draft.ws ? { ws: draft.ws } : {}) };
    cachedStorable(entry);
    drafts.set(run, entry);
  }
  while (drafts.size > DRAFTS_MAX) drafts.delete(drafts.keys().next().value);
  writeDrafts(drafts, storage, key);
}

// sweepDrafts marks the drafts of workspace ws whose runs are not live now
// as gone (the first time) and drops those gone for DRAFT_KEEP_MS; the page
// only knows the live runs of the workspace it shows. → whether anything
// changed.
export function sweepDrafts(drafts, storage, key, ws, live, now = Date.now()) {
  let changed = false;
  for (const [run, e] of drafts) {
    if (e.ws !== ws) continue;
    if (live.has(run)) {
      if (e.gone !== undefined) { const { gone, ...rest } = e; drafts.set(run, rest); changed = true; }
    } else if (e.gone === undefined) { drafts.set(run, { ...e, gone: now }); changed = true; }
    else if (now - e.gone >= DRAFT_KEEP_MS) { drafts.delete(run); changed = true; }
  }
  if (changed) writeDrafts(drafts, storage, key);
  return changed;
}

// ---------- 「稍后发送」 (FT23-02) ----------
// loomd keeps a message with notBefore until then (queue-later.json) and
// queues it at that time. 「额度重置后」 waits a minute past the reset the CLI
// reported, so the first request is not refused by a window still closing.
export const QUOTA_MARGIN_MS = 60e3;
export function laterChoices(now, resetAt) {
  const quota = resetAt ? resetAt + QUOTA_MARGIN_MS : null;
  return [
    { label: '30 分钟后', at: now + 30 * 60e3 },
    { label: '2 小时后', at: now + 2 * 3600e3 },
    quota
      ? { label: '额度重置后', at: quota, sub: dayClock(quota, now), title: '额度重置一分钟后发送' }
      : { label: '额度重置后', at: null, title: '重置时间未知：CLI 还没报告额度窗口' },
  ];
}

// parseLaterTime reads 「HH:MM」 (full-width digits and colon too) as the
// next such local time after now; null when it is not a time.
export function parseLaterTime(text, now) {
  const s = String(text || '').trim().replace(/[０-９：]/g, (c) => (c === '：' ? ':' : String.fromCharCode(c.charCodeAt(0) - 0xfee0)));
  const m = s.match(/^(\d{1,2}):(\d{2})$/);
  if (!m || +m[1] > 23 || +m[2] > 59) return null;
  const base = new Date(now);
  const at = new Date(base.getFullYear(), base.getMonth(), base.getDate(), +m[1], +m[2]);
  if (at.getTime() <= now) at.setDate(at.getDate() + 1);
  return at;
}

// laterText is a scheduled row's time: 「04:12 发送」, 「明天 07:00 发送」.
export const laterText = (notBefore, now = Date.now()) => `${dayClock(notBefore, now)} 发送`;

// ---------- image chips (FT22-01) ----------
// A pasted or dropped image is a chip in the composer, not a long path in
// the text. Each chip keeps the exact text the old inline insert wrote (a
// bare path for a pasted screenshot, the @mention of a dropped file); a send
// appends them after the message in chip order.
export const IMAGES_KEY = 'loom.composerImages';
export const isImageType = (type) => /^image\/(png|jpeg|gif|webp)$/.test(type || '');
export function withImages(text, images) {
  if (!images?.length) return text;
  const body = String(text || '').replace(/\s+$/, '');
  return (body ? body + ' ' : '') + images.map((i) => i.text).join(' ');
}
export const imagesSummary = (n) => (n > 0 ? `附图 ${n} 张` : '');

// Chips are kept per terminal like drafts (sessionStorage): {id, text, name,
// w, h, thumb} with a small JPEG data URL as the thumbnail.
const imageOK = (i) => i && typeof i.id === 'string' && typeof i.text === 'string' && i.text && typeof i.name === 'string';
export function loadImages(storage) {
  try {
    const v = JSON.parse(storage?.getItem(IMAGES_KEY) || '{}');
    if (!v || typeof v !== 'object' || Array.isArray(v)) return new Map();
    return new Map(Object.entries(v).map(([k, list]) => [k, Array.isArray(list) ? list.filter(imageOK) : []]).filter(([, list]) => list.length));
  } catch { return new Map(); }
}
export function setImages(images, storage, id, list) {
  images.delete(id);
  if (list.length) images.set(id, list);
  while (images.size > DRAFTS_MAX) images.delete(images.keys().next().value);
  try { storage?.setItem(IMAGES_KEY, JSON.stringify(Object.fromEntries(images))); } catch { /* full: the chips still live in memory */ }
}

// AG-17: references or images alone are not a question; Enter would open a
// turn without one. attached counts references and images.
export const needsQuestion = (text, attached) => attached > 0 && !String(text || '').trim();

// AG-18: loomd's paste path takes the types in clip-model.js (FT22-02: PNG,
// JPEG, GIF, WebP, the same list as upload.go); another image format alone on
// the clipboard used to do nothing at all.
export { PASTE_IMAGE_TYPES };
export function pasteImageHint(types, hasText) {
  if (hasText || types.some((t) => PASTE_IMAGE_TYPES.includes(t))) return '';
  const bad = types.find((t) => t.startsWith('image/'));
  return bad ? `只支持粘贴 PNG/JPEG/GIF/WebP 图片（剪贴板里是 ${bad.slice(6).toUpperCase()}）；其他格式可以拖进来作为文件` : '';
}

// AG-16: 清空 asks first, with what it withdraws (queued and scheduled).
export function clearQuestion(v) {
  const n = (v?.items || []).filter(it => !queuedActions(it).readonly).length, later = v?.later?.length || 0;
  return later ? `撤回这 ${n + later} 条消息（其中 ${later} 条定时）？它们不会送达。` : `撤回这 ${n} 条排队消息？它们不会送达。`;
}

// ---------- answering a waiting question (FT76-03) ----------
// While the Agent waits on one plain single-choice question, Enter in the
// composer answers it through /reply (loomd types the option's number, or
// the text into the free-form row, after checking the question still
// waits). A Codex async batch exposes a separate ID for each question.
// Synchronous batches still need the dialog controls. → {mode, text} | null
export function answerTarget(card) {
  const ask = card?.state === 'waiting' ? card.ask : null;
  if (!ask) return null;
  if (ask.terminalOnly) return { mode: 'terminal', text: ask.terminalOnly };
  const modalBatch = ask.questions > 1 && !ask.async && !ask.followUp;
  if (ask.kind !== 'question' || ask.multi || ask.preview || modalBatch || !ask.questionID) return { mode: 'terminal', text: '这个问题请在终端里回答' };
  if (ask.followUp) return { mode: 'reply', text: '本轮已结束，回复将作为新消息发送。' };
  return { mode: 'reply', text: `将作为对「${preview(ask.text || '这个问题', 40)}」的回答` };
}
// replyText is the option itself when the answer is one (ignoring the space
// around it), else the text as typed.
export function replyText(text, options) {
  const t = String(text || '').trim();
  return (options || []).includes(t) ? t : text;
}

// BG76-01: a withdraw that failed says 「已送达」 only when loomd says the
// message went out (404 with delivered); anything else is shown as it is.
export function withdrawFailure(e) {
  if (e?.status === 404 && e.body?.delivered === true) return { delivered: true, text: '已送达，无法撤回' };
  return { delivered: false, text: '撤回失败：' + (e?.message || '未知原因') };
}

// A queue preview is never the source of an edit or a clipboard write. Bind a
// full read to this exact row, including an old item's original target.
function queueIdentityMatches(a, b) {
  if (!a || !b) return !a && !b;
  return ['run', 'engine', 'pid', 'start', 'started', 'session'].every(k => (a[k] ?? '') === (b[k] ?? ''));
}
export function queueFullMatches(view, preview, full, run, ws, later) {
  const it = full?.item;
  return !!it && full.run === run && full.ws === ws && view?.ws === ws
    && full.identity?.run === run && queueIdentityMatches(view.identity, full.identity)
    && it.id === preview.id && queueIdentityMatches(it.target, preview.target)
    && full.later === later && it.created === preview.created && it.updated === preview.updated
    && it.not_before === preview.not_before && it.submit === preview.submit && !!it.parked === !!preview.parked
    && !!it.pasted === !!preview.pasted && !!it.deliveryUnknown === !!preview.deliveryUnknown
    && !!it.native === !!preview.native && it.native?.state === preview.native?.state
    && !it.truncatedFields?.length;
}
