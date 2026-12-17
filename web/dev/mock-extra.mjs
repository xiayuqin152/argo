// Routes the web UI calls that the dev mock did not implement yet. They are
// installed by mock.mjs and keep the same response shapes and status codes as
// loomd (docs/api.md v1.29–v1.34). Data is deliberately small (an empty set is
// a valid answer); the point is that the page never sees a 404 for a route the
// real server serves.
//
// Implemented here:
//   GET   /api/host/resources, GET /api/host/metrics (+ POST|GET /__mock/host)
//   GET   /api/channels
//   GET|PUT /api/automation/settings
//   GET|POST /api/scheduled/tasks, PUT|DELETE /api/scheduled/tasks/{id},
//   POST /api/scheduled/tasks/{id}/{run,restore}, GET /api/scheduled/tasks/{id}/runs,
//   GET /api/scheduled/runs/{id}, POST /api/scheduled/preview
//   GET /api/workspaces/{id}/ports
//   GET /api/workspaces/{id}/layouts, PUT /api/workspaces/{id}/layouts/{device} (FT28-03)
//   GET|POST /api/checkpoints, GET|PUT /api/checkpoints/settings,
//   POST /api/checkpoints/{id}/{plan,compare,restore,diff}, PUT /api/checkpoints/{id}/pin,
//   GET /api/checkpoints/usage, POST /api/checkpoints/prune
//   GET|POST /api/quick-commands, PUT|DELETE /api/quick-commands/{id},
//   PUT /api/quick-commands/order, POST /api/quick-commands/restore
//   GET /api/terminals/search
//   POST /api/agents/profiles (hide/show/add)
//   PUT /api/agents/{run} (rename), POST /api/agents/{run}/resume (mock.mjs resumeAgent writes)
//   POST /api/agents/background/attach
//   GET /api/agents/{run}/docs, POST /api/agents/{run}/append
//   GET /api/agents/{run}/members/{id}/message
//   GET|PATCH /api/agents/{run}/ledger[/{item}]
//   GET /api/heal/rules, PUT /api/heal/rules, POST /api/heal/run,
//   GET /api/heal/latest
//   GET /api/roles, PUT /api/roles, DELETE /api/roles
//   POST /api/agents/ping
//   GET /api/agents/launch-hints?ws= (FT33-01/FT21-01; mock Agents only, no speeds)
//   GET /api/tasks?ws= (UT-01; the mock has no background tasks)
//   GET /api/tasks/{id}/transcript, GET /api/tasks/board
//   GET|POST /api/restore, GET|POST /api/restore/ended
//   GET /api/usage/summary; POST /__mock/usage {today:{input,output,cacheRead,cacheWrite,requests}, sources} sets today's figures (WOW-08)
//   GET /api/sessions, GET /api/sessions/sources, POST /api/sessions/{id}/resume|fork {profile?, mode?, prompt?, readonly?}
//   GET /api/complete, GET /api/slash-commands
import fs from 'node:fs';
import path from 'node:path';
import { randomBytes, createHash } from 'node:crypto';
import { isUtf8 } from 'node:buffer';
import { _debug as phoneState } from './mock-phone.mjs';
import { DEFAULTS as debateDefaults, configValues as debateConfig } from '../js/debate-model.js';

const iso = () => new Date().toISOString();
const uid = (n = 8) => randomBytes(n).toString('hex');
const isDir = (p) => { try { return fs.statSync(p).isDirectory(); } catch { return false; } };
const within = (p, root) => p === root || p.startsWith(root.endsWith('/') ? root : root + '/');

function readJson(file, fallback) {
  try { return JSON.parse(fs.readFileSync(file, 'utf8')); } catch { return fallback; }
}
function writeJson(file, value) {
  fs.mkdirSync(path.dirname(file), { recursive: true, mode: 0o700 });
  const tmp = file + '.tmp';
  fs.writeFileSync(tmp, JSON.stringify(value, null, 2), { mode: 0o600 });
  fs.renameSync(tmp, file);
}

// A cron expression the way loomd accepts it: 5 fields, no extension syntax.
const cronOk = (s) => typeof s === 'string' && s.trim().split(/\s+/).length === 5 &&
  s.trim().split(/\s+/).every((f) => /^(\*|\d+(-\d+)?)(\/\d+)?$/.test(f) || /^(\*|\d+(-\d+)?)(\/\d+)?(,(\*|\d+(-\d+)?)(\/\d+)?)+$/.test(f));

// Machine monitor fixture (U164): 75 deterministic minute points ending at
// the last full minute, the shapes loomd's internal/hostres returns.
const GB = 1024 ** 3;
const mockHost = {
  override: {},
  // What loomd's hostres.Levels sends; POST /__mock/host {levels} replaces it.
  levels: { cpu: { warn: 75, bad: 90 }, mem: { warn: 50, bad: 95 }, disk: { warn: 85, bad: 95 } },
  requests: { resources: 0, metrics: 0, since: [], processes: 0, worktrees: 0 },
  worktrees: {
    projects: [], repos: [],
    worktrees: [
      { path: '/work/app', main: true, safe: false, stale: false, sizeBytes: 3 * 1024 ** 3 },
      { path: '/work/app-worktrees/old', main: false, safe: true, stale: true, sizeBytes: 1024 ** 3 },
      { path: '/work/app-worktrees/huge', main: false, safe: false, stale: false, sizeBytes: null, sizeNote: '文件太多，未计算' },
    ],
  },
  // GET /api/host/processes: the first answer has no CPU baseline (like
  // loomd), later ones do. The first workspace runs a shell and an Agent.
  processes(list) {
    const n = this.requests.processes++;
    const cpu = (v) => (n ? v : null);
    const MB = 1024 ** 2;
    const item = (kind, id, name, c, rss, processes = 1) => ({ kind, id, name, cpu: cpu(c), rss: rss * MB, processes });
    const group = (id, name, project, items) => ({
      id, name, project, items,
      cpu: n ? +items.reduce((a, it) => a + it.cpu, 0).toFixed(1) : null,
      rss: items.reduce((a, it) => a + it.rss, 0), processes: items.reduce((a, it) => a + it.processes, 0),
    });
    const ws = list[0];
    const workspaces = ws ? [group(ws.id, ws.name, 'mock', [item('agent', 'r1', 'Claude', 80 + (n % 3), 420, 3), item('terminal', 't1', 'bash', 4.5, 12, 2)])] : [];
    const shared = group('shared', '共用', '', [item('vscode', '', 'VS Code（所有工作区共用）', 6, 900, 7), item('loomd', '', 'loomd', 1.2, 96), item('ptyd', '', 'ptyd', 0.1, 31)]);
    const other = group('other', '其他', '', [item('terminal', 't9', 'old', 0, 8)]);
    const all = [...workspaces, shared, other];
    return {
      host: 'mock-devbox', at: new Date().toISOString(), spanSec: n ? 5 : 0, cpus: 64,
      total: { id: 'total', name: '合计', cpu: n ? +all.reduce((a, g) => a + g.cpu, 0).toFixed(1) : null, rss: all.reduce((a, g) => a + g.rss, 0), processes: all.reduce((a, g) => a + g.processes, 0) },
      workspaces, shared, other, unsupported: ['browser'],
    };
  },
  point(at, i) {
    const w = (a, b, c = 0) => a + b * Math.sin(i / 7 + c);
    return {
      at: new Date(at).toISOString(), spanSec: 60,
      cpu: +w(24, 9).toFixed(1), iowait: +w(3, 2, 1).toFixed(1),
      load: { one: +w(14, 5).toFixed(2), five: +w(13, 3, .5).toFixed(2), fifteen: +w(12.5, 1.5, 1).toFixed(2), cpus: 64 },
      memUsed: Math.round(w(40, 4, 2) * GB), memTotal: 125 * GB, memPercent: +(w(40, 4, 2) / 125 * 100).toFixed(1),
      diskUsed: 612 * GB, diskTotal: 984 * GB, diskPercent: 62.2,
      netIn: Math.round(w(2.4e6, 1.6e6, 3)), netOut: Math.round(w(1.1e6, 0.8e6, 4)),
      diskRead: Math.round(w(3e6, 2e6, 5)), diskWrite: Math.round(w(9e6, 5e6, 6)),
      diskReadOps: +w(40, 20, 5).toFixed(1), diskWriteOps: +w(160, 60, 6).toFixed(1),
      // FT25-03: who used the CPU in that minute.
      top: [{ name: 'mock · go test', cpu: +w(14, 6).toFixed(0) }, { name: 'chrome', cpu: 3 }],
    };
  },
  // FT47-01: the disks Argo writes to; POST /__mock/host {disks} replaces them.
  disks() {
    return this.override.disks || [{ path: '/', totalBytes: 984 * GB, usedBytes: 612 * GB, availableBytes: 372 * GB, usedPercent: 62.2, users: ['状态目录', '临时目录', '1 个仓库'] }];
  },
  history() {
    const end = Math.floor(Date.now() / 60000) * 60000;
    return Array.from({ length: 75 }, (_, k) => this.point(end - (74 - k) * 60000, k));
  },
  current() {
    const c = { ...this.point(Date.now(), 75), spanSec: 5 };
    for (const [k, v] of Object.entries(this.override)) c[k] = v;
    if (Number.isFinite(c.memUsed)) c.memPercent = +(c.memUsed / c.memTotal * 100).toFixed(1);
    return c;
  },
  metrics(since, step = 60) {
    this.requests.metrics++;
    this.requests.since.push(since);
    this.requests.steps = [...(this.requests.steps || []), step];
    // step > 60: 5-minute buckets over the asked window, with `max` (FT25-01).
    const history = step > 60
      ? Array.from({ length: Math.floor((Date.now() - since) / (step * 1000)) }, (_, k) => {
        const p = this.point(Math.floor(since / (step * 1000)) * step * 1000 + (k + 1) * step * 1000, k);
        return { ...p, spanSec: step, max: { cpu: Math.min(100, p.cpu + 30), memUsed: p.memUsed + 8 * GB, netIn: p.netIn * 2, netOut: p.netOut * 2 } };
      })
      : this.history().filter((p) => Date.parse(p.at) > since);
    return {
      host: 'mock-devbox', cpus: 64, intervalSec: 60, refreshSec: 5, stepSec: step, keep: 1440, levels: this.levels,
      disks: this.disks(), diskPath: this.disks()[0].path,
      current: this.current(), history,
    };
  },
  resources() {
    this.requests.resources++;
    const c = this.current();
    return {
      host: 'mock-devbox', at: c.at, levels: this.levels,
      load: c.load, cpu: c.cpu === null ? null : { percent: c.cpu, iowait: c.iowait, spanSec: 30 },
      memory: { totalBytes: c.memTotal, usedBytes: c.memUsed, availableBytes: c.memTotal - c.memUsed, usedPercent: c.memPercent },
      disk: this.disks()[0], disks: this.disks(),
      processes: [
        { name: 'loomd', pid: 4100, rssBytes: 96 * 1024 ** 2, processCount: 1, running: true },
        { name: 'ptyd', pid: 4101, rssBytes: 31 * 1024 ** 2, processCount: 1, running: true },
        { name: 'vscode', pid: 0, rssBytes: 0, processCount: 0, running: false },
      ],
      index: { sharedProcess: true, rssBytes: null, roots: 3, files: 1840, symbols: 52310, estimatedBytes: 6.2 * 1024 ** 2, estimate: '公式估算' },
    };
  },
};

export function installExtra(m) {
  const { fail, sendJSON, readBody, HOME, CONFIG, STATE, agents, terminals, getWs, projectOf,
    projects, workspaces, viewWorkspace, PROFILES, viewTerminal, startAgent, createTerminal, agentView, agentSummary, bumpAgent, resolveIn, resumeAgent } = m;

  // failAll: how many of the next GET /api/restore without ws fail (FT63-04);
  // failDismiss: how many of the next dismissals fail before changing anything.
  const restoreOffer = { terminals: [], ended: [], failAll: 0, failDismiss: 0 };
  const layouts = new Map(); // ws -> device -> {device, savedAt, layout}


  // ---------- small user-owned stores ----------
  const quickFile = path.join(STATE, 'quick-commands.json');
  const schedFile = path.join(STATE, 'scheduled_tasks.json');
  const rolesFile = path.join(CONFIG, 'roles.json');
  const healFile = path.join(CONFIG, 'heal-rules.json');
  const ledgerDir = path.join(STATE, 'ledger');
  const checkpoints = new Map(); // wsId -> [checkpoint]
  const automation = { crossReview: false, failureFeedback: false, reviewHandoff: false, toolMemoryLimit: '', unavailable: {}, notices: [] };
  let debateSettings = { maxRounds: debateDefaults.maxRounds, quietRounds: debateDefaults.quietRounds, argueSuggestions: debateDefaults.argueSuggestions };
  const runs = new Map(); // run id -> run
  let autoSettings = { auto: false, keep: 30, autoErrors: [] };
  let mockPorts = []; // POST /__mock/ports
  let mockUnowned = []; // FT57-03 ports this host cannot attribute
  const ledgerMemory = new Map(); // run -> items
  let mockUsage = null; // POST /__mock/usage: today's counters and coverage sources
  const sessionFavorites = new Set();
  const favoriteSource = (s) => s.source || JSON.stringify([s.engine, s.id, s.nativeHome || "mock-default"]);
  let sessionList = []; // history sessions, set by POST /__mock/sessions
  const sessionLog = []; // resume/fork request bodies
  const resumeClaims = []; // POST /api/agents/{run}/resume, for GET /__mock/resume-claims

  const quickStore = () => {
    const v = readJson(quickFile, null);
    if (!v || v.version !== 1) return { version: 1, global: [], projects: {} };
    return { version: 1, global: Array.isArray(v.global) ? v.global : [], projects: v.projects && typeof v.projects === 'object' ? v.projects : {} };
  };
  const schedItems = () => { const v = readJson(schedFile, null); return v && Array.isArray(v.items) ? v.items : []; };
  const schedRuns = () => { const v = readJson(schedFile, null); return v && Array.isArray(v.runs) ? v.runs : []; };
  const saveSched = (items, runs) => writeJson(schedFile, { version: 2, items, runs });
  const schedTrash = new Map(); // id → deleted item, its index and runs (undo)

  function itemScope(scope, projectId) {
    if (scope === 'global') return { key: 'global', list: null };
    if (scope !== 'project') fail(400, 'scope 只能是 global 或 project');
    if (!projectId) fail(400, '项目作用域需要 projectId');
    const project = projectOf(projectId);
    return { key: project.id, list: project };
  }
  function validateQuick(body, old) {
    const kind = body.kind ?? old?.kind;
    if (!['shell', 'agent'].includes(kind)) fail(400, 'kind 只能是 shell 或 agent');
    const name = String(body.name ?? old?.name ?? '').trim();
    if (!name) fail(400, '名称不能为空');
    if (name.length > 100) fail(400, '名称过长');
    const cwd = body.cwd ?? old?.cwd ?? { kind: 'project' };
    if (!cwd || !['project', 'path', 'current'].includes(cwd.kind)) fail(400, 'cwd 不合法');
    if (cwd.kind === 'path') {
      if (typeof cwd.path !== 'string' || !path.isAbsolute(cwd.path) || !isDir(cwd.path)) fail(400, 'cwd.path 必须是存在的绝对目录');
    }
    let target = body.target ?? old?.target ?? (kind === 'agent' ? 'new' : 'current');
    if (!['current', 'new'].includes(target)) fail(400, 'target 只能是 current 或 new');
    if (kind === 'agent' && target === 'current') fail(400, 'Agent 只能在新终端启动');
    if (kind === 'shell') {
      const command = String(body.command ?? old?.command ?? '');
      if (!command.trim()) fail(400, '需要 command');
      return { name, kind, command, appendEnter: body.appendEnter ?? old?.appendEnter ?? true, cwd, target };
    }
    const cli = String(body.cli ?? old?.cli ?? '');
    if (!cli || !PROFILES.some((p) => p.name === cli)) fail(400, '未知 CLI');
    return { name, kind, cli, prompt: String(body.prompt ?? old?.prompt ?? ''), cwd, target: 'new' };
  }
  function quickLocate(store, id) {
    let i = store.global.findIndex((x) => x.id === id);
    if (i >= 0) return { list: store.global, i, scope: 'global', projectId: '' };
    for (const [projectId, list] of Object.entries(store.projects)) {
      i = Array.isArray(list) ? list.findIndex((x) => x.id === id) : -1;
      if (i >= 0) return { list, i, scope: 'project', projectId };
    }
    return null;
  }

  // ---------- checkpoints ----------
  const repoRoots = (w) => {
    const roots = viewWorkspace(w).roots.filter((r) => ['repo', 'main', 'worktree'].includes(r.kind)).map((r) => r.path);
    const focus = Array.isArray(w.focus) && w.focus.length ? new Set(w.focus) : null;
    return [...new Set(roots.filter((p) => !focus || focus.has(p)))];
  };
  const cpView = (cp) => cp;
  function checkpointFor(wsId, id) {
    const list = checkpoints.get(wsId) || [];
    const cp = list.find((x) => x.id === id);
    if (!cp) fail(404, '检查点不存在');
    return cp;
  }

  // ---------- scheduled tasks ----------
  const schedItem = (body) => ({
    id: 'sched-' + uid(4), name: String(body.name || '').trim(), cron: String(body.cron || '').trim(),
    projectId: body.projectId, workspaceId: body.workspaceId, dir: body.dir, mode: body.mode,
    ...(body.role ? { role: body.role } : {}), ...(body.cli ? { cli: body.cli } : {}),
    autonomy: body.autonomy || 'readonly', ...(body.prompt ? { prompt: body.prompt } : {}), ...(body.command ? { command: body.command } : {}),
    notify: body.notify || 'failure', catchUp: !!body.catchUp, // like loomd (FT55-01/02)
    enabled: false, created: iso(), updated: iso(),
  });

  function parseDays(q) {
    if (q === null || q === '') return 7;
    const n = Number(q);
    if (!Number.isInteger(n) || n < 1 || n > 31) fail(400, 'days 必须是 1–31 的整数');
    return n;
  }

  async function api(req, res, url) {
    const p = url.pathname, m = req.method, q = (k) => url.searchParams.get(k);
    let mm;

    // Settings search builds every section, including review defaults. Reviews
    // themselves run in the real-daemon fixture; this mock has no records.
    if (p === '/api/review-debates/settings' && (m === 'GET' || m === 'PUT')) {
      if (m === 'PUT') {
        const body = await readBody(req);
        let config;
        try { config = debateConfig({ ...body, tokenBudget: body.tokenBudget ?? 0 }); }
        catch (e) { fail(400, e.message); }
        if (!config.tokenBudget) delete config.tokenBudget;
        debateSettings = config;
      }
      return sendJSON(res, 200, debateSettings), true;
    }
    if ((mm = p.match(/^\/api\/workspaces\/([^/]+)\/review-debates$/)) && m === 'GET') {
      getWs(decodeURIComponent(mm[1]));
      return sendJSON(res, 200, { items: [] }), true;
    }

    // ---------- health-adjacent ----------
    if (p === '/api/host/resources' && m === 'GET') return sendJSON(res, 200, mockHost.resources()), true;
    if (p === '/api/host/metrics' && m === 'GET') {
      const since = q('since');
      if (since !== null && !/^\d+$/.test(since)) fail(400, 'since 必须是毫秒时间戳');
      const step = q('step');
      if (step !== null && !/^\d+$/.test(step)) fail(400, 'step 必须是秒数');
      return sendJSON(res, 200, mockHost.metrics(since === null ? 0 : Number(since), step === null ? 60 : Number(step))), true;
    }
    if (p === '/api/host/processes' && m === 'GET') return sendJSON(res, 200, mockHost.processes(workspaces())), true;
    // The worktree listing the monitor's space summary adds up (sizes as the
    // server reports them: measured, or a note instead of a number).
    if (p === '/api/worktrees' && m === 'GET') {
      mockHost.requests.worktrees++;
      return sendJSON(res, 200, mockHost.worktrees), true;
    }
    // Sidebar prechecks also run in unrelated mock scenarios. Git conflict
    // predictions are exercised by the real-daemon worktree scenarios.
    if (p === '/api/worktrees/precheck' && m === 'GET') {
      const project = q('project'), base = q('base') || '';
      if (base.startsWith('-')) fail(400, 'base 不合法');
      if (project && project !== 'all' && !projects().some(item => item.id === project)) fail(404, '项目不存在');
      return sendJSON(res, 200, { supported: true, base, merges: [], sameFiles: [] }), true;
    }
    // Test control: override the current reading (e.g. {cpu: 95}) and count requests.
    if (p === '/__mock/host' && m === 'POST') {
      const { levels, ...over } = await readBody(req);
      if (levels) mockHost.levels = levels;
      Object.assign(mockHost.override, over);
      return sendJSON(res, 200, mockHost.override), true;
    }
    if (p === '/__mock/host' && m === 'GET') return sendJSON(res, 200, { override: mockHost.override, requests: mockHost.requests }), true;
    // The adb channel follows the phone fixture (Settings › 手机 shows it, PM-10).
    if (p === '/api/channels' && m === 'GET' && phoneState.channelsError) return sendJSON(res, 500, { error: phoneState.channelsError }), true;
    if (p === '/api/channels' && m === 'GET') return sendJSON(res, 200, { channels: phoneState.adbOpen ? [{ name: 'adb', kind: 'adb', state: 'ready', conns: 1, bytesIn: 0, bytesOut: 0 }] : [], bridges: [] }), true;
    if (p === '/api/device-tools' && m === 'GET') return sendJSON(res, 200, { tools: [
      { id: 'adb', platform: 'android', version: '37.0.1', path: '/mock/platform-tools/adb', source: 'managed', updateAvailable: false },
      { id: 'usbmux', platform: 'ios', version: 'builtin', path: '', source: 'builtin', updateAvailable: false },
    ] }), true;
    // File drags use real names from the seeded directory. Recursive and
    // content search run against the real daemon in e2e-files.
    if (m === 'GET' && (p === '/api/files/tree' || p === '/api/files/search' && q('mode') === 'name')) {
      const w = getWs(q('ws')), dir = resolveIn(w, q('path')).real;
      const query = p === '/api/files/search' ? q('q').toLowerCase() : '';
      if (!isDir(dir)) fail(400, '不是目录');
      const entries = fs.readdirSync(dir, { withFileTypes: true })
        .filter(entry => !query || entry.isFile() && entry.name.toLowerCase().includes(query));
      const items = entries.slice(0, 2000).flatMap((entry) => {
        const file = path.join(q('path'), entry.name);
        try {
          const real = resolveIn(w, file).real, info = fs.statSync(real);
          return info.isFile() || info.isDirectory() ? [{ name: entry.name, path: file, dir: info.isDirectory(), size: info.size }] : [];
        } catch { return []; }
      }).sort((a, b) => Number(b.dir) - Number(a.dir) || a.name.localeCompare(b.name));
      return sendJSON(res, 200, { items, truncated: entries.length > 2000 }), true;
    }
    if (p === '/api/files/search' && m === 'GET') return sendJSON(res, 200, { items: [], truncated: false }), true;
    // New-task checkout choices read the repository's setup even when it has
    // no presets. The real server returns an empty config, not a route 404.
    if (p === '/api/worktree-setup' && m === 'GET') {
      const repo = q('repo');
      if (!repo || !path.isAbsolute(repo)) fail(400, 'repo 必须是绝对路径');
      let real;
      try { real = fs.realpathSync(repo); } catch { fail(404, '仓库不存在'); }
      if (!within(real, fs.realpathSync(HOME))) fail(403, '仓库不在测试工作区内');
      const supported = fs.existsSync(path.join(real, '.git'));
      return sendJSON(res, 200, supported ? { repo: real, supported: true, config: {} }
        : { repo: real, supported: false, reason: 'not_git_repository', message: '这个目录不是 Git 仓库，无需工作树初始化设置。' }), true;
    }
    const source = p === '/api/files/text';
    if ((source || p === '/api/files/content') && (m === 'GET' || m === 'PUT')) {
      if (!source && !/\.(md|markdown)$/i.test(q('path'))) fail(400, '只支持工作区内的 Markdown 文件');
      const { real } = resolveIn(getWs(q('ws')), q('path'));
      let st;
      try { st = fs.statSync(real); } catch { fail(404, '文件不存在'); }
      if (!st.isFile() || st.size > 1 << 20) fail(400, '只支持不超过 1 MiB 的 UTF-8 文本');
      const bytes = fs.readFileSync(real);
      if (!isUtf8(bytes) || bytes.includes(0)) fail(400, '只支持不超过 1 MiB 的 UTF-8 文本');
      const snapshot = value => ({ text: value.toString('utf8'), revision: createHash('sha256').update(value).digest('hex') });
      const current = snapshot(bytes);
      res.setHeader('Cache-Control', 'no-store');
      if (m === 'GET') return sendJSON(res, 200, current), true;
      const body = await readBody(req);
      if (typeof body.text !== 'string' || body.text.includes('\0') || Buffer.byteLength(body.text) > 1 << 20) fail(400, '需要文本正文');
      const expected = req.headers['if-match'];
      if (!expected || expected === '*') fail(428, '需要 If-Match 指定已查看的版本');
      if (expected !== current.revision) return sendJSON(res, 409, { error: '文件已变更', code: 'file_changed', current }), true;
      fs.writeFileSync(real, body.text);
      return sendJSON(res, 200, snapshot(Buffer.from(body.text))), true;
    }
    // File previews/thumbnails and artifact frames use plain <img>/<iframe> or
    // HEAD (web/js/images-model.js), not fetch(). Serve the bytes with the
    // same workspace-root boundary as /api/stat.
    if ((p === '/api/image' || p === '/api/artifact') && (m === 'GET' || m === 'HEAD')) {
      const w = getWs(q('ws'));
      const { real } = resolveIn(w, q('path'));
      let st;
      try { st = fs.statSync(real); } catch { fail(404, '文件不存在'); }
      if (!st.isFile()) fail(400, '不是普通文件');
      const ext = path.extname(real).toLowerCase();
      const image = { '.png': 'image/png', '.jpg': 'image/jpeg', '.jpeg': 'image/jpeg', '.gif': 'image/gif', '.webp': 'image/webp', '.svg': 'image/svg+xml', '.bmp': 'image/bmp', '.ico': 'image/x-icon' }[ext];
      const type = image || { '.html': 'text/html; charset=utf-8', '.htm': 'text/html; charset=utf-8', '.pdf': 'application/pdf', '.md': 'text/markdown; charset=utf-8', '.txt': 'text/plain; charset=utf-8', '.json': 'application/json' }[ext] || 'application/octet-stream';
      res.writeHead(200, { 'Content-Type': type, 'Content-Length': st.size, 'Cache-Control': 'no-cache' });
      if (m === 'HEAD') { res.end(); return true; }
      fs.createReadStream(real).pipe(res);
      return true;
    }
    // /api/download serves the bytes with one optional byte range, as the
    // real handler's http.ServeContent does; the code peek and data previews
    // read a head or a tail through it (web/js/file-read.js).
    if (p === '/api/download' && (m === 'GET' || m === 'HEAD')) {
      const w = getWs(q('ws'));
      const { real } = resolveIn(w, q('path'));
      let st;
      try { st = fs.statSync(real); } catch { fail(404, '文件不存在'); }
      if (!st.isFile()) fail(400, '不是普通文件');
      const head = { 'Content-Type': 'application/octet-stream', 'Accept-Ranges': 'bytes', 'Cache-Control': 'private, no-store' };
      const r = /^bytes=(\d*)-(\d*)$/.exec(req.headers.range || '');
      let start = 0, end = st.size - 1;
      if (r) {
        if (r[1] === '') start = Math.max(0, st.size - Number(r[2]));
        else { start = Number(r[1]); if (r[2] !== '') end = Math.min(end, Number(r[2])); }
        if (start > end) { res.writeHead(416, { 'Content-Range': `bytes */${st.size}` }); res.end(); return true; }
        head['Content-Range'] = `bytes ${start}-${end}/${st.size}`;
      }
      res.writeHead(r ? 206 : 200, { ...head, 'Content-Length': end - start + 1 });
      if (m === 'HEAD' || end < start) { res.end(); return true; }
      fs.createReadStream(real, { start, end }).pipe(res);
      return true;
    }
    if (p === '/api/automation/settings') {
      if (m === 'GET') return sendJSON(res, 200, automation), true;
      if (m === 'PUT') { Object.assign(automation, await readBody(req)); return sendJSON(res, 200, automation), true; }
    }

    // ---------- ports ----------
    if ((mm = p.match(/^\/api\/workspaces\/([\w-]+)\/ports$/)) && m === 'GET') {
      getWs(mm[1]);
      return sendJSON(res, 200, { ports: mockPorts, ...(mockUnowned.length ? { unowned: mockUnowned, unownedTotal: mockUnowned.length } : {}) }), true;
    }
    // Test hook: the listening ports every workspace reports from now on.
    if (p === '/__mock/ports' && m === 'POST') {
      const body = await readBody(req);
      mockPorts = Array.isArray(body?.ports) ? body.ports : [];
      if (body?.unowned !== undefined && !Array.isArray(body.unowned)) fail(400, 'unowned 必须是数组');
      mockUnowned = body?.unowned || [];
      return sendJSON(res, 200, { ports: mockPorts }), true;
    }

    // ---------- per-device layouts (FT28-03), in memory ----------
    if ((mm = p.match(/^\/api\/workspaces\/([\w-]+)\/layouts$/)) && m === 'GET') {
      getWs(mm[1]);
      const devices = [...(layouts.get(mm[1]) || new Map()).values()].sort((a, b) => b.savedAt - a.savedAt);
      return sendJSON(res, 200, { devices }), true;
    }
    if ((mm = p.match(/^\/api\/workspaces\/([\w-]+)\/layouts\/([^/]+)$/)) && m === 'PUT') {
      getWs(mm[1]);
      const device = decodeURIComponent(mm[2]);
      const { savedAt, layout } = await readBody(req);
      if (!/^[A-Za-z0-9-]{1,64}$/.test(device) || !(savedAt > 0) || !layout || typeof layout !== 'object' || Array.isArray(layout)) fail(400, '请求无效：设备 id、savedAt 或 layout 不合法');
      if (!layouts.has(mm[1])) layouts.set(mm[1], new Map());
      const old = layouts.get(mm[1]).get(device);
      if (old && old.savedAt >= savedAt) return sendJSON(res, 200, { stored: false, savedAt: old.savedAt }), true;
      layouts.get(mm[1]).set(device, { device, savedAt, layout });
      return sendJSON(res, 200, { stored: true, savedAt }), true;
    }

    // ---------- quick commands ----------
    if (p === '/api/quick-commands') {
      const store = quickStore();
      if (m === 'GET') {
        const projectId = q('projectId');
        if (!projectId) return sendJSON(res, 200, { global: store.global, project: [] }), true;
        projectOf(projectId);
        return sendJSON(res, 200, { global: store.global, project: store.projects[projectId] || [] }), true;
      }
      if (m === 'POST') {
        const b = await readBody(req);
        const scope = itemScope(b.scope, b.projectId);
        const item = { id: uid(6), ...validateQuick(b) };
        if (scope.key === 'global') store.global.push(item);
        else store.projects[scope.key] = [...(store.projects[scope.key] || []), item];
        writeJson(quickFile, store);
        return sendJSON(res, 200, item), true;
      }
    }
    if (p === '/api/quick-commands/restore' && m === 'POST') {
      // Like loomd: the same id back at index of its scope; 409 when present.
      const b = await readBody(req);
      const store = quickStore();
      if (typeof b.id !== 'string' || !/^[\w-]+$/.test(b.id)) fail(400, 'id 无效');
      if (quickLocate(store, b.id)) fail(409, '这条常用命令已经在列表里了');
      const scope = itemScope(b.scope, b.projectId);
      const item = { id: b.id, ...validateQuick(b) };
      const list = scope.key === 'global' ? store.global : (store.projects[scope.key] ||= []);
      list.splice(Math.max(0, Math.min(Number(b.index) || 0, list.length)), 0, item);
      writeJson(quickFile, store);
      return sendJSON(res, 200, item), true;
    }
    if (p === '/api/quick-commands/order' && m === 'PUT') {
      const b = await readBody(req);
      const store = quickStore();
      const scope = itemScope(b.scope, b.projectId);
      const list = scope.key === 'global' ? store.global : (store.projects[scope.key] || []);
      if (!Array.isArray(b.ids) || b.ids.length !== list.length || new Set(b.ids).size !== b.ids.length || b.ids.some((id) => !list.some((x) => x.id === id))) fail(400, 'ids 必须恰好列出该作用域的全部命令');
      const next = b.ids.map((id) => list.find((x) => x.id === id));
      if (scope.key === 'global') store.global = next; else store.projects[scope.key] = next;
      writeJson(quickFile, store);
      return sendJSON(res, 200, { ok: true }), true;
    }
    if ((mm = p.match(/^\/api\/quick-commands\/([\w-]+)$/)) && (m === 'PUT' || m === 'DELETE')) {
      const store = quickStore();
      const found = quickLocate(store, mm[1]);
      if (!found) fail(404, '常用命令不存在');
      if (m === 'DELETE') {
        found.list.splice(found.i, 1);
        writeJson(quickFile, store);
        return sendJSON(res, 200, { ok: true }), true;
      }
      const b = await readBody(req);
      const old = found.list[found.i];
      const merged = { ...old, ...validateQuick(b, old) };
      const moveScope = b.scope !== undefined || b.projectId !== undefined;
      if (moveScope) {
        const scope = itemScope(b.scope ?? found.scope, b.projectId ?? found.projectId);
        found.list.splice(found.i, 1);
        if (scope.key === 'global') store.global.push(merged);
        else store.projects[scope.key] = [...(store.projects[scope.key] || []), merged];
      } else found.list[found.i] = merged;
      writeJson(quickFile, store);
      return sendJSON(res, 200, merged), true;
    }

    // ---------- checkpoints ----------
    if (p === '/api/checkpoints' && m === 'GET') {
      const w = getWs(q('ws'));
      return sendJSON(res, 200, (checkpoints.get(w.id) || []).map(cpView)), true;
    }
    if (p === '/api/checkpoints' && m === 'POST') {
      const w = getWs(q('ws'));
      const b = await readBody(req);
      const repos = repoRoots(w).map((root) => ({ root, path: root, name: path.basename(root), head: '', tree: '', commit: '', files: 0, skippedFiles: [] }));
      const cp = { id: uid(6), created: iso(), trigger: b.trigger || 'manual', ...(b.note ? { note: String(b.note) } : {}), repos, files: 0, skipped: [], totalFiles: 0 };
      checkpoints.set(w.id, [cp, ...(checkpoints.get(w.id) || [])].slice(0, autoSettings.keep));
      return sendJSON(res, 200, { checkpoint: cp, unchanged: false }), true;
    }
    if (p === '/api/checkpoints/usage' && m === 'GET') {
      const w = getWs(q('ws'));
      const list = checkpoints.get(w.id) || [];
      const refs = list.reduce((n, cp) => n + cp.repos.length, 0);
      return sendJSON(res, 200, { bytes: refs * 4096, refs, repos: [] }), true;
    }
    if (p === '/api/checkpoints/prune' && m === 'POST') {
      const w = getWs(q('ws'));
      const b = await readBody(req);
      if (!Number.isInteger(b.keep) || b.keep < 0 || b.keep > 200) fail(400, '保留数量只能是 0–200');
      // Pre-restore checkpoints are never selected (they undo a restore).
      const counts = {};
      const list = checkpoints.get(w.id) || [];
      const drop = list.filter((cp) => { if (cp.trigger === 'restore' || cp.pinned) return false; const k = cp.trigger === 'manual' ? 'm' : 'a'; counts[k] = (counts[k] || 0) + 1; return counts[k] > b.keep; });
      if (b.preview) {
        return sendJSON(res, 200, { keep: b.keep, remove: drop.map(({ id, created, trigger, note }) => ({ id, created, trigger, note })), restoreKept: list.filter((cp) => cp.trigger === 'restore' && !cp.pinned).length, pinnedKept: list.filter((cp) => cp.pinned).length, otherRefs: 0, bytes: drop.length * 4096 }), true;
      }
      if (b.keep === 0 && b.all !== true) fail(400, '保留 0 个需要再次确认');
      if (!Array.isArray(b.ids)) fail(400, '清理需要附上确认过的检查点清单');
      const gone = new Set(drop.filter((cp) => b.ids.includes(cp.id)).map((cp) => cp.id));
      const left = list.filter((cp) => !gone.has(cp.id));
      checkpoints.set(w.id, left);
      return sendJSON(res, 200, left), true;
    }
    if (p === '/api/checkpoints/settings') {
      if (m === 'GET') { if (q('ws')) getWs(q('ws')); return sendJSON(res, 200, { ...autoSettings, defaults: { auto: false, keep: 30 } }), true; }
      if (m === 'PUT') {
        const b = await readBody(req);
        if (b.keep !== undefined && (!Number.isInteger(b.keep) || b.keep < 1 || b.keep > 200)) fail(400, 'keep 必须是 1–200 的整数');
        if (b.auto !== undefined && typeof b.auto !== 'boolean') fail(400, 'auto 必须是布尔值');
        if (b.hintAnswered !== undefined && typeof b.hintAnswered !== 'boolean') fail(400, 'hintAnswered 必须是布尔值');
        autoSettings = { ...autoSettings, ...(b.auto !== undefined ? { auto: b.auto } : {}), ...(b.keep !== undefined ? { keep: b.keep } : {}),
          hintAnswered: !!(autoSettings.hintAnswered || b.hintAnswered || b.auto) };
        return sendJSON(res, 200, { ...autoSettings, defaults: { auto: false, keep: 30 } }), true;
      }
    }
    if ((mm = p.match(/^\/api\/checkpoints\/([\w-]+)\/pin$/)) && m === 'PUT') {
      const w = getWs(q('ws'));
      const cp = checkpointFor(w.id, mm[1]);
      const b = await readBody(req);
      if (typeof b.pinned !== 'boolean') fail(400, '请提供 pinned');
      cp.pinned = b.pinned;
      return sendJSON(res, 200, cpView(cp)), true;
    }
    if ((mm = p.match(/^\/api\/checkpoints\/([\w-]+)\/diff$/)) && m === 'POST') {
      const w = getWs(q('ws'));
      checkpointFor(w.id, mm[1]);
      const b = await readBody(req);
      if (!b.path) fail(400, '请提供 path');
      return sendJSON(res, 200, { rel: path.basename(b.path), before: true, after: true, diff: '@@ -1 +1 @@\n-old\n+new\n' }), true;
    }
    if ((mm = p.match(/^\/api\/checkpoints\/([\w-]+)\/(plan|compare|restore)$/)) && m === 'POST') {
      const w = getWs(q('ws'));
      const cp = checkpointFor(w.id, mm[1]);
      const b = await readBody(req);
      if (b.path !== undefined) fail(400, 'path 已改为 paths（文件或目录的数组）');
      if (Array.isArray(b.paths) && !b.paths.length) fail(400, '没有选择任何文件');
      if (mm[2] === 'plan') return sendJSON(res, 200, { checkpoint: cp, files: 0, warnings: [], skipped: 0, staged: 0, headMoved: false, repos: [] }), true;
      if (mm[2] === 'compare') return sendJSON(res, 200, { repo: b.repo || '', path: b.repo || '', name: path.basename(b.repo || ''), baseCommit: '', headCommit: '', spec: { kind: 'refs', base: '', head: '', mode: 'direct' }, title: '检查点对比' }), true;
      if (b.confirm !== true) fail(400, '恢复需要先确认（confirm:true）');
      if (!Array.isArray(b.files)) fail(400, '恢复需要附上确认过的文件清单');
      const pre = { id: uid(6), created: iso(), trigger: 'restore', restoreOf: cp.id, repos: cp.repos, files: 0, skipped: [], totalFiles: 0 };
      checkpoints.set(w.id, [pre, ...(checkpoints.get(w.id) || [])].slice(0, autoSettings.keep));
      return sendJSON(res, 200, { checkpoint: cp, preCheckpoint: pre, preUnchanged: false, empty: true, rewritten: [], deleted: [], unstaged: [], skipped: [], failed: [], warnings: [] }), true;
    }

    // ---------- scheduled tasks ----------
    if (p === '/api/scheduled/tasks' && m === 'GET') {
      const items = schedItems();
      return sendJSON(res, 200, { timezone: Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC', now: iso(), items }), true;
    }
    if (p === '/api/scheduled/tasks' && m === 'POST') {
      const b = await readBody(req);
      if (b.enabled === true) fail(400, '新建定时任务一律停用');
      if (!cronOk(b.cron)) fail(400, 'cron 表达式不合法');
      if (!b.name || !b.name.trim()) fail(400, '需要名称');
      if (!b.projectId || !b.workspaceId || !b.dir) fail(400, '需要 projectId、workspaceId 和 dir');
      const ws = getWs(b.workspaceId);
      if (ws.projectId !== b.projectId) fail(400, '工作区不属于该项目');
      if (!isDir(b.dir)) fail(400, '目录不可用');
      if (!['agent', 'shell'].includes(b.mode)) fail(400, 'mode 只能是 agent 或 shell');
      if (b.mode === 'agent' && !b.role && !b.cli) fail(400, 'Agent 需要 role 或 cli');
      if (b.mode === 'agent' && !b.prompt) fail(400, 'Agent 需要提示词');
      if (b.mode === 'shell' && !b.command) fail(400, 'Shell 需要命令');
      const item = schedItem(b);
      saveSched([...schedItems(), item], schedRuns());
      return sendJSON(res, 200, item), true;
    }
    if ((mm = p.match(/^\/api\/scheduled\/tasks\/([\w-]+)\/restore$/)) && m === 'POST') {
      const d = schedTrash.get(mm[1]);
      schedTrash.delete(mm[1]);
      if (!d || d.until < Date.now()) fail(404, '定时任务不存在：已超过撤销时间，或已经撤销过');
      const items = schedItems();
      items.splice(Math.min(d.index, items.length), 0, d.item);
      saveSched(items, [...schedRuns(), ...d.runs]);
      return sendJSON(res, 200, d.item), true;
    }
    if ((mm = p.match(/^\/api\/scheduled\/tasks\/([\w-]+)$/))) {
      const items = schedItems(), i = items.findIndex((x) => x.id === mm[1]);
      if (i < 0) fail(404, '定时任务不存在');
      if (m === 'DELETE') {
        // Like loomd (schedule.UndoWindow): the item can be restored for a minute.
        const runs = schedRuns();
        schedTrash.set(mm[1], { item: items[i], index: i, runs: runs.filter((r) => r.itemId === mm[1]), until: Date.now() + 60000 });
        saveSched(items.filter((x) => x.id !== mm[1]), runs.filter((r) => r.itemId !== mm[1]));
        return sendJSON(res, 200, { ok: true }), true;
      }
      if (m === 'PUT') {
        const b = await readBody(req);
        if (b.cron !== undefined && !cronOk(b.cron)) fail(400, 'cron 表达式不合法');
        const next = { ...items[i], ...b, id: items[i].id, updated: iso() };
        items[i] = next;
        saveSched(items, schedRuns());
        return sendJSON(res, 200, next), true;
      }
    }
    if ((mm = p.match(/^\/api\/scheduled\/tasks\/([\w-]+)\/run$/)) && m === 'POST') {
      const items = schedItems(), item = items.find((x) => x.id === mm[1]);
      if (!item) fail(404, '定时任务不存在');
      if (schedRuns().some((r) => r.itemId === item.id && r.status === 'running')) fail(409, '上一轮仍在运行');
      const run = { id: 'run-' + uid(4), itemId: item.id, plan: iso(), trigger: 'manual', status: 'done', summary: '', started: iso(), finished: iso() };
      saveSched(items, [run, ...schedRuns()].slice(0, 1000));
      return sendJSON(res, 200, run), true;
    }
    if ((mm = p.match(/^\/api\/scheduled\/tasks\/([\w-]+)\/runs$/)) && m === 'GET') {
      if (!schedItems().some((x) => x.id === mm[1])) fail(404, '定时任务不存在');
      const limit = Math.min(200, Math.max(1, Number(q('limit')) || 50));
      return sendJSON(res, 200, { runs: schedRuns().filter((r) => r.itemId === mm[1]).slice(0, limit) }), true;
    }
    if ((mm = p.match(/^\/api\/scheduled\/runs\/([\w-]+)$/)) && m === 'GET') {
      const run = schedRuns().find((x) => x.id === mm[1]);
      if (!run) fail(404, '运行记录不存在');
      return sendJSON(res, 200, run), true;
    }
    if (p === '/api/scheduled/preview' && m === 'POST') {
      const b = await readBody(req);
      if (!cronOk(b.cron)) fail(400, 'cron 表达式不合法');
      const start = b.after ? new Date(b.after).getTime() : Date.now();
      const next = Array.from({ length: 5 }, (_, i) => new Date(start + (i + 1) * 60000).toISOString());
      return sendJSON(res, 200, { next, timezone: Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC' }), true;
    }

    // ---------- terminal search ----------
    if (p === '/api/terminals/search' && m === 'GET') {
      const wsId = q('ws');
      if (wsId) getWs(wsId);
      const re = q('regex') === '1';
      const cs = q('caseSensitive') === '1';
      const needle = String(q('q') || '');
      const limit = Math.min(500, Math.max(1, Number(q('limit')) || 100));
      if (!needle) return sendJSON(res, 200, { results: [], truncated: false }), true;
      let rx = null;
      if (re) { try { rx = new RegExp(needle, cs ? '' : 'i'); } catch { fail(400, '正则表达式不合法'); } }
      const results = [];
      for (const t of terminals.values()) {
        if (wsId && t.ws !== wsId) continue;
        const text = t.buffer.toString('utf8');
        const lines = text.split(/\r?\n/);
        for (let i = 0; i < lines.length && results.length < limit; i++) {
          const hit = rx ? rx.test(lines[i]) : (cs ? lines[i].includes(needle) : lines[i].toLowerCase().includes(needle.toLowerCase()));
          if (hit) results.push({ terminal: t.id, ws: t.ws, context: t.context, title: t.title, line: i + 1, text: lines[i].slice(0, 400) });
        }
      }
      return sendJSON(res, 200, { results, truncated: results.length >= limit }), true;
    }

    // ---------- agent profiles, rename, resume, background attach ----------
    if (p === '/api/agents/profiles' && m === 'POST') {
      const b = await readBody(req);
      if (!['hide', 'show', 'add'].includes(b.action)) fail(400, 'action 只能是 hide、show 或 add');
      const list = PROFILES.map(({ name, engine, command, available }) => ({ name, engine, command, path: `/home/dev/.local/bin/${command}`, version: engine === 'claude' ? '2.1.0 (Claude Code)' : engine === 'codex' ? 'codex-cli 0.151.0' : '1.0.0', available, source: available ? 'detected' : 'config', hidden: false }));
      if (b.action === 'add') {
        if (!b.command || !b.name) fail(400, '添加需要 command 和 name');
        const engine = ['claude', 'codex', 'other'].includes(b.engine) ? b.engine : 'other';
        // Like loomd's config profile: kept, so the next GET lists it too.
        if (!PROFILES.some((x) => x.name === b.name)) PROFILES.push({ name: b.name, engine, command: b.command, available: true, label: b.name });
        list.push({ name: b.name, engine, command: b.command, path: b.command, version: '', available: true, source: 'config', hidden: false });
      }
      return sendJSON(res, 200, list), true;
    }
    if (p === '/api/agents/background/attach' && m === 'POST') {
      const b = await readBody(req);
      const w = getWs(b.ws);
      const profile = PROFILES.some((x) => x.name === b.profile) ? b.profile : 'claude';
      const t = startAgent(w, w.path, profile, b.context || '');
      return sendJSON(res, 200, viewTerminal(t)), true;
    }
    if ((mm = p.match(/^\/api\/agents\/([\w-]+)$/)) && m === 'PUT') {
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      const b = await readBody(req);
      if (typeof b.title !== 'string') fail(400, '需要 title');
      // FT130-03, as loomd: only a CLI with /rename takes native, checked first.
      const native = b.native === true && !!b.title.trim();
      if (native && !['claude', 'codex'].includes(a.engine)) fail(400, '这个 CLI 没有改会话名的命令，只改了 Argo 里的名字');
      a.title = b.title.trim().slice(0, 120);
      bumpAgent(a.run);
      return sendJSON(res, 200, { ...agentSummary(a), ...(native ? { native: '已发给 CLI' } : {}) }), true;
    }
    if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/resume$/)) && m === 'POST') {
      if (!agents.has(mm[1])) fail(404, 'Agent 不存在');
      const b = await readBody(req);
      resumeClaims.push({ run: mm[1], auto: !!b.auto, error: b.error || '', at: Date.now() });
      // loomd's quota rule: an exhausted quota is not continued automatically
      // before its known reset.
      const o = agents.get(mm[1]).override;
      const reset = o?.quota ? Date.parse(o.quotaResetsAt || '') : NaN;
      if (b.auto && o?.quota && !(reset <= Date.now())) {
        return sendJSON(res, 200, { sent: false, reason: 'quota', ...(reset > Date.now() ? { retryAfterMs: reset - Date.now() } : {}), message: '额度用尽' }), true;
      }
      return sendJSON(res, 200, resumeAgent(agents.get(mm[1]), String(b.error || ''))), true;
    }
    if (p === '/__mock/resume-claims' && m === 'GET') return sendJSON(res, 200, resumeClaims), true;
    if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/docs$/)) && m === 'GET') {
      if (!agents.has(mm[1])) fail(404, 'Agent 不存在');
      return sendJSON(res, 200, { docs: [] }), true;
    }
    if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/append$/)) && m === 'POST') {
      if (!agents.has(mm[1])) fail(404, 'Agent 不存在');
      const b = await readBody(req);
      if (!b || typeof b.path !== 'string' || !/\.md$/i.test(b.path)) fail(400, '只允许追加 .md 文件');
      return sendJSON(res, 200, { ok: true }), true;
    }
    if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/members\/([\w-]+)\/message$/)) && m === 'GET') {
      const a = agents.get(mm[1]);
      const mem = a?.members.find((x) => x.id === mm[2]);
      if (!mem) fail(404, '成员不存在');
      return sendJSON(res, 200, { text: '', done: true }), true;
    }

    // ---------- requirement ledger ----------
    if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/ledger$/)) && m === 'GET') {
      if (!agents.has(mm[1])) fail(404, 'Agent 不存在');
      const items = ledgerMemory.get(mm[1]) || [];
      return sendJSON(res, 200, { run: mm[1], open: items.filter((x) => x.status === 'open' || x.status === 'doing').length, items }), true;
    }
    if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/ledger\/([\w.-]+)$/)) && m === 'PATCH') {
      if (!agents.has(mm[1])) fail(404, 'Agent 不存在');
      const b = await readBody(req);
      if (!['open', 'doing', 'done', 'declined', 'superseded', 'dismissed'].includes(b.status)) fail(400, 'status 不合法');
      if (b.status === 'done' && !b.evidence && !b.task) fail(400, 'done 需要 evidence 或 task');
      if (['declined', 'superseded', 'dismissed'].includes(b.status) && !b.reason) fail(400, '需要 reason');
      if (b.status === 'superseded' && !b.supersededBy) fail(400, 'superseded 需要 supersededBy');
      const items = ledgerMemory.get(mm[1]) || [];
      let item = items.find((x) => x.id === mm[2]);
      if (!item) { item = { id: mm[2], status: 'open', summary: '', text: '' }; items.push(item); }
      Object.assign(item, { status: b.status, ...(b.evidence !== undefined ? { evidence: b.evidence } : {}), ...(b.task !== undefined ? { task: b.task } : {}), ...(b.reason !== undefined ? { reason: b.reason } : {}), ...(b.supersededBy !== undefined ? { supersededBy: b.supersededBy } : {}) });
      ledgerMemory.set(mm[1], items);
      return sendJSON(res, 200, { run: mm[1], open: items.filter((x) => x.status === 'open' || x.status === 'doing').length, items }), true;
    }

    // ---------- heal / roles / ping ----------
    if (p === '/api/heal/rules') {
      if (m === 'GET') return sendJSON(res, 200, readJson(healFile, { rules: [], defaults: [], views: [], builtin: true })), true;
      if (m === 'PUT') {
        const b = await readBody(req);
        const next = { rules: Array.isArray(b.rules) ? b.rules : [], defaults: [], views: [], builtin: true };
        writeJson(healFile, next);
        return sendJSON(res, 200, next), true;
      }
    }
    if (p === '/api/heal/run' && m === 'POST') {
      const b = await readBody(req);
      if (!b || (!b.rule && !b.run)) fail(400, '需要 rule 或 run');
      // The shape loomd's POST /api/heal/run answers (heal.Result), not the
      // {result} wrapper of /api/heal/latest.
      const rule = readJson(healFile, { rules: [] }).rules.find((r) => r.id === b.rule);
      if (!rule) fail(400, '没有这条规则');
      const started = iso();
      return sendJSON(res, 200, { rule: b.rule, run: b.run, command: rule.command, exitCode: 0, output: '', started, finished: iso() }), true;
    }
    if (p === '/api/heal/latest' && m === 'GET') return sendJSON(res, 200, {}), true;
    if (p === '/api/model-tiers' && m === 'GET') {
      return sendJSON(res, 200, { tiers: [], custom: false }), true;
    }
    if (p === '/api/roles') {
      const saved = readJson(rolesFile, null);
      if (m === 'GET') return sendJSON(res, 200, saved && Array.isArray(saved.roles) ? { roles: saved.roles, custom: true } : { roles: [], custom: false }), true;
      if (m === 'PUT') {
        const b = await readBody(req);
        if (!Array.isArray(b.roles)) fail(400, '需要 roles 数组');
        writeJson(rolesFile, { roles: b.roles });
        return sendJSON(res, 200, { roles: b.roles, custom: true }), true;
      }
      if (m === 'DELETE') {
        fs.rmSync(rolesFile, { force: true });
        return sendJSON(res, 200, { roles: [], custom: false }), true;
      }
    }
    if (p === '/api/agents/ping' && m === 'POST') {
      const b = await readBody(req);
      if (!b || typeof b.cli !== 'string' || !b.cli) fail(400, '需要 cli');
      return sendJSON(res, 200, { ok: true, kind: 'ok', ms: 1, reply: 'pong' }), true;
    }

    // ---------- background task list (UT-01) ----------
    if (p === '/api/tasks/capacity' && m === 'GET') {
      return sendJSON(res, 200, { total: 0, active: 0, rows: [], other: 0, fillText: '', maxLoad: 0 }), true;
    }
    if (p === '/api/agents/launch-hints' && m === 'GET') {
      const w = getWs(q('ws'));
      const checkouts = {}, clis = {};
      const ended = (a) => a.status === 'complete' || a.status === 'stopped' || !terminals.get(a.terminal)?.alive;
      for (const a of agents.values()) {
        if (ended(a)) continue;
        const h = (clis[a.profile] ||= { working: 0, upstream: 0 });
        if (a.status === 'active') h.working++;
        // deepest root containing the cwd (the mock has no symlinks or nested checkouts)
        const root = projectOf(w.projectId).roots.map((r) => r.path).filter((r) => a.cwd === r || String(a.cwd || '').startsWith(r + '/')).sort((x, y) => y.length - x.length)[0];
        if (root) (checkouts[root] ||= []).push({ run: a.run, ws: a.ws, terminal: a.terminal, title: a.title || a.autoTitle || a.label || '' });
      }
      return sendJSON(res, 200, { checkouts, clis }), true;
    }
    if (p === '/api/tasks' && m === 'GET') {
      getWs(q('ws'));
      return sendJSON(res, 200, { tasks: [], unreadable: [] }), true;
    }

    // ---------- task transcript ----------
    if ((mm = p.match(/^\/api\/tasks\/([^/]+)\/transcript$/)) && m === 'GET') {
      return sendJSON(res, 200, { text: '', next: Number(q('since')) || 0, generation: Number(q('generation')) || 0, status: 'complete', ended: true }), true;
    }

    // the review board (UT-07): the mock has no task records
    if (p === '/api/tasks/board' && m === 'GET') {
      if (!q('run')) fail(400, '缺少 run');
      return sendJSON(res, 200, { rows: [], unreadable: [] }), true;
    }

    // ---------- restore (internal/restore: restore.go, ended.go) ----------
    // POST /__mock/restore {terminals:[Entry], ended:[EndedRun]} sets the
    // offers (each entry carries its ws); the real routes then read, reopen
    // and dismiss them with loomd's checks: unknown ids/runs are a 404 for the
    // whole reopen, a dismissal without ids/runs is a 400 (BG231-01) and
    // dismisses only those still offered, naming the rest gone (BG263-02), a
    // dismissed Agent run leaves both offers (D69).
    if (p === '/__mock/restore' && m === 'POST') {
      const b = await readBody(req);
      restoreOffer.terminals = Array.isArray(b.terminals) ? b.terminals : [];
      restoreOffer.ended = Array.isArray(b.ended) ? b.ended : [];
      restoreOffer.failAll = Number.isInteger(b.failAll) ? b.failAll : 0;
      restoreOffer.failDismiss = Number.isInteger(b.failDismiss) ? b.failDismiss : 0;
      restoreOffer.lastEnded = null;
      return sendJSON(res, 200, { ok: true }), true;
    }
    if (p === '/__mock/restore' && m === 'GET') return sendJSON(res, 200, restoreOffer), true;
    if (p === '/api/restore') {
      if (m === 'GET') {
        if (q('ws')) getWs(q('ws'));
        else if (restoreOffer.failAll > 0) { restoreOffer.failAll--; fail(500, '读取待恢复列表失败：mock'); }
        const list = restoreOffer.terminals.filter((e) => !q('ws') || e.ws === q('ws'));
        const agents = list.filter((e) => e.kind === 'agent').length;
        return sendJSON(res, 200, { count: list.length, agents, shells: list.length - agents, terminals: list }), true;
      }
      if (m === 'POST') {
        const b = await readBody(req);
        const w = getWs(b.ws);
        const want = Array.isArray(b.ids) ? b.ids : [];
        const mine = restoreOffer.terminals.filter((e) => e.ws === b.ws);
        if (b.dismiss && !want.length) fail(400, '请求无效：忽略需要列出终端 ids');
        if (b.dismiss && restoreOffer.failDismiss > 0) { restoreOffer.failDismiss--; fail(500, '记录忽略失败：mock'); }
        const gone = want.filter((id) => !mine.some((e) => e.id === id)).sort();
        if (!b.dismiss && gone.length) fail(404, '待恢复列表里没有这些终端');
        const chosen = want.length ? mine.filter((e) => want.includes(e.id)) : mine;
        restoreOffer.terminals = restoreOffer.terminals.filter((e) => !chosen.includes(e));
        if (b.dismiss) {
          const runs = chosen.filter((e) => e.run).map((e) => e.run);
          restoreOffer.ended = restoreOffer.ended.filter((x) => !runs.includes(x.run));
          return sendJSON(res, 200, { dismissed: chosen.length, gone }), true;
        }
        const restored = chosen.map((e) => {
          const t = e.kind === 'agent' ? startAgent(w, e.cwd || w.path, e.profile || 'claude', e.context || '') : createTerminal(w, { cwd: e.cwd || w.path, title: e.title, context: e.context || '' });
          return { from: e.id, id: t.id, kind: e.kind, resumed: !!e.session };
        });
        return sendJSON(res, 200, { restored, skipped: [], failed: [] }), true;
      }
    }

    if (p === '/api/restore/ended') {
      if (m === 'GET') {
        getWs(q('ws'));
        const list = restoreOffer.ended.filter((x) => x.ws === q('ws'));
        return sendJSON(res, 200, { count: list.length, agents: list }), true;
      }
      if (m === 'POST') {
        const b = await readBody(req);
        const w = getWs(b.ws);
        if (b.runs !== undefined && !(Array.isArray(b.runs) && b.runs.every((r) => typeof r === 'string' && r))) fail(400, '请求无效：runs 必须是 run 列表');
        const want = Array.isArray(b.runs) ? b.runs : [];
        const mine = restoreOffer.ended.filter((x) => x.ws === b.ws);
        restoreOffer.lastEnded = b; // what the page sent (FT149-03: the checked runs)
        if (b.dismiss && !want.length) fail(400, '请求无效：忽略需要列出 runs');
        if (b.dismiss && restoreOffer.failDismiss > 0) { restoreOffer.failDismiss--; fail(500, '记录忽略失败：mock'); }
        const gone = want.filter((r) => !mine.some((x) => x.run === r)).sort();
        const chosen = want.length ? mine.filter((x) => want.includes(x.run)) : mine;
        // loomd: picks gone since the confirm are listed, the rest resume (FT149-03).
        if (!b.dismiss && gone.length && !chosen.length) fail(404, '这些 Agent 不在可续接列表里');
        restoreOffer.ended = restoreOffer.ended.filter((x) => !chosen.includes(x));
        if (b.dismiss) return sendJSON(res, 200, { dismissed: chosen.length, gone }), true;
        const restored = chosen.map((x) => ({ from: 'run:' + x.run, id: startAgent(w, w.path, x.profile || 'claude', '').id, kind: 'agent', resumed: true }));
        return sendJSON(res, 200, { restored, skipped: [], failed: [], ...(gone.length ? { gone } : {}) }), true;
      }
    }

    // ---------- usage ----------
    if (p === '/api/usage/summary' && m === 'GET') {
      const days = parseDays(q('days'));
      const now = new Date();
      const daily = [];
      for (let i = days - 1; i >= 0; i--) {
        const d = new Date(now); d.setDate(now.getDate() - i);
        daily.push({ date: d.toISOString().slice(0, 10), input: 0, output: 0, cacheRead: 0, cacheWrite: 0, requests: 0, total: 0 });
      }
      const zero = { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, requests: 0, total: 0 };
      const t = mockUsage?.today;
      if (t) Object.assign(daily[daily.length - 1], t, { total: t.input + t.output + t.cacheRead + t.cacheWrite });
      const today = daily[daily.length - 1];
      return sendJSON(res, 200, { generatedAt: iso(), timezone: Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC', days,
        firstDay: daily[0].date, todayDate: today.date, scanning: false, lastScan: iso(), scanDurationMs: 0,
        totals: t ? { ...today } : zero, today, daily, byCli: t ? [{ name: 'Claude Code', ...today }] : [], byModel: [], byWorkspace: [],
        pricing: { configured: false, currency: 'USD', unpricedModels: [] },
        coverage: { sources: mockUsage?.sources || [], uncovered: [], note: '' }, warnings: [] }), true;
    }
    if (p === '/api/usage/upstream' && m === 'GET') {
      const days = parseDays(q('days'));
      return sendJSON(res, 200, { generatedAt: iso(), timezone: Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC', days,
        scanning: false, requests: 0, errors: 0, errorRate: 0, byCli: [], byModel: [], byKind: [], hourly: [], warnings: [] }), true;
    }
    if (p === '/__mock/usage' && m === 'POST') {
      const b = await readBody(req);
      const keys = ['input', 'output', 'cacheRead', 'cacheWrite', 'requests'];
      if (b.today != null && (typeof b.today !== 'object' || !keys.every((k) => Number.isInteger(b.today[k]) && b.today[k] >= 0))) fail(400, 'today 需要 ' + keys.join('/') + ' 非负整数');
      if (b.sources != null && !Array.isArray(b.sources)) fail(400, 'sources 必须是数组');
      mockUsage = { today: b.today || null, sources: b.sources || [] };
      return sendJSON(res, 200, {}), true;
    }

    // ---------- sessions ----------
    if (p === '/api/sessions/trash' && m === 'GET') {
      const offset = Number(q('offset') || 0), limit = Number(q('limit') || 100);
      if (!Number.isInteger(offset) || offset < 0 || offset > 1000000 || !Number.isInteger(limit) || limit < 1 || limit > 200) fail(400, '回收站分页参数超出范围');
      return sendJSON(res, 200, { entries: [], total: 0, offset, nextOffset: 0 }), true;
    }
    // History fixtures use the same bounded Vault envelope as the real API.
    const vaultRows = () => sessionList.map((s) => {
      const expanded = workspaces().map(viewWorkspace);
      const owner = expanded.filter((w) => s.ws ? w.id === s.ws : (w.roots || []).some((r) => s.cwd === r.path || s.cwd?.startsWith(r.path + path.sep)))
        .sort((a, b) => Math.max(...b.roots.map((r) => r.path.length)) - Math.max(...a.roots.map((r) => r.path.length)))[0];
      const project = owner && projectOf(owner.projectId);
      return { ...s, source: favoriteSource(s), favorite: sessionFavorites.has(favoriteSource(s)), ws: owner?.id || '', wsName: owner?.name || '', project: project?.id || 'other', projectName: project?.name || '其他',
        empty: s.empty ?? s.messages === 0, resumeProfiles: PROFILES.filter((p) => p.engine === s.engine).map((p) => p.name) };
    });
    if (p === '/api/sessions/vault' && m === 'GET') {
      const all = vaultRows(), needle = (q('q') || '').toLocaleLowerCase();
      const filtered = all.filter((s) => (!q('ws') || s.ws === q('ws')) && (!q('project') || s.project === q('project'))
        && (q('favorites') !== '1' || s.favorite)
        && (!q('engine') || s.engine === q('engine')) && (q('hideEmpty') === '0' || !s.empty)
        && (q('who') !== 'mine' || s.kind !== 'headless')
        && (!q('task') || workspaces().map(viewWorkspace).some(w=>w.id===s.ws && (w.roots||[]).some(root=>root.worktree===q('task') && (s.cwd===root.path || s.cwd?.startsWith(root.path+path.sep)))))
        && (!needle || [s.title, s.firstPrompt, s.recentPrompt, s.cwd, s.id].some((v) => v?.toLocaleLowerCase().includes(needle))))
        .sort((a, b) => (b.updated || '').localeCompare(a.updated || ''));
      const offset = Math.max(0, Number(q('offset')) || 0), limit = Math.min(200, Math.max(1, Number(q('limit')) || 100));
      return sendJSON(res, 200, { sessions: filtered.slice(offset, offset + limit), total: filtered.length, offset,
        nextOffset: offset + limit < filtered.length ? offset + limit : 0, scan: { scanning: false, scanned: all.length, total: all.length },
        projects: projects().map((p) => ({ id: p.id, name: p.name })), workspaces: workspaces().map((w) => ({ id: w.id, name: w.name })) }), true;
    }
    if ((mm = p.match(/^\/api\/sessions\/([^/]+)\/favorite$/)) && m === 'PUT') {
      const s = vaultRows().find((s) => s.id === decodeURIComponent(mm[1]) && s.engine === q('engine'));
      if (!s) fail(404, '没有这个会话');
      const b = await readBody(req);
      if (typeof b.favorite !== 'boolean' || !b.source) fail(400, '需要 source 和 favorite');
      if (b.source !== s.source) fail(409, '会话来源已变化，请刷新后再收藏');
      if (b.favorite) sessionFavorites.add(s.source); else sessionFavorites.delete(s.source);
      return sendJSON(res, 200, { source: s.source, favorite: b.favorite }), true;
    }
    if ((mm = p.match(/^\/api\/sessions\/([^/]+)\/details$/)) && m === 'GET') {
      const s = vaultRows().find((s) => s.id === decodeURIComponent(mm[1]) && (!q('engine') || s.engine === q('engine')));
      if (!s) fail(404, '没有这个会话');
      return sendJSON(res, 200, { ...s, firstPrompt: s.firstPrompt || s.title, recentPrompt: s.recentPrompt || s.title,
        logPath: `/mock/sessions/${s.id}.jsonl`, latestTurns: [], deletable: false }), true;
    }
    if (p === '/api/sessions' && m === 'GET') {
      if (q('ws')) getWs(q('ws'));
      return sendJSON(res, 200, sessionList), true;
    }
    // Mock-only: POST /__mock/sessions [..] sets the history list; GET
    // /__mock/sessions/log lists resume/fork bodies.
    if (p === '/__mock/sessions' && m === 'POST') { sessionList = await readBody(req); return sendJSON(res, 200, {}), true; }
    if (p === '/__mock/sessions/log' && m === 'GET') return sendJSON(res, 200, { log: sessionLog }), true;
    if ((mm = p.match(/^\/api\/sessions\/([^/]+)\/handoff$/)) && m === 'GET') {
      const sess = sessionList.find((x) => x.id === decodeURIComponent(mm[1]));
      if (!sess) fail(404, '没有这个会话');
      sessionLog.push({ id: sess.id, action: 'preview', ws: q('ws'), engine: q('engine'), context: q('context') || 'focused' });
      const text = `以下是另一个 Agent 的工作上下文，以工作区现状为准。\n\n## 任务\n${sess.title}\n\n## 原会话记录\n记录文件："/mock/sessions/${sess.id}.jsonl"\n${q('context') === 'full' ? '继续之前，先读取完整的原会话记录。' : '只在缺少细节时按需读取原会话的相关部分。'}\n`;
      return sendJSON(res, 200, { text, chars: [...text].length, sections: [{ key: 'task', title: '任务', chars: [...sess.title].length, optional: false }], turns: [sess.title], hasTranscript: true }), true;
    }
    // FT32-02: the mock's library is empty and says where it would look,
    // shaped like loomd's GET /api/sessions/sources (ws is required there).
    if (p === '/api/sessions/sources' && m === 'GET') {
      if (!q('ws')) return sendJSON(res, 400, { error: '缺少 ws 参数' }), true;
      getWs(q('ws'));
      return sendJSON(res, 200, { dirs: [{ engine: 'claude', path: '~/.claude/projects', sessions: 0 }, { engine: 'codex', path: '~/.codex/sessions', sessions: 0 }], here: 0, elsewhere: 0, unassigned: 0, undeclared: [] }), true;
    }
    if ((mm = p.match(/^\/api\/sessions\/([^/]+)\/(resume|fork)$/)) && m === 'POST') {
      const b = await readBody(req);
      const w = getWs(b.ws);
      const profile = PROFILES.some((x) => x.name === b.profile) ? b.profile : (b.engine === 'codex' ? 'codex' : 'claude');
      const t = startAgent(w, w.path, profile, b.context || '');
      sessionLog.push({ id: decodeURIComponent(mm[1]), action: mm[2], ...b, terminal: t.id });
      return sendJSON(res, 200, viewTerminal(t)), true;
    }

    // ---------- completion ----------
    if (p === '/api/slash-commands' && m === 'GET') return sendJSON(res, 200, { claude: [{ name: 'compact', desc: '压缩上下文' }, { name: 'rename', aliases: ['name'], desc: '给当前会话改名' }], codex: [{ name: 'compact', desc: '压缩上下文' }, { name: 'rename', desc: '重命名当前会话' }] }), true;
    if (p === '/api/complete' && m === 'GET') {
      if (q('ws')) getWs(q('ws'));
      return sendJSON(res, 200, []), true;
    }
    return false;
  }

  return { api };
}
