import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm, { SourceTextModule, SyntheticModule } from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const readCSS = (file) => fs.readFileSync(new URL(`../../css/${file}`, import.meta.url), 'utf8');
const noop = () => {};

function makeH(document) {
  return function h(spec, ...args) {
    const [head, ...classes] = spec.split('.');
    const [tag, id] = head.split('#');
    const el = document.createElement(tag || 'div');
    if (id) el.id = id;
    if (classes.length) el.className = classes.join(' ');
    for (const arg of args) {
      if (arg === null || arg === undefined || arg === false) continue;
      if (typeof arg === 'string') el.append(arg);
      else if (Array.isArray(arg)) { for (const c of arg) if (c) el.append(c); }
      else if (arg?.nodeType) el.append(arg);
      else if (typeof arg === 'object') {
        for (const [k, v] of Object.entries(arg)) {
          if (v === undefined || v === null) continue;
          if (k === 'hidden') el.hidden = !!v;
          else if (k === 'disabled') el.disabled = !!v;
          else if (k === 'dataset') Object.assign(el.dataset, v);
          else if (k.startsWith('on') && typeof v === 'function') el.addEventListener(k.slice(2), v);
          else el.setAttribute(k, String(v));
        }
      }
    }
    return el;
  };
}

test('Specs #1, #2, #3: tasks.js open-url force:primary, usagestats.css z-index yield, and exited floating terminal banner actions', () => {
  assert.match(readJS('tasks.js'), /bus\.emit\('open-url',\s*\{\s*url:\s*shown\.url,\s*force:\s*'primary',\s*ctx:\s*it\.key,\s*hostID:\s*ws\.hostID\s*\|\|\s*activeHostID\(\)\s*\}\)/);
  assert.match(readJS('browser.js'), /if\s*\(force\s*===\s*'primary'\)/);
  assert.match(readCSS('usagestats.css'), /\.usage-backdrop:has\(~\s*\.backdrop\)\s*\{\s*z-index:\s*850;\s*\}/);

  const termsSrc = readJS('terminals.js');
  assert.match(termsSrc, /closeFloatingPane\(this\)/);
  assert.match(termsSrc, /async function closeFloatingPane\(p\)/);
  assert.match(termsSrc, /请先切回这个终端所在的主机和工作区，再在此重新打开/);
});

test('Spec #4: disk-banner.js scopes banners per host, detaches across host switches, and yields z-index below .backdrop', async () => {
  const dom = createDOM();
  const h = makeH(dom.document);
  const overlays = h('div#overlays');
  dom.document.body.append(overlays);
  let activeHost = 'host-a';
  const listeners = new Map();
  const bus = {
    on(ev, fn) { (listeners.get(ev) || listeners.set(ev, []).get(ev)).push(fn); },
    emit(ev, ...args) { for (const fn of listeners.get(ev) || []) fn(...args); },
  };
  const ctx = vm.createContext({ document: dom.document, Map, Array, Object, String });
  const synth = (id, obj) => new SyntheticModule(Object.keys(obj), function () {
    for (const [k, v] of Object.entries(obj)) this.setExport(k, v);
  }, { context: ctx, identifier: id });
  const stubs = {
    './util.js': { h, icon: () => h('span'), bus },
    './host-client.js': { activeHostID: () => activeHost },
    './disk-banner-model.js': await import('../../js/disk-banner-model.js'),
  };
  const mod = new SourceTextModule(readJS('disk-banner.js'), { context: ctx, identifier: 'disk-banner.js' });
  await mod.link((spec) => synth(spec, stubs[spec]));
  await mod.evaluate();
  mod.namespace.initDiskBanner();

  bus.emit('disk-refused', { code: 'disk_full', mount: '/', error: '远程 / 磁盘已满' }, 'host-a');
  assert.equal(dom.document.body.querySelectorAll('.disk-bar').length, 1);

  // Switch to host-b -> host-a's banner detaches:
  activeHost = 'host-b';
  bus.emit('host', 'host-b');
  assert.equal(dom.document.body.querySelectorAll('.disk-bar').length, 0);

  // Switch back to host-a -> host-a's banner re-mounts; removing host-a purges it:
  activeHost = 'host-a';
  bus.emit('host', 'host-a');
  assert.equal(dom.document.body.querySelectorAll('.disk-bar').length, 1);
  bus.emit('hosts-removed', ['host-a']);
  assert.equal(dom.document.body.querySelectorAll('.disk-bar').length, 0);

  assert.match(readCSS('app.css'), /\.disk-bar:has\(~\s*\.backdrop\)[^{]*\{\s*z-index:\s*850;\s*\}/);
});

test('Specs #5, #6, #7, #8: checkpoints focus guards, cross-host floating feeds/approvals, open-in-app !ready guard, and backgroundAction guards', () => {
  const ckSrc = readJS('checkpoints.js');
  assert.match(ckSrc, /const focus = focusRef\(\);[\s\S]*?if \(!stillFocused\(focus\)\) return false;/);
  assert.match(ckSrc, /检查点恢复完成，但有 \$\{failedCount\} 个文件失败/);
  assert.match(ckSrc, /async function showResult\(res, cp, ws, hostID = ws\?\.hostID \|\| activeHostID\(\), focus = focusRef\(\)\)\s*\{\s*if \(!stillFocused\(focus\)\) return;/);

  const kaSrc = readJS('keep-awake.js');
  assert.match(kaSrc, /bus\.on\('floating-terminal'/);
  assert.match(kaSrc, /hostViews\(\)\.some\(\(h\)\s*=>\s*h\.id\s*===\s*floatingHost\s*&&\s*h\.online\)/);
  assert.match(readJS('session-view.js'), /if \(m\.hostID && m\.hostID !== this\.answerHostID\) return;/);
  const aaSrc = readJS('agent-approvals.js');
  assert.match(aaSrc, /import \{ subscribeFeed, unsubscribeFeed \} from '\.\/events\.js';/);
  assert.match(aaSrc, /function syncFloatingApprovals\(\)/);

  const oiSrc = readJS('open-in-app.js');
  assert.match(oiSrc, /disabled:\s*!ready\s*\|\|\s*saving/);
  assert.match(oiSrc, /async function save\(box\)\s*\{\s*if \(!ready \|\| saving\) return;/);

  const bgSrc = readJS('background.js');
  assert.match(bgSrc, /const actingKey = \(hostID, id\) =>/);
  assert.match(bgSrc, /if \(!stillFocused\(scope\)\) return;/);
});

test('Specs #9, #10, #11, #12: sidebar/overview remote close, quickcommands per-host recent/undo, agent-history, and bg-commands/kit/continue guards', () => {
  const sbSrc = readJS('sidebar.js');
  assert.match(sbSrc, /if \(hostFocused\(origin\.hostID\)\) toastError\('关闭失败：', e\)/);
  assert.match(sbSrc, /bus\.emit\('remote-terminal-closed'/);
  assert.match(readJS('overview.js'), /bus\.on\('remote-terminal-closed'/);

  assert.match(readJS('host-storage.js'), /'loom\.quickCommands\.recent'/);
  const qcSrc = readJS('quickcommands.js');
  assert.match(qcSrc, /export function invalidateQuickCommands\(hostID = activeHostID\(\)\)\s*\{\s*cache\.bound\(hostID\)\.clear\(\);\s*\}/);
  assert.match(qcSrc, /editDialog\(null, app\.ws\?\.projectId \|\| '', \(\) => \{ if \(box\.isConnected && activeHostID\(\) === hostID\) reload\(\); \}\)/);

  assert.match(readJS('main.js'), /const intent = typeof beginNavigation === 'function' \? beginNavigation\(\) : \(\) => true;/);
  const ahSrc = readJS('agent-history.js');
  assert.doesNotMatch(ahSrc, /workspaces-changed/);
  assert.match(ahSrc, /bus\.on\('workspace-deleted',\s*onHostWorkspaces\)/);
  assert.match(ahSrc, /isImeOwned\(e\)/);

  assert.match(readJS('bg-commands.js'), /function scopeValid\(scope, crossHost\)/);
  assert.match(readJS('agent-kit.js'), /if \(!stillFocused\(scope\) \|\| anchor\?\.isConnected === false\) return;/);
  assert.match(readJS('agentcontinue.js'), /if \(hostFocused\(hostID\)\) bus\.emit\('agents'\);/);
});
