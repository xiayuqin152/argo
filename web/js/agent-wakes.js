import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { h, bus, icon } from './util.js';
import { modal, toastError } from './ui.js';
import { clockText, fullText } from './time-text.js';

export function scheduledText(scheduled) {
  if (!scheduled?.count) return '';
  const parts = [];
  if (scheduled.conditions) parts.push(`等待条件 ${scheduled.conditions} 条`);
  const timed = scheduled.count - (scheduled.conditions || 0);
  if (timed) parts.push(`定时 ${timed} 条，下一条 ${clockText(scheduled.next)}`);
  return parts.join('，');
}

// Capture the host before opening the dialog: cancelling after a host switch
// still operates on the host that owns this timer and terminal id.
export function scheduledChip({ run = '', terminal = '', scheduled, compact = false }, hostID = activeHostID()) {
  const label = scheduledText(scheduled);
  if (!label) return null;
  const detail = '查看或取消定时消息';
  return h('button.agent-scheduled.btn.sm', {
    type: 'button', title: compact ? label + ' · ' + detail : detail, 'aria-label': label,
    onclick: (event) => { event.stopPropagation(); openScheduled({ run, terminal, scheduled }, hostID); },
  }, compact ? [icon('clock'), scheduled.conditions ? String(scheduled.count) : clockText(scheduled.next)] : label);
}

async function openScheduled({ run, terminal, scheduled }, hostID) {
  const hostApi = apiFor(hostID);
  const list = h('ol', { 'aria-label': '定时消息' });
  async function refresh() {
    try {
      const v = run ? await hostApi.queue(run) : await hostApi.terminalWakes(terminal);
      const items = run ? [...(v.later || []), ...(v.items || []).filter((it) => it.not_before)]
        : (v.items || []).filter((it) => ['observing', 'pending'].includes(it.status) && ['wake', 'condition'].includes(it.source));
      if (run && terminal) { const extra = await hostApi.terminalWakes(terminal); items.push(...(extra.items || []).filter((it) => it.source === 'condition' && ['observing', 'pending'].includes(it.status))); }
      const at = (it) => it.source === 'condition' ? it.condition.deadline : it.notBefore || it.not_before;
      items.sort((a, b) => Date.parse(at(a)) - Date.parse(at(b)));
      scheduled.count = items.length;
      scheduled.conditions = items.filter((it) => it.source === 'condition').length;
      const nextTimer = items.find((it) => it.source !== 'condition');
      scheduled.next = nextTimer?.notBefore || nextTimer?.not_before || '';
      bus.emit('agent-extras');
      list.replaceChildren(...items.map((it) => h('li',
        h('p', it.text), it.source === 'condition' ? h('p', `terminal:${it.condition.terminal} ${it.condition.kind} · ${it.status === 'observing' ? '等待中，截止 ' + fullText(it.condition.deadline) : '结果待投递：' + it.condition.outcome}`) : h('time', fullText(it.notBefore || it.not_before)),
        it.reason ? h('p', it.reason) : null,
        h('button.btn.sm', { type: 'button', onclick: async () => {
          try {
            if (run && it.source !== 'condition') await hostApi.withdrawQueued(run, it.id); else await hostApi.cancelTerminalWake(terminal, it.id);
            await refresh();
          } catch (e) { toastError('取消失败：', e); }
        } }, '取消'))));
      if (!items.length) list.append(h('li', '没有待发的定时消息'));
    } catch (e) { list.replaceChildren(h('li', { role: 'alert' }, `读取失败：${e.message}`)); }
  }
  refresh();
  await modal({ title: '定时消息', body: list, buttons: [{ label: '关闭' }] });
}
