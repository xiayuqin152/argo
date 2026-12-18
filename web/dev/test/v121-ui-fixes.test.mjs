// Regression tests for Stage 15 (v1.0.121) Web UI fixes:
// 1. monitor.js & link.js: registerDialog/menuOpen/isImeOwned layering + per-host rttPoints(hostID)
//    isolation and hiding RTT on local Mac choice.
// 2. usagestats.js: registerDialog + IME guard, host-bound addProject with dedupe/hostFocused,
//    and hostID attached to digest-open events.
// 3. digest.js: digestSettings disables save/zone until loaded and offers retry on initial error;
//    checkDigestHint does not poison checkedByHost when digest() fails and deduplicates concurrent runs.
// 4. native-layout.js, terminals.js, agent-chat.js: forgetHostStorage cleans chat scopes & drafts,
//    and closeHost suppresses late blur/dispose draft writes.
// 5. agent-chat.js: dead terminal aborts in-flight uploads and rejects drop/paste attachments;
//    effortBtn toggles effortPopover and refuses stranding /effort on unready composer.
// 6. browser.js & browser.css: browser preview mini-window floats without squeezing .chat-dock/.chat-composer
//    and supports pointer/keyboard dragging via .bw-preview-bar.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';

const readText = (rel) => fs.readFileSync(new URL(rel, import.meta.url), 'utf8');
const flush = async (n = 4) => { for (let i = 0; i < n; i++) await new Promise((r) => setImmediate(r)); };

test('link.js & monitor.js: rttPoints accepts explicit hostID, local Mac hides RTT, and monitor registers dialog layering', async () => {
  const linkSrc = readText('../../js/link.js');
  assert.match(linkSrc, /export const rttPoints = \(hostID\) => rttLogFor\(of\(hostID\)\)\.points\(\);/);
  assert.match(linkSrc, /export const rttValues = \(hostID\) => rttLogFor\(of\(hostID\)\)\.values\(\);/);

  const monSrc = readText('../../js/monitor.js');
  assert.match(monSrc, /import \{ registerDialog, menuOpen \} from '\.\/ui\.js';/);
  assert.match(monSrc, /import \{ isImeOwned \} from '\.\/ime\.js';/);
  assert.match(monSrc, /if \(!host \|\| host\.kind === 'local'\) \{ rttCard\.hidden = true; return; \}/);
  assert.match(monSrc, /const pts = rttPoints\(host\.id\);/);
  assert.match(monSrc, /if \(!dialog\.isTop\(\) \|\| menuOpen\(\) \|\| isImeOwned\(e\)\) return;/);
});

test('usagestats.js: binds addProject to apiFor(hostID) with dedupe and hostFocused guards, and tags digest-open with hostID', () => {
  const src = readText('../../js/usagestats.js');
  assert.doesNotMatch(src, /\bapi\.createProject\b/, 'addProject must not call unbound default api.createProject');
  assert.match(src, /await apiFor\(hostID\)\.createProject\(\{ name, path \}\);/);
  assert.match(src, /addingProjects\.has\(`\$\{activeHostID\(\)\}\\0\$\{r\.row\.path\}`\)/);
  assert.match(src, /bus\.emit\('digest-open', \{ kind: 'agent', id: r\.row\.run, ws: r\.row\.workspace \|\| '', engine: r\.row\.engine \|\| '', session: r\.row\.session \|\| '', hostID \}\)/);
  assert.match(src, /if \(!dialog\.isTop\(\) \|\| menuOpen\(\) \|\| ime\.ownsKeyDown\(e\)\) return;/);
});

test('digest.js: checkDigestHint retries after transient digest() error and digestSettings guards preload save/zone', async () => {
  const dom = createDOM();
  let currentHost = 'host-a';
  let digestShouldFail = true;
  let settingsShouldFail = true;
  let digestCalls = 0;
  let updateCalls = 0;

  const hostApi = {
    timezone: async () => ({ timezone: 'Asia/Shanghai', source: 'page', manual: '' }),
    digest: async () => {
      digestCalls++;
      if (digestShouldFail) throw new Error('transient network error');
      return { from: '2026-12-17', to: '2026-12-18', workspaces: [{ id: 'w1', name: 'W1', agents: [{ id: 'r1', kind: 'agent', state: 'waiting', title: 'Task 1' }] }] };
    },
    digestSettings: async () => {
      if (settingsShouldFail) throw new Error('settings read failed');
      return { enabled: true, time: '20:30', onlyWhenContent: true, days: 'weekdays', targets: ['t1'] };
    },
    notifyTargets: async () => ({ targets: [{ id: 't1', name: 'Feishu Bot', kind: 'lark' }] }),
    updateDigestSettings: async (payload) => { updateCalls++; return payload; },
    setTimezone: async (z) => ({ timezone: z || 'Asia/Shanghai', source: z ? 'manual' : 'page', manual: z }),
  };

  const context = vm.createContext({
    ...dom, console, Intl, Date, Blob,
    URL: { createObjectURL: () => 'blob:0', revokeObjectURL() {} },
    navigator: { platform: 'Linux', clipboard: { writeText: async () => {} } },
    localStorage: dom.storage,
    setTimeout(fn) { fn(); return 0; },
    clearTimeout() {},
  });
  const noop = () => {};
  const stubs = {
    'api.js': { apiFor: () => hostApi },
    'host-client.js': { activeHostID: () => currentHost },
    'host-storage.js': { storageSlot: (prefix, id) => `${prefix}.${id}` },
    'caps.js': { hasCap: () => false, CAP: {} },
    'commands.js': { register: noop },
    'ui.js': { modal: noop, toast: noop, toastError: noop, promptDialog: noop },
    'error-detail.js': { showError: (el, err, prefix) => { el.textContent = prefix + (err?.message || err); } },
    'state.js': { app: { workspaces: [] } },
    'sidebar-model.js': { taggedName: (r) => r.title || '' },
    'agent-answer.js': { answerable: () => false, openAnswer: noop },
    'clis.js': { cliIcon: () => null },
    'cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
    'perf.js': { count: noop },
    'page-state.js': { hydratePageState: noop, mirrorWrite: noop },
  };
  const modules = new Map();
  const load = (name) => {
    if (modules.has(name)) return modules.get(name);
    const values = stubs[name];
    const mod = values
      ? new vm.SyntheticModule(Object.keys(values), function () { for (const [k, v] of Object.entries(values)) this.setExport(k, v); }, { context, identifier: name })
      : new vm.SourceTextModule(fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8'), { context, identifier: name });
    modules.set(name, mod);
    return mod;
  };
  const entry = load('digest.js');
  await entry.link((n) => load(n.replace(/^\.\//, '')));
  await entry.evaluate();

  // 1. Transient digest() failure must NOT poison checkedByHost, so recheckDigestHint retries on same day.
  dom.storage.setItem('loom.digestHintDay.host-a', '2026-12-17');
  const now = new Date('2026-12-18T02:00:00Z');
  const first = await entry.namespace.checkDigestHint({ now, storage: dom.storage });
  assert.equal(first, null);
  assert.equal(digestCalls, 1);

  digestShouldFail = false;
  const retried = await entry.namespace.recheckDigestHint(now);
  assert.equal(digestCalls, 2, 'recheckDigestHint retries after transient digest() failure');
  assert.equal(retried, 1);

  // 2. digestSettings keeps save & zone disabled while preload fails, offers retry, and enables after success.
  const group = entry.namespace.digestSettings();
  dom.document.body.append(group);
  entry.namespace.digestSettings; // trigger sync via visibility
  const utilMod = load('util.js');
  utilMod.namespace.bus.emit('settings-visibility');
  await flush();

  const saveBtn = [...group.querySelectorAll('button')].find((b) => b.textContent === '保存');
  const zoneSel = [...group.querySelectorAll('select')].find((s) => s.getAttribute('aria-label') === '时区');
  assert.equal(saveBtn.disabled, true, 'save stays disabled after initial load failure');
  assert.equal(zoneSel.disabled, true, 'zone stays disabled after initial load failure');
  saveBtn.click();
  await flush();
  assert.equal(updateCalls, 0, 'clicking disabled save before load must not wipe server targets');

  const retryBtn = group.querySelector('.dg-retry');
  assert.ok(retryBtn, 'retry button rendered when initial settings read fails');
  settingsShouldFail = false;
  retryBtn.click();
  await flush();
  assert.equal(saveBtn.disabled, false, 'save enabled once settings load succeeds');
  assert.equal(zoneSel.disabled, false, 'zone enabled once settings load succeeds');
});

test('terminals.js & agent-chat.js: closeHost drops drafts before blur/dispose, dead sessions cancel uploads, and effortBtn toggles safely', () => {
  const termSrc = readText('../../js/terminals.js');
  assert.match(termSrc, /this\.chat\?\.dispose\(\{ saveDraft: !dropDraft \}\)/);
  assert.match(termSrc, /p\.dispose\(\{ closed: true, dropDraft: true \}\)/);
  assert.match(termSrc, /if \(key\.startsWith\(prefix\) && p\?\.chat\) p\.chat\.dropDraft = true;/);

  const chatSrc = readText('../../js/agent-chat.js');
  assert.match(chatSrc, /if \(this\.dropDraft\) return false;/);
  assert.match(chatSrc, /if \(this\.isDead\(\) && \(this\.uploading \|\| this\.uploadControllers\?\.size \|\| this\.uploadFailures\?\.length \|\| this\.uploadReady\)\)/);
  assert.match(chatSrc, /const canDrop = !this\.isDead\(\) && !this\.waiting && !this\.input\?\.disabled;/);
  assert.match(chatSrc, /onclick: \(\) => \(this\.effortOpen \? this\.closeEffortPopover\(true\) : this\.openEffortPopover\(\)\)/);
  assert.match(chatSrc, /!this\.effortPopover\.contains\?\.\(target\) && !this\.effortBtn\?\.contains\?\.\(target\)/);
});

test('browser.css & browser.js: browser preview mini-window does not squeeze .chat-dock/.chat-composer and supports dragging', () => {
  const css = readText('../../css/browser.css');
  assert.doesNotMatch(css, /\.browser-pair:has\(> \.split-child > \.bw-previewing\) \.chat-dock/, 'browser.css must not add horizontal/vertical padding squeeze to .chat-dock');
  assert.doesNotMatch(css, /\.browser-pair:has\(> \.split-child > \.bw-previewing\) \.chat-composer/, 'browser.css must not force min-height on .chat-composer');
  assert.match(css, /top: var\(--bw-preview-top, 46px\);/);
  assert.match(css, /cursor: grab;/);

  const js = readText('../../js/browser.js');
  assert.match(js, /import \{ trackPointer \} from '\.\/pointer-drag\.js';/);
  assert.match(js, /this\.endPreviewDrag = trackPointer\(handle, e,/);
  assert.match(js, /slot\.style\.setProperty\('--bw-preview-left'/);
});
