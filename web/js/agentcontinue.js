// v1.45 automatic continuation chips (docs/api.md「自动续跑增强」). The
// server owns the state; this module only turns `agent.continue` into the
// short text the existing status rows show and into the drawer block.
import { h, bus } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { hostFocused } from './state.js';
import { toastError } from './ui.js';
import { autoRecords } from './agentrail-model.js';

// continueChip is the compact plan status: 续跑 2/3 or 续跑已停.
// full uses the longer wording in the drawer; rows keep it tight.
export function continueChip(cont, { full = false } = {}) {
  const p = cont?.plan;
  if (!p) return null;
  if (p.status === 'stopped') return h('span.continue-chip.bad', { title: p.reason || '已停止自动续跑' }, full ? '自动续跑已停止' : '续跑已停');
  if (p.sent > 0) return h('span.continue-chip', { title: `计划还没做完，已自动续跑 ${p.sent}/${p.limit} 次` }, `${full ? '自动续跑 ' : '续跑 '}${p.sent}/${p.limit}`);
  if (p.status === 'needs-you') return h('span.continue-chip.warn', { title: p.reason || '输入框里有内容或不在空闲状态' }, '续跑待输入');
  if (p.status === 'failed') return h('span.continue-chip.bad', { title: p.reason || '自动续跑失败' }, '续跑失败');
  // AG-04: the user's own queued message goes first; 「继续」 waits for it.
  if (p.status === 'queued') return h('span.continue-chip.warn', { title: p.reason || '有排队消息，先送排队' }, '续跑让路');
  return null;
}

// continueBlock is the drawer's compact per-run switch and the stop reason.
export function continueBlock(a, d) {
  const cont = d?.continue || a?.continue;
  const auto = autoInputsRow(a, d);
  if (!cont) return auto ? h('div.dr-continue', auto) : null;
  const p = cont.plan || {};
  const run = a?.run;
  const row = h('div.dr-continue',
    h('div.dc-switches', h('span.dc-label', '自动续跑'),
      h('div.switch', {
        role: 'switch', tabindex: '0', 'aria-checked': p.enabled ? 'true' : 'false', 'aria-label': '计划没做完时自动续跑',
        title: '计划没做完时自动续跑（单独设置会覆盖全局）',
        onclick: () => update(!p.enabled), onkeydown: (e) => { if (e.key === ' ' || e.key === 'Enter') { e.preventDefault(); update(!p.enabled); } },
      }, h('span.knob')), h('span.dc-name', '计划')));
  if (p.status === 'stopped' && p.reason) row.append(h('div.dc-note', { role: 'status' }, p.reason));
  if (p.status === 'needs-you' && p.reason) row.append(h('div.dc-note', { role: 'status' }, p.reason));
  if ((p.status === 'failed' || p.status === 'queued') && p.reason) row.append(h('div.dc-note', { role: 'status' }, p.reason));
  if (auto) row.append(auto);

  const hostID = a?.hostID || activeHostID();
  function update(on) {
    apiFor(hostID).setAgentContinue(run, { plan: on }).then((v) => {
      a.continue = v;
      if (d) d.continue = v;
      if (hostFocused(hostID)) bus.emit('agents');
    }).catch((e) => { if (hostFocused(hostID)) toastError('保存自动续跑设置失败：', e); });
  }
  return row;
}

// Runs whose record list is open, so a re-render of the pane keeps it open.
const autoOpen = new Set();

// autoInputsRow is FT50-01's 「Argo 替你续跑过 N 次」: the run's record of the
// 「继续」 Argo typed itself, folded by default; a click toggles it in place.
function autoInputsRow(a, d) {
  const list = autoRecords(d?.autoInputs);
  if (!list.length || !a?.run) return null;
  // The view carries the newest records and the count of all of them.
  const total = Math.max(list.length, Number.isInteger(d.autoInputCount) ? d.autoInputCount : 0);
  const run = a.run;
  const items = h('ul.dc-auto-list', { 'aria-label': 'Argo 自动续跑记录' },
    ...list.map((r) => h('li', h('span.when', r.when), h('span.argo-tag', { title: r.error }, r.label))),
    total > list.length ? h('li.when', `只列出最近 ${list.length} 次`) : null);
  const btn = h('button.dc-auto', {
    type: 'button', title: '这些「继续」是 Argo 自动发的，不是你说的',
    onclick: () => {
      const open = !autoOpen.has(run);
      if (open) autoOpen.add(run); else autoOpen.delete(run);
      show(open);
    },
  }, `Argo 替你续跑过 ${total} 次`);
  function show(open) {
    items.hidden = !open;
    btn.setAttribute('aria-expanded', open ? 'true' : 'false');
  }
  show(autoOpen.has(run));
  return h('div.dc-auto-row', btn, items);
}
