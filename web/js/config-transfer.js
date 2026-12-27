// 「导出配置…」「导入配置…」 at the bottom of the settings page (FT28-01).
//
// Export: this host's configuration from loomd, the page settings of this
// window, and — through the Mac shell (`config.transfer`) — the Mac's host
// list and every other connected host's export, saved as one
// argo-config-<date>.json. Credentials are never in it.
//
// Import: the file is previewed per category against this window's host
// (loomd answers for its sections, the page for its own), the user picks
// categories and what to do with same-name items, and only then loomd backs
// up and writes. Each window imports into its own host; the Mac host list is
// export only here.
import { fullText } from './time-text.js';
import { h, store, asset, ensureStylesheet, bus } from './util.js';
import { app, saveSettings } from './state.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { storageSlot } from './host-storage.js';
import { modal, toast, toastError } from './ui.js';
import { inNativeShell, post, shellHas, shellUpgradeToast, SHELL_CAP } from './bridge.js';
import * as M from './config-transfer-model.js';
import { closeSettings, openSettings, settingsOpen } from './settings.js';

const RECENT_KEY = 'loom.agent.recent';
const recentKey = (hostID) => storageSlot(RECENT_KEY, hostID);
const SHELL_TIMEOUT_MS = 15000;
const STATUS_TEXT = { new: '新增', same: '相同', differs: '不同', skipped: '已跳过' };
const RESULT_TEXT = { done: '已导入', failed: '失败', notRun: '未执行' };

const shellCan = () => inNativeShell() && shellHas(SHELL_CAP.configTransfer);

let shellSeq = 0;
// The shell's part of an export: {hosts, currentName, machines:[{name, host, config, error}]}.
function askShell() {
  if (!shellCan()) return Promise.resolve(null);
  const id = ++shellSeq;
  return new Promise((resolve) => {
    const done = (v) => { clearTimeout(timer); window.removeEventListener('loom:native', on); resolve(v); };
    const on = (e) => { const d = e.detail; if (d?.type === 'configExport' && d.id === id) done(d); };
    const timer = setTimeout(() => done(null), SHELL_TIMEOUT_MS);
    window.addEventListener('loom:native', on);
    if (!post({ type: 'configExport', id })) done(null);
  });
}

function pageSettings() {
  const out = {};
  for (const key of Object.keys(M.PAGE_SETTINGS)) if (key in app.settings) out[key] = app.settings[key];
  return out;
}

// Blob + <a download>; inside the Mac shell the navigation becomes a
// WKDownload with a save panel (BrowserDownloads.swift).
function download(name, text) {
  const url = URL.createObjectURL(new Blob([text], { type: 'application/json;charset=utf-8' }));
  const a = h('a', { href: url, download: name, rel: 'noopener' });
  a.style.display = 'none';
  // native-overlay-exempt: empty download link, clicked and removed synchronously.
  document.body.append(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 30000);
}

let busyOwner = null;
let importInFlight = 0;
async function exportConfig() {
  if (busyOwner || importInFlight > 0) return;
  const hostID = activeHostID(), hostApi = apiFor(hostID);
  const token = {};
  busyOwner = token;
  try {
    const [own, shell] = await Promise.all([hostApi.configExport(), askShell()]);
    const machines = [{ name: shell?.currentName || own.host, current: true, ...own }];
    const missed = [];
    for (const m of shell?.machines || []) {
      if (m?.config && typeof m.config === 'object') machines.push({ ...m.config, name: m.name, current: false });
      else missed.push(m?.name || '未命名主机');
    }
    const file = M.buildFile({ page: { settings: pageSettings(), agentRecent: store.get(recentKey(hostID), []) }, macHosts: shell?.hosts ?? null, machines });
    const name = M.fileName();
    download(name, JSON.stringify(file, null, 2) + '\n');
    const parts = [`已导出 ${name}（${machines.length} 台主机）`, '凭据需重新填写'];
    if (missed.length) parts.push(`${missed.join('、')} 没有读到`);
    if (!shell && inNativeShell()) parts.push('Mac 主机列表需要新版 Argo 才能导出');
    toast(parts.join('；'), missed.length ? 'warn' : '');
  } catch (e) {
    toastError('导出配置失败：', e);
  } finally {
    if (busyOwner === token) busyOwner = null;
  }
}

function chooseFile() {
  return new Promise((resolve) => {
    const input = h('input', { type: 'file', accept: '.json,application/json' });
    input.style.display = 'none';
    input.addEventListener('change', () => { resolve(input.files?.[0] || null); input.remove(); }, { once: true });
    input.addEventListener('cancel', () => { resolve(null); input.remove(); }, { once: true });
    // native-overlay-exempt: display:none file input opens the system chooser.
    document.body.append(input);
    input.click();
  });
}

async function importConfig() {
  if (busyOwner || importInFlight > 0) return;
  // An old shell has no file chooser for the page; say so instead of a dead button.
  if (inNativeShell() && !shellHas(SHELL_CAP.configTransfer)) { toast(shellUpgradeToast('导入配置'), 'warn'); return; }
  const hostID = activeHostID(), hostApi = apiFor(hostID);
  const token = {};
  busyOwner = token;
  let handedToDialog = false;
  try {
    const f = await chooseFile();
    if (!f || activeHostID() !== hostID) return;
    let doc;
    const rawText = await f.text();
    if (activeHostID() !== hostID) return;
    try { doc = M.parseFile(rawText); } catch (e) { toast('无法导入：' + e.message, 'err'); return; }
    const health = await hostApi.health({ quiet: true }).catch(() => null);
    if (activeHostID() !== hostID) return;
    const index = M.pickMachine(doc.machines, { host: health?.host || '' });
    const plans = await preview(hostApi, doc.machines[index]);
    if (activeHostID() !== hostID) return;
    handedToDialog = true;
    await importDialog({ doc, index, plans, hostID, hostApi, token }, f.name);
  } catch (e) {
    if (activeHostID() === hostID) toastError('导入配置失败：', e);
  } finally {
    if (!handedToDialog && busyOwner === token) busyOwner = null;
  }
}

const preview = async (hostApi, machine) => (machine ? (await hostApi.configPreview(machine)).sections || [] : []);

function pagePlan(doc, hostID = activeHostID()) {
  if (!doc.page) return null;
  const incoming = M.pageEntries(doc.page.settings, doc.page.agentRecent);
  const current = M.pageEntries(app.settings, store.get(recentKey(hostID), []));
  return { ...M.PAGE_SECTION, items: M.planPage(incoming, current) };
}

// A command or script, whole: monospace, wrapped, never cut.
const code = (text) => h('pre.ct-code', text);

function runBlock(r) {
  return h('div.ct-run', h('div.ct-run-label', r.current ? `${r.label}：文件里` : r.label), code(r.text),
    r.current ? [h('div.ct-run-label', `${r.label}：本地现在`), code(r.current)] : null);
}

function itemRow(it) {
  const rows = it.status === 'differs' ? M.changeRows(it) : [];
  const detail = it.reason || (it.status === 'differs' && !rows.length && !it.runs?.length ? `本地：${M.brief(it.current)} → 文件：${M.brief(it.incoming)}` : '');
  return h('li.ct-item', h('div.ct-line', h('span.ct-st.ct-' + it.status, STATUS_TEXT[it.status] || it.status),
    h('span.ct-name', it.label), detail ? h('span.ct-detail', detail) : null),
    rows.map((r) => h('div.ct-change', h('span.ct-field', r.field), h('span.ct-detail', `本地：${r.current} → 文件：${r.incoming}`))),
    (it.runs || []).map(runBlock));
}

// One category: its switch, the same-name choice, counts and the items. A
// category that makes this host run something starts unchecked and opens.
function sectionBox(sec, choice, changed) {
  const c = M.counts(sec.items);
  const writable = (c.new || 0) + (c.differs || 0) > 0;
  const runs = M.sectionRuns(sec).length;
  const id = 'ct-sec-' + sec.id;
  const box = h('input', { type: 'checkbox', id, checked: writable && choice.on, disabled: !writable,
    onchange: (e) => { choice.on = e.target.checked; changed(); } });
  const countText = ['new', 'differs', 'same', 'skipped'].filter((k) => c[k]).map((k) => `${STATUS_TEXT[k]} ${c[k]}`).join(' · ');
  const over = c.differs ? h('select.ct-over', { 'aria-label': `${sec.label}：同名项`, onchange: (e) => { choice.overwrite = e.target.value === 'overwrite'; changed(); } },
    h('option', { value: 'skip', selected: !choice.overwrite }, '同名项：跳过'),
    h('option', { value: 'overwrite', selected: choice.overwrite }, '同名项：覆盖')) : null;
  return h('div.ct-sec',
    h('div.ct-head', box, h('label', { for: id }, sec.label), runs ? h('span.ct-runs', `会执行 ${runs} 条`) : null,
      h('span.ct-counts', countText || '没有内容'), over),
    h('details.ct-list', { open: runs > 0 }, h('summary', `查看 ${sec.items.length} 项`), h('ul', sec.items.map(itemRow))));
}

// Next to the confirm button: everything the checked categories will run.
function execBox(runs) {
  if (!runs.length) return [];
  return [h('p.ct-warn', { role: 'note' }, `会在本地执行以下命令（${runs.length} 条）：`),
    h('ul.ct-exec', runs.map((r) => h('li', h('div.ct-run-label', `${r.section} · ${r.item} · ${r.label}`), code(r.text))))];
}

function hostsBox(hosts) {
  return h('div.ct-sec',
    h('div.ct-head', h('input', { type: 'checkbox', disabled: true, 'aria-label': 'Mac 主机列表' }), h('span', 'Mac 主机列表'),
      h('span.ct-counts', `${hosts.length} 台 · 仅导出`)),
    h('p.ct-note', '在 Mac 的「管理远程…」里导入主机列表还没有做；主机需要在这台 Mac 上重新配对。'),
    h('details.ct-list', h('summary', `查看 ${hosts.length} 台`), h('ul', hosts.map((x) =>
      h('li.ct-item', h('span.ct-st.ct-skipped', '仅导出'), h('span.ct-name', x.name || x.address || '未命名'),
        h('span.ct-detail', [x.address, x.gatewayPort].filter(Boolean).join(':')))))));
}

function importDialog(state, fileLabel) {
  const hostID = state.hostID || activeHostID();
  const stillOnHost = () => !state.hostID || activeHostID() === state.hostID;
  const hostApi = state.hostApi || apiFor(hostID);
  const choices = new Map(); // section id → {on, overwrite}
  let sourceSeq = 0;
  const choice = (sec) => { if (!choices.has(sec.id)) choices.set(sec.id, { on: M.defaultOn(sec), overwrite: false }); return choices.get(sec.id); };
  const list = h('div.ct-sections');
  const exec = h('div.ct-exec-box');
  const err = h('div.error-text', { role: 'alert' });
  const showExec = () => exec.replaceChildren(...execBox(M.selectedRuns(state.plans, choices)));
  const fill = () => {
    const page = pagePlan(state.doc, hostID);
    const omitted = state.doc.machines[state.index]?.omitted || [];
    list.replaceChildren(
      ...state.plans.map((p) => sectionBox(p, choice(p), showExec)),
      ...(page ? [sectionBox(page, choice(page), showExec)] : []),
      ...(state.doc.macHosts?.length ? [hostsBox(state.doc.macHosts)] : []),
      ...(omitted.length ? [h('p.ct-note', '导出时没有带上：' + omitted.map((o) => `${o.label}（${o.reason}）`).join('、'))] : []));
    showExec();
  };
  const source = state.doc.machines.length > 1 ? h('select.ct-source', { 'aria-label': '从哪台主机的配置导入',
    onchange: async (e) => {
      const next = Number(e.target.value);
      const seq = ++sourceSeq;
      try {
        const nextPlans = await preview(hostApi, state.doc.machines[next]);
        if (seq !== sourceSeq || !stillOnHost()) return;
        for (const id of [...choices.keys()]) {
          if (id !== M.PAGE_SECTION.id) choices.delete(id);
        }
        state.plans = nextPlans;
        state.index = next;
        err.textContent = '';
        fill();
      } catch (x) {
        if (seq !== sourceSeq || !stillOnHost()) return;
        e.target.value = String(state.index);
        err.textContent = '读取差异失败：' + (x.message || x);
      }
    } }, state.doc.machines.map((m, i) => h('option', { value: String(i), selected: i === state.index }, M.machineLabel(m)))) : null;
  fill();
  const body = h('div.ct-dialog',
    h('p.settings-desc', `文件：${fileLabel}${state.doc.exportedAt ? '，导出于 ' + fullText(state.doc.exportedAt) : ''}。只导入到这个窗口的主机；导入只新增或覆盖，不删除这里已有的项，写入前先备份。`),
    h('p.ct-note', M.CREDENTIAL_NOTE),
    source ? h('div.form-row', h('label', '来源主机'), source) : null,
    list, exec, err);
  const token = state.token || {};
  let dialogCtl = null;
  let inFlight = false;
  let disposed = false;
  const releaseOwner = () => { if (busyOwner === token) busyOwner = null; };
  const dispose = () => {
    if (disposed) return;
    disposed = true;
    offHost();
    releaseOwner();
  };
  const offHost = bus.on('host', () => { if (!stillOnHost()) { dialogCtl?.close(null); dispose(); } });
  return modal({
    title: '导入配置', body,
    init: (ctl) => { dialogCtl = ctl; },
    onDispose: dispose,
    onLate: () => {},
    buttons: [
      { label: '取消', value: null },
      { label: '导入所选', primary: true, onClick: async (ctl) => {
        if (!stillOnHost()) { (ctl || dialogCtl)?.close(null); dispose(); return true; }
        if (importInFlight > 0 || (busyOwner && busyOwner !== token)) {
          err.textContent = '已有另一项配置导出或导入正在进行，请稍后再试';
          return false;
        }
        busyOwner = token;
        err.textContent = '';
        inFlight = true;
        importInFlight++;
        try {
          const result = await runImport({ ...state, hostApi }, choices);
          if (result?.changed) {
            if (!disposed && stillOnHost()) {
              try { state.plans = await preview(hostApi, state.doc.machines[state.index]); if (!disposed && stillOnHost()) fill(); } catch { /* keep the old list */ }
              if (!disposed && stillOnHost()) {
                err.textContent = result.changed;
                return false;
              }
            }
            (ctl || dialogCtl)?.close(null);
            dispose();
            toast((stillOnHost() ? '配置导入未完成：' : '原主机配置导入未完成：') + result.changed, 'err');
            return true;
          }
          if (result?.error) {
            if (!disposed && stillOnHost()) {
              err.textContent = result.error;
              return false;
            }
            (ctl || dialogCtl)?.close(null);
            dispose();
            toast(result.error, 'err');
            return true;
          }
          if (result) {
            if (stillOnHost()) showResult(result);
            else toast('原主机的配置导入已完成');
          }
          return true;
        } finally {
          inFlight = false;
          importInFlight--;
          if (disposed || dialogCtl?.background) releaseOwner();
        }
      } },
    ],
  }).finally(() => {
    if (!inFlight && !dialogCtl?.background) dispose();
    else releaseOwner();
  });
}

// Writes the confirmed categories: loomd first (it backs up both halves),
// then the page's own settings.
async function runImport(state, choices) {
  const hostID = state.hostID || activeHostID();
  const rKey = recentKey(hostID);
  const hostApi = state.hostApi || apiFor(hostID);
  const apply = {}, tokens = {};
  for (const p of state.plans) {
    const c = choices.get(p.id);
    if (c?.on && p.items.some((it) => it.status === 'new' || it.status === 'differs')) { apply[p.id] = { overwrite: c.overwrite }; tokens[p.id] = p.token; }
  }
  const page = pagePlan(state.doc, hostID);
  const pc = page && choices.get(page.id);
  const pageKeys = page && pc?.on ? M.chosen(page.items, pc.overwrite) : new Set();
  if (!Object.keys(apply).length && !pageKeys.size) return { error: '没有选择要导入的内容' };
  const before = { 'loom.settings': app.settings, [rKey]: store.get(rKey, []) };
  let server = { results: [], backup: '' };
  const machine = state.doc.machines[state.index];
  if (machine || pageKeys.size) {
    try {
      server = await hostApi.configImport({ machine: machine || { host: '', sections: {} }, apply, tokens, page: before });
    } catch (e) {
      if (e.status === 409 && e.body?.code === 'config_changed') return { changed: e.message + '。差异已重新读取，请再确认一次。' };
      return { error: '导入失败：' + (e.message || e) };
    }
  }
  const results = [...server.results];
  if (pageKeys.size) {
    const next = M.applyPage(page.items, pageKeys, {});
    const settingKeys = Object.keys(next.settings);
    const ok = (!settingKeys.length || !store.unreadable('loom.settings'))
      && (next.agentRecent === null || store.set(rKey, next.agentRecent));
    if (ok && settingKeys.length) {
      for (const key of settingKeys) app.settings[key] = next.settings[key];
      saveSettings();
      if (pageKeys.has('customShortcuts')) (await import('./custom-shortcuts.js')).applyStoredShortcuts();
    }
    results.push({ id: page.id, label: page.label, status: ok ? 'done' : 'failed', applied: [...pageKeys], error: ok ? '' : '页面存储无法写入，原值保持不变' });
  }
  return { results, backup: server.backup };
}

function showResult({ results, backup }) {
  const failed = results.some((r) => r.status !== 'done');
  if (settingsOpen()) { closeSettings({ focus: false }); openSettings(); } // re-read the switches loomd owns
  modal({ title: failed ? '导入未全部完成' : '导入完成', center: true, body: h('div.ct-dialog',
    h('ul.ct-results', results.map((r) => h('li.ct-item', h('span.ct-st.ct-' + r.status, RESULT_TEXT[r.status] || r.status),
      h('span.ct-name', r.label), h('span.ct-detail', r.error || (r.status === 'done' ? `${r.applied.length} 项` : '前一类失败后没有执行'))))),
    failed ? h('p.ct-note', '已导入的部分保留；修好原因后再导入同一个文件，只会写入还缺的项。') : null,
    backup ? h('p.ct-note', '导入前的备份：', h('code', backup)) : null),
    buttons: [{ label: '完成', value: true, primary: true }] });
}

// The settings page's footer; settings.js adds it once.
export function configTransferFooter() {
  ensureStylesheet('config-transfer', asset('/css/config-transfer.css'));
  return h('footer.settings-foot',
    h('span.settings-foot-text', '把常用命令、角色、工作树初始化、通知事件和页面设置存成一个文件，换 Mac 或重装后导入；不含凭据。'),
    h('button.btn.sm', { type: 'button', onclick: () => exportConfig() }, '导出配置…'),
    h('button.btn.sm', { type: 'button', onclick: () => importConfig() }, '导入配置…'));
}
