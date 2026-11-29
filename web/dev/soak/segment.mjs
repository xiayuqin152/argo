#!/usr/bin/env node
// One soak-monkey segment: a private Loom world, a real loomd owned by the
// supervisor, a latency proxy, a Playwright page (WebKit by default), and a
// seeded random walk over everyday operations. Every step is followed by the
// same invariant checks; a failure takes a screenshot and records the seed and
// step number.
//
// This file is normally started by monkey.mjs inside web/dev/sandbox.sh. It
// refuses to run unsandboxed unless --allow-unsandboxed is given, because it
// starts loomd and writes to the dismantled private world.

import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { Rng } from './rng.mjs';
import { LatencyProxy } from './net-proxy.mjs';
import { BrowserHost } from './browser-host.mjs';
import { inferTranscriptState, newestTranscript } from './transcript-state.mjs';
import {
  INSTRUMENT, LIGHT_SNAPSHOT, collectPage, collectServerStats, dirBytes, LogTail,
} from './metrics.mjs';
import { buildActions } from './actions.mjs';
import { World, sleep, now } from './world.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const has = (k) => argv.includes(k);
const num = (k, d) => {
  const v = Number(opt(k, d));
  if (!Number.isFinite(v)) throw new Error(`${k} 需要数字`);
  return v;
};

const cfg = {
  bin: opt('--bin'),
  out: path.resolve(opt('--out')),
  seed: num('--seed', 1),
  minutes: num('--minutes', 16),
  engine: opt('--engine', 'webkit'),
  sandboxRoot: path.resolve(opt('--sandbox-root', process.env.SANDBOX_DIR || '/tmp')),
  latencyMs: num('--latency', 85),
  jitterMs: num('--jitter', 20),
  sampleSeconds: num('--sample-seconds', 30),
  only: opt('--only', ''),
  maxSteps: num('--max-steps', 0),
  allowUnsandboxed: has('--allow-unsandboxed'),
};
if (!cfg.bin) throw new Error('需要 --bin <argo>');
if (!cfg.out) throw new Error('需要 --out <目录>');
if (!['webkit', 'chromium'].includes(cfg.engine)) throw new Error('--engine 只能是 webkit 或 chromium');
if (!cfg.allowUnsandboxed && !process.env.SANDBOX_DIR) throw new Error('拒绝在沙箱外运行；请通过 web/dev/soak/run.sh，或显式加 --allow-unsandboxed');
if (!fs.existsSync(cfg.bin)) throw new Error(`找不到 Argo：${cfg.bin}`);
cfg.bin = fs.realpathSync(cfg.bin);
fs.mkdirSync(path.join(cfg.out, 'evidence'), { recursive: true });

const logFile = fs.openSync(path.join(cfg.out, 'events.log'), 'a');
function log(msg) {
  const line = `${new Date().toISOString()} ${msg}`;
  fs.writeSync(logFile, line + '\n');
  console.log(line);
}

const HOME = process.env.HOME || '';
if (!HOME) throw new Error('HOME 未设置');
const base = fs.realpathSync(fs.mkdtempSync(path.join(cfg.sandboxRoot, 'seg-')));
const BIN = path.join(base, 'bin');
const XDG = {
  state: path.join(base, 'state'),
  data: path.join(base, 'data'),
  config: path.join(base, 'config'),
  cache: path.join(base, 'cache'),
  run: path.join(base, 'run'),
};
for (const d of [BIN, XDG.state, XDG.data, XDG.config, XDG.cache, XDG.run]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
try { fs.symlinkSync(cfg.bin, path.join(BIN, 'argo')); } catch { /* already there */ }
const runId = crypto.randomBytes(4).toString('hex');
const env = { ...process.env };
for (const k of Object.keys(env)) {
  if (/^(XDG_|LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|FAKE_|SOAK_|TMUX|TERM_PROGRAM)/.test(k)) delete env[k];
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) delete env[k];
}
Object.assign(env, {
  HOME,
  XDG_STATE_HOME: XDG.state, XDG_DATA_HOME: XDG.data, XDG_CONFIG_HOME: XDG.config,
  XDG_CACHE_HOME: XDG.cache, XDG_RUNTIME_DIR: XDG.run,
  LOOM_CLI_PATH: BIN, LOOM_DEBUG_PPROF: '1', SOAK_MARK: runId,
  PATH: `${BIN}:${path.join(HOME, '.local/bin')}:${process.env.PATH}`,
  FAKE_CTL: path.join(base, 'fake-ctl'), FAKE_LEDGER: path.join(base, 'fake-ledger.jsonl'),
  LANG: 'C.UTF-8', TZ: 'Asia/Shanghai', TERM: 'xterm-256color', SHELL: '/bin/bash',
  GIT_AUTHOR_NAME: 'soak', GIT_AUTHOR_EMAIL: 'soak@example.com', GIT_COMMITTER_NAME: 'soak', GIT_COMMITTER_EMAIL: 'soak@example.com',
});
fs.mkdirSync(env.FAKE_CTL, { recursive: true });

class Segment {
  constructor() {
    this.cfg = cfg;
    this.rng = new Rng(cfg.seed);
    this.ambientRng = new Rng((cfg.seed ^ 0x9e3779b9) >>> 0);
    this.step = 0;
    this.wsId = '';
    this.ctx = '';
    this.problems = [];
    this.seenProblems = new Map();
    this.seenErrors = new Set();
    this.pendingConsole = [];
    this.pendingPageErrors = [];
    this.lastRequestFailures = [];
    this.badResponses = [];
    this.bootConsole = [];
    this.samples = [];
    this.actions = [];
    this.holds = new Set();
    this.checking = false;
    this.lastReloadAt = 0;
    this.outage = false;
    this.restarting = false;
    this.reloading = false;
    this.lastSlow = {};
    this.ambientTimer = null;
    this.ambientBusy = false;
    this.sampleTimer = null;
    this.samplingBusy = false;
    this.startedAt = 0;
    this.warmUntil = 0;
    this.page = null;
    this.context = null;
    this.browser = null;
    this.cdp = null;
    this.proxy = null;
    this.host = null;
    this.world = null;
    this.logTails = [];
    this.logWarnings = [];
    this.startError = null;
  }

  // ---- small plumbing ---------------------------------------------------
  api(...args) { return this.world.api(...args); }

  sleep(ms) { return sleep(ms); }

  log(msg) { log(msg); }

  async ev(js, ms = 5000) {
    return withTimeout(this.page.evaluate(js), ms, '页面求值超时');
  }

  async until(pred, what, ms = 5000) {
    const end = now() + ms;
    let last;
    while (now() < end) {
      try {
        last = typeof pred === 'string' ? await this.ev(pred, Math.max(1000, Math.min(5000, end - now()))) : await pred();
        if (last) return last;
      } catch (e) { last = e.message; }
      await sleep(80);
    }
    throw new Error(`等待超时：${what}（${JSON.stringify(last)?.slice(0, 300)}）`);
  }

  async click(selector, { timeout = 5000 } = {}) {
    const loc = this.page.locator(selector).first();
    await loc.waitFor({ state: 'visible', timeout });
    await loc.click({ timeout });
  }

  key(spec) { return this.page.keyboard.press(spec); }

  currentWsId() { return this.wsId; }

  currentCtx() { return this.ctx; }

  async closeModals() {
    for (let i = 0; i < 4; i++) {
      const open = await this.ev(`(() => ({ dialog: !!document.querySelector('.dialog, .palette, .menu'), settings: !document.getElementById('settings')?.hidden }))()`, 3000).catch(() => ({}));
      if (open.settings) {
        const back = this.page.locator('.settings-back');
        if (await back.count()) await back.first().click({ timeout: 3000 }).catch(() => {});
        else await this.key('Escape').catch(() => {});
        await sleep(100);
        continue;
      }
      if (!open.dialog) return;
      // A modal opened by a mis-clicked palette command (worktree setup, new
      // project, rename…) must not block every later interaction. Prefer its
      // explicit cancel, then Escape.
      const cancel = this.page.locator('.dialog footer .btn', { hasText: '取消' });
      if (await cancel.count()) await cancel.first().click({ timeout: 2000 }).catch(() => {});
      else await this.key('Escape').catch(() => {});
      await sleep(120);
    }
    // A context menu may ignore Escape; a click in the title bar dismisses it
    // without activating any item.
    const menu = await this.ev(`!!document.querySelector('.menu')`, 2000).catch(() => false);
    if (menu) await this.page.mouse.click(4, 4).catch(() => {});
  }

  inferState(rec) {
    let file = rec.session ? `${HOME}/.claude/projects/${rec.cwd.replace(/[^\p{L}\p{N}]/gu, '-')}/${rec.session}.jsonl` : '';
    if (!file || !fs.existsSync(file)) file = newestTranscript(HOME, rec.cwd);
    return inferTranscriptState(file);
  }

  async serverAgent(ws, run) {
    const list = await this.world.api('GET', `/api/agents?ws=${encodeURIComponent(ws)}`);
    return list.find((x) => x.run === run) || null;
  }

  async screenshot(tag) {
    if (!this.page) return '';
    const clean = String(tag).replace(/[^A-Za-z0-9_-]+/g, '-').slice(0, 80);
    const file = path.join(cfg.out, 'evidence', `${cfg.seed}-s${String(this.step).padStart(4, '0')}-${clean}.png`);
    try {
      await withTimeout(this.page.screenshot({ path: file, timeout: 8000 }), 12000, '截图超时');
      return file;
    } catch (e) {
      log(`截图失败 ${file}: ${e.message}`);
      return '';
    }
  }

  async fail(kind, message, details = {}) {
    const key = `${kind}|${String(message).replace(/[0-9a-f]{6,}|\d+/g, 'N').slice(0, 220)}`;
    const prior = this.seenProblems.get(key);
    if (prior && now() - prior.at < 120000) {
      prior.count++;
      log(`问题[重复 ${prior.count}] 步骤 ${this.step} ${this.actionName}: ${message.slice(0, 200)}`);
      return;
    }
    const shot = await this.screenshot(`${kind}-${this.actionName || 'step'}`);
    let context = null;
    try { context = await this.ev(`(() => ({ ws: __loom.app.wsId, ctx: __loom.app.ui.ctx, status: document.getElementById('statusbar')?.innerText?.replace(/\\s+/g, ' ').trim(), dialogs: document.querySelectorAll('.dialog, .palette, .menu').length, panes: document.querySelectorAll('.pane[data-term]').length, terms: __loom.app.terms.size, agents: __loom.app.agents.size, active: (() => { const e = document.activeElement; return e ? e.tagName + '.' + String(e.className || '').split(/\\s+/).slice(0, 3).join('.') + (e.closest?.('.pane')?.dataset?.term ? ' pane=' + e.closest('.pane').dataset.term : '') : 'none'; })() }))()`, 2000); } catch { /* page may be gone */ }
    if (context && this.lastRequestFailures.length) context.requests = this.lastRequestFailures.slice(-5);
    const rec = { kind, message: String(message), seed: cfg.seed, step: this.step, action: this.actionName || '', at: new Date().toISOString(), engine: cfg.engine, screenshot: shot, details, context };
    this.problems.push(rec);
    this.seenProblems.set(key, { at: now(), count: (prior?.count || 0) + 1 });
    fs.appendFileSync(path.join(cfg.out, 'problems.jsonl'), JSON.stringify(rec) + '\n');
    log(`问题[${kind}] 步骤 ${this.step} ${this.actionName}: ${message}${shot ? ` (${shot})` : ''}`);
  }

  // ---- browser native-host stand-in -------------------------------------
  async onHostMessage(msg) {
    try {
      if (!msg || msg.type !== 'browser') return;
      const ws = msg.ws || this.wsId;
      const tab = msg.tab ? this.host.tabs.get(msg.tab) : null;
      switch (msg.op) {
        case 'open':
          await this.host.adopt(ws, msg.url);
          break;
        case 'navigate':
          if (tab) this.host.state(tab, { url: msg.url, title: hostOf(msg.url), loading: false });
          break;
        case 'close':
          if (tab) this.host.closed(tab);
          break;
        case 'activate':
          this.host.ui('activate', { ws, tab: msg.tab }).catch(() => {});
          break;
        case 'reorder':
          this.host.ui('reorder', { ws, tabs: msg.tabs }).catch(() => {});
          break;
        case 'releaseTakeover':
          this.host.ui('takeover', { ws, tab: msg.tab, active: false }).catch(() => {});
          break;
        case 'back': case 'forward': case 'reload': case 'stop':
          if (tab) this.host.state(tab, { loading: false, canGoBack: true, canGoForward: true });
          break;
        default:
          // find / zoom / pick / record / keyboard are native page operations;
          // the Web UI's message is the observable side under test.
          break;
      }
    } catch (e) {
      log(`宿主处理浏览器消息失败 ${msg?.op}: ${e.message}`);
    }
  }

  // ---- launch -----------------------------------------------------------
  async setupWorld() {
    this.world = new World({ bin: cfg.bin, base, env, log });
    const fixtures = this.world.prepareFixtures({ home: HOME, fakeScript: path.join(DIR, '..', 'fake-agent.mjs') });
    await this.world.start();
    await this.world.createProjectAndWorkspaces(fixtures.roots);
    await this.world.createShells();
    await this.world.createAgents();
    this.baselineTerminals = new Set([...this.world.shells.map((s) => s.id), ...this.world.agents.map((a) => a.terminal)]);
    this.logTails = [
      new LogTail(path.join(this.world.stateDir, 'loomd.log')),
      new LogTail(path.join(this.world.stateDir, 'ptyd.log')),
    ];
    log(`世界就绪：${this.world.workspaces.length} 个工作区，${this.world.shells.length} 个输出终端，${this.world.agents.length} 个 fake Agent`);
    // Give every Agent a real first turn immediately, at a realistic pace.
    for (const a of this.world.agents) {
      const sleep = this.rng.int(20, 60);
      await this.world.sendInput(a.terminal, `开始第 ${this.rng.int(1, 99)} 轮 [fake {"sleep":${sleep}}]\r`);
      a.lastPromptAt = now();
    }
  }

  async setupBrowser() {
    this.proxy = await new LatencyProxy({
      targetPort: this.world.port, latencyMs: cfg.latencyMs, jitterMs: cfg.jitterMs, seed: cfg.seed ^ 0x51ed,
    }).listen();
    const pw = await loadPlaywright();
    this.browser = await launchBrowser(pw, cfg.engine);
    this.context = await this.browser.newContext({
      viewport: { width: 1280, height: 860 }, deviceScaleFactor: 2, locale: 'zh-CN', timezoneId: 'Asia/Shanghai',
    });
    await this.context.addInitScript(INSTRUMENT);
    await this.context.addInitScript(`(() => {
      try { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true }); } catch {}
      window.__nativeMessages = [];
      const push = (m) => {
        try {
          window.__nativeMessages.push({ ...m, at: performance.now() });
          if (window.__nativeMessages.length > 300) window.__nativeMessages.splice(0, window.__nativeMessages.length - 300);
        } catch {}
      };
      window.webkit = { messageHandlers: { loom: { postMessage(m) { push(m); try { window.__toHost?.(m); } catch {} } } } };
      window.loomNative = { hostID: 'soak-monkey' };
      // The fake Mac host announces the same pre-script capabilities as a
      // current shell; without them the page (D49) disables find/zoom/history
      // and the browser action cannot exercise them.
      window.loom = { shell: { build: 1264, caps: ['browser.find', 'browser.zoom', 'browser.history', 'app.update'] } };
    })()`);
    await this.context.addInitScript(`(() => {
      try {
        for (const id of ${JSON.stringify(this.world.workspaces.map((w) => w.id))}) {
          const k = 'loom.ws.' + id;
          const ui = JSON.parse(localStorage.getItem(k) || '{}');
          ui.codeHidden = true;
          ui.editorTabs = { tabs: [], active: null, manual: true };
          ui.editorState = 1;
          localStorage.setItem(k, JSON.stringify(ui));
        }
      } catch {}
    })()`);
    await this.context.exposeBinding('__toHost', async (_src, msg) => { await this.onHostMessage(msg); });
    this.page = await this.context.newPage();
    this.page.on('console', (m) => {
      if (this.bootConsole.length < 300) this.bootConsole.push({ type: m.type(), text: m.text() });
      if (m.type() !== 'error') return;
      const text = m.text();
      const verdict = classifyConsole(text, this.outage || this.restarting || this.reloading);
      if (verdict.allow) {
        this.whitelisted = (this.whitelisted || 0) + 1;
        if (this.whitelisted <= 5 || this.whitelisted % 50 === 0) log(`console error 白名单 ${this.whitelisted}（${verdict.why}）：${text.slice(0, 160)}`);
        return;
      }
      this.pendingConsole.push({ text, responses: this.badResponses.filter((r) => now() - r.at < 4000).slice(-6) });
    });
    this.page.on('pageerror', (e) => {
      const message = e?.message || String(e);
      // WebKit surfaces the cancellation of an in-flight same-origin fetch
      // during page.reload as a pageerror even though the fetch's own promise
      // is handled (the instrumentation records no unhandledrejection). It is
      // an engine artifact: the reloaded page reaches ready and the following
      // invariants pass. Counted in the summary, never silently dropped.
      if ((this.reloading || now() - (this.lastReloadAt || 0) < 30000) && /Fetch API cannot load .*due to access control checks/i.test(message)) {
        this.knownEngineErrors = (this.knownEngineErrors || 0) + 1;
        log(`WebKit 重载取消请求的引擎报错（已记录，不计为应用异常）：${message.slice(0, 200)}`);
        return;
      }
      this.pendingPageErrors.push({ name: e?.name || '', message, stack: String(e?.stack || ''), action: this.actionName || '' });
    });
    this.page.on('requestfailed', (r) => {
      this.lastRequestFailures.push({ url: r.url(), error: r.failure()?.errorText || '' });
      if (this.lastRequestFailures.length > 20) this.lastRequestFailures.shift();
    });
    this.page.on('response', (r) => {
      if (r.status() < 400) return;
      this.badResponses.push({ url: r.url(), status: r.status(), action: this.actionName || '', at: now() });
      if (this.badResponses.length > 40) this.badResponses.shift();
    });
    this.page.on('crash', () => { this.pendingPageErrors.push('页面 crash'); });
    if (cfg.engine === 'chromium') {
      this.cdp = await this.context.newCDPSession(this.page);
      await this.cdp.send('Performance.enable').catch(() => {});
      await this.cdp.send('HeapProfiler.enable').catch(() => {});
    }
    // Host first: /api/browser/tabs must already know there is a ready Mac.
    await this.connectHost();
    const proxyBase = `http://127.0.0.1:${this.proxy.port}`;
    await this.page.goto(`${proxyBase}/?t=${encodeURIComponent(this.world.token)}`, { waitUntil: 'domcontentloaded', timeout: 90000 });
    const waitBoot = async (label, timeoutMs) => {
      const bootStart = now();
      const bootWatch = setInterval(async () => {
        try {
          const st = await this.page.evaluate(`({ ready: document.documentElement.dataset.ready, hasLoom: !!window.__loom, body: document.body?.innerHTML?.length || 0, url: location.href, state: document.readyState, text: document.body?.innerText?.slice(0, 120) || '' })`);
          log(`启动中（${label}）${Math.round((now() - bootStart) / 1000)}s：${JSON.stringify(st)}`);
          if (this.bootConsole.length) log(`启动 console：${JSON.stringify(this.bootConsole.slice(-6))}`);
        } catch (e) { log(`启动探针失败：${e.message}`); }
      }, 10000);
      try {
        await this.until(`document.documentElement.dataset.ready === '1' && !!window.__loom`, `页面就绪（${label}）`, timeoutMs);
      } finally { clearInterval(bootWatch); }
    };
    try {
      await waitBoot('首次加载', 90000);
    } catch (e) {
      log(`首次加载失败，console：${JSON.stringify(this.bootConsole.slice(-40))}`);
      log(`请求失败：${JSON.stringify(this.lastRequestFailures.slice(-10))}`);
      this.bootRetries = (this.bootRetries || 0) + 1;
      log('重载页面一次');
      await this.page.reload({ waitUntil: 'domcontentloaded', timeout: 60000 }).catch(() => {});
      await waitBoot('重载后', 60000);
    }
    await this.until(`__loom.term.workspaceStatus() === 'ready'`, '终端列表就绪', 30000);
    this.wsId = await this.ev('__loom.app.wsId');
    this.ctx = await this.ev('__loom.app.ui.ctx');
    await this.until(`document.getElementById('statusbar')?.innerText.includes('已连接')`, '全部连接已建立', 30000);
    log(`页面就绪：${cfg.engine}，ws ${this.wsId}，ctx ${this.ctx}，代理延迟 ${cfg.latencyMs}±${cfg.jitterMs} ms`);
  }

  async connectHost() {
    try { this.host?.close(); } catch { /* gone */ }
    this.host = new BrowserHost({
      url: `ws://127.0.0.1:${this.world.port}/api/browser/host`,
      token: this.world.token,
      origin: this.world.baseUrl,
      log,
    });
    await this.host.connect();
    log(`浏览器宿主 ready (epoch ${this.host.epoch})`);
  }

  // ---- ambient load -----------------------------------------------------
  startAmbient() {
    this.ambientTimer = setInterval(() => { void this.ambientTick(); }, 5000);
  }

  async ambientTick() {
    if (this.ambientBusy || this.checking || this.outage || this.restarting) return;
    this.ambientBusy = true;
    try {
      for (const a of this.world.agents) {
        if (a.closed || this.holds.has(a.run)) continue;
        if ((a.manualUntil || 0) > now()) continue;
        const st = this.inferState(a);
        if (st.state === 'done' || st.state === 'unknown') {
          // Give the daemon's 1.5 s working→done debounce and its record poll
          // time to observe the finished turn before starting another one.
          if (now() - (a.lastPromptAt || 0) < 4000) continue;
          if (now() - (st.lastAt || 0) < 7000) continue;
          const seconds = this.ambientRng.int(20, 60);
          await this.world.sendInput(a.terminal, `继续第 ${this.ambientRng.int(1, 999)} 轮 [fake {"sleep":${seconds}}]\r`);
          a.lastPromptAt = now();
        } else if (st.state === 'error') {
          await this.world.sendInput(a.terminal, `恢复 [fake {"sleep":20}]\r`);
          a.lastPromptAt = now();
        }
      }
    } catch (e) {
      // A terminal may be closing; the next tick sees the new truth.
      log(`环境负载跳过：${e.message}`);
    } finally { this.ambientBusy = false; }
  }

  // ---- invariants -------------------------------------------------------
  async consistencyOnce() {
    const wsId = this.wsId;
    const snap = await this.ev(LIGHT_SNAPSHOT, 5000);
    if (snap.ws) this.wsId = snap.ws;
    if (snap.ctx) this.ctx = snap.ctx;
    const failures = [];
    const ws = this.world.workspaces.find((w) => w.id === this.wsId);
    if (!ws) return { failures: ['页面没有当前工作区'], snap };
    const terms = await this.world.api('GET', `/api/terminals?ws=${encodeURIComponent(this.wsId)}`);
    const cardsByWs = {};
    for (const w of this.world.workspaces) cardsByWs[w.id] = await this.world.api('GET', `/api/agents?ws=${encodeURIComponent(w.id)}`);
    const cards = cardsByWs[this.wsId] || [];
    const serverIds = terms.map((t) => t.id).sort();
    const appIds = [...new Set(snap.uiTerminals)].sort();
    const paneIds = [...new Set(snap.internalPaneTerms || [])].sort();
    const layoutIds = [...new Set(snap.layoutTerms || [])].sort();
    const missing = (a, b) => a.filter((x) => !b.includes(x));
    const extra = (a, b) => a.filter((x) => !b.includes(x));
    if ((snap.internalPaneTerms || []).length !== paneIds.length) failures.push(`窗格对象重复：${snap.internalPaneTerms.length} 个对象、${paneIds.length} 个终端`);
    if ((snap.layoutTerms || []).length !== layoutIds.length) failures.push(`标签布局重复：${snap.layoutTerms.length} 个叶子、${layoutIds.length} 个终端`);
    if (appIds.join(',') !== serverIds.join(',')) failures.push(`app.terms 与服务端不一致：少 [${missing(serverIds, appIds).join(',')}] 多 [${extra(appIds, serverIds).join(',')}]`);
    if (paneIds.join(',') !== serverIds.join(',')) failures.push(`窗格与服务端不一致：少 [${missing(serverIds, paneIds).join(',')}] 多 [${extra(paneIds, serverIds).join(',')}]`);
    if (layoutIds.join(',') !== serverIds.join(',')) failures.push(`标签布局与服务端不一致：少 [${missing(serverIds, layoutIds).join(',')}] 多 [${extra(layoutIds, serverIds).join(',')}]`);
    // DOM panes exist only for contexts the page has rendered so far; they
    // must never contain a terminal the server does not have.
    const domGhosts = [...new Set(snap.paneTerms)].filter((id) => !serverIds.includes(id));
    if (domGhosts.length) failures.push(`DOM 里有服务端不存在的窗格：[${domGhosts.join(',')}]`);
    if (snap.paneTerms.length !== [...new Set(snap.paneTerms)].length) failures.push(`DOM 窗格重复：${snap.paneTerms.length} 个元素、${new Set(snap.paneTerms).size} 个终端`);
    if (snap.wsExpanded !== 'false') {
      const rows = [...new Set(snap.sidebarAgents.filter((a) => a.ws === this.wsId).map((a) => a.terminal))].sort();
      const agentTerms = cards.map((c) => c.terminal).sort();
      if (rows.join(',') !== agentTerms.join(',')) failures.push(`侧栏 Agent 行与服务端不一致：少 [${missing(agentTerms, rows).join(',')}] 多 [${extra(rows, agentTerms).join(',')}]`);
    }
    // Server state vs the fake CLI's own transcript.
    for (const rec of this.world.agents) {
      if (rec.closed) continue;
      const truth = this.inferState(rec).state;
      if (truth === 'unknown') continue;
      const card = (cardsByWs[rec.ws] || []).find((c) => c.run === rec.run);
      if (!card) {
        if (now() - (rec.createdAt || 0) > 20000) failures.push(`Agent ${rec.run} 在服务端没有卡片（真实状态 ${truth}）`);
        continue;
      }
      const mapped = card.state;
      if (mapped !== truth) failures.push(`Agent ${rec.run} 状态不一致：transcript=${truth} 服务端=${mapped}`);
    }
    // The page's own card model must agree with the server for this ws.
    const ui = new Map(snap.uiAgents.filter((a) => a.ws === this.wsId).map((a) => [a.run, a.state]));
    for (const card of cards) {
      const s = ui.get(card.run);
      if (s === undefined) failures.push(`页面没有 Agent ${card.run} 的卡片（服务端 ${card.state}）`);
      else if (s !== card.state) failures.push(`页面 Agent ${card.run} 状态 ${s}，服务端 ${card.state}`);
    }
    // Open WebSockets: terminals (one IO each) + per-ws agents/ui/watch/browser.
    const bound = serverIds.length + 24 + this.world.workspaces.length * 4;
    if (snap.wsOpen > bound) failures.push(`页面 WebSocket ${snap.wsOpen} 个，超过上界 ${bound}（${serverIds.length} 个终端）`);
    return { failures, snap, terms, cards };
  }

  async waitConsistent(ms = 5000) {
    const end = now() + ms;
    let last = null;
    while (now() < end) {
      last = await this.consistencyOnce();
      if (!last.failures.length) return last;
      await sleep(180);
    }
    throw new Error(last.failures.join('；'));
  }

  async lightCheck() {
    if (this.outage || this.restarting || this.reloading) return;
    this.checking = true;
    try {
    const snap = await this.ev(LIGHT_SNAPSHOT, 5000);
    if (snap.ws) this.wsId = snap.ws;
    if (snap.ctx) this.ctx = snap.ctx;
    if (!snap.ready) throw new Error('页面 document ready 丢失');
    // New uncaught errors/rejections.
    for (const e of snap.errors) {
      const key = `${e.kind}|${e.detail}`;
      if (this.seenErrors.has(key)) continue;
      this.seenErrors.add(key);
      await this.fail('page-error', `${e.kind}: ${e.detail.slice(0, 500)}`);
    }
    if (this.pendingPageErrors.length) {
      const list = this.pendingPageErrors.splice(0);
      const text = list.map((e) => `${e.name}: ${e.message}${e.stack ? '\n' + e.stack.split('\n').slice(0, 4).join('\n') : ''}`).join(' | ');
      await this.fail('page-error', `未捕获异常：${text.slice(0, 1200)}`, { action: list[0]?.action || '' });
    }
    if (this.pendingConsole.length) {
      const list = this.pendingConsole.splice(0);
      const text = list.map((x) => x.text).join(' | ');
      const responses = list.flatMap((x) => x.responses || []);
      await this.fail('console-error', `console error：${text.slice(0, 800)}`, { responses: responses.slice(-6) });
    }
    // Loading states that never finish.
    if (snap.workspaceStatus !== 'ready') {
      try { await this.until(`__loom.term.workspaceStatus() === 'ready'`, '终端列表就绪', 4000); }
      catch { throw new Error(`终端列表持续处于 ${snap.workspaceStatus}`); }
    }
    if (/正在读取终端/.test(snap.wsNotice || '')) throw new Error(`工作区提示条一直显示「${snap.wsNotice.slice(0, 80)}」`);
    if ((snap.drawerLoading || []).some((t) => /正在读取/.test(t))) {
      try { await this.until(`![...document.querySelectorAll('.pane.agent-session-pane .dr-now')].some((e) => e.textContent.includes('正在读取'))`, '会话信息加载完成', 4000); }
      catch { throw new Error('Agent 会话信息一直显示「正在读取」'); }
    }
    if (snap.browserSpin > 0) {
      try { await this.until(`![...document.querySelectorAll('.bw-spin')].some((e) => e.offsetParent !== null)`, '浏览器标签加载完成', 4000); }
      catch { throw new Error('浏览器标签一直显示加载中'); }
    }
    if (/已断开|重新连接中|自动重连已停止/.test(snap.status || '')) {
      // A workspace/context switch closes old sockets and opens new ones; the
      // bar may say "reconnecting" for a moment. Persisting is the bug.
      try { await this.until(`document.getElementById('statusbar')?.innerText.includes('已连接')`, '连接恢复', 15000); }
      catch { throw new Error(`状态栏持续断开：${snap.status.slice(0, 120)}`); }
    }
    await this.waitConsistent(8000);
    } finally { this.checking = false; }
  }

  // ---- lifecycle helpers used by actions --------------------------------
  async reloadPage() {
    this.reloading = true;
    this.lastReloadAt = now();
    try {
      await this.page.reload({ waitUntil: 'domcontentloaded', timeout: 30000 });
      await this.until(`document.documentElement.dataset.ready === '1' && !!window.__loom`, '重载后页面就绪', 45000);
      await this.until(`__loom.term.workspaceStatus() === 'ready'`, '重载后终端列表就绪', 20000);
      this.wsId = await this.ev('__loom.app.wsId');
      this.ctx = await this.ev('__loom.app.ui.ctx');
    } finally { this.reloading = false; this.lastReloadAt = now(); }
  }

  async reconnectPage({ what }) {
    const end = now() + 45000;
    let last = '';
    while (now() < end) {
      let s;
      try {
        s = await this.ev(`(() => ({ status: document.getElementById('statusbar')?.innerText?.replace(/\\s+/g, ' ').trim() || '', reconnect: !!document.querySelector('#statusbar [data-key="reconnect"]'), wsOpen: __soak.wsOpen, ready: document.documentElement.dataset.ready }))()`, 3000);
      } catch (e) { s = { status: `页面不可达：${e.message}` }; }
      last = JSON.stringify(s);
      if (s.ready && /已连接/.test(s.status) && (s.wsOpen || 0) > 0) {
        await this.until(`__loom.term.workspaceStatus() === 'ready'`, `${what} 后终端列表就绪`, 20000);
        return;
      }
      if (s.reconnect) {
        await this.click('#statusbar [data-key="reconnect"]', { timeout: 3000 }).catch(() => {});
        await sleep(600);
      }
      await sleep(250);
    }
    throw new Error(`${what} 后页面 45 秒没有恢复连接（${last}）`);
  }

  async closeBrowserPane() {
    try {
      const panes = await this.ev(`[...document.querySelectorAll('.pane.bw-pane')].map((e) => e.dataset.pane)`);
      for (const key of panes) {
        await this.ev(`__loom.term.closePane(${JSON.stringify(key)}, { ask: false })`);
      }
      if (panes.length) await this.until(`!document.querySelector('.pane.bw-pane')`, '浏览器窗格关闭', 5000);
    } catch { /* pane may have been closed by the action */ }
  }

  async trimExtras() {
    if (this.outage || this.restarting || this.reloading) return;
    const wsId = this.wsId;
    let terms;
    try { terms = await this.world.api('GET', `/api/terminals?ws=${encodeURIComponent(wsId)}`); } catch { return; }
    const extras = terms.filter((t) => !this.baselineTerminals.has(t.id));
    if (extras.length <= 6) return;
    for (const t of extras.slice(0, extras.length - 6)) {
      try {
        await this.ev(`__loom.term.closePane('terminal:' + ${JSON.stringify(t.id)}, { ask: false })`, 4000);
        await sleep(120);
      } catch { /* already gone */ }
    }
  }

  // ---- sampling ---------------------------------------------------------
  startSampling() {
    this.sampleTimer = setInterval(() => { void this.sampleTick(); }, Math.max(5, cfg.sampleSeconds) * 1000);
  }

  phase() {
    if (this.outage || this.restarting || this.reloading) return 'disrupted';
    if (now() < this.warmUntil) return 'warm';
    return 'run';
  }

  async sampleTick(phase = null) {
    if (this.samplingBusy) return;
    this.samplingBusy = true;
    try { await this.sample(phase || this.phase()); } catch (e) { log(`采样失败：${e.message}`); }
    finally { this.samplingBusy = false; }
  }

  async sample(phase) {
    const t = Math.round((now() - this.startedAt) / 100) / 10;
    let pageM = {};
    if (this.page) pageM = await collectPage(this.page, this.cdp).catch((e) => ({ sampleError: e.message }));
    const server = await collectServerStats({ stateDir: this.world.stateDir, pids: this.world.pids }).catch((e) => ({ statsError: e.message }));
    let terminals = null;
    let agents = null;
    try {
      const all = await this.world.api('GET', '/api/terminals');
      terminals = all.length;
      agents = all.filter((x) => x.agent).length;
    } catch { /* during restart */ }
    const row = {
      t, phase, engine: cfg.engine,
      terminals, agents,
      state_bytes: dirBytes(this.world.stateDir),
      ...server,
      dom_nodes: pageM.domNodes, heap_bytes: pageM.heapBytes, js_listeners: pageM.jsListeners,
      ws_open: pageM.wsOpen, ws_total: pageM.wsTotal, bus_listeners: pageM.busListeners,
      xterm_live: pageM.xtermLive, xterm_panes: pageM.xtermPanes, panes: pageM.panes,
      timeouts: pageM.timeouts, intervals: pageM.intervals,
      workspace: pageM.ws, workspaceStatus: pageM.workspaceStatus,
      sampleError: pageM.sampleError || '', statsError: server.statsError || '',
    };
    this.samples.push(row);
    fs.appendFileSync(path.join(cfg.out, 'samples.jsonl'), JSON.stringify(row) + '\n');
    this.scanLogs();
  }

  scanLogs() {
    for (const tail of this.logTails) {
      for (const line of tail.read()) {
        if (/panic:|fatal error:|^fatal:/.test(line)) {
          void this.fail('daemon-log', `${tail.file}: ${line.slice(0, 500)}`);
        } else if (/\blevel=error\b|"level":"error"|\sERROR\s/.test(line)) {
          void this.fail('daemon-log', `${tail.file}: ${line.slice(0, 500)}`);
        } else if (/\berror=/.test(line)) {
          if (this.logWarnings.length < 500) this.logWarnings.push({ at: new Date().toISOString(), file: tail.file, line: line.slice(0, 500) });
        }
      }
    }
  }
}

// ---- Playwright resolution -------------------------------------------------

async function loadPlaywright() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  for (const c of candidates) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  try {
    const { createRequire } = await import('node:module');
    return createRequire(import.meta.url)('playwright-core');
  } catch {
    throw new Error(`找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ')}）`);
  }
}

async function launchBrowser(pw, engine) {
  if (engine === 'webkit') {
    return pw.webkit.launch({ headless: true, timeout: 60000 });
  }
  const exe = process.env.LOOM_CHROME || '';
  const opts = { headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] };
  if (exe && fs.existsSync(exe)) opts.executablePath = exe;
  return pw.chromium.launch(opts);
}

function hostOf(url) {
  try { return new URL(url).host; } catch { return url; }
}

function classifyConsole(text, during) {
  if (/ResizeObserver loop/i.test(text)) return { allow: true, why: '浏览器自身的 ResizeObserver 告警' };
  if (/favicon/i.test(text)) return { allow: true, why: '页面没有 favicon，资源 404 不是应用状态' };
  if (/vscode|workbench|coder/i.test(text)) return { allow: true, why: '编辑器列已隐藏，VS Code iframe 由独立服务提供' };
  if (/The user aborted a request|AbortError/i.test(text)) return { allow: true, why: '导航/重载时页面主动取消请求' };
  // The page deliberately closes sockets it is replacing (workspace/context
  // switch, layout rebuild). WebKit reports the in-flight close as an error
  // even though no application call failed; there is no state to recover.
  if (/WebSocket is closed before the connection is established/i.test(text)) return { allow: true, why: '页面主动替换未完成的 WebSocket' };
  if (during && /WebSocket|websocket|net::ERR_|Failed to load resource|Could not parse HTTP response|Connection reset by peer|Connection terminated unexpectedly/i.test(text)) return { allow: true, why: '断网/重启窗口内预期的传输失败' };
  return { allow: false, why: '' };
}

function withTimeout(promise, ms, what) {
  let timer;
  return Promise.race([
    promise,
    new Promise((_, reject) => { timer = setTimeout(() => reject(new Error(what)), ms); }),
  ]).finally(() => clearTimeout(timer));
}

// ---- run -------------------------------------------------------------------

async function main() {
  const S = new Segment();
  const actions = buildActions(S);
  S.startedAt = now();
  S.warmUntil = S.startedAt;
  let exitCode = 0;
  let shutdown = null;
  const doShutdown = () => (shutdown ||= (async () => {
    clearInterval(S.ambientTimer);
    clearInterval(S.sampleTimer);
    try { await S.closeBrowserPane(); } catch { /* gone */ }
    try { S.host?.close(); } catch { /* gone */ }
    try { await S.browser?.close(); } catch { /* gone */ }
    try { await S.proxy?.close(); } catch { /* gone */ }
    try { await S.world?.stop(); } catch (e) { log(`停止世界失败：${e.message}`); }
  })());
  process.on('SIGINT', async () => { log('收到 SIGINT，清理'); await doShutdown(); process.exit(130); });
  process.on('SIGTERM', async () => { log('收到 SIGTERM，清理'); await doShutdown(); process.exit(143); });

  try {
    log(`段开始：seed ${cfg.seed}，${cfg.minutes} 分钟，${cfg.engine}，Argo ${cfg.bin}`);
    await S.setupWorld();
    for (const a of S.world.agents) a.createdAt = now();
    await S.setupBrowser();
    S.actions = actions;
    S.startAmbient();
    // A quiet warm window: two samples describe the page before any random
    // action adds terminals. The run clock starts after it, so each segment
    // really gets its planned number of action minutes.
    const WARM_MS = 25000;
    S.warmUntil = now() + WARM_MS;
    await sleep(3000);
    await S.sampleTick('warm');
    await sleep(Math.max(0, S.warmUntil - now() - 2000));
    await S.sampleTick('warm');
    S.startSampling();
    const deadline = S.warmUntil + cfg.minutes * 60 * 1000;
    while (now() < deadline && (!cfg.maxSteps || S.step < cfg.maxSteps)) {
      S.step++;
      const eligible = actions.filter((a) => {
        if (cfg.only && a.name !== cfg.only) return false;
        if (a.enabled && !a.enabled()) return false;
        if (a.cooldown) {
          const gap = a.cooldown === 'reload' ? 60000 : 120000;
          if (now() - (S.lastSlow[a.cooldown] || 0) < gap) return false;
        }
        return true;
      });
      if (!eligible.length) { await sleep(500); continue; }
      const action = S.rng.weighted(eligible);
      S.actionName = action.name;
      S.actionCounts = S.actionCounts || {};
      S.actionCounts[action.name] = (S.actionCounts[action.name] || 0) + 1;
      const t0 = performance.now();
      try {
        await withTimeout(Promise.resolve().then(() => action.run(S)), action.timeout ?? 15000, `动作 ${action.name} 超时`);
        const ms = performance.now() - t0;
        if (action.cooldown) S.lastSlow[action.cooldown] = now();
        if (!action.slow && ms > 5000) await S.fail('feedback', `${action.name} 用了 ${Math.round(ms)} ms 才有反馈（超过 5 秒）`);
        log(`步骤 ${S.step} ${action.name} ${Math.round(ms)} ms`);
      } catch (e) {
        await S.fail('action', `${action.name}: ${e.message}`);
      }
      try { await S.lightCheck(); } catch (e) { await S.fail('invariant', e.message); }
      try { await S.trimExtras(); } catch { /* best effort */ }
      await sleep(S.rng.int(250, 1200));
    }

    // Settle: let the last turns finish, drop the extras, take three samples.
    await sleep(6000);
    try { await S.trimExtras(); } catch { /* best effort */ }
    await sleep(4000);
    for (let i = 0; i < 3; i++) { await S.sampleTick('settle'); await sleep(1000); }
    S.scanLogs();
    const summary = await analyzeSegment(S);
    fs.writeFileSync(path.join(cfg.out, 'summary.json'), JSON.stringify(summary, null, 2));
    if (summary.problems.length) exitCode = 1;
  } catch (e) {
    S.startError = e.stack || e.message;
    log(`段失败：${e.stack || e.message}`);
    if (S.page) await S.screenshot('fatal');
    exitCode = 1;
  } finally {
    fs.writeFileSync(path.join(cfg.out, 'problems.json'), JSON.stringify(S.problems, null, 2));
    if (S.samples.length && !fs.existsSync(path.join(cfg.out, 'summary.json'))) {
      try {
        const summary = await analyzeSegment(S);
        fs.writeFileSync(path.join(cfg.out, 'summary.json'), JSON.stringify(summary, null, 2));
      } catch { /* best effort */ }
    }
    // Keep the daemon logs with the evidence before the world is removed.
    for (const name of ['loomd.log', 'ptyd.log', 'supervise/events.jsonl']) {
      try { fs.copyFileSync(path.join(S.world?.stateDir || '', name), path.join(cfg.out, name.replace('/', '-'))); } catch { /* absent */ }
    }
    fs.writeFileSync(path.join(cfg.out, 'cleanup.json'), JSON.stringify({ runId, base, pids: S.world?.pids || {}, startError: S.startError }, null, 2));
    await doShutdown();
    process.exit(exitCode);
  }
}

async function analyzeSegment(S) {
  const { trendVerdict } = { trendVerdict: trendVerdictLite };
  const run = S.samples.filter((r) => r.phase === 'run');
  const warm = S.samples.filter((r) => r.phase === 'warm');
  const settle = S.samples.filter((r) => r.phase === 'settle');
  const values = (rows, key) => rows.map((r) => Number(r[key])).filter((v) => Number.isFinite(v));
  const warmTerminals = median(values(warm, 'terminals'));
  const terminalPeak0 = Math.max(...values(run, 'terminals'), warmTerminals || 0);
  const terminalDelta = Math.max(0, (terminalPeak0 || 0) - (warmTerminals || 0));
  // Per-terminal allowances: an extra xterm legitimately adds DOM nodes,
  // listeners, sockets and a few fds. The trend gate looks for growth beyond
  // what the live terminal count explains.
  const allowance = {
    dom_nodes: 300 + 500 * terminalDelta, heap_bytes: (8 << 20) + (2 << 20) * terminalDelta, js_listeners: 50 + 70 * terminalDelta, ws_open: 4 + terminalDelta,
    bus_listeners: 25, xterm_live: 4 + terminalDelta, panes: 4 + terminalDelta,
    loomd_goroutines: 10 + 8 * terminalDelta, ptyd_goroutines: 10 + 8 * terminalDelta,
    loomd_fds: 8 + 6 * terminalDelta, ptyd_fds: 8 + 6 * terminalDelta,
    loomd_rss_kb: (32 << 10) + 4096 * terminalDelta, ptyd_rss_kb: (32 << 10) + 4096 * terminalDelta,
    loomd_heap_inuse: (8 << 20) + (2 << 20) * terminalDelta, ptyd_heap_inuse: (8 << 20) + (2 << 20) * terminalDelta,
  };
  const enforceTrends = cfg.minutes >= 10;
  const trends = [];
  for (const key of Object.keys(allowance)) {
    const xs = values(run, key);
    if (xs.length < 4) continue;
    const verdict = trendVerdict(xs.slice(Math.ceil(xs.length * 0.1)), { allowance: allowance[key] });
    const peak = Math.max(...xs);
    const click = { key, samples: xs.length, peak, enforced: enforceTrends, ...verdict };
    trends.push(click);
    if (verdict.rising && enforceTrends) await S.fail('trend', `${key} 持续上涨：${verdict.reason}（峰值 ${peak}）`);
  }
  // Upper bounds over the whole run, relative to the warm baseline.
  const bounds = [];
  const limitFor = (key, rel, abs, perTerminal = 0) => {
    const base = median(values(warm, key));
    if (!Number.isFinite(base)) return null;
    return { key, base, limit: base + Math.max(abs, base * rel) + perTerminal * terminalDelta, terminalDelta };
  };
  const limits = [
    limitFor('loomd_goroutines', 0.5, 30, 8), limitFor('ptyd_goroutines', 0.5, 30, 8),
    limitFor('loomd_fds', 0.3, 24, 6), limitFor('ptyd_fds', 0.3, 24, 6),
    limitFor('loomd_rss_kb', 0.4, 96 << 10, 4096), limitFor('ptyd_rss_kb', 0.4, 96 << 10, 4096),
    limitFor('loomd_heap_inuse', 0.5, 32 << 20, 2 << 20), limitFor('ptyd_heap_inuse', 0.5, 32 << 20, 2 << 20),
  ].filter(Boolean);
  for (const b of limits) {
    if (!values(run, b.key).length) continue;
    const peak = Math.max(...values(run, b.key));
    if (Number.isFinite(peak) && peak > b.limit) {
      await S.fail('bound', `${b.key} 峰值 ${peak} 超过上界 ${Math.round(b.limit)}（warm 基线 ${Math.round(b.base)}）`);
    }
    bounds.push({ ...b, peak });
  }
  const wsPeak = Math.max(...values(run, 'ws_open'), 0);
  const terminalPeak = Math.max(...values(run, 'terminals'), 0);
  const wsBound = terminalPeak + 24 + S.world.workspaces.length * 4;
  if (wsPeak > wsBound) await S.fail('bound', `页面 WebSocket 峰值 ${wsPeak} 超过上界 ${wsBound}（${terminalPeak} 个终端）`);
  return {
    seed: cfg.seed, engine: cfg.engine, minutes: cfg.minutes,
    startedAt: new Date(S.startedAt).toISOString(), endedAt: new Date().toISOString(),
    steps: S.step, actions: S.actionCounts || {}, bootRetries: S.bootRetries || 0, knownEngineErrors: S.knownEngineErrors || 0,
    samples: S.samples.length, warmSamples: warm.length, runSamples: run.length, settleSamples: settle.length,
    problems: S.problems, trends, bounds, wsPeak, terminalPeak, wsBound,
    logWarnings: S.logWarnings.slice(0, 100),
    startError: S.startError,
    exit: S.problems.length ? 'problems' : 'ok',
  };
}

function median(xs) {
  if (!xs.length) return NaN;
  const s = [...xs].sort((a, b) => a - b);
  return s[Math.floor(s.length / 2)];
}

// A local copy of soak-web-trend's judgement, so this runner stays a single
// directory. Same semantics: trailing minimum, then slope/monotone/R².
function trendVerdictLite(values, { allowance = 0, window = 3 } = {}) {
  if (values.length < 3) return { rising: false, reason: '样本不足', slope: 0, r2: 0, monotone: 1, projected: 0 };
  const smoothed = [];
  for (let i = 0; i < values.length; i++) {
    let m = Infinity;
    for (let j = Math.max(0, i - window + 1); j <= i; j++) m = Math.min(m, values[j]);
    smoothed.push(m);
  }
  const n = smoothed.length;
  const xs = smoothed.map((_, i) => i);
  const mx = xs.reduce((a, b) => a + b, 0) / n;
  const my = smoothed.reduce((a, b) => a + b, 0) / n;
  let sxx = 0, sxy = 0, syy = 0;
  for (let i = 0; i < n; i++) { sxx += (xs[i] - mx) ** 2; sxy += (xs[i] - mx) * (smoothed[i] - my); syy += (smoothed[i] - my) ** 2; }
  const slope = sxx ? sxy / sxx : 0;
  const r2 = syy ? (sxy * sxy) / (sxx * syy) : 0;
  let up = 0;
  for (let i = 1; i < n; i++) if (smoothed[i] >= smoothed[i - 1]) up++;
  const monotone = n > 1 ? up / (n - 1) : 1;
  const projected = slope * (n - 1);
  const floor = Math.max(allowance, 1);
  const rising = projected > floor && monotone >= 0.75 && r2 >= 0.6;
  return { rising, reason: rising ? `斜率 ${slope.toFixed(3)}/采样，投影 ${projected.toFixed(1)}，单调 ${monotone.toFixed(2)}，R²=${r2.toFixed(2)}` : `未达增长门槛（投影 ${projected.toFixed(1)} ≤ ${floor}）`, slope, r2, monotone, projected };
}

main().catch((e) => { console.error(e.stack || e); process.exit(1); });
