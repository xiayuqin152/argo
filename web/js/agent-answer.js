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
import { highlight } from './highlight-model.js';
import { isDiffLanguage, isMermaidLanguage, parseDiffLines } from './chat-code-model.js';
import { renderChatMermaidBlock, openCodeZoomModal } from './chat-mermaid.js';
import { renderMathBlockNode, renderMathInlineNode, tryRenderFencedMathBlock } from './chat-math.js';
import { chatSourceFile } from './chat-source-links-model.js';
import { autoLabel } from './agentrail-model.js';
import { answerable, pathSegments, extractAnswerPathCandidates, processSummary, processNeedsImages, answerTables, turnCache, locateHit } from './agent-answer-model.js';
import { tableView } from './table-view.js';
import { copyText, copyLater } from './clipboard.js';
import { findCommitTokens, probeCommits, openCommitMenu, commitHint } from './commit-links.js';
import { timeNodes } from './time-hints.js';
import { answerQuote } from './quote-model.js';
import { chooseQuoteTarget } from './quote-to.js';
import { messageImages } from './images.js';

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
export async function readAnswer(src, pick = {}, { images = false } = {}) {
  checkAnswerSource(src, { allowFloating: true });
  const client = answerApi(src);
  const v = src.session && !src.run?.startsWith('unmanaged:')
    ? await client.sessionAnswer(src.session.id, {
        ws: src.ws,
        engine: src.session.engine,
        ...(src.session.source ? { source: src.session.source } : {}),
        external: src.external ? '1' : undefined,
        ...(images ? { images: true } : {}),
      })
    : await client.agentAnswer(src.run, { ...pick, session: src.session?.id, ...(images ? { images: true } : {}) });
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
  let hitFrame = 0;
  const cancelHitFrame = () => {
    if (hitFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(hitFrame);
    }
    hitFrame = 0;
  };
  const go = async (n) => {
    if (!n || n < 1 || n > cur.view.turns || n === cur.view.turn) return;
    cancelHitFrame();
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
  // Process images are fetched only when the folded process is opened and the
  // compact read retained metadata without data. The request stays bound to
  // the modal's pinned host/workspace/session and this exact turn.
  const answerPick = (view) => {
    if (view?.prompt?.nativeId) return { prompt: view.prompt.nativeId };
    if (view?.turn > 0) return { turn: view.turn };
    return {};
  };
  const loadProcessMedia = async (procEl, entry) => {
    const { view } = entry;
    const current = () => ctl && cur === entry && procEl.isConnected && procEl.open;
    if (!current() || procEl.hasAttribute('aria-busy') || !processNeedsImages(view)
        || !procEl.querySelector('.answer-image-pending')) return;
    procEl.setAttribute('aria-busy', 'true');
    try {
      const full = await readAnswer(pinned, answerPick(view), { images: true });
      if (!current()) return;
      const id = view.prompt?.nativeId;
      const sameTurn = id ? id === full.prompt?.nativeId
        : view.turn === full.turn && view.turns === full.turns && view.prompt?.at === full.prompt?.at;
      if (!sameTurn || view.at !== full.at || view.text !== full.text) throw new Error('回答已更新，请重新打开');
      // Only fill the thumbnails. Preserve the user's selection, search hit,
      // and disclosure focus, and keep image data out of the turn cache.
      const updates = [];
      for (const [i, item] of view.process.entries()) {
        if (!item.images?.some(img => !img.data)) continue;
        const fresh = full.process[i];
        if (!fresh || item.id !== fresh.id || item.at !== fresh.at || item.role !== fresh.role
            || item.text !== fresh.text || item.images.length !== fresh.images?.length
            || item.images.some((img, j) => img.type !== fresh.images[j]?.type || !fresh.images[j]?.data)) {
          throw new Error('过程记录已更新，请重新打开');
        }
        const slot = procEl.querySelector(`[data-item="${i}"] .answer-image-pending`);
        if (slot) updates.push([slot, processImages(fresh.images, entry.link, pinned)]);
      }
      for (const [slot, images] of updates) slot.replaceWith(images);
    } catch (e) {
      if (current()) toastError('读取过程图片失败，重新展开可重试。', e);
    } finally {
      procEl.removeAttribute('aria-busy');
    }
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
    const entry = cur;
    const proc = view.process.length ? h('details.answer-process', {
      ontoggle: () => { if (proc.open) void loadProcessMedia(proc, entry); },
    }, h('summary', processSummary(view.process)), ...view.process.map((it, i) => processItem(it, cur.link, i, pinned))) : null;
    body.replaceChildren(...[
      h('div.answer-head', promptLine(view.prompt), nav, keepBtn, copy, forward),
      proc,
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
    if (at) {
      const hitSeq = seq;
      hitFrame = requestAnimationFrame(() => {
        hitFrame = 0;
        if (!ctl || seq !== hitSeq || body.isConnected === false) return;
        revealHit(body, at, caseSensitive);
      });
    }
  } });
  ctl = null;
  cancelHitFrame();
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
  const content = at.where === 'process' ? (el.querySelector?.(':scope > .md') || el) : el;
  const range = textRange(content, at.term, caseSensitive);
  let mathHit = null;
  if (!range && at.term && typeof content.querySelectorAll === 'function') {
    const needle = caseSensitive ? at.term : at.term.toLowerCase();
    for (const mEl of content.querySelectorAll('[data-tex]')) {
      const tex = String(mEl.dataset?.tex || '');
      if ((caseSensitive ? tex : tex.toLowerCase()).includes(needle)) {
        mEl.classList.add('chat-math-hit');
        mathHit ||= mEl;
      }
    }
  }
  const box = body.closest('.body') || body;
  const rect = (range || mathHit || el).getBoundingClientRect();
  box.scrollTop += rect.top - box.getBoundingClientRect().top - box.clientHeight / 3;
  if (range && globalThis.CSS?.highlights && globalThis.Highlight) CSS.highlights.set('answer-hit', new Highlight(range));
  return true;
}

function clearHit() { globalThis.CSS?.highlights?.delete('answer-hit'); }

// textRange is the first occurrence of term in el's text, across inline
// elements (a hit half in **bold**), or null.
function textRange(el, term, caseSensitive) {
  if (!term) return null;
  const skip = (n) => {
    for (let cur = n?.parentNode; cur && cur !== el; cur = cur.parentNode) {
      if (cur.hidden) return true;
      const tag = String(cur.tagName || cur.localName || '').toLowerCase();
      if (tag === 'annotation' || tag === 'annotation-xml' || tag === 'button' || tag === 'svg' || tag === 'math' || tag === 'style' || tag === 'script') return true;
      if (cur.classList?.contains?.('sv-math-block')
        || cur.classList?.contains?.('sv-math-inline')
        || cur.classList?.contains?.('sv-math-inline-display')
        || cur.classList?.contains?.('sv-code-head')
        || cur.classList?.contains?.('sv-mermaid-diagram')
        || cur.classList?.contains?.('answer-you')
        || cur.classList?.contains?.('answer-role')
        || cur.classList?.contains?.('argo-tag')) return true;
    }
    return false;
  };
  const walk = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
  const nodes = [];
  let all = '';
  for (let n = walk.nextNode(); n; n = walk.nextNode()) {
    if (!n.data || skip(n)) continue;
    nodes.push({ n, at: all.length });
    all += n.data;
  }
  let start = -1;
  let end = -1;
  if (caseSensitive) {
    start = all.indexOf(term);
    if (start < 0) return null;
    end = start + term.length;
  } else {
    const needle = term.toLowerCase();
    if (!needle) return null;
    let folded = '';
    const origStart = [];
    const origEnd = [];
    for (let i = 0; i < all.length;) {
      const cp = all.codePointAt(i);
      const step = cp > 0xffff ? 2 : 1;
      const ch = all.slice(i, i + step);
      const low = ch.toLowerCase();
      for (let k = 0; k < low.length; k++) {
        origStart.push(i);
        origEnd.push(i + step);
      }
      folded += low;
      i += step;
    }
    const fIdx = folded.indexOf(needle);
    if (fIdx < 0) return null;
    start = origStart[fIdx];
    end = origEnd[fIdx + needle.length - 1];
  }
  if (!(start >= 0 && end > start && end <= all.length)) return null;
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
  for (const text of texts) {
    if (typeof extractAnswerPathCandidates === 'function') {
      for (const abs of extractAnswerPathCandidates(text, cwd, app.home)) files.add(abs);
    } else {
      for (const seg of pathSegments(text, cwd, app.home)) if (seg.abs) files.add(seg.abs);
    }
  }
  const list = [...files].slice(0, MAX_PROBES);
  if (!list.length) return routes;
  const found = await pathRoutes(list.map((path) => ({ hostID, ws: src.ws, terminal: src.terminal, path })));
  list.forEach((path, i) => { if (found[i]) routes.set(path, found[i]); });
  return routes;
}

function processImages(images, link, pinned) {
  if (!Array.isArray(images) || !images.length) return null;
  const file = { hostID: link?.hostID || pinned?.hostID, ws: pinned?.ws, ctx: pinned?.ctx, cwd: link?.cwd || '', home: app.home };
  if (images.every(img => img.data)) {
    const box = messageImages('', images, file);
    if (box.childNodes.length) return box;
    return h('span.answer-image-count', '图片格式不可用');
  }
  return h('div.message-images.answer-image-pending', { role: 'group', 'aria-label': `图片 ${images.length} 张` },
    h('span.answer-image-count', `图片 ${images.length} 张`));
}

function processItem(it, link, i, pinned = null) {
  if (it.type === 'steps') {
    return h('ul.answer-steps', ...(it.steps || []).map((s) => h('li', { title: s.Text }, h('span.answer-tool', s.Role), ' ', oneLine(s.Text))));
  }
  return h('div.answer-msg', { dataset: { item: String(i) } },
    h('div.answer-role', it.role === 'user' ? '你' : it.label || 'Agent'),
    h('div.md', ...renderMarkdown(it.text || '', link)),
    processImages(it.images, link, pinned));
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

const ANSWER_HL_CLASS = { kw: 'hl-kw', str: 'hl-str', num: 'hl-num', com: 'hl-com', tag: 'hl-tag', attr: 'hl-attr' };
const ANSWER_TASK_RE = /^\[([ xX])\]\s+/;
const ANSWER_CALLOUT_LABELS = {
  note: '备注',
  tip: '提示',
  important: '重要',
  warning: '警告',
  caution: '注意',
};

function buildAnswerHighlightedCode(text, lang) {
  const src = String(text ?? '');
  if (typeof isDiffLanguage === 'function' && isDiffLanguage(lang) && typeof parseDiffLines === 'function') {
    const rows = parseDiffLines(src);
    return h('code.sv-diff-code', ...rows.map((row) => h(`span.sv-diff-line.sv-diff-${row.kind}`, row.text + '\n')));
  }
  if (typeof highlight === 'function' && lang) {
    const tokens = highlight(src, lang);
    if (tokens.length > 1 || (tokens.length === 1 && tokens[0].c)) {
      const code = h('code');
      for (let i = 0; i < tokens.length; i++) {
        const tok = tokens[i];
        if (tok.c) code.append(h(`span.${ANSWER_HL_CLASS[tok.c] || ('hl-' + tok.c)}`, tok.t));
        else code.append(document.createTextNode(tok.t));
      }
      return code;
    }
  }
  return h('code', src);
}

function buildAnswerCodeBlock(b) {
  const lang = String(b.lang || '').trim();
  const text = String(b.text ?? '');
  if (typeof icon !== 'function' || typeof copyText !== 'function') {
    return h('pre.md-code', buildAnswerHighlightedCode(text, lang));
  }
  const copy = h('button.icon-btn.sv-copy', {
    type: 'button',
    title: '复制代码',
    'aria-label': '复制代码',
    onclick: () => copyText(text, '已复制代码'),
  }, icon('copy'));
  const zoom = typeof openCodeZoomModal === 'function'
    ? h('button.icon-btn.sv-code-zoom', {
        type: 'button',
        title: '放大查看代码',
        'aria-label': '放大查看代码',
        onclick: () => openCodeZoomModal({
          text,
          lang,
          buildCodeNode: () => buildAnswerHighlightedCode(text, lang),
          copyValue: (v, msg) => copyText(v, msg),
          flashCopied: () => {},
        }),
      }, icon('maximize'))
    : null;
  const acts = zoom ? h('div.sv-code-actions', zoom, copy) : h('div.sv-code-actions', copy);
  const head = h('div.sv-code-head', lang ? h('span.sv-lang', lang) : h('span.sv-lang'), acts);
  return h('div.sv-code', head, h('pre.md-code', buildAnswerHighlightedCode(text, lang)));
}

function inlineNodes(nodes, link, inLink = false) {
  return (nodes || []).flatMap((n, idx) => {
    switch (n.type) {
      case 'br': return [h('br')];
      case 'code': {
        const codeUrl = inLink ? '' : safeCodeHttpUrl(n.text);
        if (codeUrl) return [answerExternalLink(codeUrl, [h('code', n.text)], link, 'chat-code-link')];
        if (inLink) return [h('code', n.text)];
        return [h('code', ...withPaths(n.text, link))];
      }
      case 'math':
        return [typeof renderMathInlineNode === 'function'
          ? renderMathInlineNode(n.text, { display: !!n.display, inLink })
          : h(n.display ? 'span.sv-math-inline-display' : 'span.sv-math-inline', { dataset: { tex: n.text } }, h('code', n.text))];
      case 'strong': return [h('strong', ...inlineNodes(n.children, link, inLink))];
      case 'em': return [h('em', ...inlineNodes(n.children, link, inLink))];
      case 'del': return [h('del', ...inlineNodes(n.children, link, inLink))];
      case 'link': {
        const children = inlineNodes(n.children, link, true);
        if (n.relative) {
          const home = typeof app === 'object' ? (app?.home || '') : '';
          const resolved = typeof chatSourceFile === 'function'
            ? chatSourceFile(n.href, { hostID: link?.hostID || '_', ws: '_', ctx: '_', cwd: link?.cwd || '', home }, true)
            : null;
          const route = resolved?.path ? link?.routes?.get?.(resolved.path) : null;
          if (route && typeof link?.open === 'function') {
            return [h('a.answer-path', {
              href: '#',
              title: `${route === 'preview' ? '预览' : '在代码区打开'} ${resolved.path}`,
              onclick: (e) => { e.preventDefault(); link.open({ path: resolved.path, line: resolved.line || 0, column: resolved.column || 0 }); },
            }, ...children)];
          }
          return [h('span', { title: n.href }, ...children)];
        }
        return [answerExternalLink(n.href, children, link)];
      }
      default: {
        let txt = n.text ?? '';
        const prev = idx > 0 ? nodes[idx - 1] : null;
        if (prev && (prev.type === 'br' || (prev.type === 'math' && prev.display)) && txt.startsWith('\n')) txt = txt.slice(1);
        if (idx + 1 < nodes.length && nodes[idx + 1]?.type === 'math' && nodes[idx + 1].display && txt.endsWith('\n')) txt = txt.slice(0, -1);
        if (inLink) return typeof timeNodes === 'function' ? timeNodes(txt) : [document.createTextNode(txt)];
        return withPaths(txt, link);
      }
    }
  });
}

function renderMarkdown(text, link) {
  const renderListItem = (it, blockFn) => {
    if (Array.isArray(it)) return inlineNodes(it, link);
    if (it && Array.isArray(it.blocks)) {
      return it.blocks.flatMap((child, idx) => (idx === 0 && child.type === 'para' ? inlineNodes(child.inline, link) : [blockFn(child)]));
    }
    return [];
  };
  return parseMarkdown(text, { relativeLinks: true }).map(function block(b) {
    switch (b.type) {
      case 'code': {
        const lang = String(b.lang || '').trim();
        if (typeof isMermaidLanguage === 'function' && isMermaidLanguage(lang) && typeof renderChatMermaidBlock === 'function') {
          return renderChatMermaidBlock(b, {
            copyValue: typeof copyText === 'function' ? (v, msg) => copyText(v, msg) : null,
            flashMdCopied: () => {},
          });
        }
        if (typeof tryRenderFencedMathBlock === 'function') {
          const mathNode = tryRenderFencedMathBlock(b, { buildFallbackCodeBlock: () => buildAnswerCodeBlock(b) });
          if (mathNode) return mathNode;
        }
        return buildAnswerCodeBlock(b);
      }
      case 'math':
        return typeof renderMathBlockNode === 'function'
          ? renderMathBlockNode(b.text, { unclosed: !!b.unclosed })
          : h('pre.md-code', h('code', b.text));
      case 'heading': return h(`div.md-h.md-h${Math.min(b.level, 4)}`, { role: 'heading', 'aria-level': String(Math.min(b.level + 2, 6)) }, ...inlineNodes(b.inline, link));
      case 'list': {
        if (!b.ordered && typeof icon === 'function') {
          const getLead = (it) => (Array.isArray(it) ? it : (it?.blocks?.[0]?.type === 'para' ? it.blocks[0].inline : null));
          const taskMatch = (it) => {
            const lead = getLead(it);
            return lead?.[0]?.type === 'text' ? ANSWER_TASK_RE.exec(lead[0].text) : null;
          };
          if (b.items.some((it) => !!taskMatch(it))) {
            return h('ul.sv-task-list', ...b.items.map((it) => {
              const m = taskMatch(it);
              if (!m) return h('li', ...renderListItem(it, block));
              const checked = m[1] !== ' ';
              const lead = getLead(it);
              const restText = lead[0].text.slice(m[0].length);
              const tokens = restText ? [{ type: 'text', text: restText }, ...lead.slice(1)] : lead.slice(1);
              const extraBlocks = !Array.isArray(it) && Array.isArray(it?.blocks) ? it.blocks.slice(1).map(block) : [];
              const bodyTag = extraBlocks.length ? 'div.sv-task-body' : 'span.sv-task-body';
              return h('li.sv-task', { dataset: { checked: String(checked) } },
                h('span.sv-task-box', { role: 'img', 'aria-label': checked ? '已完成' : '未完成' }, checked ? icon('check') : null),
                h(bodyTag, ...inlineNodes(tokens, link), ...extraBlocks));
            }));
          }
        }
        return h(b.ordered ? 'ol' : 'ul', b.ordered && b.start !== 1 ? { start: String(b.start) } : {},
          ...b.items.map((it) => h('li', ...renderListItem(it, block))));
      }
      case 'callout': {
        const kind = b.kind || 'note';
        return h(`aside.md-callout.md-callout-${kind}`, { dataset: { callout: kind } },
          h('div.md-callout-title', ANSWER_CALLOUT_LABELS[kind] || kind.toUpperCase()),
          ...b.blocks.map(block));
      }
      case 'quote': return h('blockquote', ...b.blocks.map(block));
      case 'table': return tableView(b, (c) => inlineNodes(c, link));
      case 'rule': return h('hr');
      default: return h('p', ...inlineNodes(b.inline, link));
    }
  });
}
