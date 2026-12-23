// Explicit metadata search: no feed enrichment, transcript reads or polling.
import { h, bus } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app } from './state.js';
import { errorLine } from './error-model.js';
import { previewArtifact } from './images.js';
import { toastError } from './ui.js';
import { stateLabel, reportBadge, checkBadge } from './team-model.js';

const fields = { summary: '汇报结论', reportFile: '报告路径', changed: '改动路径', 'artifact.label': '产物名称', 'artifact.path': '产物路径' };

export class TeamReportSearch {
  constructor(pane) {
    this.pane = pane;
    this.hostID = activeHostID(); this.wsID = app.wsId; this.run = pane.run;
    this.query = ''; this.history = false; this.seq = 0;
    this.rows = []; this.data = null; this.error = ''; this.loading = false;
    this.off = ['host', 'workspace'].map((event) => bus.on(event, () => this.close()));
  }
  current() {
    return !this.closed && !this.pane.disposed && this.pane.teamReportSearch === this
      && activeHostID() === this.hostID && app.wsId === this.wsID && this.pane.run === this.run;
  }
  cancel() { this.seq++; this.abort?.abort(); this.abort = null; this.loading = false; }
  close() {
    if (this.closed) return;
    this.closed = true; this.cancel(); this.off.forEach((off) => off());
    if (this.pane.teamReportSearch === this) this.pane.teamReportSearch = null;
    this.pane.teamSearchComposing = false;
    this.pane.reportControl.reset();
  }
  changed() {
    this.cancel(); this.rows = []; this.data = null; this.error = '';
  }
  async search(offset = 0) {
    if (!this.current()) return;
    this.cancel();
    const query = this.query.trim(), history = this.history;
    if (!query) { this.changed(); this.update(); return; }
    const seq = this.seq, controller = this.abort = new AbortController();
    this.loading = true; this.error = '';
    if (!offset) { this.rows = []; this.data = null; }
    this.update();
    try {
      const data = await apiFor(this.hostID).teamReportSearch(this.run, this.wsID, query,
        { history, offset, signal: controller.signal });
      if (!this.current() || seq !== this.seq || controller.signal.aborted) return;
      if (data.workspace !== this.wsID || data.run !== this.run || data.query !== query || data.history !== history) {
        throw new Error('搜索响应与当前团队不一致，请重试');
      }
      this.data = data;
      // Pages can overlap when records arrive between explicit reads. Keep
      // each execution's identity; never redirect a hit to its family's latest.
      this.rows = [...new Map([...(offset ? this.rows : []), ...data.rows].map((row) => [row.id, row])).values()];
    } catch (e) {
      if (!this.current() || seq !== this.seq || controller.signal.aborted) return;
      this.error = '搜索失败：' + errorLine(e);
    } finally {
      if (this.current() && seq === this.seq) {
        this.loading = false; this.abort = null; this.update();
      }
    }
  }
  input() {
    const change = (e) => {
      this.query = e.currentTarget.value; this.changed();
      if (!this.pane.teamSearchComposing && !e.isComposing) this.update();
    };
    return h('input.text.team-search', { key: 'team-report-query', type: 'search', value: this.query, maxlength: '200',
      placeholder: '结论词或文件路径，按 Enter 搜索', 'aria-label': '搜索团队汇报与文件', dataset: { key: 'team-report-query', localEscape: '1' },
      oninput: change, oncompositionstart: () => { this.pane.teamSearchComposing = true; },
      oncompositionend: (e) => { this.pane.teamSearchComposing = false; change(e); },
      onkeydown: (e) => {
        if (e.isComposing || e.keyCode === 229 || this.pane.teamSearchComposing) return;
        if (e.key === 'Enter') { e.preventDefault(); this.search(); }
        else if (e.key === 'Escape') {
          e.preventDefault(); e.stopPropagation(); this.close();
          this.pane.reportControl.toggle.focus();
        }
      } });
  }
  update() {
    if (this.current()) this.pane.reportControl.results.replaceChildren(this.render(this.pane.ctx));
  }
  render(ctx) {
    const c = this.data?.coverage;
    const incomplete = c && (c.truncated || c.unreadable > 0 || c.scopeUnreadable > 0);
    const coverage = c ? `已读取本团队 ${c.executions} 轮，搜索 ${c.searched} ${this.history ? '轮' : '个任务族的最新轮'}；`
      + `${c.missingReports} 轮没有已接收汇报，${c.protocolErrors} 轮汇报异常。` : '';
    const count = incomplete && !this.history ? '覆盖不完整，最新轮次尚未确认。'
      : `${incomplete ? '已读记录' : '本次搜索'}命中 ${this.data?.total} 轮；当前列出 ${this.rows.length} 轮。`;
    const gaps = c ? [c.reason,
      c.unreadable ? `${c.unreadable} 条任务元数据不可读（所属团队未知）` : '',
      c.scopeUnreadable ? `${c.scopeUnreadable} 条团队范围元数据缺失或不可读` : '',
    ].filter(Boolean).join('；') : '';
    const box = h('section.team-report-results', { 'aria-label': '汇报与文件搜索结果', dataset: { key: 'team-report-results' } },
      h('div.team-report-actions', h('button.btn.sm', { type: 'button', onclick: () => this.search() }, '搜索'),
        h('label', h('input', { type: 'checkbox', checked: this.history, dataset: { key: 'team-report-history' },
          onchange: (e) => { this.history = e.currentTarget.checked; this.changed(); this.search(); } }), ' 包括历史轮次'),
        this.loading ? h('button.btn.sm', { type: 'button', onclick: () => { this.cancel(); this.error = '搜索已取消'; this.update(); } }, '取消搜索') : null),
      h('p.team-note', '仅查已接收的结论、报告与产物路径、改动路径；按字面子串匹配，忽略大小写。'),
      h('p.team-note', { role: 'status', 'aria-live': 'polite', dataset: { key: 'team-report-status' } },
        this.loading ? '正在搜索…' : this.error || (this.data ? count + coverage : '输入结论词或文件路径后搜索。')),
      incomplete ? h('p.team-note.warn', `${gaps}。`
        + (this.history ? '当前仅列出已读轮次，轮次序号基于已读记录，覆盖不完整。' : '无法确认各任务族最新轮；请重试或勾选历史检索已读轮次。')) : null,
      c?.protocolErrors ? h('p.team-note.warn', '汇报协议异常时，无法确认接收状态的报告路径和产物不参与匹配。') : null,
      c?.errors?.length ? h('p.team-note.warn', [...new Set(c.errors)].join('；')) : null);
    for (const row of this.rows) {
      const currentRow = () => this.current() && this.rows.includes(row);
      const card = { state: row.state, outcome: row.outcome, reportError: row.reportError, check: { state: row.check } };
      const badge = reportBadge(card), check = checkBadge(card);
      box.append(h('article.team-report-hit', { dataset: { key: 'report-hit:' + row.id } },
        h('button.team-report-open', { type: 'button', onclick: () => { if (currentRow()) this.pane.openMember('task:' + row.id); } },
          h('b', row.name || '未命名任务'), h('span.team-note', `第 ${row.round}/${row.rounds} 轮 · ${row.id}${row.id !== row.latest ? ' · 历史轮次' : ''}`)),
        h('div.team-note', `进程：${stateLabel(row.state)}${badge ? ' · ' + badge.text : ''}${check ? ' · ' + check.text + '（记录）' : ''}`),
        row.reportError ? h('p.team-note.warn', row.reportError) : null,
        ...row.matches.map((match) => h('div.team-report-match', h('span.team-note', `${fields[match.field] || match.field}：`),
          h('span', match.snippet), match.path ? h('button.btn.sm', { type: 'button', title: match.path,
            onclick: () => {
              if (!currentRow()) return;
              previewArtifact({ hostID: this.hostID, ws: this.wsID, ctx, path: match.path, terminal: this.pane.agent?.terminal }).catch((e) => toastError('打开文件失败', e));
            } }, '打开文件') : null)),
        row.moreMatches ? h('p.team-note', `另有 ${row.moreMatches} 个字段命中，打开该轮查看。`) : null));
    }
    if (this.data?.next != null) box.append(h('button.btn.sm', { type: 'button', disabled: this.loading,
      onclick: () => this.search(this.data.next) }, '更多结果'));
    return box;
  }
}

// Keep this input out of the summary morph. Only the user starts a search,
// and a feed refresh must leave both its selection and IME composition alone.
export function reportControl(pane) {
  const results = h('div');
  const toggle = h('button.btn.sm', { type: 'button', dataset: { key: 'team-report-mode' }, onclick() {
    if (pane.teamReportSearch) {
      pane.teamReportSearch.close();
      toggle.focus();
      return;
    }
    const search = pane.teamReportSearch = new TeamReportSearch(pane);
    const input = search.input();
    toggle.textContent = '收起';
    toggle.setAttribute('aria-expanded', 'true');
    row.replaceChildren(input, toggle);
    search.update();
    input.focus();
  } });
  const row = h('div.team-report-actions');
  const el = h('div.session-reports', { dataset: { draft: 'off' } }, row, results);
  function reset() {
    toggle.textContent = '查找汇报与文件';
    toggle.setAttribute('aria-expanded', 'false');
    row.replaceChildren(toggle);
    results.replaceChildren();
  }
  reset();
  return { el, toggle, results, reset };
}
