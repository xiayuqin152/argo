// Usage statistics: the compact 「今日 Token」 status-bar indicator and the
// click-through panel (docs/api.md, usage_stats). The data comes from the
// native Claude/Codex transcripts via GET /api/usage/summary; no chart library
// is used — the bars are CSS.
import { h, morph, icon, bus, store } from './util.js';
import { app, hostFocused } from './state.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { register } from './commands.js';
import { toast, toastError, registerDialog, menuOpen } from './ui.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { formatTokens } from './usage.js';
import { focusableElements, captureFocusTarget, restoreFocus } from './focus.js';
import { createVisiblePoller, bindPageVisibility } from './polling.js';
import { setLivePanelOpen, createLiveView, speedSuffixText, speedSuffixTitle } from './tps-live.js';
import {
  usageIndicatorText, usageIndicatorTitle, formatCost, todayOf,
  dayBars, rankRows, pricingNote, pricingAction, pricingRows, pricingPayload, blankPricingRow,
  coverageText, metricOf, cacheHitPercent, PANEL_DAYS, panelDays, emptyUsage,
} from './usagestats-model.js';

// withCache switches the panel's figures to the four-counter total; the
// default leaves cache reads out (US-03). The status bar always uses the
// default figure.
const WITH_CACHE_KEY = 'loom.usage.withCache';
let withCache = store.get(WITH_CACHE_KEY, false) === true;
// US-10: the panel's range (today, 7 or 30 days), kept like withCache. The
// status bar reads today from whichever range was loaded.
const DAYS_KEY = 'loom.usage.days';
let days = panelDays(store.get(DAYS_KEY, 7));
// Ranking columns showing every row instead of the top 5, and whether the
// 「其他」 row of 按工作区 is open (UD-10). Per page, not saved.
const expanded = new Set();
let otherOpen = false;

let summary = null;
let upstream = null;
let upstreamError = null;
let error = '';
let seq = 0;
let panel = null;
let liveView = null;
let forceNext = false;
let activeRead = null;
let claiming = null;
let removing = null;
const addingProjects = new Set();
// The inline price-table editor (feat/usage-by-repo); null when closed.
let pricingEdit = null;
const pricingRowKeys = new WeakMap();
let nextPricingRowId = 0;
function pricingRowKey(row) {
  let id = pricingRowKeys.get(row);
  if (!id) { id = 'pr-' + (++nextPricingRowId); pricingRowKeys.set(row, id); }
  return id;
}
function uniqueKey(used, base) {
  const k = String(base);
  if (!used.has(k)) { used.add(k); return k; }
  let n = 2;
  while (used.has(`${k}#${n}`)) n++;
  const out = `${k}#${n}`;
  used.add(out);
  return out;
}

let lastUsageText = null;
let lastUsageTitle = null;
function emitUsage() {
  const text = error ? '今日 —' : usageIndicatorText(summary);
  const title = error ? '用量统计读取失败：' + error : usageIndicatorTitle(summary);
  if (text === lastUsageText && title === lastUsageTitle) return;
  lastUsageText = text;
  lastUsageTitle = title;
  bus.emit('usage');
}

const usagePoller = createVisiblePoller({
  load: () => {
    if (!panel && app.settings.usageIndicator === false) return Promise.resolve({ skipped: true });
    const includeUpstream = !!panel;
    const requestDays = panel ? days : 1;
    const read = { my: ++seq, hostID: activeHostID(), force: forceNext, includeUpstream, requestDays };
    activeRead = read;
    forceNext = false;
    const client = apiFor(read.hostID);
    return usageLoadPair(client, requestDays, read.force, { includeUpstream }).then((result) => ({ ...result, read }));
  },
  onData: (payload) => {
    if (payload?.skipped) return null;
    const { data, health, healthError, read } = payload;
    if (read !== activeRead || read.my !== seq || !hostFocused(read.hostID)) return null;
    // A range switched while this read was in flight (or a closed-panel 1-day
    // read landed after the panel opened): read the chosen range now.
    if (panel && data?.days !== days) { forceNext = true; return 0; }
    summary = data;
    if (read.includeUpstream) {
      upstream = health;
      upstreamError = healthError;
    }
    error = '';
    emitUsage();
    panel?.render();
    if (data?.scanning) { forceNext = true; return 1200; }
    return null;
  },
  onError: (e) => {
    const read = activeRead;
    if (!read || read.my !== seq || !hostFocused(read.hostID)) return null;
    error = e?.message || String(e);
    emitUsage();
    panel?.render();
    return null;
  },
});

export function load(force = false) {
  forceNext ||= force;
  return usagePoller.refresh();
}

// usageIndicator is the status-bar button; null when the user turned it off.
// The live output speed is appended only while output is being generated, so
// the item stays short when nothing runs.
export function usageIndicator() {
  if (app.settings.usageIndicator === false) return null;
  const speed = app.settings.workspaceMode === 'session' ? '' : speedSuffixText();
  const text = (error ? '今日 —' : usageIndicatorText(summary)) + speed;
  const base = error ? '用量统计读取失败：' + error : usageIndicatorTitle(summary);
  const title = speed ? base + '\n' + speedSuffixTitle() : base;
  return h('button.sb-item.usage', {
    type: 'button', dataset: { key: 'usage' }, title, 'aria-label': title,
    onclick: () => openUsagePanel(),
  }, app.settings.workspaceMode === 'session' ? null : icon('chart'), text);
}

function metric(label, value, title) {
  return h('div.us-metric', title ? { title } : {}, h('span.us-metric-label', label), h('span.us-metric-value', value));
}

function barChart(data) {
  const used = new Set();
  return h('div.us-days', { style: { gridTemplateColumns: `repeat(${data.length}, minmax(0, 1fr))` } }, data.map((d, i) => h('div.us-day', {
    key: uniqueKey(used, d.date || ('day-' + i)),
    title: `${d.date}：Token ${d.tokens} · ${d.requests} 次请求${d.cost != null ? ` · ${formatCost(d.cost, summary.pricing?.currency)}${d.costPartial ? '（部分）' : ''}` : ''}`,
  }, h('div.us-bar-wrap', h('i.us-bar', { style: { height: d.height + '%' } })),
  h('span.us-day-label', d.label || '\u00a0'))));
}

function rowTitle(r) {
  return `${r.name}：Token ${r.tokens} · ${r.requests} 次请求${r.cost != null ? ` · ${formatCost(r.cost, summary.pricing?.currency)}${r.costPartial ? '（部分）' : ''}` : ''}`;
}

function rankRow(r, { key, tag = null, onclick = null, extra = null } = {}) {
  const head = h('div.us-rank-head', h('span.us-rank-name', r.name), tag, h('span.us-rank-val', r.tokens));
  const bar = h('div.us-rank-bar', h('i', { style: { width: r.share + '%' } }));
  const props = key !== undefined ? { key } : {};
  if (!onclick) return h('div.us-rank-row', { ...props, title: rowTitle(r) }, head, bar, extra);
  return h('div.us-rank-row', props, h('button.us-rank-open', { type: 'button', title: rowTitle(r), 'aria-expanded': extra ? 'true' : undefined, onclick }, head, bar), extra);
}

// moreToggle shows every row of a ranking, or the top n again.
function moreToggle(key, count, n) {
  if (count <= n) return null;
  const open = expanded.has(key);
  return h('button.us-more', { type: 'button', onclick: () => { open ? expanded.delete(key) : expanded.add(key); panel?.render(); } },
    open ? '收起' : `展开全部 ${count}`);
}

function rankColumn(key, title, rows, rowOptions = () => ({})) {
  const list = rankRows(rows, expanded.has(key) ? Infinity : 5, withCache);
  const used = new Set();
  return h('div.us-rank', { key: 'col-' + key }, h('h4', title),
    list.length ? list.map((r) => rankRow(r, { key: uniqueKey(used, r.row.name ?? r.name), ...rowOptions(r) })) : h('p.us-none', '暂无数据'),
    moreToggle(key, (rows || []).length, 5));
}

// The 「其他」 row opens the usage outside every Project per repository (or
// per top-level directory when no checkout resolves); a row can be added as
// a Project (UD-10).
function workspaceRowOptions(r) {
  if (r.name !== '其他' || !(summary.byOther || []).length) return {};
  return { onclick: () => { otherOpen = !otherOpen; panel?.render(); }, extra: otherOpen ? otherList() : null };
}

function otherList() {
  const rows = summary.byOther || [];
  const list = rankRows(rows, expanded.has('other') ? Infinity : 5, withCache);
  const used = new Set();
  return h('div.us-other',
    rows.some((r) => r.repo) ? h('h5.us-other-title', '按仓库') : null,
    list.map((r) => otherItem(r, uniqueKey(used, (r.row.repo ? 'repo:' : 'dir:') + (r.row.path || r.name)))),
    moreToggle('other', rows.length, 5));
}

function otherLastDay(row) {
  return (row.children || []).reduce((max, c) => (c.lastDay > max ? c.lastDay : max), '');
}

function otherItem(r, itemKey) {
  const children = r.row.children || [];
  const key = 'other:' + r.row.path;
  const open = expanded.has(key);
  const name = children.length
    ? h('button.us-other-open', {
      type: 'button', dataset: { path: r.row.path }, 'aria-expanded': String(open),
      title: open ? '收起这个仓库的工作树' : '展开这个仓库的工作树',
      onclick: () => toggleOther(r.row.path),
    }, icon(open ? 'chevronDown' : 'chevron', 'us-other-chevron'), h('span.us-rank-name', r.name))
    : h('span.us-rank-name', r.name);
  const last = otherLastDay(r.row);
  const title = `${r.row.path || r.name}\n${rowTitle(r)}${last ? ` · 最后活动 ${last}` : ''}`;
  const adding = addingProjects.has(`${activeHostID()}\0${r.row.path}`);
  return h('div.us-other-item', { key: itemKey },
    h('div.us-other-row', { title },
      name, h('span.us-rank-val', r.tokens),
      r.row.addable ? h('button.us-add', { type: 'button', disabled: adding, title: `把 ${r.row.path} 添加为项目，之后它的用量单独成行`, onclick: () => addProject(r.row) }, adding ? '添加中…' : '添加为项目') : null),
    open ? otherChildren(r) : null);
}

function otherChildren(r) {
  const key = 'other:' + r.row.path;
  if (!expanded.has(key)) return null;
  const used = new Set();
  return h('div.us-other-children', (r.row.children || []).map((c) => h('div.us-other-child', {
    key: uniqueKey(used, c.path || c.name),
    title: `${c.path}：Token ${formatTokens(metricOf(c, withCache)) || '0'}${c.lastDay ? ` · 最后活动 ${c.lastDay}` : ''}`,
  }, h('span.us-rank-name', c.name),
  h('span.us-other-last', c.lastDay ? `最后活动 ${c.lastDay.slice(5)}` : ''),
  h('span.us-rank-val', formatTokens(metricOf(c, withCache)) || '0'))));
}

function toggleOther(path) {
  const key = 'other:' + path;
  if (expanded.has(key)) expanded.delete(key);
  else expanded.add(key);
  panel?.render();
  [...(panel?.body.querySelectorAll('.us-other-open') || [])].find((b) => b.dataset.path === path)?.focus();
}

async function addProject(row) {
  const path = row.path;
  const hostID = activeHostID();
  const pendingKey = `${hostID}\0${path}`;
  if (!path || addingProjects.has(pendingKey)) return;
  // A repository row is added as that repository, under its displayed name;
  // a directory row keeps its basename.
  const name = row.repo ? row.name : (path.split('/').filter(Boolean).pop() || path);
  addingProjects.add(pendingKey);
  panel?.render();
  try {
    await apiFor(hostID).createProject({ name, path });
    if (hostFocused(hostID)) {
      toast(`已添加项目「${name}」`);
      load(true);
    }
  } catch (e) {
    if (hostFocused(hostID)) toastError('添加项目失败：', e);
  } finally {
    addingProjects.delete(pendingKey);
    if (hostFocused(hostID)) panel?.render();
  }
}

// 按 Agent (US-08): the runs Argo started open their terminal or native
// session (the review rows' path); usage of other sessions is per cwd.
function agentRowOptions(r) {
  if (r.row.kind !== 'agent') return { tag: h('span.us-tag', { title: '不是 Argo 启动的会话，按工作目录合计' }, '外部') };
  const hostID = activeHostID();
  return { onclick: () => { closePanel(false); bus.emit('digest-open', { kind: 'agent', id: r.row.run, ws: r.row.workspace || '', engine: r.row.engine || '', session: r.row.session || '', hostID }); } };
}

function cliRowOptions(r) {
  if (r.row.declared) {
    const owner = r.row.owner;
    return { tag: h('span.us-declared-actions',
      h('span.us-tag', { title: '没有 Argo 记录的会话按 profile 声明的 models 归到这个 CLI' }, '按模型声明'),
      owner?.models?.length ? h('button.us-add.us-claim-remove', {
        type: 'button', title: '清除这个 CLI 的全部模型归属规则', 'aria-label': `移除 ${owner.name} 的全部模型归属`,
        disabled: !!removing, onclick: () => removeAttribution(r.row),
      }, removing?.command === owner.command ? '移除中…' : '移除全部归属') : null) };
  }
  if (!r.row.claim?.models?.length) return {};
  const open = claiming?.bucket === r.row.name;
  return {
    tag: h('button.us-add.us-claim-open', { type: 'button', 'aria-expanded': open ? 'true' : 'false', onclick: () => toggleClaim(r.row) }, '认领'),
    extra: open ? claimEditor(r.row) : null,
  };
}

function toggleClaim(row) {
  if (claiming?.bucket === row.name) {
    claiming = null;
    panel?.render();
    panel?.body.querySelector('.us-claim-open')?.focus();
    return;
  }
  claiming = {
    bucket: row.name, engine: row.claim.engine, model: row.claim.models[0].name,
    command: '', profiles: row.claim.candidates || [], error: '', saving: false, hostID: activeHostID(),
  };
  if (!claiming.profiles.length) claiming.error = '没有可归属的同引擎包装 CLI';
  panel?.render();
  panel?.body.querySelector('.us-claim-model input')?.focus();
}

function claimPercent(row, model) {
  const whole = metricOf(row, true);
  if (!whole) return '0%';
  const value = metricOf(model, true) * 100 / whole;
  return (value > 0 && value < 0.1 ? '<0.1' : String(Math.round(value * 10) / 10)) + '%';
}

function claimEditor(row) {
  const current = claiming;
  const profiles = current.profiles || [];
  const usedModels = new Set();
  const usedProfiles = new Set(['']);
  return h('div.us-claim',
    h('p.us-claim-note', '按完整模型名归到一个包装 CLI；同一模型不能归到多个 CLI。占比按四项 Token 合计。'),
    h('div.us-claim-models', { role: 'radiogroup', 'aria-label': '要认领的模型' },
      row.claim.models.slice(0, 5).map((m) => h('label.us-claim-model', { key: uniqueKey(usedModels, 'claim-model-' + m.name) },
        h('input', { type: 'radio', name: 'us-claim-model', value: m.name, checked: current.model === m.name, disabled: current.saving, onchange: () => { current.model = m.name; } }),
        h('code.us-claim-model-name', m.name),
        h('span.us-claim-share', claimPercent(row, m))))),
    h('select.us-claim-cli', { 'aria-label': '归到 CLI', disabled: current.saving || !current.profiles, onchange: (e) => {
      current.command = e.target.value;
      const save = panel?.body.querySelector('.us-claim-save');
      if (save) save.disabled = current.saving || !current.model || !current.command || !current.profiles;
    } },
      h('option', { key: '', value: '' }, '选择 CLI'),
      profiles.map((p) => h('option', { key: uniqueKey(usedProfiles, p.command), value: p.command, selected: current.command === p.command },
        p.name === p.command ? p.name : `${p.name}（${p.command}）`))),
    current.error ? h('p.us-error.us-claim-error', { role: 'alert' }, current.error) : null,
    h('button.btn.sm.us-claim-save', { type: 'button', disabled: current.saving || !current.model || !current.command || !current.profiles, onclick: () => saveClaim() },
      current.saving ? '保存中…' : '保存归属'));
}

async function saveClaim() {
  const current = claiming;
  const profile = current?.profiles?.find((p) => p.command === current.command);
  if (!current || !profile || !current.model || current.saving) return;
  const models = [...(profile.models || [])];
  if (!models.includes(current.model)) models.push(current.model);
  current.saving = true;
  current.error = '';
  panel?.render();
  try {
    await apiFor(current.hostID).editProfile({ action: 'models', command: profile.command, models });
    if (claiming === current) claiming = null;
    if (hostFocused(current.hostID)) {
      toast(`已把 ${current.model} 归到 ${profile.name}`);
      load(true);
    }
  } catch (e) {
    if (claiming !== current) return;
    current.saving = false;
    current.error = e?.message || String(e);
    panel?.render();
    panel?.body.querySelector('.us-claim-save')?.focus();
  }
}

async function removeAttribution(row) {
  const owner = row.owner;
  if (!owner || removing) return;
  const current = { command: owner.command, hostID: activeHostID() };
  removing = current;
  panel?.render();
  try {
    await apiFor(current.hostID).editProfile({ action: 'models', command: owner.command, models: [] });
    if (hostFocused(current.hostID)) {
      toast(`已移除 ${owner.name} 的全部模型归属`);
      load(true);
    }
  } catch (e) {
    if (hostFocused(current.hostID)) toastError('移除归属失败：', e);
  } finally {
    if (removing === current) {
      removing = null;
      panel?.render();
    }
  }
}

// 价格表（feat/usage-by-repo）: the note's button opens the editor inline.
// The table lives in config.json, which the gateway shares, so saving goes
// through the server's minimal-key update; amounts appear on the next read.
function pricingBlock(summary) {
  const action = pricingAction(summary);
  const open = !!pricingEdit;
  return h('div.us-pricing-block',
    h('div.us-pricing-line',
      h('p', pricingNote(summary)),
      h('button.us-add.us-pricing-open', {
        type: 'button', title: action.title, 'aria-expanded': open ? 'true' : 'false', disabled: pricingEdit?.saving,
        onclick: () => openPricingEditor(),
      }, open ? '收起' : action.label)),
    open ? pricingEditor() : null);
}

async function openPricingEditor() {
  if (pricingEdit) {
    pricingEdit = null;
    panel?.render();
    return;
  }
  const hostID = activeHostID();
  const current = { hostID, loading: true, error: '', warnings: [], currency: 'USD', rows: null, saving: false };
  pricingEdit = current;
  panel?.render();
  try {
    const table = await apiFor(hostID).usagePricing();
    if (pricingEdit !== current) return;
    pricingEdit.loading = false;
    pricingEdit.currency = table?.currency || 'USD';
    pricingEdit.warnings = table?.warnings || [];
    pricingEdit.rows = pricingRows(table, summary);
    panel?.render();
    revealPricing();
    panel?.body.querySelector('.us-pricing-model')?.focus();
  } catch (e) {
    if (pricingEdit !== current) return;
    pricingEdit.loading = false;
    pricingEdit.error = e?.message || String(e);
    panel?.render();
    revealPricing();
  }
}

function revealPricing() {
  panel?.body.querySelector('.us-pricing')?.scrollIntoView({ block: 'nearest' });
}

function pricingEditor() {
  const current = pricingEdit;
  if (current.loading) return h('div.us-pricing', { key: 'pricing-loading' }, h('p.us-pricing-hint', '正在读取价格表…'));
  if (!current.rows || current.warnings.length) return h('div.us-pricing', { key: 'pricing-error' },
    h('p.us-pricing-error', { role: 'alert' }, '读取价格表失败：' + (current.error || current.warnings.join('；'))),
    h('button.btn.sm.us-pricing-retry', { type: 'button', onclick: () => { pricingEdit = null; openPricingEditor(); } }, '重试'));
  return h('div.us-pricing', { key: 'pricing-form', dataset: { key: 'usage-pricing' } },
    h('div.us-pricing-head',
      h('span.us-pricing-title', '单价（每百万 token）'),
      h('label.us-pricing-currency-field', h('span', '币种'),
        h('input.us-pricing-currency', {
          type: 'text', value: current.currency, maxlength: '16', disabled: current.saving,
          'aria-label': '币种', title: '金额会带上这个单位，例如 USD、CNY',
          oninput: (e) => { current.currency = e.target.value; },
        }))),
    h('p.us-pricing-hint', '单价由你填写，不内置任何价格。新模型的单价全留空时保持未定价；其余空白项按 0 计。'),
    h('div.us-pricing-rows', current.rows.map((row, index) => pricingRow(row, index))),
    current.error ? h('p.us-pricing-error', { role: 'alert' }, current.error) : null,
    h('div.us-pricing-actions',
      h('button.btn.sm.us-pricing-add', { type: 'button', disabled: current.saving, onclick: () => addPricingRow() }, '添加模型'),
      h('button.btn.sm.us-pricing-save', { type: 'button', disabled: current.saving, onclick: () => savePricing() }, current.saving ? '保存中…' : '保存'),
      h('button.btn.sm', { type: 'button', disabled: current.saving, onclick: () => { pricingEdit = null; panel?.render(); } }, '取消')));
}

function pricingRow(row, index) {
  const field = (key, label) => h('label.us-pricing-field',
    h('span', label),
    h('input.us-pricing-input', {
      type: 'number', min: '0', step: 'any', inputmode: 'decimal', value: row[key], disabled: pricingEdit?.saving,
      oninput: (e) => { row[key] = e.target.value; pricingEdit.error = ''; },
    }));
  return h('div.us-pricing-row', { key: pricingRowKey(row), dataset: { key: 'usage-price-row-' + index } },
    h('input.us-pricing-model', {
      type: 'text', value: row.model, title: row.model, placeholder: '模型名', 'aria-label': '模型名', disabled: pricingEdit?.saving,
      oninput: (e) => { row.model = e.target.value; },
    }),
    field('input', '输入'), field('output', '输出'), field('cacheRead', '缓存读'), field('cacheWrite', '缓存写'),
    h('button.us-add.us-pricing-copy', {
      type: 'button', title: '复制这一行的单价，模型名留空', disabled: pricingEdit?.saving,
      onclick: () => addPricingRow({ input: row.input, output: row.output, cacheRead: row.cacheRead, cacheWrite: row.cacheWrite }),
    }, '复制'),
    h('button.us-add.us-pricing-remove', {
      type: 'button', title: '移除这一行', disabled: pricingEdit?.saving,
      onclick: () => removePricingRow(row),
    }, '移除'));
}

function addPricingRow(prices = {}) {
  if (!pricingEdit) return null;
  const row = blankPricingRow(prices);
  pricingEdit.rows.push(row);
  panel?.render();
  revealPricing();
  const models = panel?.body.querySelectorAll('.us-pricing-model');
  models?.[models.length - 1]?.focus();
  return row;
}

function removePricingRow(row) {
  if (!pricingEdit) return;
  const index = pricingEdit.rows.indexOf(row);
  pricingEdit.rows = pricingEdit.rows.filter((r) => r !== row);
  panel?.render();
  revealPricing();
  // Keep keyboard focus in the table instead of falling through to the time
  // range: the neighbour that took this row's place, the new last row when the
  // final row went, or the add-model button once no rows remain.
  const remaining = panel?.body.querySelectorAll('.us-pricing-row') || [];
  if (!remaining.length) {
    panel?.body.querySelector('.us-pricing-add')?.focus();
    return;
  }
  const target = remaining[Math.min(Math.max(index, 0), remaining.length - 1)];
  target?.querySelector('.us-pricing-remove')?.focus();
}

async function savePricing() {
  const current = pricingEdit;
  if (!current || current.saving || !current.rows || current.warnings.length) return;
  let payload;
  try {
    payload = pricingPayload(current.rows, current.currency);
  } catch (e) {
    current.error = e?.message || String(e);
    panel?.render();
    revealPricing();
    return;
  }
  current.saving = true;
  current.error = '';
  panel?.render();
  try {
    await apiFor(current.hostID).saveUsagePricing(payload);
    if (pricingEdit !== current) return;
    pricingEdit = null;
    toast('已保存价格表，金额按你填的单价估算');
    if (hostFocused(current.hostID)) load(true);
    panel?.render();
  } catch (e) {
    if (pricingEdit !== current) return;
    current.saving = false;
    current.error = e?.message || String(e);
    panel?.render();
    revealPricing();
    // The editor is re-enabled after a failed PUT: return focus to Save so the
    // user does not jump to the time range. The draft rows and error stay put.
    panel?.body.querySelector('.us-pricing-save')?.focus();
  }
}

function rangeSwitch() {
  return h('div.us-days-switch', { role: 'group', 'aria-label': '时间范围' }, PANEL_DAYS.map(([d, label]) =>
    h('button.us-range-btn' + (d === days ? '.on' : ''), { key: 'range-' + d, type: 'button', 'aria-pressed': d === days ? 'true' : 'false', onclick: () => setDays(d) }, label)));
}

function setDays(d) {
  if (d === days) return;
  days = d;
  store.set(DAYS_KEY, days);
  load(true);
  panel?.render();
  panel?.body.querySelector('.us-days-switch .us-range-btn.on')?.focus();
}

const UPSTREAM_KINDS = ['no_eligible_upstream', 'rate_limit', 'upstream_request_failed', 'disconnected', 'quota', 'other'];
const UPSTREAM_KIND_LABELS = {
  no_eligible_upstream: '上游 503（no eligible upstream account）',
  rate_limit: '上游限流（429）',
  upstream_request_failed: '上游请求失败',
  disconnected: '上游连接中断',
  quota: '上游额度限制',
  other: '上游错误',
};

// usageLoadPair keeps the summary usable when the host predates the upstream
// endpoint or that one read fails. Only the summary error rejects the whole
// pair; the upstream failure is data for the panel, never a reason to hide a
// successful summary.
export function usageLoadPair(client, days, force, { includeUpstream = true } = {}) {
  const summary = client.usageSummary(days, force);
  if (!includeUpstream) {
    return summary.then((data) => ({ data, health: null, healthError: null }));
  }
  const health = Promise.resolve().then(() => client.upstreamStatus(days, force)).then(
    (data) => ({ data, error: null }),
    (error) => ({ data: null, error }),
  );
  return Promise.all([summary, health]).then(([data, up]) => ({ data, health: up.data, healthError: up.error }));
}

export function upstreamNotice(health, healthError) {
  if (health || !healthError) return null;
  const status = Number(healthError?.status) || 0;
  if (status === 404 || status === 405) return { kind: 'upgrade', text: '上游统计需要升级该主机后才能查看' };
  return { kind: 'error', text: '上游统计读取失败：' + (healthError?.message || String(healthError)) };
}

// upstreamHourly is the 24-hour view. It is independent of the selected days:
// just after midnight the selected day can have zero errors while the last
// 24 hours still show yesterday's burst.
export function upstreamHourly(upstream) {
  const hours = upstream?.hourly || [];
  const totals = new Map();
  let errors = 0;
  for (const hour of hours) {
    errors += hour.errors || 0;
    for (const [kind, count] of Object.entries(hour.byKind || {})) totals.set(kind, (totals.get(kind) || 0) + count);
  }
  const kinds = UPSTREAM_KINDS.map((name, index) => ({ name, index, label: UPSTREAM_KIND_LABELS[name] || name, errors: totals.get(name) || 0 })).filter((r) => r.errors);
  return { hours, errors, hasErrors: errors > 0, kinds };
}

function upstreamRankColumn(title, rows, showRate) {
  const used = new Set();
  return h('div.us-up-rank', { key: title }, h('h4', title), rows?.length
    ? rows.slice(0, 5).map((r) => h('div.us-up-rank-row', { key: uniqueKey(used, r.name) },
      h('span.us-up-rank-name', { title: r.name }, r.label || r.name),
      h('span.us-up-rank-value', `${r.errors} 次 / ${r.sessions} 会话${showRate ? ` · ${r.errorRate.toFixed(1)}%` : ''}`)))
    : h('p.us-none', '暂无错误'));
}

function upstreamSection() {
  if (!upstream) {
    const notice = upstreamNotice(null, upstreamError);
    if (!notice) return null;
    return h('section.us-section.us-upstream', { key: 'upstream-notice' },
      h('div.us-section-head', h('h3', '上游健康'), h('span.us-range', '原生错误记录 · 不调用模型')),
      notice.kind === 'upgrade'
        ? h('p.us-none', notice.text)
        : h('p.us-error', { role: 'alert' }, notice.text));
  }
  const hourly = upstreamHourly(upstream);
  const max = Math.max(1, ...hourly.hours.map((h) => h.errors));
  const usedHours = new Set();
  const chart = hourly.hasErrors ? h('div.us-up-chart', { role: 'img', 'aria-label': '最近 24 小时上游错误，按类别堆叠' }, hourly.hours.map((hour, idx) =>
    h('div.us-up-hour', { key: uniqueKey(usedHours, hour.at || ('h-' + idx)), title: `${hour.at}：${hour.errors} 次上游错误` },
      h('div.us-up-stack', UPSTREAM_KINDS.map((kind, i) => {
        const count = hour.byKind?.[kind] || 0;
        return count ? h('i.us-up-kind-' + i, { style: { height: `${count * 100 / max}%` }, title: `${kind} ${count}` }) : null;
      }))))) : null;
  const selected = upstream.errors > 0;
  const usedLegend = new Set();
  return h('section.us-section.us-upstream',
    h('div.us-section-head', h('h3', '上游健康'), h('span.us-range', '原生错误记录 · 不调用模型')),
    h('div.us-up-summary', `${upstream.errors} 次错误 · 错误率 ${upstream.errorRate.toFixed(1)}%（近 ${upstream.days} 天）${!selected && hourly.hasErrors ? `；近 24 小时 ${hourly.errors} 次` : ''}`),
    chart,
    hourly.hasErrors ? h('div.us-up-legend', hourly.kinds.map((r) => h('span', { key: uniqueKey(usedLegend, r.name) }, h('i.us-up-kind-' + r.index), `${r.label} ${r.errors}`))) : null,
    !selected && !hourly.hasErrors ? h('p.us-none', '这段时间没有上游错误') : null,
    selected ? h('div.us-up-ranks',
      upstreamRankColumn('按错误类别', upstream.byKind, false),
      upstreamRankColumn('按 CLI（错误率）', upstream.byCli, true),
      upstreamRankColumn('按模型（错误率）', upstream.byModel, true)) : null);
}

function usageDetails(key, title, openSections, ...children) {
  return h('details.us-details', { key, dataset: { key }, open: openSections.has(key) },
    h('summary', { tabindex: '0' }, title), ...children);
}

function renderBody(body, openSections) {
  const burst = upstream?.burst;
  const burstAlert = burst ? h('p.us-up-burst', { key: 'burst', role: 'alert' }, burst.text + '；多个会话同类错误，优先检查共享上游') : null;
  if (error) {
    morph(body, [
      burstAlert,
      h('p.us-error', { key: 'err', role: 'alert' }, '读取用量失败：' + error),
      h('button.btn.sm', { key: 'retry', type: 'button', onclick: () => load(true) }, '重试'),
    ], { hold: 'none' });
    return;
  }
  if (!summary) {
    morph(body, [burstAlert, h('p.us-loading', { key: 'loading' }, '正在读取本地 transcript…')], { hold: 'none' });
    return;
  }
  const showingEmpty = !!body.querySelector('.us-empty');
  const empty = (summary.days === days || showingEmpty) ? emptyUsage(summary) : null;
  if (empty) { morph(body, [burstAlert, emptyBlock(empty, openSections)], { hold: 'none' }); return; }
  const today = todayOf(summary);
  const scanning = summary.scanning;
  const cost = today?.cost;
  const hit = cacheHitPercent(today);
  const caliber = withCache ? '含缓存读' : '不含缓存读';
  const usedAgents = new Set();
  morph(body, [
    h('section.us-today', { key: 'today' },
      h('div.us-today-main', { title: withCache ? '未缓存输入 + 输出 + 缓存读 + 缓存写' : '未缓存输入 + 输出 + 缓存写；缓存读见用量明细' },
        h('div.us-big', formatTokens(metricOf(today, withCache)) || '0'),
        h('div.us-cap', `今日 Token（${caliber}）`),
        h('span.us-cap', `${today?.requests || 0} 次请求`))),
    burstAlert,
    usageDetails('usage-totals', '用量明细 · 缓存与排行', openSections,
      h('div.us-metrics',
        metric('未缓存输入', formatTokens(today?.input) || '0'),
        metric('输出', formatTokens(today?.output) || '0'),
        metric('缓存读', formatTokens(today?.cacheRead) || '0'),
        metric('缓存写', formatTokens(today?.cacheWrite) || '0'),
        metric('命中率', hit === null ? '—' : hit + '%', '缓存读 ÷（未缓存输入 + 缓存读 + 缓存写）'),
        metric('请求', String(today?.requests || 0))),
      h('section.us-section',
        h('div.us-section-head', rangeSwitch(), scanning ? h('span.us-scan', '扫描中…') : h('span.us-range', { title: '按这个时区切分每天；可在 设置 › 通知 › 每日回顾 里改' }, summary.firstDay && summary.todayDate ? `${summary.firstDay.slice(5)} – ${summary.todayDate.slice(5)} · ${summary.timezone || '本地时区'}` : summary.timezone || '本地时区')),
        (summary.daily || []).length > 1 ? barChart(dayBars(summary, withCache)) : null),
      h('section.us-section',
        h('div.us-section-head', h('h3', `排行（${summary.days > 1 ? `近 ${summary.days} 天` : '今天'}）`),
          h('label.us-toggle', { title: '排行、柱状图和今日大数字是否计入缓存读' },
            h('input', { type: 'checkbox', checked: withCache, onchange: (e) => setWithCache(e.target.checked) }),
            '含缓存读')),
        h('div.us-ranks',
          rankColumn('cli', '按 CLI', summary.byCli, cliRowOptions),
          rankColumn('model', '按模型', summary.byModel),
          rankColumn('ws', '按工作区', summary.byWorkspace, workspaceRowOptions))),
      (summary.byAgent || []).length ? h('section.us-section.us-agents',
        h('h3', '按 Agent'),
        h('div.us-rank', rankRows(summary.byAgent, expanded.has('agent') ? Infinity : 10, withCache).map((r, i) =>
          rankRow(r, { key: uniqueKey(usedAgents, r.row.kind === 'agent' ? 'run:' + r.row.run : 'ext:' + (r.row.name + '#' + i)), ...agentRowOptions(r) })),
        moreToggle('agent', summary.byAgent.length, 10))) : null),
    // A failed/unsupported upstream read stays visible without opening any
    // details. Successful historical data is available on demand.
    upstream ? usageDetails('usage-upstream', '上游明细', openSections, upstreamSection()) : upstreamSection(),
    usageDetails('usage-prices', '价格与统计范围', openSections,
      h('section.us-notes',
        cost != null ? h('div.us-cost', { title: '金额 = 各项 token × 你填的单价 ÷ 100 万' },
          formatCost(cost, summary.pricing?.currency) + (today.costPartial ? '（部分模型未定价）' : ''),
          h('span.us-cost-note', '按你填的单价估算')) : null,
        pricingBlock(summary),
        h('p', coverageText(summary) + '只统计写进 transcript 的调用：CLI 自己的辅助调用（如生成标题）和没落盘的重试不在其中，所以请求数会比网关的账本少。'),
        summary.coverage?.uncovered?.length
          ? h('div.us-uncovered', h('b', '未覆盖的包装 CLI'),
            h('ul', summary.coverage.uncovered.map((u) => h('li', { title: u.command || '' }, `${u.name}：${u.reason}`))))
          : null,
        summary.warnings?.length
          ? h('details.us-warnings', { dataset: { key: 'usage-warnings' }, open: openSections.has('usage-warnings') },
            h('summary', { tabindex: '0' }, `警告（${summary.warnings.length}）`), h('ul', summary.warnings.map((w) => h('li', w))))
          : null)),
  ], { hold: 'none' });
}

// WOW-08: nothing in the range — one block with the reason, the directories
// that were read and where to set up a CLI; the range switch stays so a
// longer range is one click away.
function emptyBlock(e, openSections) {
  return h('section.us-empty', { key: 'empty' },
    h('div.us-section-head', rangeSwitch()),
    h('div.us-empty-body',
      h('span.us-empty-icon', { 'aria-hidden': 'true' }, icon('chart')),
      h('h3', e.title),
      h('p', e.reason),
      e.sources.length ? h('ul.us-empty-dirs', e.sources.map((s) => h('li', h('code', s.home), h('span', ` ${s.label} · ${s.files} 个 transcript`)))) : null,
      e.uncovered.length
        ? h('div.us-uncovered', h('b', '未覆盖的包装 CLI'), h('ul', e.uncovered.map((u) => h('li', { title: u.command || '' }, `${u.name}：${u.reason}`))))
        : null,
      summary.warnings?.length
        ? h('details.us-warnings', { dataset: { key: 'usage-warnings' }, open: openSections.has('usage-warnings') },
          h('summary', { tabindex: '0' }, `警告（${summary.warnings.length}）`), h('ul', summary.warnings.map((w) => h('li', w))))
        : null,
      h('p', '用 Claude Code、Codex 或它们的包装 CLI 跑过对话后，这里按天统计 Token。'),
      h('button.btn.sm', { type: 'button', onclick: () => { closePanel(false); void import('./settings.js').then((m) => m.openSettings('agent')); } }, icon('settings'), '设置 Agent CLI…')));
}

function setWithCache(on) {
  withCache = !!on;
  store.set(WITH_CACHE_KEY, withCache);
  panel?.render();
  // Re-rendering replaced the checkbox; keep keyboard focus on it.
  panel?.body.querySelector('.us-toggle input')?.focus();
}

function closePanel(restore = true) {
  if (!panel) return;
  claiming = null;
  removing = null;
  pricingEdit = null;
  const { root, onKey, dialog, unbindIme, prev, prevTarget } = panel;
  dialog.remove();
  unbindIme();
  root.remove();
  document.removeEventListener('keydown', onKey, true);
  panel = null;
  setLivePanelOpen(false);
  liveView?.destroy();
  liveView = null;
  if (restore) restoreFocus(prev, prevTarget);
}

export function openUsagePanel() {
  if (panel) { closePanel(); return true; }
  liveView = createLiveView();
  const summaryBody = h('div.us-summary');
  const openSections = new Set();
  // The live DOM stays attached while summary reads replace only their own
  // content. Chart hover, metric focus and live details survive each refresh.
  const body = h('div.usage-body', liveView.el, summaryBody);
  const closeBtn = h('button.icon-btn', { type: 'button', title: '关闭 (Esc)', 'aria-label': '关闭用量统计', onclick: () => closePanel() }, icon('x'));
  const refreshBtn = h('button.btn.sm', { type: 'button', title: '重新读取 transcript', onclick: () => load(true) }, '刷新');
  const box = h('section.usage-panel', { role: 'dialog', 'aria-modal': 'true', 'aria-label': '用量统计', tabindex: '-1' },
    h('header.usage-head', h('h2', '用量统计'), h('span.us-range', '本地原生 transcript'), refreshBtn, closeBtn),
    body);
  const ime = createImeGuard();
  const unbindIme = typeof box.addEventListener === 'function' ? bindImeGuard(box, ime) : () => {};
  const dialog = registerDialog({
    close: () => closePanel(false),
    onShortcut: (id) => { if (id === 'closeTab' || id === 'usageStats') closePanel(); },
  });
  const root = h('div.usage-backdrop', { 'data-native-overlay': true, onmousedown: (e) => { if (e.target === root && dialog.isTop() && !menuOpen()) closePanel(); } }, box);
  // A-05: the backdrop covers the page, so Tab cycles inside the panel (ui.js modal rule).
  const onKey = (e) => {
    if (!dialog.isTop() || menuOpen() || ime.ownsKeyDown(e)) return;
    if (e.key === 'Escape' && !e.defaultPrevented) { e.preventDefault(); closePanel(); return; }
    // Only while the keyboard is in the panel (or lost to <body>): a palette or dialog above keeps its own Tab.
    const a = document.activeElement;
    if (e.key !== 'Tab' || (a && a !== document.body && !root.contains(a))) return;
    const items = focusableElements(root);
    if (!items.length) return;
    const i = items.indexOf(document.activeElement);
    if (e.shiftKey && i <= 0) { e.preventDefault(); items[items.length - 1].focus(); }
    else if (!e.shiftKey && (i === items.length - 1 || i < 0)) { e.preventDefault(); items[0].focus(); }
  };
  const prev = document.activeElement;
  document.addEventListener('keydown', onKey, true);
  document.getElementById('overlays').append(root);
  // Begin on an available control, using the same rules as the Tab cycle.
  // Disabled model selectors and closed disclosures cannot take focus.
  const start = () => (focusableElements(body)[0] || box).focus();
  panel = { root, body, onKey, dialog, unbindIme, prev, prevTarget: captureFocusTarget(prev), render: () => {
    const a = document.activeElement, held = a === box || body.contains(a);
    const target = captureFocusTarget(a);
    const selection = a?.selectionStart == null ? null : [a.selectionStart, a.selectionEnd];
    for (const details of summaryBody.querySelectorAll('details[data-key]')) {
      if (details.open) openSections.add(details.dataset.key);
      else openSections.delete(details.dataset.key);
    }
    renderBody(summaryBody, openSections);
    if (held && !body.contains(document.activeElement)) {
      if (!restoreFocus(a, target, body)) start();
      else if (selection && document.activeElement.matches('input[type="text"], textarea')) document.activeElement.setSelectionRange(...selection);
    }
  } };
  setLivePanelOpen(true);
  load();
  renderBody(summaryBody, openSections);
  start();
  return true;
}

register('usageStats', {
  title: '用量统计…', run: () => openUsagePanel(), icon: 'chart', category: '视图',
});

// A failed read shows the outage, not the usage: once the link is back the
// indicator reads again instead of staying 「今日 Token —」 until the minute timer.
bus.on('conn', (state) => { if (state === 'ok' && error) load(true); });
// The totals are the focused host's: drop the old host's and read the new one's.
bus.on('host', () => {
  seq++; summary = null; upstream = null; upstreamError = null; error = ''; activeRead = null; claiming = null; removing = null; pricingEdit = null;
  addingProjects.clear();
  emitUsage(); panel?.render();
  load(true);
});

// The status bar refreshes on its own timeline; the panel also refreshes when
// opened or when the user asks. A minute is enough for a spend indicator and
// keeps the old no-periodic-polling rule for the connection state. Scanning
// uses the same visible-only poller and therefore never renews server demand
// in a hidden page.
bindPageVisibility(usagePoller);
usagePoller.start();
setInterval(() => { if (!document.hidden && (panel || app.settings.usageIndicator !== false)) load(); }, 60_000);
