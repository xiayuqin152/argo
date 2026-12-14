import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import vm from 'node:vm';
import { indexWarning, indexReady } from '../../js/index-warning.js';
import { createDOM } from './support/overlay-dom.mjs';

test('D-WATCH-04: a ready index visibly reports incomplete directory coverage', () => {
  const w = indexWarning([{ root: '/repo', state: 'ready', watched: 10, limit: 10, truncated: true }]);
  assert.equal(w.text, '目录监听覆盖不完整');
  assert.match(w.title, /\/repo：已监听 10 个目录，上限 10/);
  assert.match(w.title, /保存文件、Git 变更或切换上下文/);
});

test('kernel watch errors stay visible even below the configured count limit', () => {
  const w = indexWarning([{ root: '/r', watched: 2, limit: 100000, truncated: true, error: 'no space left on device' }]);
  assert.match(w.title, /no space left on device/);
});

test('file count truncation has a separate message; full coverage has no warning', () => {
  assert.equal(indexWarning([{ state: 'ready', watched: 10, limit: 10, truncated: false }]), null);
  assert.equal(indexWarning([{ filesTruncated: true }]).text, '索引文件数已达上限');
  assert.equal(indexWarning([]), null);
});

test('WF-12: the ready item names the generated code taken in from index.include', async () => {
  assert.deepEqual(indexReady([{ symbols: 5 }, { symbols: 2 }]), { text: '索引就绪', title: '7 个符号' });
  const r = indexReady([{ symbols: 5, generated: 30 }, { symbols: 2, generated: 12, generatedTruncated: true }]);
  assert.equal(r.text, '索引就绪 · 生成代码 42');
  assert.match(r.title, /其中生成代码 42 个文件（config.json 的 index.include），已达上限/);
});

test('watch quota exhaustion produces its own distinct warning and prefers watchError over index error', () => {
  const w = indexWarning([{
    root: '/quota-repo',
    state: 'ready',
    watched: 100,
    limit: 100,
    truncated: true,
    watchReason: 'quota',
    watchError: '目录监听数量已达上限',
    error: 'unrelated index error',
  }]);
  assert.equal(w.text, '监听配额已耗尽');
  assert.equal(
    w.title,
    '/quota-repo：已监听 100 个目录，上限 100；目录监听数量已达上限\n保存文件、Git 变更或切换上下文时更新索引。',
  );
});

test('watch coverage gap with explicit watchReason=gap reports incomplete coverage', () => {
  const w = indexWarning([{
    root: '/gap-repo',
    state: 'ready',
    watched: 5,
    limit: 100000,
    truncated: true,
    watchReason: 'gap',
    watchError: 'permission denied',
  }]);
  assert.equal(w.text, '目录监听覆盖不完整');
  assert.equal(
    w.title,
    '/gap-repo：已监听 5 个目录，上限 100000；permission denied\n保存文件、Git 变更或切换上下文时更新索引。',
  );
});

test('invalid Git metadata produces a distinct warning without watch truncation hint', () => {
  const w = indexWarning([{
    root: '/empty-git',
    state: 'ready',
    watched: 4,
    limit: 100000,
    truncated: false,
    gitError: '.git is not a valid git repository (missing HEAD, objects, or refs)',
  }]);
  assert.equal(w.text, 'Git 元数据无效');
  assert.equal(
    w.title,
    '/empty-git：.git is not a valid git repository (missing HEAD, objects, or refs)（已按普通文件夹建立索引和目录监听）',
  );
  assert.doesNotMatch(w.title, /保存文件、Git 变更或切换上下文/);
});

test('invalid Git metadata with state=error reports failed symbol indexing instead of plain-folder index success', () => {
  const w = indexWarning([{
    root: '/broken-config',
    state: 'error',
    error: 'git ls-files in /broken-config: exit status 128: fatal: bad config line 1 in file .git/config',
    watched: 4,
    limit: 100000,
    truncated: false,
    gitError: 'git rev-parse: fatal: bad config line 1 in file .git/config',
  }]);
  assert.equal(w.text, 'Git 元数据无效');
  assert.equal(
    w.title,
    '/broken-config：git rev-parse: fatal: bad config line 1 in file .git/config（已按普通文件夹建立目录监听，符号索引构建失败）',
  );
  assert.doesNotMatch(w.title, /已按普通文件夹建立索引和目录监听/);

  // Mixed list: state=error and state=ready roots each render their own accurate suffix.
  const mixed = indexWarning([
    {
      root: '/broken-config',
      state: 'error',
      error: 'git ls-files failed',
      watched: 2,
      limit: 100000,
      truncated: false,
      gitError: 'git rev-parse: bad config',
    },
    {
      root: '/empty-git',
      state: 'ready',
      watched: 2,
      limit: 100000,
      truncated: false,
      gitError: '.git/HEAD is empty or invalid',
    },
  ]);
  assert.deepEqual(mixed.title.split('\n'), [
    '/broken-config：git rev-parse: bad config（已按普通文件夹建立目录监听，符号索引构建失败）',
    '/empty-git：.git/HEAD is empty or invalid（已按普通文件夹建立索引和目录监听）',
  ]);
});

test('combined warnings join distinct labels with middle dot and include all detail sections', () => {
  const w = indexWarning([
    {
      root: '/r-quota',
      watched: 10,
      limit: 10,
      truncated: true,
      watchReason: 'quota',
      watchError: '目录监听数量已达上限',
      filesTruncated: true,
    },
    {
      root: '/r-gap',
      watched: 3,
      limit: 10,
      truncated: true,
      watchReason: 'gap',
      watchError: 'permission denied',
    },
    {
      root: '/r-badgit',
      watched: 2,
      limit: 10,
      truncated: false,
      gitError: '.git/HEAD is empty or invalid',
    },
  ]);
  assert.equal(w.text, '监听配额已耗尽 · 目录监听覆盖不完整 · Git 元数据无效');
  const lines = w.title.split('\n');
  assert.deepEqual(lines, [
    '/r-quota：已监听 10 个目录，上限 10；目录监听数量已达上限',
    '/r-gap：已监听 3 个目录，上限 10；permission denied',
    '保存文件、Git 变更或切换上下文时更新索引。',
    '/r-badgit：.git/HEAD is empty or invalid（已按普通文件夹建立索引和目录监听）',
    '索引文件数已达上限：部分文件未进入符号索引',
  ]);
});

test('single root with both quota exhaustion and invalid Git metadata reports both categories', () => {
  const w = indexWarning([{
    root: '/both',
    watched: 2,
    limit: 2,
    truncated: true,
    watchReason: 'quota',
    watchError: 'no space left on device',
    gitError: '.git does not point to a valid git directory',
  }]);
  assert.equal(w.text, '监听配额已耗尽 · Git 元数据无效');
  assert.match(w.title, /\/both：已监听 2 个目录，上限 2；no space left on device/);
  assert.match(w.title, /\/both：\.git does not point to a valid git directory（已按普通文件夹建立索引和目录监听）/);
});

test('statusbar renders indexWarning as a warn detailItem button with clickable detail menu', async () => {
  const dom = createDOM();
  dom.Node.prototype.after = function (...nodes) {
    const parent = this.parentNode;
    if (!parent) return;
    const at = parent.childNodes.indexOf(this);
    for (const n of nodes) { parent.childNodes.splice(at + 1, 0, n); n.parentNode = parent; }
  };
  dom.Node.prototype.insertBefore = function (node, ref) {
    if (node.parentNode) node.remove();
    const at = ref ? this.childNodes.indexOf(ref) : -1;
    this.childNodes.splice(at < 0 ? this.childNodes.length : at, 0, node);
    node.parentNode = this;
    return node;
  };
  dom.Node.prototype.isEqualNode = function () { return false; };

  const menuCalls = [];
  const app = { wsId: 'w1', ws: { id: 'w1', name: 'WS', roots: [] }, ui: { ctx: 'root:/r' }, git: new Map(), agentsByWs: new Map(), pageHostName: 'local' };
  const bar = dom.document.createElement('footer');
  dom.document.body.append(bar);
  const context = vm.createContext({
    ...dom, console, navigator: { platform: 'Linux' }, CSS: { escape: String },
    setTimeout: (fn) => { fn(); return 0; }, clearTimeout() {}, setInterval: () => 0, clearInterval() {},
  });
  const utilSrc = await fs.readFile(new URL('../../js/util.js', import.meta.url), 'utf8');
  const sbSrc = await fs.readFile(new URL('../../js/statusbar.js', import.meta.url), 'utf8');
  const warnSrc = await fs.readFile(new URL('../../js/index-warning.js', import.meta.url), 'utf8');
  const noop = () => {};
  const modules = new Map();
  const special = {
    './state.js': { app },
    './host-client.js': { activeHostID: () => 'h1', hostDirectory: () => ({ list: () => [] }), pageHostID: () => 'h1' },
    './hosts.js': { hostViews: () => [], hostView: () => null, hostAction: noop, readRouter: noop, routerProblem: () => '' },
    './host-auth.js': { authFailed: () => false },
    './hosts-model.js': { stateText: () => '', summarize: () => null, statusLine: () => '' },
    './api.js': { connection: () => 'ok', connectionDetail: () => ({ state: 'ok' }), api: {} },
    './bridge.js': { post: noop },
    './link.js': { linkRtt: () => null, linkUnknown: () => false, linkExhausted: () => false, linkDetail: () => ({}), linkMismatch: () => null, linkMismatchDowngrade: () => false, linkMismatchReplace: () => false, rttValues: () => [] },
    './rtt-model.js': { rttStats: () => null, rttSummary: () => '' },
    './terminals.js': { broadcastSummary: () => null },
    './statusbar-agents-model.js': { hostAgentCards: () => ({ cards: [], manual: [] }), agentSummary: () => ({ top: null }) },
    './overview.js': { openOverview: noop, overviewOpen: () => false, closeOverview: noop },
    './commands.js': { run: noop },
    './contexts.js': { contextLabel: () => ({ name: 'main' }), contextRoots: () => [], parseKey: () => ({}) },
    './hostres.js': { hostResources: () => ({ cpu: 10 }), ownLevels: () => ({}) },
    './hostmon-model.js': { barReading: () => ({ text: 'CPU 10%', title: 'CPU 10%', level: '' }), hostChoicesForPage: () => [], hostChoiceFor: () => null },
    './monitor.js': { openMonitor: noop },
    './ports.js': { portsItem: () => null },
    './press.js': { deferRender: () => false },
    './perf.js': { count: noop },
    './usagestats.js': { usageIndicator: () => null },
    './profile-switch.js': { profileSwitchItem: () => null },
    './health-warnings.js': { healthWarnings: () => [], warningMenuItems: () => [], retryWarning: noop, retriesInFlight: () => false },
    './digest.js': { digestHintItem: () => null },
    './ui.js': { contextMenu: (x, y, items, opts) => menuCalls.push({ x, y, items, opts }), toast: noop, backgroundJobs: () => [] },
    './git-op.js': { gitOpBadge: () => null },
    './reconnect.js': { manualReconnect: noop },
    './bgtasks.js': { bgTasks: () => [], openBgTask: noop, bgCapacity: () => null },
    './bgtasks-model.js': { waitingItem: () => null, capacityText: () => '' },
    './leave.js': { leaveItem: () => null },
    './announce-model.js': { createAnnouncer: () => () => [] },
    './presentation.js': { presenting: () => false, setPresenting: noop },
    './sidebar.js': { agentTerminals: () => [] },
    './keep-awake.js': { setKeepAwakeMode: noop },
    './keep-awake-model.js': { keepAwakeState: () => null, keepAwakeStatusText: () => '' },
    './page-state.js': { hydratePageState: noop, mirrorWrite: noop },
    './clis.js': { cliIcon: () => '' },
    './cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
    './fuzzy.js': { fuzzy: noop },
    './time-text.js': { whenText: () => '', relText: () => '', waitText: () => '', fullText: () => '', overnight: () => false },
  };
  async function load(spec) {
    if (modules.has(spec)) return modules.get(spec);
    let mod;
    if (spec === './statusbar.js') mod = new vm.SourceTextModule(sbSrc, { context, identifier: 'statusbar.js' });
    else if (spec === './util.js') mod = new vm.SourceTextModule(utilSrc, { context, identifier: 'util.js' });
    else if (spec === './index-warning.js') mod = new vm.SourceTextModule(warnSrc, { context, identifier: 'index-warning.js' });
    else {
      const vals = special[spec] || {};
      mod = new vm.SyntheticModule(Object.keys(vals), function () { for (const [k, v] of Object.entries(vals)) this.setExport(k, v); }, { context, identifier: spec });
    }
    modules.set(spec, mod);
    if (mod instanceof vm.SourceTextModule) await mod.link(load);
    return mod;
  }
  const sb = await load('./statusbar.js');
  await sb.evaluate();
  const { bus } = modules.get('./util.js').namespace;
  sb.namespace.initStatusbar(bar);

  bus.emit('index', [{
    root: '/empty-git',
    state: 'ready',
    symbols: 3,
    watched: 2,
    limit: 100000,
    truncated: false,
    gitError: '.git is not a valid git repository',
  }]);

  const btn = bar.querySelector('[data-key="index-warning"]');
  assert.ok(btn, 'expected detailItem button with data-key="index-warning"');
  assert.equal(btn.tagName.toLowerCase(), 'button');
  assert.match(btn.className, /\bsb-item\b/);
  assert.match(btn.className, /\bwarn\b/);
  assert.equal(btn.textContent, 'Git 元数据无效');
  assert.match(btn.getAttribute('title'), /\/empty-git：\.git is not a valid git repository（已按普通文件夹建立索引和目录监听）/);
  assert.match(btn.getAttribute('aria-label'), /Git 元数据无效：/);

  btn.getBoundingClientRect = () => ({ left: 10, bottom: 20 });
  btn._on?.click ? btn._on.click({ currentTarget: btn }) : btn.onclick?.({ currentTarget: btn });
  assert.equal(menuCalls.length, 1);
  assert.equal(menuCalls[0].opts.label, 'Git 元数据无效');
  assert.deepEqual(Array.from(menuCalls[0].items, (x) => x.header), [
    '/empty-git：.git is not a valid git repository（已按普通文件夹建立索引和目录监听）',
  ]);
});
