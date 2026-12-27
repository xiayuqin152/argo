import { h, morph, bus } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app } from './state.js';
import { crosscheckNote } from './team-model.js';
import { renderMarkdown } from './session-markdown.js';

const SCOPE_NOTE = 'prev 仅表示续接，验收范围需看双方摘要。未列出不表示已解决、通过或失败。';
let nextID = 0;

function verification(side, index, label, matchIndex) {
  const step = side.report.verified[index], check = side.crosscheck?.[index];
  const note = crosscheckNote(check && { ...check, exitCode: check.exit_code });
  return h('div.tc-report-step',
    h('p.team-msg', `${label} verified[${index}]${matchIndex === undefined ? ' · 对方汇报未知，未配对' : matchIndex === null ? ' · 对方未列出' : ` · 对齐对方 verified[${matchIndex}]`}`),
    h('pre', step.cmd),
    h('p.' + (step.ok ? 'ok' : 'bad'), `worker 自报：${step.ok ? '通过' : '未通过'} (${step.ok})`),
    h('p.tc-vx.' + (note?.tone || 'dim'), { title: note?.title || '' }, `过程核对 crosscheck[${index}]：` + (note?.text || '未知（未记录核对）')),
    check ? h('details', h('summary', '原 crosscheck'), h('pre', JSON.stringify(check, null, 2))) : null);
}

function reportSide(side, label, reason, showVerified) {
  const box = h('section.tc-report-side', { 'aria-label': label }, h('h4', label));
  if (!side) {
    box.append(h('p', '上一轮未知：' + reason));
    return box;
  }
  box.append(h('code', side.execution_id));
  const report = side.report;
  if (!report) {
    box.append(h('p', '汇报未知：缺少结构化 report'), side.report_error ? h('p', side.report_error) : '');
    return box;
  }
  const summaryNodes = typeof renderMarkdown === 'function' ? renderMarkdown(report.summary || '') : null;
  const summaryEl = Array.isArray(summaryNodes)
    ? h('div.tc-report-md.sv-text', ...summaryNodes)
    : h('pre', report.summary);
  box.append(h('p', 'worker 自报 status：', h('code', report.status)), h('h5', '原 summary'), summaryEl);
  for (const [field, label] of [['changed', '改动'], ['commits', '提交'], ['assumptions', '假设'], ['blockers', '阻塞']]) {
    const items = report[field];
    box.append(h('h5', `${label} (${field})`), items?.length ? h('ul', items.map((item) => h('li', item))) : h('p.team-msg', '未列出'));
  }
  if (showVerified) {
    box.append(h('h5', '验收命令 (verified)'));
    if (!report.verified.length) box.append(h('p.team-msg', '未列出'));
    report.verified.forEach((_step, index) => box.append(verification(side, index, label)));
  }
  return box;
}

function reportView(data) {
  const aligned = !!data.current.report && !!data.previous?.report;
  const reason = data.unavailable ? `${data.unavailable.message} (${data.unavailable.code})` : '缺少上一轮元数据';
  const view = h('div.tc-report-body',
    h('p.team-note', SCOPE_NOTE),
    h('div.tc-report-grid', reportSide(data.previous, '上一轮', reason, !aligned), reportSide(data.current, '本轮', '', !aligned)));
  if (data.previous_id) view.prepend(h('p.team-msg', 'recorded prev：', h('code', data.previous_id)));
  if (aligned) {
    view.append(h('h4', '验收命令：按精确文本及出现顺序对齐'), h('p.team-msg', '索引从 0 开始；重复命令逐项保留。文本有变化时分别显示。'));
    if (!data.verified.length) view.append(h('p.team-msg', '双方均未列出验收命令'));
    for (const pair of data.verified) {
      view.append(h('div.tc-report-grid.tc-report-pair',
        pair.previous_index == null ? h('p.team-msg', '上一轮：未列出') : verification(data.previous, pair.previous_index, '上一轮', pair.current_index),
        pair.current_index == null ? h('p.team-msg', '本轮：未列出') : verification(data.current, pair.current_index, '本轮', pair.previous_index)));
    }
  }
  return view;
}

// One member-owned, on-demand read. Ordinary team/member refreshes only render
// this state; they never read reports or replace its exact execution pair.
export function memberReportComparison(pane, task, { hostID, wsID, run, memberID }) {
  if (!pane) return null;
  const key = JSON.stringify([hostID, wsID, run, memberID, task.id]);
  let state = pane.memberReportComparison;
  if (state?.key !== key) {
    state?.dispose();
    const execution = task.id, previous = task.prev || '';
    const contentID = 'task-report-comparison-' + (++nextID);
    let retired = false, controller = null, generation = 0;
    state = { key, expanded: false, loading: false, data: null, error: '' };
    const current = () => !retired && !pane.disposed && activeHostID() === hostID && app.wsId === wsID
      && pane.run === run && String(pane.selected) === String(memberID);
    const paint = () => {
      if (!pane.detailVisible()) { pane.needsRender = true; return; }
      const root = pane.body.querySelector('.tc-report-comparison');
      if (root?.dataset.key === key) morph(root, contents());
    };
    const cancel = () => { generation++; controller?.abort(); controller = null; state.loading = false; };
    const read = async (event) => {
      if (!current() || !state.expanded || state.loading) return;
      // Loading removes the manual read button; hand focus back before morph.
      if (event?.currentTarget === document.activeElement) {
        event.currentTarget.closest('.tc-report-comparison').querySelector('button').focus({ preventScroll: true });
      }
      const seq = ++generation, request = controller = new AbortController();
      state.loading = true; state.error = ''; state.data = null; paint();
      try {
        const data = await apiFor(hostID).taskReportComparison(run, execution, { ws: wsID, signal: request.signal });
        if (!current() || !state.expanded || request.signal.aborted || seq !== generation) return;
        if (data.current.execution_id !== execution || data.previous_id !== previous
          || data.previous && data.previous.execution_id !== previous) throw new Error('汇报配对与所选成员不符，请收起后重新打开成员');
        state.data = data;
      } catch (error) {
        if (!current() || request.signal.aborted || seq !== generation) return;
        state.error = error.message || '读取汇报失败';
      } finally {
        if (seq === generation) {
          controller = null; state.loading = false;
          if (current() && state.expanded) paint();
        }
      }
    };
    const toggle = () => {
      if (!current()) return;
      state.expanded = !state.expanded;
      if (state.expanded) read();
      else { cancel(); state.data = null; state.error = ''; }
      paint();
    };
    const contents = () => [
      h('button.btn.sm', { type: 'button', 'aria-expanded': String(state.expanded), 'aria-controls': contentID,
        onclick: toggle }, state.expanded ? '收起上一轮汇报对照' : '对照上一轮汇报'),
      h('div', { id: contentID, hidden: !state.expanded }, !state.expanded ? [] : [
        state.loading ? h('p.team-msg', { role: 'status' }, '正在读取两轮结构化汇报…') : null,
        state.error ? h('p.tc-err', { role: 'alert' }, state.error) : null,
        !state.loading ? h('button.btn.sm', { type: 'button', onclick: read }, state.error ? '重试读取汇报' : '重新读取汇报') : null,
        state.data ? reportView(state.data) : null,
      ]),
    ];
    const offHost = bus.on('host', () => state.dispose()), offWorkspace = bus.on('workspace', () => state.dispose());
    state.dispose = () => {
      retired = true; cancel(); state.expanded = false; state.data = null; state.error = ''; paint();
      offHost(); offWorkspace();
      if (pane.memberReportComparison === state) pane.memberReportComparison = null;
    };
    state.render = () => h('section.tc-report-comparison', { dataset: { key }, 'aria-label': '两轮结构化汇报对照' }, contents());
    pane.memberReportComparison = state;
  }
  return state.render();
}
