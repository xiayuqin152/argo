// 「本轮回答」 (FT2-01) and 「复制回答 Markdown」 (FT2-02): an on-demand,
// read-only layer over GET /api/agents/{run}/answer, opened from the pane's
// 会话操作 menu, an Agent row's menu or the command palette; 「查看计划」
// (FT76-01) shows a waiting plan in the same layer. Esc closes it;
// nothing stays on screen. The copy is the native Markdown, not the TUI's
// hard-wrapped rendering.
import { h, icon, bus, isMac } from './util.js';
import { api, apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app } from './state.js';
import { displayName } from './agent-name.js';
import { modal, toast, toastError } from './ui.js';
import { inNativeShell, openExternal } from './bridge.js';
import { handleTerminalLink, isLoopbackUrl, remoteLinkHint, terminalLinkHint } from './link-actions.js';
import { openLocalPath, pathRoutes } from './file-links.js';
import { parseMarkdown, safeCodeHttpUrl } from './markdown-model.js';
import { renderMathBlockNode, renderMathInlineNode, tryRenderFencedMathBlock } from './chat-math.js';
import { autoLabel } from './agentrail-model.js';
import { answerable, pathSegments, processSummary, answerTables, turnCache, locateHit } from './agent-answer-model.js';
import { tableView } from './table-view.js';
import { copyText, copyLater } from './clipboard.js';
import { findCommitTokens, probeCommits, openCommitMenu, commitHint } from './commit-links.js';
import { timeNodes } from './time-hints.js';
import { answerQuote } from './quote-model.js';
import { chooseQuoteTarget } from './quote-to.js';

export { answerable };

const answerApi = (src) => (src?.hostID && typeof apiFor === 'function' ? apiFor(src.hostID) : api);
const pinSource = (src) => (src?.hostID ? src : { ...(src || {}), ws: src?.ws ?? app.wsId, hostID: activeHostID() });

// External sources are tied to the host/workspace where they were opened.
// A delayed read must never place one host's answer into another host's draft.
export function checkAnswerSource(src, { allowFloating = false } = {}) {
  if (allowFloating && src?.floating) return;
  if (src.hostID && (src.hostID !== activeHostID() || (!src.crossWorkspace && src.ws !== app.wsId))) {
    throw new Error('主机或工作区已切换，请重新打开回答');
  }
}
export async function readAnswer(src, pick = {}) {
  checkAnswerSource(src, { allowFloating: true });
  const client = answerApi(src);
  const v = src.session && !src.run?.startsWith('unmanaged:')
    ? await client.sessionAnswer(src.session.id, {
        ws: src.ws,
        engine: src.session.engine,
        ...(src.session.source ? { source: src.session.source } : {}),
        external: src.external ? '1' : undefined,
      })
    : await client.agentAnswer(src.run, { ...pick, session: src.session?.id });
  checkAnswerSource(src, { allowFloating: true });
  return v;
}


// Path links are probed before the layer opens, so no underline appears late.
const MAX_PROBES = 60;

// src: { run, ws, terminal, ctx } of the Agent the menu was opened on.
export function answerMenuItems(src) {
  return [
    { label: '查看本轮回答', icon: 'eye', onClick: () => openAnswer(src) },
    { label: '复制回答 Markdown', icon: 'copy', onClick: () => copyAnswer(src) },
    { label: '转给其他 Agent…', icon: 'send', title: '把这条回答作为引用放进另一个 Agent 的输入框；补一句再发，不会自动发送', onClick: (ev) => forwardAnswer(src, { x: ev?.clientX, y: ev?.clientY }) },
  ];
}

// FT2-03: the latest answer (its native Markdown, FT2-02) goes to another
// Agent of the context as a reference chip, from 「〈A 的标题〉· 最后回答」.
// view: the answer the layer shows (its turn), else the latest is read.
export async function forwardAnswer(src, { view = null, x, y, anchor = null } = {}) {
  const pinned = pinSource(src);
  let v = view;
  if (!v) {
    try { v = await readAnswer(pinned); } catch (e) { toastError('读取回答失败：', e); return; }
  }
  try { checkAnswerSource(pinned); } catch (e) { toastError('转交失败：', e); return; }
  const r = answerQuote({ source: pinned.title || (app.agents.get(pinned.run) ? displayName(pinned.run) : 'Agent'), text: v?.text, turn: v?.turn && v.turn < v.turns ? v.turn : 0 });
  if (r.error) { toast(r.error, 'warn'); return; }
  chooseQuoteTarget(r.quote, { ctx: pinned.ctx || app.ui.ctx, exclude: pinned.terminal, x, y, anchor, title: '转给哪个 Agent' });
}

// tables: only the answer's tables (FT41-01, 「查看回答里的表格」).
// turn / prompt pick an earlier turn (FT93-01, a conclusion's jump); none is the latest.
// hit: a session full-text match in that turn (FT10-02); the layer opens
// scrolled to it, the hit marked.
export async function openAnswer(src, { tables = false, turn, prompt, hit = null, caseSensitive = false } = {}) {
  const pinned = pinSource(src);
  let v;
  try { v = await readAnswer(pinned, { turn, prompt }); } catch (e) { toastError('读取回答失败：', e); return; }
  const found = tables ? answerTables(v.text) : null;
  if (found && !found.length) { toast(v.text ? '最近一条回答里没有表格' : '这一轮还没有回答', 'warn'); return; }
  let ctl;
  // Each turn is shown with its links probed, so nothing underlines late.
  const prepare = async (view) => ({ view, link: await linkContext(pinned, [view.text, ...view.process.map((it) => it.text || '')], () => ctl?.close(null)) });
  let cur = await prepare(v);
  try { checkAnswerSource(pinned, { allowFloating: true }); } catch (e) { toastError('读取回答失败：', e); return; }
  const link = cur.link;
  const title = pinned.title || (app.agents.get(pinned.run) ? displayName(pinned.run) : '');
  if (found) {
    const body = h('div.answer', ...found.map((t) => tableView(t, (c) => inlineNodes(c, link))));
    await modal({ title: `回答里的表格（${found.length}）${title ? ' · ' + title : ''}`, body, init: (c) => { ctl = c; c.box.classList.add('answer-dialog'); } });
    return;
  }
  const body = h('div.answer');
  const titleOf = (view) => `${view.turn && view.turn < view.turns ? `第 ${view.turn} 轮回答` : '本轮回答'}${title ? ' · ' + title : ''}`;
  // Stepping keeps the shown turn until the next one is ready (no loading
  // state); the turn before the shown one is fetched ahead.
  const fetchTurn = turnCache((n) => readAnswer(pinned, { turn: n }).then(prepare), (p) => p.view.turn >= p.view.turns);
  const prefetch = (view) => { if (view.turn > 1) fetchTurn(view.turn - 1).catch(() => {}); };
  let seq = 0;
  const go = async (n) => {
    if (!n || n < 1 || n > cur.view.turns || n === cur.view.turn) return;
    clearHit();
    const mine = ++seq;
    let next;
    try { next = await fetchTurn(n); } catch (e) { if (mine === seq) toastError('读取这一轮回答失败：', e); return; }
    if (mine !== seq || !ctl) return;
    const nav = document.activeElement?.dataset?.nav;
    cur = next;
    show();
    body.closest('.body')?.scrollTo(0, 0);
    const again = body.querySelector(`[data-nav="${nav}"]:not(:disabled)`) || body.querySelector('[data-nav]:not(:disabled)');
    if (nav && again) again.focus();
    prefetch(cur.view);
  };
  const keep = async (button) => {
    const view = cur.view, part = selectedPart(body);
    try {
      checkAnswerSource(pinned, { allowFloating: true });
      const l = await answerApi(pinned).addConclusion(pinned.run, { turn: view.turn, prompt: view.prompt.nativeId, at: view.at || undefined, question: view.prompt.by === 'argo' ? autoLabel(view.prompt) : view.prompt.text || '', text: part || view.text, part: !!part });
      toast(`${part ? '已把选中部分记为结论' : '已记为结论'}（共 ${l.items.length} 条）`);
      if (pinned.hostID === activeHostID()) bus.emit('agent-conclusions', { run: pinned.run, items: l.items });
      if (button.isConnected) button.replaceChildren(icon('check'), '已记为结论');
    } catch (e) { toastError('记为结论失败：', e); }
  };
  const show = () => {
    const view = cur.view;
    const keepBtn = h('button.btn.answer-keep', {
      type: 'button', hidden: !!pinned.session, disabled: !view.text || !view.prompt?.nativeId || !view.turn,
      title: '把这一轮回答记为结论；先选中回答里的一段文字，就只记选中部分',
      onclick: (e) => keep(e.currentTarget),
    }, icon('pin'), selectedPart(body) ? '记选中部分' : '记为结论');
    const copy = h('button.btn.answer-copy', { type: 'button', disabled: !view.text, onclick: () => copyText(view.text, '已复制回答 Markdown') }, icon('copy'), '复制 Markdown');
    const forward = h('button.btn.answer-forward', { type: 'button', disabled: !view.text, title: '把这条回答作为引用放进另一个 Agent 的输入框；不会自动发送',
      onclick: (e) => { const r = e.currentTarget.getBoundingClientRect(); ctl?.close(null); void forwardAnswer(pinned, { view, x: r.left, y: r.bottom }); } }, icon('send'), '转给其他 Agent…');
    const nav = view.turns > 1 ? h('div.answer-nav', { role: 'group', 'aria-label': '切换回合' },
      h('button.btn.sm', { type: 'button', 'data-nav': 'prev', disabled: view.turn <= 1, title: '上一轮 (←)', onclick: () => go(view.turn - 1) }, '上一轮'),
      h('span.answer-turn', { 'aria-live': 'polite' }, `${view.turn}/${view.turns}`),
      h('button.btn.sm', { type: 'button', 'data-nav': 'next', disabled: view.turn >= view.turns, title: '下一轮 (→)', onclick: () => go(view.turn + 1) }, '下一轮')) : null;
    const note = !view.text || view.final ? null
      : view.turn < view.turns ? '这一轮在这段回答之后还有步骤，这是它最后一段回答' : 'Agent 还在继续，这是目前最后一段回答';
    body.replaceChildren(...[
      h('div.answer-head', promptLine(view.prompt), nav, keepBtn, copy, forward),
      view.process.length ? h('details.answer-process', h('summary', processSummary(view.process)), ...view.process.map((it, i) => processItem(it, cur.link, i))) : null,
      note ? h('div.answer-note', note) : null,
      view.text ? h('div.answer-body.md', ...renderMarkdown(view.text, cur.link)) : h('p.answer-empty', '这一轮还没有回答')].filter(Boolean));
    const head = ctl?.box.querySelector('header h2');
    if (head) head.textContent = titleOf(view);
  };
  show();
  // 「记为结论」 says whether it keeps only the selected part.
  const onSelection = () => {
    const btn = body.querySelector('.answer-keep');
    if (!btn || btn.disabled) return;
    const label = selectedPart(body) ? '记选中部分' : '记为结论';
    if (btn.lastChild?.textContent !== label) btn.replaceChildren(icon('pin'), label);
  };
  const onKey = (e) => {
    if (e.altKey || e.ctrlKey || e.metaKey || e.shiftKey || e.isComposing || /^(INPUT|TEXTAREA|SELECT)$/.test(e.target.tagName)) return;
    if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') { e.preventDefault(); go(cur.view.turn + (e.key === 'ArrowLeft' ? -1 : 1)); }
  };
  document.addEventListener('selectionchange', onSelection);
  const at = hit ? locateHit(cur.view, hit, { caseSensitive }) : null;
  if (hit && !at) toast('这一轮里没有找到那条消息，已打开这一轮', 'warn');
  await modal({ title: titleOf(cur.view), body, init: (c) => {
    ctl = c; c.box.classList.add('answer-dialog'); c.box.addEventListener('keydown', onKey); prefetch(cur.view);
    if (at) requestAnimationFrame(() => revealHit(body, at, caseSensitive));
  } });
  ctl = null;
  clearHit();
  document.removeEventListener('selectionchange', onSelection);
}

// FT10-02: revealHit opens the part locateHit found (unfolding the process
// for one of its messages), scrolls the layer to the first occurrence of the
// hit there and marks it: a CSS highlight where the engine has one, the
// part's outline always.
function revealHit(body, at, caseSensitive) {
  const el = at.where === 'prompt' ? body.querySelector('.answer-prompt')
    : at.where === 'answer' ? body.querySelector('.answer-body')
      : body.querySelector(`.answer-process [data-item="${at.index}"]`);
  if (!el) return false;
  const fold = el.closest('details');
  if (fold) fold.open = true;
  el.classList.add('answer-hit');
  const range = textRange(el, at.term, caseSensitive);
  const box = body.closest('.body') || body;
  const rect = (range || el).getBoundingClientRect();
  box.scrollTop += rect.top - box.getBoundingClientRect().top - box.clientHeight / 3;
  if (range && globalThis.CSS?.highlights && globalThis.Highlight) CSS.highlights.set('answer-hit', new Highlight(range));
  return true;
}

function clearHit() { globalThis.CSS?.highlights?.delete('answer-hit'); }

// textRange is the first occurrence of term in el's text, across inline
// elements (a hit half in **bold**), or null.
function textRange(el, term, caseSensitive) {
  const fold = (s) => (caseSensitive ? s : s.toLowerCase());
  const skip = (n) => {
    for (let cur = n?.parentNode; cur && cur !== el; cur = cur.parentNode) {
      const tag = String(cur.tagName || cur.localName || '').toLowerCase();
      if (tag === 'annotation' || tag === 'annotation-xml' || tag === 'button') return true;
    }
    return false;
  };
  const walk = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
  const nodes = [];
  let all = '';
  for (let n = walk.nextNode(); n; n = walk.nextNode()) {
    if (skip(n)) continue;
    nodes.push({ n, at: all.length });
    all += n.data;
  }
  const start = fold(all).indexOf(fold(term));
  if (start < 0) return null;
  const end = start + term.length;
  const place = (i, isEnd) => {
    const k = nodes.findLastIndex((x) => (isEnd ? x.at < i : x.at <= i));
    return k < 0 ? null : [nodes[k].n, i - nodes[k].at];
  };
  const a = place(start, false), b = place(end, true);
  if (!a || !b) return null;
  const range = document.createRange();
  range.setStart(...a);
  range.setEnd(...b);
  return range;
}

// promptLine is the turn's message: the user's own, or Argo's automatic one
// (FT50-01) shown by its label.
function promptLine(p) {
  if (p?.by === 'argo') return h('div.answer-prompt', { title: p.error || '' }, h('span.argo-tag', autoLabel(p)));
  return p ? h('div.answer-prompt', { title: p.text }, h('span.answer-you', '你'), oneLine(p.text)) : h('div.answer-prompt');
}

// selectedPart is the text the user selected inside the shown answer, or ''.
function selectedPart(body) {
  const sel = document.getSelection();
  const answer = body.querySelector('.answer-body');
  if (!sel || sel.isCollapsed || !answer || !answer.contains(sel.anchorNode) || !answer.contains(sel.focusNode)) return '';
  return sel.toString().trim();
}

// FT76-01 「查看计划」: the plan a waiting ExitPlanMode call asks to approve,
// read again from the native record by its call id, in the same Markdown
// layer. Approval stays in the terminal (D69): the layer only leads there.
// src: { run, ws, terminal, ctx, plan, toTerminal }.
export async function openPlan(src) {
  const pinned = pinSource(src);
  let v;
  try {
    checkAnswerSource(pinned, { allowFloating: true });
    v = await answerApi(pinned).agentPlan(pinned.run, pinned.plan);
    checkAnswerSource(pinned, { allowFloating: true });
  } catch (e) { toastError('读取计划失败：', e); return; }
  let ctl;
  const link = await linkContext(pinned, [v.text], () => ctl?.close(null));
  try { checkAnswerSource(pinned, { allowFloating: true }); } catch (e) { toastError('读取计划失败：', e); return; }
  const title = app.agents.get(pinned.run) ? displayName(pinned.run) : '';
  const copy = h('button.btn.answer-copy', { type: 'button', onclick: () => copyText(v.text, '已复制计划 Markdown') }, icon('copy'), '复制 Markdown');
  const body = h('div.answer',
    h('div.answer-head', h('div.answer-prompt', '等你批准这份计划；批准、拒绝或修改都在终端里'), copy),
    h('div.answer-body.md', ...renderMarkdown(v.text, link)));
  await modal({ title: title ? `计划 · ${title}` : '计划', body,
    buttons: pinned.terminal ? [{ label: '去终端批准', primary: true, onClick: () => {
      try { checkAnswerSource(pinned, { allowFloating: true }); pinned.toTerminal?.(); } catch (e) { toastError('无法切到终端：', e); }
    } }] : [],
    init: (c) => { ctl = c; c.box.classList.add('answer-dialog'); } });
}

// Links in a layer's Markdown: local paths that exist and commit ids loomd
// confirms (FT80-01), probed before the layer opens so nothing underlines late.
async function linkContext(src, texts, close) {
  const hostID = src.hostID || activeHostID();
  const sameWs = hostID === activeHostID() && src.ws === app.wsId;
  const info = sameWs ? app.terms.get(src.terminal) : null;
  const cwd = info?.cwdNow || info?.cwd || '';
  const run = info?.agent?.run;
  const commitSrc = { hostID, ws: src.ws, dir: cwd, ctx: src.ctx, leave: close, ...(run ? { run } : {}) };
  const [routes, commits] = sameWs
    ? await Promise.all([probePaths(texts, cwd, src, hostID), probeCommits(commitSrc, texts.flatMap((t) => findCommitTokens(t).map((c) => c.text)))])
    : [new Map(), new Map()];
  const remoteHost = info?.remote?.host || '';
  return {
    cwd,
    ctx: sameWs ? (src.ctx || undefined) : undefined,
    key: sameWs && src.terminal ? 'terminal:' + src.terminal : undefined,
    hostID,
    remoteHost,
    leave: close,
    routes,
    commits,
    commitSrc,
    open: (file) => { close(); openLocalPath({ hostID, ws: src.ws, terminal: src.terminal, ctx: src.ctx, ...file }); },
  };
}

// The menu and palette copy runs inside the click: WebKit refuses a clipboard
// write after an await, so the text goes to the clipboard as a promise.
export async function copyAnswer(source) {
  const src = pinSource(typeof source === 'string' ? { run: source, ws: app.wsId } : source);
  const text = readAnswer(src).then((v) => { if (!v.text) throw new Error('这一轮还没有回答'); return v.text; });
  try { await copyLater(text); toast('已复制回答 Markdown'); }
  catch (e) { toastError('复制回答失败：', e); }
}


const oneLine = (s) => String(s || '').replace(/\s+/g, ' ').trim();

async function probePaths(texts, cwd, src, hostID = src.hostID || activeHostID()) {
  const routes = new Map();
  const files = new Set();
  for (const text of texts) for (const seg of pathSegments(text, cwd, app.home)) if (seg.abs) files.add(seg.abs);
  const list = [...files].slice(0, MAX_PROBES);
  if (!list.length) return routes;
  const found = await pathRoutes(list.map((path) => ({ hostID, ws: src.ws, terminal: src.terminal, path })));
  list.forEach((path, i) => { if (found[i]) routes.set(path, found[i]); });
  return routes;
}

function processItem(it, link, i) {
  if (it.type === 'steps') {
    return h('ul.answer-steps', ...(it.steps || []).map((s) => h('li', { title: s.Text }, h('span.answer-tool', s.Role), ' ', oneLine(s.Text))));
  }
  return h('div.answer-msg', { dataset: { item: String(i) } }, h('div.answer-role', it.role === 'user' ? '你' : it.label || 'Agent'), h('div.md', ...renderMarkdown(it.text || '', link)));
}

// Feature modules turn spans of plain answer text into links (FT80-02: a
// bare 「!1651」 MR number). fn(text, {cwd, ctx}) → [{start, end, title,
// open(ev)}]; overlapping or broken results are dropped.
const textLinkers = [];
export function registerAnswerTextLinks(fn) { textLinkers.push(fn); }
function linkedText(text, link) {
  const spans = [];
  for (const fn of textLinkers) {
    try { spans.push(...(fn(text, { cwd: link.cwd, ctx: link.ctx }) || [])); } catch (e) { reportError(e); }
  }
  spans.sort((a, b) => a.start - b.start);
  const out = [];
  let at = 0;
  for (const sp of spans) {
    if (!Number.isInteger(sp.start) || !(sp.end > sp.start) || sp.start < at || sp.end > text.length) continue;
    if (sp.start > at) out.push(...timeNodes(text.slice(at, sp.start)));
    out.push(h('a.answer-link', { href: '#', title: sp.title || '', onclick: (e) => { e.preventDefault(); sp.open(e); } }, text.slice(sp.start, sp.end)));
    at = sp.end;
  }
  if (at < text.length || !out.length) out.push(...timeNodes(text.slice(at)));
  return out;
}

// Text nodes only; local paths that exist become links through the same
// route as a terminal path link, confirmed commit ids open the commit menu,
// zoned times get a hover hint (FT91-01).
function withPaths(text, link) {
  return pathSegments(text, link.cwd, app.home).flatMap((seg) => {
    const route = seg.abs && link.routes.get(seg.abs);
    if (!route) return withCommits(seg.text, link);
    return h('a.answer-path', { href: '#', title: `${route === 'preview' ? '预览' : '在代码区打开'} ${seg.abs}`,
      onclick: (e) => { e.preventDefault(); link.open({ path: seg.abs, line: seg.line, column: seg.col }); } }, seg.text);
  });
}

function withCommits(text, link) {
  const out = [];
  let at = 0;
  for (const t of link.commits.size ? findCommitTokens(text) : []) {
    const c = link.commits.get(t.text);
    if (!c) continue;
    if (t.start > at) out.push(...linkedText(text.slice(at, t.start), link));
    out.push(h('a.answer-commit', { href: '#', title: `${commitHint(c)}，单击打开菜单`,
      onclick: (e) => { e.preventDefault(); openCommitMenu(c, e, link.commitSrc, () => e.target.focus()); } }, t.text));
    at = t.end;
  }
  if (at < text.length || !out.length) out.push(...linkedText(text.slice(at), link));
  return out;
}

function answerLinkHint(href, link) {
  const mac = typeof isMac === 'boolean' ? isMac : false;
  if (link?.remoteHost && typeof isLoopbackUrl === 'function' && isLoopbackUrl(href)) {
    return remoteLinkHint(link.remoteHost, { mac });
  }
  return typeof terminalLinkHint === 'function'
    ? terminalLinkHint({ native: typeof inNativeShell === 'function' ? inNativeShell() : false, mac, swap: !!app.settings?.browserLinkSwap })
    : '';
}

function answerPointerSelectionOn(e, el) {
  if (!e || !(e.detail > 0)) return false;
  const sel = typeof document !== 'undefined' && typeof document.getSelection === 'function' ? document.getSelection() : null;
  if (!sel || sel.isCollapsed || !String(sel.toString?.() || '').trim()) return false;
  if (el && typeof sel.containsNode === 'function') return sel.containsNode(el, true);
  return true;
}

function answerExternalLink(href, children, link, cls = '') {
  const title = answerLinkHint(href, link);
  return h(cls ? `a.${cls}` : 'a', {
    href,
    rel: 'noopener noreferrer',
    target: '_blank',
    ...(title ? { title } : {}),
    onauxclick: (e) => {
      if (e?.button === 1) e.preventDefault?.();
    },
    onclick: (e) => {
      if (answerPointerSelectionOn(e, e?.currentTarget)) {
        e?.preventDefault?.();
        return;
      }
      if (typeof handleTerminalLink === 'function') {
        const handled = handleTerminalLink(href, e, {
          native: typeof inNativeShell === 'function' ? inNativeShell() : false,
          mac: typeof isMac === 'boolean' ? isMac : false,
          swap: !!app.settings?.browserLinkSwap,
          ctx: link?.ctx,
          key: link?.key,
          hostID: link?.hostID,
          remoteHost: link?.remoteHost || '',
          onArgo: link?.leave,
        });
        if (handled === true) return;
        if (handled === false) {
          e?.preventDefault?.();
          return;
        }
      }
      e?.preventDefault?.();
      openExternal(href);
    },
  }, ...children);
}

function inlineNodes(nodes, link, inLink = false) {
  return nodes.flatMap((n) => {
    switch (n.type) {
      case 'code': {
        const codeUrl = inLink ? '' : safeCodeHttpUrl(n.text);
        if (codeUrl) return [answerExternalLink(codeUrl, [h('code', n.text)], link, 'chat-code-link')];
        return [h('code', ...withPaths(n.text, link))];
      }
      case 'math':
        return [typeof renderMathInlineNode === 'function'
          ? renderMathInlineNode(n.text, { display: !!n.display, inLink })
          : h(n.display ? 'span.sv-math-inline-display' : 'span.sv-math-inline', { dataset: { tex: n.text } }, h('code', n.text))];
      case 'strong': return [h('strong', ...inlineNodes(n.children, link, inLink))];
      case 'em': return [h('em', ...inlineNodes(n.children, link, inLink))];
      case 'link': return [answerExternalLink(n.href, inlineNodes(n.children, link, true), link)];
      default: return withPaths(n.text, link);
    }
  });
}

function renderMarkdown(text, link) {
  return parseMarkdown(text).map(function block(b) {
    switch (b.type) {
      case 'code': {
        if (typeof tryRenderFencedMathBlock === 'function') {
          const mathNode = tryRenderFencedMathBlock(b, { buildFallbackCodeBlock: () => h('pre.md-code', h('code', b.text)) });
          if (mathNode) return mathNode;
        }
        return h('pre.md-code', h('code', b.text));
      }
      case 'math':
        return typeof renderMathBlockNode === 'function'
          ? renderMathBlockNode(b.text, { unclosed: !!b.unclosed })
          : h('pre.md-code', h('code', b.text));
      case 'heading': return h(`div.md-h.md-h${Math.min(b.level, 4)}`, { role: 'heading', 'aria-level': String(Math.min(b.level + 2, 6)) }, ...inlineNodes(b.inline, link));
      case 'list': return h(b.ordered ? 'ol' : 'ul', b.ordered && b.start !== 1 ? { start: String(b.start) } : {}, ...b.items.map((it) => h('li', ...inlineNodes(it, link))));
      case 'quote': return h('blockquote', ...b.blocks.map(block));
      case 'table': return tableView(b, (c) => inlineNodes(c, link));
      case 'rule': return h('hr');
      default: return h('p', ...inlineNodes(b.inline, link));
    }
  });
}
