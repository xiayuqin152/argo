// Agent composer add-ons (delivery.js composerAddons):
//  - FT6-02 发送对象: the composer's own Agent is picked by default; a check
//    menu adds other Agents of the same task / workspace. Every target gets
//    its own delivery (its own queue and question hold), the composer's
//    last-send line sums them up and 明细 lists each target (FT102-02).
//    After a multi-send the composer goes back to its own Agent; 再发给同一组
//    or ⌥↩ uses the last group once (FT102-01).
//  - FT6-03 发送历史: ↑ in an empty box recalls this Agent's last 50 sent
//    messages, ⌥↑ every Agent's of this host (localStorage, one key per
//    host, text and reference labels only, never the referenced content).
//  - FT6-01 ; 常用话术: ; at the start of the box, a line or after a space
//    lists the 「发给当前 Agent」 quick commands; picking one inserts it.
// Imported by main.js.
import { h, icon, bus, cliLabel, asset } from './util.js';
import { app, hostIdentity } from './state.js';
import { contextMenu } from './ui.js';
import { composerAddons, openQueue, targetCwd } from './delivery.js';
import { focusTerminal, paneOf } from './terminals.js';
import { messageCommands, loadMessageCommands, saveMessageSuggestion } from './quickcommands.js';
import { stateLabel } from './agentstate.js';
import * as M from './multisend-model.js';
import { displayName } from './agent-name.js';
import { deliverableAgents, targetKey, keyTerminal } from './manual-agents.js';
import { preview } from './delivery-model.js';
import { activeHostID, HostScopedMap } from './host-client.js';

if (!document.querySelector('link[data-loom="multisend"]')) document.head.append(h('link', { rel: 'stylesheet', href: asset('/css/multisend.css'), dataset: { loom: 'multisend' } }));

const storage = (() => { try { return window.localStorage; } catch { return null; } })();
// The focused host's history (BG22-01); the key follows host switches and
// waits for the page host's health identity when it is not known yet.
let sent = { key: null, list: new Map() };
function hostHistory(key = M.historyKey(hostIdentity())) {
  if (key !== sent.key) sent = { key, list: M.loadHistory(storage, key) };
  return sent;
}
// Another Argo window of this origin sent something: read its history.
window.addEventListener('storage', (e) => {
  if (e.key && e.key === sent.key) sent = { key: e.key, list: M.loadHistory(storage, e.key) };
});

const nameOf = (a) => a?.title || cliLabel(a?.profile) || 'Agent';
// A rebuild keeps this host/workspace/terminal/run's selection. A different
// owner starts with its own Agent, even when another host uses the same IDs.
const picks = new HostScopedMap();
let seq = 0;

composerAddons.push(({ pane, run, ta, notice, grow, place, send, refs }) => {
  const id = pane.id;
  const hostID = pane.hostID, ws = pane.ws;
  const ownPicks = picks.bound(hostID), pickKey = JSON.stringify([ws, id, run]);
  const currentOwner = () => {
    const current = paneOf(id, hostID);
    return activeHostID() === hostID && app.wsId === ws && current?.agent?.run === run && current?.ws === ws;
  };
  // Health can supply the history identity after the composer opened. Resolve
  // it only while this owner is focused, then keep it for a late receipt.
  let historyKey = null;
  const rememberHistory = () => {
    if (!historyKey && currentOwner()) historyKey = M.historyKey(hostIdentity());
  };
  rememberHistory();
  const n = ++seq;
  const picked = () => ownPicks.get(pickKey) || new Set([run]);
  const setPicked = (set) => { if (set.size === 1 && set.has(run)) ownPicks.delete(pickKey); else ownPicks.set(pickKey, set); };

  // ---------- targets ----------
  const chipLabel = h('span');
  const chip = h('button.btn.sm.ms-to', { type: 'button', id: `ms-to-${n}`, 'aria-haspopup': 'menu', 'aria-expanded': 'false', onclick: () => openPicker() }, icon('agents'), chipLabel);
  // Managed Agents and hand-started CLIs alike: a pick is a targetKey.
  const cands = () => (currentOwner()
    ? M.candidates({ ws: app.ws, agents: deliverableAgents(app.terms, app.agents.values(), app.wsId), terms: app.terms, run })
    : { task: null, sameTask: [], others: [] });
  // Allocation-free presence check matching deliverableAgents + M.candidates.
  function hasOtherTarget() {
    if (!currentOwner()) return false;
    const terms = app.terms;
    for (const a of app.agents.values()) {
      if (a && a.run !== run && a.terminal && terms.has(a.terminal) && terms.get(a.terminal)?.alive !== false && a.exitCode == null && !a.endReason) {
        return true;
      }
    }
    if (run === '') return false;
    const curWs = app.wsId;
    for (const t of terms?.values?.() || []) {
      if (!t || !t.id || !t.alive || t.agent || !t.unmanaged?.engine) continue;
      if (curWs && t.ws && t.ws !== curWs) continue;
      if (!terms.has(t.id) || terms.get(t.id)?.alive === false) continue;
      let claimed = false;
      for (const a of app.agents.values()) {
        if (a && a.terminal === t.id) { claimed = true; break; }
      }
      if (!claimed) return true;
    }
    return false;
  }
  const clear = h('button.icon-btn.ms-clear', { type: 'button', hidden: true, title: '只发给本 Agent', 'aria-label': '清除发送对象，只发给本 Agent', onclick: () => { update(new Set([run])); ta.focus(); } }, icon('x'));
  let sendBtn = null, sendBtnSpan = null, sendAria = '';
  // FT136-01: with other targets, each reads the draft's file references from
  // its own directory; the hover lists what each one gets.
  const refNote = h('span.ms-refnote', { hidden: true, tabindex: '0' }, '引用按各自目录换算');
  const describeRefs = () => {
    if (!currentOwner()) return;
    const r = refs?.() || { drops: [], code: null };
    const lines = [...picked()].map((t) => {
      const forms = M.refForms(r, t === run ? (pane.info?.cwdNow || pane.info?.cwd || '') : targetCwd(t), app.ws?.roots || []);
      return `${displayName(t)}：${forms.length ? forms.join(' ') : '没有文件引用'}`;
    });
    refNote.title = lines.join('\n');
    refNote.setAttribute('aria-label', '引用按各自目录换算：' + lines.join('；'));
  };
  refNote.addEventListener('mouseenter', describeRefs);
  refNote.addEventListener('focus', describeRefs);
  let lastChipHidden, lastClearHidden, lastRefHidden, lastSendText, lastSendAria, lastChipText, lastChipMany, lastChipTitle, lastChipAria;
  function paintChip() {
    if (!currentOwner()) {
      if (lastChipHidden !== true) { chip.hidden = true; lastChipHidden = true; }
      if (lastClearHidden !== true) { clear.hidden = true; lastClearHidden = true; }
      if (lastRefHidden !== true) { refNote.hidden = true; lastRefHidden = true; }
      if (sendBtn) {
        if (sendBtnSpan && lastSendText !== '发送') { sendBtnSpan.textContent = '发送'; lastSendText = '发送'; }
        if (lastSendAria !== sendAria) { sendBtn.setAttribute('aria-label', sendAria); lastSendAria = sendAria; }
      }
      return;
    }
    const set = picked();
    const only = set.size === 1 && set.has(run);
    const chipHidden = only && !hasOtherTarget();
    if (chipHidden !== lastChipHidden) { chip.hidden = chipHidden; lastChipHidden = chipHidden; }
    if (only !== lastClearHidden) { clear.hidden = only; lastClearHidden = only; }
    const refHidden = only || !set.size;
    if (refHidden !== lastRefHidden) { refNote.hidden = refHidden; lastRefHidden = refHidden; }
    // FT102-01: the send button says who gets it before Enter is pressed.
    if (sendBtn) {
      const label = M.sendLabel(set, run, displayName);
      const nextSendText = label || '发送';
      if (sendBtnSpan && nextSendText !== lastSendText) { sendBtnSpan.textContent = nextSendText; lastSendText = nextSendText; }
      const nextSendAria = label || sendAria;
      if (nextSendAria !== lastSendAria) { sendBtn.setAttribute('aria-label', nextSendAria); lastSendAria = nextSendAria; }
    }
    const text = only ? '多发' : set.size === 1 ? `发给 ${displayName([...set][0])}` : `发给 ${set.size} 个`;
    if (text !== lastChipText) { chipLabel.textContent = text; lastChipText = text; }
    const many = !only;
    if (many !== lastChipMany) { chip.classList.toggle('ms-many', many); lastChipMany = many; }
    const title = only ? '同一条消息也发给其他 Agent' : `发送对象：${[...set].map(displayName).join('、')}`;
    if (title !== lastChipTitle) { chip.title = title; lastChipTitle = title; }
    const aria = only ? '选择更多发送对象' : `发送对象：${set.size} 个，点击修改`;
    if (aria !== lastChipAria) { chip.setAttribute('aria-label', aria); lastChipAria = aria; }
  }
  let menu = null;
  function items() {
    const set = picked();
    const c = cands();
    const self = app.agents.get(run) || { run, title: pane.label?.(), profile: pane.agent?.profile };
    // The sidebar's name (FT137-02); two Agents it cannot tell apart read
    // the same here too, so a row is kept by its run, not its label.
    const row = (a, isSelf = false) => {
      const key = targetKey(a);
      const base = (a.run === run && !app.agents.has(run) ? nameOf(a) : displayName(key)) + (isSelf ? '（本 Agent）' : '');
      return { id: 'run:' + key, label: base, checkbox: true, checked: set.has(key), keep: true, sub: `${cliLabel(a.profile)} · ${stateLabel(a)}`, onClick: () => toggle(key) };
    };
    const out = [{ header: '发送对象' }, row(self, true)];
    if (c.sameTask.length) out.push({ header: `同任务 · ${c.task}` }, ...c.sameTask.map((a) => row(a)));
    if (c.others.length) out.push({ header: c.task ? '同工作区其他 Agent' : '同工作区' }, ...c.others.map((a) => row(a)));
    out.push('-');
    if (c.sameTask.length) out.push({ label: '全选同任务', keep: true, onClick: () => update(new Set([run, ...c.sameTask.map(targetKey)])) });
    out.push({ label: '只发给本 Agent', onClick: () => update(new Set([run])) });
    return out;
  }
  function update(set) {
    setPicked(set);
    paintChip();
    if (menu?.isConnected) menu._setItems(items());
  }
  function toggle(r) {
    const set = new Set(picked());
    if (set.has(r)) set.delete(r); else set.add(r);
    update(set);
  }
  function openPicker() {
    if (!currentOwner()) return;
    const r = chip.getBoundingClientRect();
    menu = contextMenu(r.left, r.top, items(), { anchor: chip, label: '发送对象', wide: true });
    // The composer sits at the pane bottom: open upwards from the chip.
    menu.style.top = Math.max(4, r.top - menu.getBoundingClientRect().height - 4) + 'px';
  }
  // A hand-started CLI comes and goes with the terminal list, not the cards.
  let repaintTimer = 0;
  const scheduleRepaint = () => {
    if (repaintTimer) return;
    repaintTimer = setTimeout(() => { repaintTimer = 0; repaint(); }, 16);
  };
  const repaint = () => {
    if (!ta.isConnected && !document.contains(chip)) { unbindAll(); return; }
    paintChip();
    if (typeof currentOwner === 'function' && !currentOwner()) closePicker();
    else if (menu?.isConnected) menu._setItems(items());
  };
  const unbindAll = () => { offAgents(); offTerminals(); offHost(); offWs(); };
  const closePicker = () => {
    if (menu) { menu._close?.(); menu.remove?.(); menu = null; }
  };
  const onAgents = (d) => {
    if (!ta.isConnected && !document.contains(chip)) { unbindAll(); return; }
    if (typeof hostID !== 'undefined' && d?.hostID && d.hostID !== hostID) return;
    if (typeof ws !== 'undefined' && d?.wsID && d.wsID !== ws) return;
    if (typeof scheduleRepaint === 'function') scheduleRepaint();
    else repaint();
  };
  const onTerminals = () => {
    if (!ta.isConnected && !document.contains(chip)) { unbindAll(); return; }
    if (typeof scheduleRepaint === 'function') scheduleRepaint();
    else repaint();
  };
  const onScope = () => {
    if (!ta.isConnected && !document.contains(chip)) { unbindAll(); return; }
    if (typeof hideList === 'function') hideList();
    if (typeof currentOwner === 'function' && !currentOwner()) closePicker();
    if (typeof scheduleRepaint === 'function') scheduleRepaint();
    else repaint();
  };
  const offAgents = bus.on('agents', onAgents);
  const offTerminals = bus.on('terminals-changed', onTerminals);
  const offHost = bus.on('host', onScope);
  const offWs = bus.on('workspace', onScope);
  place(refNote);
  place(chip);
  place(clear);
  sendBtn = chip.parentElement?.querySelector('.dq-send') || null;
  sendBtnSpan = sendBtn?.querySelector('span') || null;
  sendAria = sendBtn?.getAttribute('aria-label') || '';
  sendBtn?.setAttribute('aria-describedby', chip.id);
  paintChip();

  // ---------- after a multi-send ----------
  // group: the last multi-send's targets, offered once (再发给同一组, ⌥↩).
  // Taking it puts it back in the picker, so the chip shows it until the
  // send resets it.
  let group = null;
  const composerEl = ta.closest('.dq-composer');
  const lastEl = composerEl?.querySelector('.dq-last');
  const hideBtn = lastEl?.querySelector('.dq-last-hide') || null;
  const again = h('button.dq-last-act.ms-again', { type: 'button', hidden: true, title: '下一条也发给这一组（⌥↩ 直接发送）',
    onclick: () => { if (group) { update(new Set(group)); group = null; again.hidden = true; ta.focus(); } } }, '再发给同一组（⌥↩）');
  const detailId = `ms-detail-${n}`;
  const detailToggle = h('button.dq-last-act.ms-detail-toggle', { type: 'button', hidden: true, 'aria-expanded': 'false', 'aria-controls': detailId,
    onclick: () => showDetail(detail.hidden) }, '明细');
  const detail = h('ul.ms-detail', { id: detailId, hidden: true, 'aria-label': '每个发送对象的结果' });
  lastEl?.insertBefore(detailToggle, hideBtn);
  lastEl?.insertBefore(again, hideBtn);
  lastEl?.after(detail);
  function showDetail(open) {
    detail.hidden = !open;
    detailToggle.setAttribute('aria-expanded', String(open));
  }
  function resetAfter() {
    detailToggle.hidden = true;
    showDetail(false);
    detail.replaceChildren();
    again.hidden = true;
  }
  // FT102-02: one row per target; a row moves to that Agent, a queued one
  // opens that Agent's queue.
  function renderDetail(sum) {
    const ownHost = typeof hostID !== 'undefined' ? hostID : undefined;
    const ownWs = typeof ws !== 'undefined' ? ws : undefined;
    const agentsMap = ownHost && typeof app.agents?.bound === 'function' ? app.agents.bound(ownHost) : app.agents;
    detail.replaceChildren(...sum.rows.map((r) => {
      const term = agentsMap?.get(r.run)?.terminal || keyTerminal(r.run);
      return h('li', { dataset: { kind: r.kind, run: r.run } },
        h('button.ms-detail-go', { type: 'button', disabled: !term || undefined, title: term ? `切到 ${r.name}` : '这个 Agent 已经不在了',
          onclick: () => {
            if (!term) return;
            if (ownHost && typeof activeHostID === 'function' && activeHostID() !== ownHost) return;
            if (ownWs && app.wsId && app.wsId !== ownWs) return;
            focusTerminal(term);
          } }, r.text),
        ['queued', 'native', 'unknown'].includes(r.kind) && r.run && !keyTerminal(r.run) ? h('button.dq-last-act', { type: 'button', 'aria-label': `查看 ${r.name} 的消息状态`, onclick: () => (ownHost ? openQueue(r.run, { hostID: ownHost }) : openQueue(r.run)) }, '查看队列') : null);
    }));
    detailToggle.hidden = false;
    detailToggle.textContent = `明细（${sum.rows.length}）`;
    showDetail(sum.kind === 'failed');
  }

  // ---------- history ----------
  let nav = null;
  const setText = (value, caret) => {
    ta.value = value;
    ta.setSelectionRange(caret, caret);
    // The composer's own input handling (grow, @ lookup, draft) sees it.
    ta.dispatchEvent(new Event('input', { bubbles: true }));
    grow();
  };
  function recall(e) {
    rememberHistory();
    const historyList = historyKey ? hostHistory(historyKey).list : new Map();
    const r = M.recallKey({ key: e.key, alt: e.altKey, value: ta.value, start: ta.selectionStart, end: ta.selectionEnd }, nav,
      (all) => M.recallList(historyList, run, all));
    if (!r) return false;
    e.preventDefault();
    setText(r.value, r.caret);
    nav = r.nav;
    if (r.entry?.ref) { notice.textContent = `原来引用了 ${r.entry.ref}，引用内容没有保存，需要时重新引用`; notice.dataset.kind = ''; }
    return true;
  }

  // ---------- ; snippets ----------
  const list = h('ul.dq-complete.ms-snippets', { role: 'listbox', id: `ms-sn-${n}`, hidden: true, 'aria-label': '常用话术' });
  ta.closest('.dq-composer')?.prepend(list);
  let shown = [], optionEls = [], sel = 0, query = null, lookupSeq = 0, blurTimer = 0;
  const projectId = () => (currentOwner() ? app.ws?.projectId || '' : '');
  // The cached list answers at once; this read brings commands added elsewhere.
  if (currentOwner()) loadMessageCommands(projectId(), hostID).catch(() => {});
  function hideList() {
    lookupSeq++;
    if (list.hidden) return;
    shown = []; optionEls = []; query = null; list.hidden = true;
    ta.setAttribute('aria-controls', `dq-lb-${id}`);
    ta.setAttribute('aria-expanded', 'false');
    ta.removeAttribute('aria-activedescendant');
  }
  function updateSelection(prevSel, nextSel) {
    if (prevSel !== nextSel && optionEls[prevSel]) optionEls[prevSel].setAttribute('aria-selected', 'false');
    const nextEl = optionEls[nextSel];
    if (nextEl) {
      nextEl.setAttribute('aria-selected', 'true');
      nextEl.scrollIntoView?.({ block: 'nearest' });
    }
    ta.setAttribute('aria-activedescendant', `${list.id}-${nextSel}`);
  }
  function showList() {
    if (!shown.length) { hideList(); return; }
    optionEls = shown.map((c, i) => h('li', { role: 'option', id: `${list.id}-${i}`, 'aria-selected': i === sel ? 'true' : 'false',
      onmousedown: (e) => { e.preventDefault(); pick(i); } }, icon(c.suggested ? 'plus' : 'send'),
      h('span.ms-sn-name', c.suggested ? '存为常用话术' : c.name),
      h('span.ms-sn-text', c.suggested ? `${preview(c.text)}（近 7 天 ${c.count} 次）` : preview(c.text))));
    list.replaceChildren(...optionEls);
    list.hidden = false;
    ta.setAttribute('aria-controls', list.id);
    ta.setAttribute('aria-expanded', 'true');
    ta.setAttribute('aria-activedescendant', `${list.id}-${sel}`);
  }
  function lookup(fromLoad = false) {
    const gen = ++lookupSeq;
    if (!currentOwner() || !ta.isConnected) { hideList(); return; }
    query = M.semiQuery(ta.value, ta.selectionStart);
    if (!query) { hideList(); return; }
    const pid = projectId();
    const all = messageCommands(pid, hostID);
    if (!all) { // first use before the read finished: show when it lands
      if (fromLoad) { hideList(); return; }
      const want = ta.value, caret = ta.selectionStart;
      loadMessageCommands(pid, hostID).then(() => {
        if (gen !== lookupSeq || !ta.isConnected || document.activeElement !== ta || !currentOwner()) return;
        if (ta.value === want && ta.selectionStart === caret) lookup(true);
      }).catch(() => {});
      return;
    }
    // FT137-04: with no message commands yet, offer what this page's history
    // says the user keeps sending; picking one opens the new form, it never
    // inserts or sends.
    rememberHistory();
    const historyList = historyKey ? hostHistory(historyKey).list : new Map();
    shown = all.length ? M.matchSnippets(all, query.q).slice(0, 8)
      : M.messageSuggestions(historyList, { existing: all }).map((s) => ({ ...s, suggested: true })).slice(0, 8);
    sel = 0;
    showList();
  }
  function pick(i) {
    const c = shown[i];
    if (!c || !query) return;
    if (c.suggested) {
      const r = M.applySnippet(ta.value, query.start, ta.selectionStart, '');
      hideList();
      setText(r.value, r.caret);
      saveMessageSuggestion(c.text);
      return;
    }
    const r = M.applySnippet(ta.value, query.start, ta.selectionStart, c.text);
    hideList();
    setText(r.value, r.caret);
    hideList();
  }
  ta.addEventListener('input', () => {
    if (nav && ta.value !== nav.value) nav = null;
    lookup();
  });
  ta.addEventListener('focus', () => {
    if (blurTimer && typeof clearTimeout === 'function') { clearTimeout(blurTimer); blurTimer = 0; }
  });
  ta.addEventListener('blur', () => {
    lookupSeq++;
    blurTimer = setTimeout(() => { blurTimer = 0; hideList(); }, 100);
  });

  return {
    keydown(e) {
      if (!list.hidden && shown.length) {
        if (e.key === 'ArrowDown' || e.key === 'ArrowUp') { e.preventDefault(); const prevSel = sel; sel = (sel + (e.key === 'ArrowDown' ? 1 : -1) + shown.length) % shown.length; updateSelection(prevSel, sel); return true; }
        if ((e.key === 'Enter' && !e.shiftKey) || e.key === 'Tab') { e.preventDefault(); pick(sel); return true; }
        if (e.key === 'Escape') { e.preventDefault(); hideList(); return true; }
      } else if (e.key === 'Escape') {
        lookupSeq++;
      }
      if ((e.key === 'ArrowUp' || e.key === 'ArrowDown') && !e.shiftKey && !e.ctrlKey && !e.metaKey) return recall(e);
      // ⌥↩ is a newline, except right after a multi-send: then it sends this
      // draft to that group once.
      if (e.key === 'Enter' && e.altKey && group && ta.value.trim() && !e.shiftKey && !e.ctrlKey && !e.metaKey && !e.isComposing) {
        e.preventDefault();
        update(new Set(group));
        send('auto');
        return true;
      }
      return false;
    },
    targets() {
      rememberHistory();
      resetAfter();
      group = null;
      return [...picked()];
    },
    sent(a, all) {
      nav = null;
      rememberHistory();
      const runs = all.filter((x) => x.r.ok).map((x) => x.r.run || x.run || x.key);
      if (historyKey) {
        const history = hostHistory(historyKey);
        if (M.recordSent(history.list, runs, { text: a.draft, ref: a.ref, at: a.at })) M.saveHistory(storage, history.key, history.list);
      }
      const next = M.afterSend(run, all);
      if (next.picked === null) setPicked(new Set([run]));
      if (!currentOwner()) return;
      if (all.length > 1) {
        renderDetail(M.sendSummary(all, displayName));
      }
      // FT102-01: back to this Agent after a multi-send that reached anyone;
      // the group stays on offer for one more message.
      if (next.picked === null) {
        paintChip();
        group = next.group;
        again.hidden = false;
        return;
      }
      // A picked Agent that has gone since was reported failed once; it
      // leaves the selection so the next message does not fail again.
      const c = cands();
      const alive = new Set([run, ...[...c.sameTask, ...c.others].map(targetKey)]);
      const set = picked();
      if ([...set].some((r) => !alive.has(r))) { setPicked(new Set([...set].filter((r) => alive.has(r)))); paintChip(); }
    },
  };
});
