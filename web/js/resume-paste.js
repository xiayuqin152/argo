// FT89-02: a fresh Agent's composer recognises a pasted resume command
// (resume-paste-model.js) and asks loomd whether this host has that session
// (GET /api/sessions/{id}/resume-check). Found: one line above the input with
// 「在这里接着那个会话」 (POST /api/sessions/{id}/resume, then the empty Agent
// closes; asked first if it started working meanwhile), across CLIs
// 「交给这个 Agent 接手」 (the FT34 session handoff text, sent to this Agent)
// and 「照原样发送」. Not found: 「这台主机上没有这个会话」, and the message is
// sent as usual. A refusal is resumeSession's own text.
import { h, cliLabel } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app, stillFocused } from './state.js';
import { toast, confirmDialog } from './ui.js';
import { adoptTerminal, revealPane, closePane, openTerminal } from './terminals.js';
import { parseResumePaste, resumeOffer, resumeProfile, canHandOff } from './resume-paste-model.js';
import { sessionCliChoice } from './sessions-model.js';
import { cachedProfiles, refreshProfiles } from './profiles-cache.js';

// How long a send waits for a check still in flight; past it the message
// goes out as before.
const CHECK_WAIT_MS = 1500;

// ctl: {pane, ta, sendAsIs(), draftInsert(termId, text)}. → {el, typed(),
// gate(text) → Promise<boolean> (true: send now)}.
export function resumePasteBar({ pane, ta, sendAsIs, draftInsert }) {
  const run = pane.agent.run;
  const hostID = pane.hostID || activeHostID();
  const paneWs = pane.ws || app.wsId;
  const hostApi = apiFor(hostID);
  const onPaneScope = () => stillFocused({ hostID, wsID: paneWs });
  const el = h('div.dq-resume', { hidden: true, role: 'status', 'aria-live': 'polite' });
  // An Agent with a user message never becomes fresh again: no more checks.
  let talked = false;
  let cur = null; // {key, parsed, promise, check}
  let asIs = ''; // the text 「照原样发送」 let through
  let busy = false;
  let askedProfiles = false;

  function lookup(text) {
    if (talked) return null;
    const parsed = parseResumePaste(text);
    if (!parsed) { cur = null; return null; }
    const key = `${parsed.engine}:${parsed.id}`;
    // A found or missing answer holds for this text; a refusal (another
    // writer, another workspace) is asked again on the next edit.
    if (cur?.key === key && !cur.check?.refusal) { cur.parsed = parsed; return cur; }
    const me = { key, parsed, check: undefined };
    me.promise = hostApi.resumeCheck(parsed.id, { ws: paneWs, run, engine: parsed.engine }).then((c) => {
      me.check = c;
      if (!c.fresh) talked = true;
      return c;
    }, () => { me.check = null; return null; }); // a failed check offers nothing
    cur = me;
    return me;
  }

  function show(offer, { hold = false } = {}) {
    if (!offer) { el.hidden = true; el.replaceChildren(); return; }
    el.hidden = false;
    el.dataset.kind = offer.missing ? 'missing' : offer.refusal ? 'refused' : 'found';
    const text = h('span.dq-resume-text', { title: offer.text }, offer.text);
    if (offer.missing) { el.replaceChildren(text); return; }
    const acts = [];
    if (offer.refusal) {
      acts.push(h('span.dq-resume-why', { title: offer.refusal }, offer.refusal));
      if (offer.terminal) acts.push(h('button.dq-last-act', { type: 'button', onclick: () => {
        if (!onPaneScope()) { toast('请先切回该 Agent 所属的工作区或主机', 'warn'); return; }
        void openTerminal(offer.terminal, { hostID, ws: paneWs });
      } }, '切到那个终端'));
    } else {
      // Which CLI: the session's own, else this Agent's on the same engine;
      // when neither tells, the user picks first (loomd refuses to guess).
      const session = cur?.check?.session;
      const want = resumeProfile(session, pane.agent);
      let pick = null;
      if (!want && session) {
        const choice = sessionCliChoice(cachedProfiles(hostID) || [], session, cliLabel);
        // No CLI list read yet in this page: read it once, then redraw.
        if (!choice.options.length && !askedProfiles) {
          askedProfiles = true;
          refreshProfiles(hostID).then(() => { if (!busy && cur?.check?.session === session) typed(); }, () => {});
        }
        pick = h('select.text.dq-resume-cli', { 'aria-label': '用哪个 CLI 接着那个会话' },
          h('option', { value: '', disabled: true }, choice.placeholder || '选择用哪个 CLI…'),
          ...choice.options.map((o) => h('option', { value: o.value, disabled: o.disabled || undefined }, o.label)));
        pick.value = '';
        acts.push(pick);
      }
      const go = h('button.btn.sm.primary.dq-resume-here', { type: 'button', disabled: !!pick, title: '续接这个会话，并关掉这个还没用过的 Agent', onclick: () => here(go, want || pick?.value || '') }, '在这里接着那个会话');
      pick?.addEventListener('change', () => { go.disabled = !pick.value; });
      acts.push(go);
    }
    if (canHandOff(cur?.check?.session, pane.agent)) {
      const take = h('button.btn.sm.dq-resume-handoff', { type: 'button', title: '把那个会话的交接内容（任务、进度、最近的对话、改过的文件）发给这个 Agent，由它接着做', onclick: () => handOff(take) }, '交给这个 Agent 接手');
      acts.push(take);
    }
    acts.push(h('button.btn.sm.dq-resume-send', { type: 'button', title: '把这段文字原样发给这个 Agent', onclick: () => { asIs = ta.value; show(null); sendAsIs(); } }, '照原样发送'));
    el.replaceChildren(text, ...acts);
    if (hold) el.querySelector('button')?.focus();
  }

  // The text changed: drop the line if it no longer names that session, and
  // show the answer as soon as it is known.
  function typed() {
    const me = lookup(ta.value);
    if (!me) { show(null); return; }
    if (me.check !== undefined) { show(resumeOffer(me.check)); return; }
    me.promise.then(() => { if (cur === me && !busy) show(resumeOffer(me.check)); });
  }

  async function gate(text) {
    if (busy) return false;
    if (asIs && asIs === text) { asIs = ''; return true; }
    const me = lookup(text);
    if (!me) return true;
    if (me.check === undefined) await Promise.race([me.promise, new Promise((r) => setTimeout(r, CHECK_WAIT_MS))]);
    if (busy) return false;
    const offer = me.check === undefined ? null : resumeOffer(me.check);
    if (!offer || offer.missing) { show(offer); return true; }
    show(offer, { hold: true });
    return false;
  }

  // The handoff text a fork onto this CLI would send, with the user's own
  // words as the instruction (GET /api/sessions/{id}/handoff?prompt=), goes
  // out through this composer as a normal message.
  async function handOff(button) {
    const me = cur;
    const session = me?.check?.session;
    if (!session || busy) return;
    busy = true;
    button.disabled = true;
    button.textContent = '准备交接…';
    let v;
    try {
      v = await hostApi.sessionHandoff(session.id, { ws: paneWs, engine: session.engine, source: session.source }, 'prompt=' + encodeURIComponent(me.parsed.rest || ''));
    } catch (e) {
      if (cur === me) show({ text: el.querySelector('.dq-resume-text')?.textContent || '', refusal: '交接失败：' + e.message });
      return;
    } finally {
      busy = false;
    }
    if (cur !== me) return; // the text changed meanwhile: its own line stands
    if (!v?.message) { show({ text: el.querySelector('.dq-resume-text')?.textContent || '', refusal: '交接失败：没有拿到交接内容' }); return; }
    ta.value = v.message;
    asIs = v.message;
    show(null);
    if (onPaneScope()) sendAsIs();
    else toast('已准备交接内容，请切回该 Agent 所属的工作区或主机发送', 'warn');
  }

  async function here(button, profile) {
    const me = cur;
    const session = me?.check?.session;
    if (!session || busy) return;
    busy = true;
    button.disabled = true;
    button.textContent = '续接中…';
    try {
      let info;
      try {
        // The empty Agent's CLI is only an automatic fallback. Like history's
        // autoProfile, it must yield to a trusted saved launch even when that
        // profile was removed from the current configuration; a picker choice
        // remains an explicit override.
        const automatic = !!profile && !session.profile && profile === resumeProfile(session, pane.agent);
        const selection = automatic ? { autoProfile: profile } : profile && profile !== session.profile ? { profile } : {};
        info = await hostApi.resumeSession(session.id, { ws: paneWs, engine: session.engine, ...(session.source ? { source: session.source } : {}), ...selection });
      } catch (e) {
        if (cur === me) cur = null;
        show({ text: el?.querySelector?.('.dq-resume-text')?.textContent || '', refusal: e.message, terminal: e.status === 409 ? e.body?.terminal || '' : '' });
        if (typeof document !== 'undefined' && !document.contains?.(el) && onPaneScope()) toast('续接失败：' + e.message, 'err');
        return;
      }
      if (cur === me) cur = null;
      show(null);
      if (!onPaneScope()) {
        if (typeof document === 'undefined' || document.contains?.(el)) toast('已在原工作区续接该会话');
        return;
      }
      const np = adoptTerminal({ ...info, hostID }, { nextTo: info.context === pane.ctx ? pane.id : null, focus: true });
      if (np) revealPane(np.key, { focus: true });
      // The user's own words around the command stay a draft there.
      if (me.parsed.rest) draftInsert(info.id, me.parsed.rest);
      // BG130-01: the line may have waited a while; a prompt typed into the
      // terminal meanwhile makes this Agent no longer empty. Asked again right
      // before closing; a busy (or unknown) Agent is closed only when the user
      // says so, otherwise both stay.
      const still = await hostApi.resumeCheck(session.id, { ws: paneWs, run, engine: session.engine, source: session.source }).catch(() => null);
      if (still && !still.fresh) talked = true;
      if (!onPaneScope()) return;
      if (!still?.fresh && !(await confirmDialog('关闭原来的 Agent？', `「${pane.label()}」已经开始工作。那个会话已在新终端里接着；结束并关闭它会打断正在进行的这一轮。`, { ok: '结束并关闭', danger: true }))) return;
      if (!onPaneScope()) return;
      await closePane(pane.key, { ask: false });
    } finally {
      busy = false;
    }
  }

  return { el, typed, gate };
}
