// Commit ids as links (FT80-01). A hex word in a terminal or in 「本轮回答」
// is a candidate (linkage.js findCommitTokens); loomd checks the batch in the
// repository of the pane's directory (POST /api/git/objects) and only the
// commits it confirms are drawn, like path links: probed first, then
// underlined, never late. A click opens the commit menu: 审阅这个提交 (refs
// review <sha>^ → <sha>, a root commit against the empty tree), 复制完整提交号
// and the rows optional site modules add through commitMenuExtras. The
// menu is exported for other commit lists (FT87-01).
import { bus } from './util.js';
import { apiFor } from './api.js';
import { activeHostID, normHostID, sameHostID } from './host-client.js';
import { app } from './state.js';
import { contextMenu, toast } from './ui.js';
import { copyText } from './clipboard.js';
import { whenText } from './time-text.js';
import { findCommitTokens } from './linkage.js';

export { findCommitTokens };

export const MAX_COMMITS = 60; // one request, loomd's own bound
const TTL = 15000; // like path routes: a commit made a moment ago shows up soon

// Feature rows of the commit menu: {prepare?(src) → Promise, item(commit, src)
// → {label, icon?, onClick} | null}. prepare runs with the probe, so the
// item can answer synchronously when the menu opens.
export const commitMenuExtras = [];

// src: {hostID?, ws, dir, ctx, run?, leave?} where the commit was shown (run:
// the Agent whose pane or answer it was); leave closes the
// view it was shown in before the review opens. One cache entry per token
// holds the promise of its commit ({sha, base, title, author, time} | null).
const cache = new Map();
const srcHostOf = (src) => src?.hostID || activeHostID();
const keyOf = (src, token) => `${normHostID(srcHostOf(src))}\0${src.ws}\0${src.dir}\0${src.run || ''}\0${token}`;

// probeCommits → Map(token → commit) of the tokens that are commits there;
// one request for the ones not answered in the last TTL. A failed check
// draws no links: the text stays plain.
export async function probeCommits(src, tokens) {
  if (!src?.ws || !src.dir) return new Map();
  const hostID = srcHostOf(src);
  const pinnedSrc = src.hostID ? src : { ...src, hostID };
  const now = Date.now();
  // Hex words keep coming in a long session: drop the expired answers.
  if (cache.size > 2000) for (const [k, c] of cache) if (now - c.at >= TTL) cache.delete(k);
  const want = [...new Set(tokens)];
  const fresh = want.filter((t) => { const c = cache.get(keyOf(pinnedSrc, t)); return !c || now - c.at >= TTL; }).slice(0, MAX_COMMITS);
  if (fresh.length) {
    // FT175-01: with the Agent's run, loomd also asks the repositories it
    // worked in when the directory is in none (a workspace root).
    const req = apiFor(hostID).gitObjects({ ws: pinnedSrc.ws, dir: pinnedSrc.dir, tokens: fresh, ...(pinnedSrc.run ? { run: pinnedSrc.run } : {}) })
      .then((v) => new Map((v?.commits || []).map((c) => [c.token, c])), () => new Map());
    for (const t of fresh) cache.set(keyOf(pinnedSrc, t), { at: now, p: req.then((m) => m.get(t) || null) });
  }
  const prepared = Promise.all(commitMenuExtras.map((x) => Promise.resolve(x.prepare?.(pinnedSrc)).catch(() => null)));
  const found = await Promise.all(want.map((t) => cache.get(keyOf(pinnedSrc, t))?.p || null));
  await prepared;
  const out = new Map();
  want.forEach((t, i) => { if (found[i]) out.set(t, found[i]); });
  return out;
}

const short = (sha) => sha.slice(0, 9);
// The hover: short title and the author time in the page's clock.
export const commitHint = (c) => `${short(c.sha)} ${c.title}${c.author ? ` · ${c.author}` : ''}${c.time ? ` · ${whenText(c.time)}` : ''}`;

export function commitMenuItems(commit, src) {
  const hostID = srcHostOf(src);
  return [
    { header: `${short(commit.sha)} ${commit.title}`, title: `${commit.sha}\n${commit.author} · ${commit.time}` },
    src?.ctx ? { label: '审阅这个提交', icon: 'diff', onClick: () => {
      if (!sameHostID(hostID, activeHostID()) || (src.ws && src.ws !== app.wsId)) {
        toast('已切换到其他主机或工作区，请切回原工作区后再审阅提交', 'warn');
        return;
      }
      src.leave?.();
      bus.emit('commit-review', { ctx: src.ctx, dir: src.dir, commit });
    } } : null,
    { label: '复制完整提交号', icon: 'copy', onClick: () => copyText(commit.sha, '已复制完整提交号') },
    ...commitMenuExtras.map((x) => { try { return x.item(commit, src); } catch { return null; } }),
  ].filter(Boolean);
}

// focusBack gives the keyboard back to the terminal after Escape or an action.
export function openCommitMenu(commit, ev, src, focusBack) {
  const x = Number.isFinite(ev?.clientX) ? ev.clientX : 8, y = Number.isFinite(ev?.clientY) ? ev.clientY : 8;
  const el = contextMenu(x, y, commitMenuItems(commit, src), { label: '提交操作' });
  const base = el._restore;
  el._restore = (reason) => {
    if ((reason === 'escape' || reason === 'action') && focusBack) { try { focusBack(); return; } catch { /* closed */ } }
    base?.(reason);
  };
}

// terminalCommitLinks: the promise of the xterm links of the confirmed
// commits on a row, null without candidates (the row stays synchronous).
// cells maps offsets of text to buffer cells; onRow keeps the hovered row's.
export function terminalCommitLinks(pane, text, cells, onRow) {
  const toks = findCommitTokens(text).filter(onRow);
  if (!toks.length) return null;
  const run = pane.agent?.run || pane.info.agent?.run;
  const src = { hostID: pane.hostID || activeHostID(), ws: pane.ws, dir: pane.info.cwdNow || pane.info.cwd, ctx: pane.ctx, ...(run ? { run } : {}) };
  return probeCommits(src, toks.map((t) => t.text)).then((found) => toks.filter((t) => found.has(t.text)).map((t) => {
    const c = found.get(t.text);
    return {
      text: t.text,
      range: { start: cells[t.start], end: cells[t.end - 1] },
      decorations: { underline: true, pointerCursor: true },
      activate: (ev) => openCommitMenu(c, ev, src, () => pane.focus()),
      press: (ev) => openCommitMenu(c, ev, src, () => pane.focus()), copy: c.sha, // EX1-08 link hints
      hover: () => { pane.host.title = `${commitHint(c)}，单击打开菜单`; },
      leave: () => { pane.host.title = ''; },
    };
  }), () => []);
}
