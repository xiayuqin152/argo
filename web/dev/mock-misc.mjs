// Mock of the v1.10 loomd parts the web "misc" branch talks to (docs/api.md
// v1.10, web/docs/misc.md), plugged into mock.mjs with installMisc(ctx):
//   - GET /api/health
//   - terminal io ?flow=1&since=N: snapshot / prefix / ack flow control /
//     gap (ptyd protocol.go semantics over the mock's 1 MiB replay buffer)
//   - POST /api/paste-image
//   - agent cards with the v1.10 state view; POST /api/agents/{run}/reset|seen|interrupt;
//     terminal.unmanaged for an agent CLI typed by hand
//   - POST /api/redact {text} → {text, masked} (FT119-01; only redact.go's sk- rule)
//   - multi-repo tasks: POST/DELETE /api/workspaces/{id}/tasks…, retired names,
//     POST /api/workspaces/{id}/task-base (fetch origin's default branch)
//     POST /api/workspaces/{id}/review-fetch (WF-13 「先 fetch」)
//   - loomd ui page events: feed "ui" of WebSocket /api/events (mock-events.mjs), POST /api/ui/ack
// Mock-only helpers under /__mock/ drive the e2e (gap, agent state, ui emit, …).
import fs from 'node:fs';
import path from 'node:path';
import { randomBytes, createHash } from 'node:crypto';
import { sniff, IMAGE_TYPE } from './mock-upload.mjs';
import { mergeEvents, filterEvents, pageOf } from '../js/activity-timeline-model.js';
import { browserAuditEvents } from './mock-browser.mjs';

// bughunt7 #8: mirror loomd's stable timeline ids. The mock's arrays are
// bounded windows too, so position-based ids would renumber on every new
// event. Derive ids from the record's own time+content fingerprint, with a
// per-fingerprint occurrence suffix, identical in spirit to the Go stableKey.
const stableKey = (...parts) => createHash('sha256').update(parts.join('\0')).digest('hex').slice(0, 16);
const makeStableIds = (prefix) => {
  const seen = new Map();
  return (...parts) => {
    const key = stableKey(prefix, ...parts);
    const n = seen.get(key) || 0;
    seen.set(key, n + 1);
    return n === 0 ? key : `${key}-${n}`;
  };
};

const FRAME_MAX = 64 << 10, FLOW_HIGH = 100 << 10, FLOW_LOW = 5 << 10;
const UNREAD_FOR = 30 * 60 * 1000;
const iso = (ms) => (ms ? new Date(ms).toISOString() : '0001-01-01T00:00:00Z');

export function installMisc(m) {
  const { terminals, agents, getWs, fail, sendJSON, readBody, viewTerminal, agentSummary, agentView, viewWorkspace, workspaces, saveWorkspaces, createWorktrees, git, gitStatus, HOME, CONFIG, PROFILES, harnessInjected, termOut, bumpAgent } = m;
  const capabilities = () => m.extraCapabilities?.() || []; // /api/health and the page's boot data
  const flowStats = new Map(); // terminal id -> {attaches, resumes, snapshots, gaps, acked, maxUnacked}
  let sayNo = 0; // native ids for the transcript-only rail fixture
  let pasteFails = 0; // POST /__mock/paste-image/fail
  let redactFail = ''; // /__mock/redact: the next /api/redact answers 500 with this text
  const stat = (id) => { let s = flowStats.get(id); if (!s) { s = { attaches: 0, resumes: 0, snapshots: 0, gaps: 0, acked: 0, maxUnacked: 0, sinceSeen: [] }; flowStats.set(id, s); } return s; };

  // ---------- terminal io with flow control ----------
  const ringStart = (t) => (t.total || 0) - t.buffer.length;
  function modesOf(buf) {
    const s = buf.toString('latin1');
    const on = (n) => s.lastIndexOf(`\x1b[?${n}h`) > s.lastIndexOf(`\x1b[?${n}l`);
    return { 1049: on(1049), 2004: on(2004), 1: on(1), 25: !(s.lastIndexOf('\x1b[?25l') > s.lastIndexOf('\x1b[?25h')), 1000: on(1000), 1002: on(1002), 1003: on(1003), 1006: on(1006) };
  }
  class FlowConn {
    constructor(t, conn) { this.t = t; this.conn = conn; this.pos = 0; this.unacked = 0; this.blocked = false; }
    snapshot() {
      const t = this.t, st = stat(t.id);
      const modes = modesOf(t.buffer);
      // modes in effect at the replay start; the mock knows them only when the buffer was trimmed
      const prefix = ringStart(t) > 0 && modes[2004] ? '\x1b[?2004h' : '';
      this.pos = ringStart(t);
      const end = t.total || 0;
      st.snapshots++;
      // Real ptyd contract: `end` is the stream boundary captured with the
      // snapshot, and `sizes` are geometry changes after the replay start.
      this.conn.sendJSON({ type: 'snapshot', modes, cols: t.cols, rows: t.rows, offset: this.pos, end, prefix: prefix.length, resume: false,
        sizes: (t.sizes || []).filter((g) => g.offset > this.pos && g.offset < end) });
      this.unacked = prefix.length; this.blocked = false;
      if (prefix) this.conn.sendBinary(Buffer.from(prefix, 'latin1'));
    }
    attach(since) {
      const t = this.t, st = stat(t.id);
      st.attaches++;
      st.sinceSeen.push(since);
      if (since !== null && since >= ringStart(t) && since <= (t.total || 0)) {
        this.pos = since; st.resumes++; st.snapshots++;
        const end = t.total || 0;
        this.conn.sendJSON({ type: 'snapshot', modes: modesOf(t.buffer), cols: t.cols, rows: t.rows, offset: since, end, resume: true,
          sizes: (t.sizes || []).filter((g) => g.offset > since && g.offset < end) });
      } else this.snapshot();
      this.pump();
    }
    pump() {
      const t = this.t, st = stat(t.id);
      while (!this.blocked && this.pos < (t.total || 0)) {
        if (this.pos < ringStart(t)) { // fell behind the buffer: keep the tail, drop the rest
          const dropped = ringStart(t) - this.pos;
          st.gaps++;
          this.conn.sendJSON({ type: 'gap', dropped });
          this.snapshot();
          continue;
        }
        const off = this.pos - ringStart(t);
        const chunk = t.buffer.subarray(off, Math.min(t.buffer.length, off + FRAME_MAX));
        this.conn.sendBinary(Buffer.from(chunk));
        this.pos += chunk.length;
        this.unacked += chunk.length;
        st.maxUnacked = Math.max(st.maxUnacked, this.unacked);
        if (this.unacked >= FLOW_HIGH) this.blocked = true;
      }
    }
    forceGap() { this.pos = Math.max(0, ringStart(this.t) - 1); if (ringStart(this.t) === 0) { stat(this.t.id).gaps++; this.conn.sendJSON({ type: 'gap', dropped: 0 }); this.snapshot(); } this.blocked = false; this.pump(); }
    ack(n) {
      stat(this.t.id).acked += n;
      this.unacked = Math.max(0, this.unacked - n);
      if (this.blocked && this.unacked <= FLOW_LOW) this.blocked = false;
      this.pump();
    }
    // termOut appended to the buffer: send what this client can take
    sendBinary() { this.pump(); }
    sendJSON(o) { this.conn.sendJSON(o); }
    close(code) { this.conn.close(code); }
  }
  function flowIo(t, conn, url) {
    const sinceRaw = url.searchParams.get('since');
    const since = sinceRaw !== null && /^\d+$/.test(sinceRaw) ? Number(sinceRaw) : null;
    const fc = new FlowConn(t, conn);
    fc.attach(since);
    conn.sendJSON({ type: 'title', title: t.title });
    if (!t.alive) conn.sendJSON({ type: 'exit', code: t.exitCode });
    t.conns.add(fc);
    conn.on('close', () => t.conns.delete(fc));
    conn.on('binary', (b) => m.termInput(t, b));
    conn.on('text', (s) => {
      let o; try { o = JSON.parse(s); } catch { return; }
      if (o.type === 'resize' && o.cols > 0 && o.rows > 0) {
        const cols = Math.min(o.cols | 0, 1000), rows = Math.min(o.rows | 0, 500);
        // Real ptyd records geometry changes, not identical resize messages.
        if (cols !== t.cols || rows !== t.rows) {
          t.cols = cols; t.rows = rows;
          t.sizes = [...(t.sizes || []), { offset: t.total || 0, cols, rows }].slice(-32);
        }
      }
      if (o.type === 'ack' && Number.isInteger(o.n) && o.n > 0 && o.n <= 1 << 30) fc.ack(o.n);
    });
  }

  // ---------- agent state view (v1.10) ----------
  const RAW = { active: 'working', waiting: 'waiting', complete: 'done', stopped: 'done', error: 'error' };
  // FT34-04 (internal/server handedView): the fork a run was handed to; its
  // finished turn waits for nobody.
  const handedView = (a) => (a.handedTo ? { handedTo: a.handedTo, ...(stateView(a).state === 'done' ? { attention: 0, unread: false } : {}) } : {});
  function stateView(a) {
    const st = a._st || (a._st = { state: null, since: 0, seen: 0, resetRaw: null });
    const o = a.override || null;
    const started = !!(a.title || a.autoTitle);
    let raw = o?.state || (started ? RAW[a.status] || 'done' : 'idle');
    if (st.resetRaw !== null) { if (raw === st.resetRaw) raw = 'reset'; else st.resetRaw = null; }
    if (raw !== st.state) { st.state = raw; st.since = raw === 'idle' ? 0 : Date.now(); }
    const state = raw === 'reset' || raw === 'idle' ? 'done' : raw;
    const interrupted = raw === 'reset' ? false : o?.interrupted ?? a.status === 'stopped';
    const upstream = !!o?.upstream;
    // loomd's labels (state.Text): a model or policy failure, a quota, an upstream error.
    const quota = state === 'error' && !!o?.quota;
    const errorText = { model: '模型不可用', policy: '被安全策略拦下' }[o?.failKind] || (quota ? '额度用尽' : upstream ? '上游出错' : '出错');
    const text = { working: '运行中', waiting: '等你回答', error: errorText }[state] || (interrupted ? '已中断' : st.since ? '已完成' : '空闲');
    const unread = state !== 'working' && st.since > 0 && st.since > st.seen;
    const attention = state === 'waiting' ? 5 : state === 'error' ? 4 : state === 'done' && unread && Date.now() - st.since < UNREAD_FOR ? 2 : state === 'working' ? 1 : 0;
    // loomd's error fields: upstream, quota, quotaResetsAt, errorAt, the
    // card's reasons and resume sentence.
    const err = state === 'error' ? { upstream, errorAt: iso(st.since), ...(quota ? { quota: true, ...(o.quotaResetsAt ? { quotaResetsAt: o.quotaResetsAt } : {}) } : {}),
      ...(o ? { failKind: o.failKind, failNote: o.failNote, resetsClock: o.resetsClock, error: o.error, resumeText: o.resumeText } : {}),
      // loomd's continue.error (errorContinueView): what its automatic 「续跑」
      // did with this very error (FT154-01).
      ...(o?.continueError ? { continue: { plan: {}, error: { enabled: true, ...o.continueError, error: iso(st.since) } } } : {}) } : {};
    return { state, interrupted, stateText: text, stateStartedAt: iso(st.since), unread, attention, ...(o?.reply && state === 'done' ? { reply: o.reply } : {}), ...err };
  }
  // loomd removes a legacy MMDD/未命名 date field from a stored or native
  // automatic title before it reaches the page. Manual renames never match
  // this three-field form and are shown unchanged.
  const TITLE_TYPES = new Set(['功能', '设计', '修复', '优化', '发布', '探索', '文档', '研究', '评审']);
  const withoutDate = (title) => {
    const f = String(title || '').split(' | ');
    return f.length === 3 && (/^\d{4}$/.test(f[0]) || f[0] === '未命名') && TITLE_TYPES.has(f[1]) && f[2].trim()
      ? `${f[1]} | ${f.slice(2).join(' | ')}` : title;
  };
  const unmanagedOf = (t) => {
    if (t.agent || !t.alive || !t.foreground) return undefined;
    const name = path.basename(t.foreground);
    const p = PROFILES.find((x) => x.command === name);
    const engine = name === 'agy' ? 'other' : p?.engine;
    return engine ? { engine, process: name, name: name === 'agy' ? 'Antigravity' : p.name, ...(t.unmanagedTitle ? { title: withoutDate(t.unmanagedTitle) } : {}),
      // v1.21 generic state: a fixture may report a transition for a terminal
      // whose io stream is not attached (the web reads it over HTTP).
      ...(t.unmanagedState ? { state: t.unmanagedState, stateText: t.unmanagedStateText || (t.unmanagedState === 'waiting' ? '等你回答' : '已完成') } : {}),
      // stateAt: when that signal arrived; usage.model: the CLI's latest call (the sidebar's time and model columns).
      ...(t.unmanagedStateAt ? { stateAt: t.unmanagedStateAt } : {}),
      ...(t.unmanagedModel ? { usage: { context: 12000, window: 200000, percent: 6, level: 0, compactions: 0, model: t.unmanagedModel } } : {}) } : undefined;
  };
  function term(t) {
    const v = viewTerminal(t);
    if (v.agent) { const a = agents.get(v.agent.run); if (a) Object.assign(v.agent, stateView(a)); }
    const um = unmanagedOf(t);
    if (um) v.unmanaged = um;
    // FT66-01: loomd reports remote only for a live plain terminal.
    else if (!v.agent && t.alive && t.remote) v.remote = t.remote;
    return v;
  }

  // ---------- tasks (v1.10) ----------
  const RETIRED = path.join(CONFIG, 'retired-tasks.json');
  const retired = () => { try { return new Set(JSON.parse(fs.readFileSync(RETIRED, 'utf8'))); } catch { return new Set(); } };
  const retire = (name) => { const s = retired(); s.add(name); fs.mkdirSync(CONFIG, { recursive: true, mode: 0o700 }); fs.writeFileSync(RETIRED, JSON.stringify([...s], null, 2), { mode: 0o600 }); };
  const taken = (w, name) => viewWorkspace(w).tasks.some(t => t.name === name) || retired().has(name)
    || viewWorkspace(w).roots.some(r => ['main','repo'].includes(r.kind) && fs.existsSync(path.join(path.dirname(r.path), 'worktrees', name)));
  function suggest(w, name) { for (let i = 2; i < 100; i++) if (!taken(w, `${name}-${i}`)) return `${name}-${i}`; return `${name}-${randomBytes(2).toString('hex')}`; }
  function conflict(res, msg, suggestion) { sendJSON(res, 409, { error: msg, suggestion }); return true; }
  function mainRoots(w, repos) {
    if (!Array.isArray(repos) || !repos.length) fail(400, '至少选一个仓库');
    const roots = viewWorkspace(w).roots;
    return repos.map(p => { const r = roots.find(x => x.path === p || x.repo === p); if (!r) fail(403, `不是该工作区的仓库：${p}`); if (!['main','repo'].includes(r.kind)) fail(400, '请选择 Git 仓库'); return r; });
  }
  // The repository's display name, as loomd sends it (OR-032): "svc-api", not the "main" checkout dir or the worktree dir.
  const repoLabel = (r) => (r?.worktree ? r.name.replace(' · ' + r.worktree, '') : r?.name || '');
  function make(w, roots, name, base, bases = {}) {
    const before = roots.map((r) => ({ r, exists: git(r.path, ['rev-parse', '--verify', '--quiet', `refs/heads/${name}`]).ok, cur: git(r.path, ['rev-parse', '--abbrev-ref', 'HEAD']).out.trim() }));
    const paths = createWorktrees(roots.map((r) => r.path), { branch: name, ...(base ? { base } : {}), bases });
    return paths.map((p, i) => ({ name: repoLabel(m.storedRoot(p)), repo: before[i].r.repo, root: before[i].r.path, path: p, branch: name, base: before[i].exists ? name : bases[before[i].r.path] || base || before[i].cur,
      commit: git(p, ['rev-parse', 'HEAD']).out.trim(), newBranch: !before[i].exists }));
  }
  function finish(res, w, name, repos) {
    const p = m.projectOf(w.projectId), known = new Set(p.roots.map(r => r.path));
    const roots = [...p.roots, ...repos.filter(r => !known.has(r.path)).map(r => m.storedRoot(r.path))];
    // Like loomd: the requesting Workspace focuses what it created (task or added repo).
    const focused = { ...w, focus: [...new Set([...(w.focus || []), ...repos.map(r => r.path)])], updated: new Date().toISOString() };
    saveWorkspaces(workspaces().map(x => x === w ? focused : x), m.projects().map(old => old === p ? {...p, roots} : old));
    return sendJSON(res, 200, {name, repos, workspace: viewWorkspace(focused)}) || true;
  }

  // ---------- loomd ui events ----------
  const uiConns = new Map(); // wsId -> Set(conn)
  const presence = []; // FT23-01: page presence/leave messages in arrival order
  const uiPending = new Map(); // id -> event
  const uiAcks = [];
  // FT39-01: the same checks as workspace.CleanRequirement.
  function cleanRequirement(r) {
    const text = String(r?.text || '').replace(/\r\n/g, '\n').trim(), url = String(r?.url || '').trim();
    if ([...text].length > 4000) fail(400, '需求文字最多 4000 个字');
    if (/[\u0000-\u0008\u000b-\u001f\u007f]/.test(text)) fail(400, '需求文字里有控制字符');
    if (url) { let u = null; try { u = new URL(url); } catch { /* invalid */ } if (!u || !/^https?:$/.test(u.protocol) || !u.host || url.length > 2000 || /\s/.test(url)) fail(400, '需求链接需要是 http(s) 网址'); }
    return { ...(text ? { text } : {}), ...(url ? { url } : {}) };
  }
  function setRequirement(w, name, req) {
    const project = m.projectOf(w.projectId);
    saveWorkspaces(workspaces(), m.projects().map((p) => {
      if (p !== project) return p;
      const all = { ...(p.taskRequirements || {}) };
      if (req.text || req.url) all[name] = req; else delete all[name];
      return { ...p, taskRequirements: all };
    }));
  }

  function emitUi(ev) {
    const id = randomBytes(12).toString('hex');
    const msg = { type: 'ui', id, ...ev };
    // loomd sends each event to one page (uibus rankLocked, BG3-02); the mock
    // has no presence, so the newest connection on ws, else the last listed.
    // One-way notices (Bus.Post: review.replied) go to every page.
    let conns = [...(uiConns.get(ev.ws) || [])];
    if (!conns.length || ev.op === 'review.replied') conns = [...uiConns.values()].flatMap((s) => [...s]);
    if (ev.op !== 'review.replied') conns = conns.slice(-1);
    uiPending.set(id, msg);
    for (const c of conns) c.sendJSON(msg);
    return { id, delivered: conns.length };
  }

  async function rawBody(req, max) {
    const chunks = []; let size = 0;
    for await (const c of req) { size += c.length; if (size > max) fail(413, '图片超过 10 MiB'); chunks.push(c); }
    return Buffer.concat(chunks);
  }

  const mockComponents = [
    { name: 'supervise', label: '看护进程', pids: [4101], build: '0.1.0-c8f937e6', current: false, restart: 'idle', why: '和 Argo 服务一起重启，页面和 Mac 会断开几秒后自动重连；终端和 Agent 不受影响' },
    { name: 'ptyd', label: '终端守护进程', pids: [4102], build: '0.1.0-557ac640', current: false, deleted: true, restart: 'idle', why: '没有终端时才重启，不会结束任何终端' },
    { name: 'agents', label: 'Agent 包装进程', pids: [4103, 4104], build: '0.1.0-557ac640', current: false, deleted: true, why: '包装进程随 Agent 一起运行，不能单独重启；结束这个 Agent 并续接后，它会用新版本启动' },
    { name: 'serve', label: 'Argo 服务', pids: [4100], build: 'mock-1.10', current: true },
  ];

  let mockArgoRuntime = {
    supported: true,
    supervised: true,
    canUpdate: true,
    updating: false,
    current: { version: '1.0.105', build: 5262, commit: '3067ce9ff97490de0b8e75eb0495e4a24738a2c3' },
    latest: { version: '1.0.106', build: 5263, commit: '0123456789abcdef0123456789abcdef01234567' },
    latestSha256: 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855',
    rolledBack: [],
  };

  // ---------- routes ----------
  async function api(req, res, url) {
    const p = url.pathname, method = req.method, q = (k) => url.searchParams.get(k);
    let mm;
    if (p === '/api/health' && method === 'GET') {
      sendJSON(res, 200, { version: 'mock-1.10', uptime: Math.round(process.uptime()), rg: true, user: process.env.USER || 'mock', host: m.hostID || 'mock-devbox', home: HOME, capabilities: capabilities() });
      return true;
    }
    if (p === '/__mock/runtime/argo' && method === 'POST') {
      mockArgoRuntime = { ...mockArgoRuntime, ...(await readBody(req)) };
      sendJSON(res, 200, mockArgoRuntime);
      return true;
    }
    if (p === '/api/runtime/argo' && method === 'GET') {
      const check = q('check') === '1';
      const cur = mockArgoRuntime.current;
      const latest = mockArgoRuntime.latest;
      const hasCheckErr = Boolean(check && mockArgoRuntime.checkError);
      const blocked = Boolean(check && !hasCheckErr && mockArgoRuntime.blockedByRollback);
      const available = Boolean(check && !hasCheckErr && !blocked && latest && latest.build > cur.build);
      sendJSON(res, 200, {
        supported: mockArgoRuntime.supported,
        supervised: mockArgoRuntime.supervised,
        canUpdate: mockArgoRuntime.canUpdate && !blocked,
        updating: Boolean(mockArgoRuntime.updating),
        reason: mockArgoRuntime.reason || undefined,
        current: cur,
        link: '/home/mock/.local/bin/argo',
        checked: check,
        available,
        blockedByRollback: blocked,
        ...(check ? {
          ...(!hasCheckErr ? { status: blocked ? 'rolled_back' : available ? 'available' : 'current' } : {}),
          ...(!hasCheckErr && latest ? { latest, latestSha256: mockArgoRuntime.latestSha256 } : {}),
          rollbackReason: blocked ? (mockArgoRuntime.rollbackReason || undefined) : undefined,
          checkError: mockArgoRuntime.checkError || undefined,
        } : {}),
        rolledBack: mockArgoRuntime.rolledBack || [],
      });
      return true;
    }
    if (p === '/api/runtime/argo/update' && method === 'POST') {
      if (!mockArgoRuntime.canUpdate || mockArgoRuntime.blockedByRollback) {
        fail(409, mockArgoRuntime.rollbackReason || mockArgoRuntime.reason || '当前服务端不可升级');
      }
      const prev = mockArgoRuntime.current;
      const next = mockArgoRuntime.latest || prev;
      if (next.build <= prev.build) {
        sendJSON(res, 200, { status: 'current', current: prev, target: prev, sha256: mockArgoRuntime.latestSha256, link: '/home/mock/.local/bin/argo', restarted: false });
        return true;
      }
      mockArgoRuntime = { ...mockArgoRuntime, current: next };
      sendJSON(res, 200, { status: 'restarted', current: prev, target: next, sha256: mockArgoRuntime.latestSha256, link: '/home/mock/.local/bin/argo', path: `/home/mock/.local/share/loom/bin/v${next.version}/argo`, restarted: true });
      return true;
    }
    // UD-03 设置 › 关于: the shape loomd's internal/drift returns. A
    // restart only goes for a stale, restartable component.
    if (p === '/api/components' && method === 'GET') {
      sendJSON(res, 200, { components: mockComponents });
      return true;
    }
    if ((mm = p.match(/^\/api\/components\/([a-z]+)\/restart$/)) && (method === 'POST' || method === 'DELETE')) {
      const c = mockComponents.find((x) => x.name === mm[1]);
      if (!c || c.restart !== 'idle') fail(404, '没有这个组件，或它不能无损重启');
      if (method === 'POST') { c.pending = true; c.waiting = '1 个 Agent 在工作'; sendJSON(res, 202, { components: mockComponents }); }
      else { c.pending = false; delete c.waiting; res.writeHead(204); res.end(); }
      return true;
    }
    // The next `count` pastes fail as a loomd error would (e2e failure injection).
    if (p === '/__mock/paste-image/fail' && method === 'POST') { pasteFails = (await readBody(req)).count ?? 1; sendJSON(res, 200, { ok: true }); return true; }
    if (p === '/api/paste-image' && method === 'POST') {
      const body = await rawBody(req, 10 << 20);
      if (pasteFails > 0) { pasteFails--; fail(500, '保存图片失败：磁盘已满（模拟）'); }
      // Same magic numbers and refusal as loomd's raw paste (upload.go).
      const kind = sniff(body);
      if (!kind) fail(400, '只支持 PNG、JPEG、GIF 或 WebP 图片');
      const ext = IMAGE_TYPE[kind];
      const dir = path.join(HOME, '.local', 'state', 'loom', 'paste');
      fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
      const file = path.join(dir, `paste-${new Date().toISOString().replace(/\D/g, '').slice(0, 14)}-${randomBytes(4).toString('hex')}${ext}`);
      fs.writeFileSync(file, body, { mode: 0o600, flag: 'wx' });
      sendJSON(res, 200, { path: file, size: body.length, type: kind });
      return true;
    }
    if (p === '/api/terminals' && method === 'GET') {
      const wsId = q('ws'), ctx = q('context');
      sendJSON(res, 200, [...terminals.values()].filter((t) => (!wsId || t.ws === wsId) && (ctx === null || t.context === ctx)).map(term));
      return true;
    }
    if ((mm = p.match(/^\/api\/terminals\/([\w-]+)$/)) && method === 'GET') {
      const t = terminals.get(mm[1]);
      if (!t) fail(404, '终端不存在');
      sendJSON(res, 200, term(t));
      return true;
    }
    // feat/activity-timeline: assemble the timeline from the same mock agent
    // records agentView() exposes, mirroring loomd's /api/activity contract.
    if (p === '/api/activity' && method === 'GET') {
      const evs = [];
      for (const a of agents.values()) {
        const v = agentView(a);
        const sessionTarget = { kind: 'session', ws: v.ws, run: v.run, terminal: v.terminal };
        const idM = makeStableIds('message'), idT = makeStableIds('tool'),
          idC = makeStableIds('change'), idE = makeStableIds('effect'), idAp = makeStableIds('approval');
        (v.userTurns || []).forEach((t) => evs.push({
          id: `${v.run}/message/m/${t.nativeId || idM(t.at, t.text)}`, at: t.at, type: 'message', ws: v.ws, run: v.run,
          terminal: v.terminal, agent: v.title, text: t.text, target: sessionTarget,
        }));
        (v.process || []).forEach((item) => {
          if (item.type !== 'step' && item.type !== 'steps') return;
          const steps = item.steps || [item];
          steps.forEach((st) => evs.push({
            id: `${v.run}/tool/t/${idT(st.at, st.text)}`, at: st.at, type: 'tool', ws: v.ws, run: v.run,
            terminal: v.terminal, agent: v.title, text: st.text, target: sessionTarget,
          }));
        });
        (v.changes || []).forEach((c) => evs.push({
          id: `${v.run}/change/c/${idC(c.at, c.path, c.kind)}`, at: c.at, type: 'change', ws: v.ws, run: v.run,
          terminal: v.terminal, agent: v.title, text: c.path, path: c.path, kind: c.kind,
          target: { kind: 'file', ws: v.ws, path: c.path },
        }));
        (v.asks || []).forEach((ask) => evs.push({
          id: `${v.run}/ask/a/${ask.questionID}`, at: ask.at, type: 'ask', ws: v.ws, run: v.run,
          terminal: v.terminal, agent: v.title, text: ask.text, target: sessionTarget,
        }));
        (v.effects || []).forEach((e) => evs.push({
          id: `${v.run}/effect/e/${idE(e.at, e.text, e.kind)}`, at: e.at, type: 'effect', ws: v.ws, run: v.run,
          terminal: v.terminal, agent: v.title, text: e.text, kind: e.kind, target: sessionTarget,
        }));
        // Approval audit fixture: a destructive effect implies one decided
        // approval card, shaped like loomd's agentApprovalView timeline event.
        (v.effects || []).filter((e) => e.kind === 'destructive').forEach((e) => evs.push({
          id: `approval/mock-${idAp(e.at, e.text)}`, at: e.at, type: 'approval', ws: v.ws, run: v.run,
          terminal: v.terminal, agent: v.run, text: e.text, kind: 'approved', target: sessionTarget,
        }));
      }
      const merged = mergeEvents([{ items: [...evs, ...browserAuditEvents] }]);
      const types = new Set((q('type') || '').split(',').map((s) => s.trim()).filter(Boolean));
      const filtered = filterEvents(merged, {
        ws: q('ws') || '', run: q('run') || '', types, q: q('q') || '',
      });
      const limit = Math.min(500, Math.max(1, Number(q('limit')) || 200));
      const page = pageOf(filtered, limit, 0);
      sendJSON(res, 200, {
        items: page.items, hasMore: page.hasMore,
        nextCursor: page.hasMore ? `mock-cursor-${page.items.length}` : '',
        window: { from: q('from') || '', to: q('to') || '' },
        sources: {
          message: 'mock userTurns', tool: 'mock process steps', change: 'mock changes',
          ask: 'mock asks', effect: 'mock effects', approval: 'mock approval audit fixture',
          browser: 'mock native browser audit fixture: origin、动作、关联 ID 与时间；最多 2000 条',
          missing: [
            '浏览器审计从支持 hostID 与目录回执的 Mac 连接开始采集；断连期间、旧连接迟到事件与历史操作不补录',
            '防睡眠开始/结束由 Mac 壳按页面实时事件驱动，argo 无持久或查询接口',
            '通知没有逐条历史：提问/出错/完成的触发事实由 ask 与 Agent 状态事件承载',
          ],
        },
      });
      return true;
    }
    if (p === '/api/agents' && method === 'GET') {
      const wsId = q('ws');
      sendJSON(res, 200, [...agents.values()].filter((a) => !wsId || a.ws === wsId).map((a) => ({ ...agentSummary(a), ...stateView(a), ...handedView(a) })));
      return true;
    }
    // tool-drift (FT52-02) is its own GET route below; both are reserved names.
    if ((mm = p.match(/^\/api\/agents\/([\w-]+)$/)) && method === 'GET' && mm[1] !== 'profiles' && mm[1] !== 'tool-drift') {
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      sendJSON(res, 200, { ...agentView(a), ...stateView(a) });
      return true;
    }
    if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/(reset|seen)$/)) && method === 'POST') {
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      const v = stateView(a), st = a._st, now = Date.now();
      if (mm[2] === 'reset') { a.override = null; st.resetRaw = (a.title || a.autoTitle) ? RAW[a.status] || 'done' : 'idle'; st.state = 'reset'; st.since = now; } // earlier evidence no longer counts
      st.seen = now;
      m.bumpAgent(a.run);
      sendJSON(res, 200, { ...agentView(a), ...stateView(a), _before: v.state });
      return true;
    }
    if ((mm = p.match(/^\/api\/workspaces\/([\w-]+)\/tasks$/)) && method === 'POST') {
      const w = getWs(mm[1]);
      const b = await readBody(req);
      const branch = typeof b.name === 'string' ? b.name : '';
      if (!branch || branch.startsWith('-') || git(HOME, ['check-ref-format', '--branch', branch]).status !== 0) fail(400, `任务名不合法 "${branch}"`);
      const name = branch.replaceAll('/', '-');
      const roots = mainRoots(w, b.repos);
      if (viewWorkspace(w).tasks.some((t) => t.name === name && !t.retired)) return conflict(res, `任务 ${name} 已存在，请用「追加仓库」`, suggest(w, name));
      if (retired().has(name) || viewWorkspace(w).tasks.some(t => t.name === name && t.retired)) return conflict(res, `任务名 ${name} 用过（Agent 会话历史会串到新任务），请换一个名字`, suggest(w, name));
      const bases = {};
      for (const [id, base] of Object.entries(b.bases || {})) {
        const r = mainRoots(w, [id])[0];
        if (!roots.includes(r)) fail(400, `bases 里的仓库 "${id}" 不在 repos 里`);
        bases[r.path] = base;
      }
      const requirement = b.requirement ? cleanRequirement(b.requirement) : null; // FT39-01, loomd's rules
      const repos = make(w, roots, branch, typeof b.base === 'string' && b.base ? b.base : undefined, bases);
      retire(name);
      if (requirement) setRequirement(w, name, requirement);
      return finish(res, w, name, repos);
    }
    if ((mm = p.match(/^\/api\/workspaces\/([\w-]+)\/task-base$/)) && method === 'POST') {
      const w = getWs(mm[1]);
      const b = await readBody(req);
      const root = mainRoots(w, [b.repo])[0].path;
      let branch = typeof b.branch === 'string' ? b.branch : '';
      if (b.task) {
        const task = viewWorkspace(w).tasks.find((t) => t.name === b.task && !t.retired);
        if (!task) fail(404, `任务 ${b.task} 不存在`);
        branch = git(task.roots[0], ['symbolic-ref', '--quiet', '--short', 'HEAD']).out.trim() || b.task;
      }
      const local = git(root, ['symbolic-ref', '--quiet', '--short', 'HEAD']).out.trim() || 'HEAD';
      if (branch && git(root, ['show-ref', '--verify', '--quiet', `refs/heads/${branch}`]).ok) return sendJSON(res, 200, { root, base: branch, fetched: false, existing: true, local }) || true;
      if (!git(root, ['remote']).out.split('\n').includes('origin')) return sendJSON(res, 200, { root, base: local, fetched: false, noRemote: true, local }) || true;
      let head = git(root, ['symbolic-ref', '--quiet', 'refs/remotes/origin/HEAD']).out.trim().replace(/^refs\/remotes\/origin\//, '');
      if (!head) {
        const ls = git(root, ['ls-remote', '--symref', 'origin', 'HEAD']);
        if (!ls.ok) return sendJSON(res, 502, { error: `读取 origin 的默认分支失败：${ls.err}`, local }) || true;
        head = (ls.out.match(/^ref: refs\/heads\/(\S+)\tHEAD$/m) || [])[1] || '';
      }
      const f = git(root, ['fetch', '--no-tags', 'origin', `+refs/heads/${head}:refs/remotes/origin/${head}`]);
      if (!f.ok) return sendJSON(res, 502, { error: `git fetch origin ${head} 失败：${f.err}`, local }) || true;
      return sendJSON(res, 200, { root, base: `origin/${head}`, commit: git(root, ['rev-parse', `origin/${head}`]).out.trim(), fetched: true, local }) || true;
    }
    // WF-13 「先 fetch」: same rules as loomd's FetchRefs (named remote refs;
    // an empty ref = origin's default branch; local refs need nothing).
    if ((mm = p.match(/^\/api\/workspaces\/([\w-]+)\/review-fetch$/)) && method === 'POST') {
      const w = getWs(mm[1]);
      const b = await readBody(req);
      const root = viewWorkspace(w).roots.find((r) => r.path === b.repo)?.path;
      if (!root) fail(403, `${b.repo} 不是该工作区的目录`);
      const remotes = git(root, ['remote']).out.split('\n').filter(Boolean);
      const fetched = [];
      for (const ref of Array.isArray(b.refs) ? b.refs : []) {
        let remote = '', branch = '';
        if (ref === '') {
          if (!remotes.includes('origin')) continue;
          branch = git(root, ['symbolic-ref', '--quiet', 'refs/remotes/origin/HEAD']).out.trim().replace(/^refs\/remotes\/origin\//, '') || 'master';
          remote = 'origin';
        } else {
          const i = ref.indexOf('/');
          if (i < 0 || !remotes.includes(ref.slice(0, i))) continue;
          remote = ref.slice(0, i); branch = ref.slice(i + 1);
        }
        const f = git(root, ['fetch', '--no-tags', remote, `+refs/heads/${branch}:refs/remotes/${remote}/${branch}`]);
        if (!f.ok) return sendJSON(res, 502, { error: `git fetch ${remote} ${branch} 失败：${f.err}`, local: '' }) || true;
        fetched.push(`${remote}/${branch}`);
      }
      return sendJSON(res, 200, { fetched }) || true;
    }
    if ((mm = p.match(/^\/api\/workspaces\/([\w-]+)\/tasks\/([^/]+)\/repos$/)) && method === 'POST') {
      const w = getWs(mm[1]);
      const name = decodeURIComponent(mm[2]);
      const task = viewWorkspace(w).tasks.find((t) => t.name === name);
      if (!task || task.retired) fail(404, `任务 ${name} 不存在`);
      const b = await readBody(req);
      const roots = mainRoots(w, [b.repo]);
      if (task.roots.some((p0) => viewWorkspace(w).roots.find((r) => r.path === p0)?.repo === roots[0].repo)) fail(409, `任务 ${name} 已包含仓库 ${roots[0].repo}`);
      return finish(res, w, name, make(w, roots, name, typeof b.base === 'string' && b.base ? b.base : undefined));
    }
    if ((mm = p.match(/^\/api\/workspaces\/([\w-]+)\/tasks\/([^/]+)\/changes$/)) && method === 'GET') {
      const w = getWs(mm[1]);
      const name = decodeURIComponent(mm[2]);
      const task = viewWorkspace(w).tasks.find((t) => t.name === name);
      if (!task || task.retired) fail(404, `任务 ${name} 不存在`);
      const worktrees = task.roots.map((root) => {
        const s = gitStatus(root);
        const r = viewWorkspace(w).roots.find((x) => x.path === root);
        if (!s) return { name: repoLabel(r), root, repo: r?.repo || '', branch: '', ahead: 0, behind: 0, count: 0, truncated: false, files: [], error: 'git status 失败' };
        // FT39-02, loomd's rules: unpushed from git status (-1 without remote refs), baseAhead since branch.<b>.argoBase (-1 without).
        const recorded = s.branch ? git(root, ['config', '--get', `branch.${s.branch}.argoBase`]).out.trim() : '';
        const baseAhead = recorded ? +git(root, ['rev-list', '--count', `${recorded}..HEAD`]).out.trim() : -1;
        const remotes = git(root, ['for-each-ref', '--count=1', 'refs/remotes/']).out.trim();
        return { name: repoLabel(r), root, repo: r?.repo || '', branch: s.branch, ahead: s.ahead, behind: s.behind, unpushed: remotes || s.unpushed ? s.unpushed : -1, baseAhead, count: s.files.length, truncated: false, files: s.files.slice(0, 20) };
      });
      sendJSON(res, 200, { name, worktrees });
      return true;
    }
    if ((mm = p.match(/^\/api\/workspaces\/([\w-]+)\/tasks\/([^/]+)\/restore$/)) && method === 'POST') { // FT46-04
      const w = getWs(mm[1]);
      const name = decodeURIComponent(mm[2]);
      const task = viewWorkspace(w).tasks.find((t) => t.name === name && t.retired);
      if (!task) fail(404, `没有已退役的任务 ${name}`);
      const project = m.projectOf(w.projectId);
      saveWorkspaces(workspaces(), m.projects().map((p) => (p === project ? { ...p, hiddenTasks: (p.hiddenTasks || []).filter((n) => n !== name) } : p)));
      sendJSON(res, 200, { ok: true, missing: task.roots.filter((r) => !fs.existsSync(r)), workspace: viewWorkspace(w) });
      return true;
    }
    if ((mm = p.match(/^\/api\/workspaces\/([\w-]+)\/tasks\/([^/]+)\/requirement$/)) && method === 'PUT') {
      const w = getWs(mm[1]);
      const name = decodeURIComponent(mm[2]);
      if (!viewWorkspace(w).tasks.some((t) => t.name === name)) fail(404, `任务 ${name} 不存在`);
      setRequirement(w, name, cleanRequirement(await readBody(req)));
      sendJSON(res, 200, { ok: true, workspace: viewWorkspace(w) });
      return true;
    }
    if ((mm = p.match(/^\/api\/workspaces\/([\w-]+)\/tasks\/([^/]+)$/)) && method === 'DELETE') {
      const w = getWs(mm[1]);
      const name = decodeURIComponent(mm[2]);
      if (!viewWorkspace(w).tasks.some((t) => t.name === name && !t.retired)) fail(404, `任务 ${name} 不存在`);
      const project = m.projectOf(w.projectId);
      saveWorkspaces(workspaces(), m.projects().map(p => p === project ? {...p, hiddenTasks: [...(p.hiddenTasks || []), name]} : p));
      retire(name);
      sendJSON(res, 200, { ok: true, workspace: viewWorkspace(w) });
      return true;
    }
    if (p === '/api/ui/ack' && method === 'POST') {
      const b = await readBody(req);
      const ev = typeof b.id === 'string' ? uiPending.get(b.id) : null;
      if (!ev) fail(404, '没有这个事件');
      uiPending.delete(b.id);
      uiAcks.push({ ...b, op: ev.op, at: Date.now() });
      sendJSON(res, 200, { ok: true });
      return true;
    }
    // ---- mock-only ----
    if ((mm = p.match(/^\/__mock\/terminals\/([\w-]+)\/flow$/)) && method === 'GET') { sendJSON(res, 200, flowStats.get(mm[1]) || null); return true; }
    if ((mm = p.match(/^\/__mock\/terminals\/([\w-]+)\/gap$/)) && method === 'POST') {
      const t = terminals.get(mm[1]);
      if (!t) fail(404, '终端不存在');
      let n = 0;
      for (const c of t.conns) if (c instanceof FlowConn) { c.forceGap(); n++; }
      sendJSON(res, 200, { conns: n });
      return true;
    }
    if ((mm = p.match(/^\/__mock\/terminals\/([\w-]+)\/foreground$/)) && method === 'POST') {
      const t = terminals.get(mm[1]);
      if (!t) fail(404, '终端不存在');
      const b = await readBody(req);
      t.foreground = typeof b.process === 'string' ? b.process : '';
      if (typeof b.title === 'string') t.unmanagedTitle = b.title.slice(0, 200);
      if (typeof b.state === 'string') t.unmanagedState = b.state;
      if (typeof b.stateText === 'string') t.unmanagedStateText = b.stateText;
      if (typeof b.stateAt === 'string') t.unmanagedStateAt = b.stateAt;
      if (typeof b.model === 'string') t.unmanagedModel = b.model;
      // {remote: {via, host, target}} as loomd's terminal.remote; null clears.
      if (b.remote === null) t.remote = undefined;
      else if (b.remote !== undefined) {
        const r = b.remote;
        if (!r || !['ssh', 'mosh', 'kubectl', 'docker'].includes(r.via) || typeof r.host !== 'string' || !r.host) fail(400, 'remote 需要 via（ssh/mosh/kubectl/docker）和 host');
        t.remote = { via: r.via, host: r.host, target: typeof r.target === 'string' ? r.target : r.host };
      }
      sendJSON(res, 200, term(t));
      return true;
    }
    if ((mm = p.match(/^\/__mock\/terminals\/([\w-]+)\/output$/)) && method === 'POST') { // raw output, as if the program wrote it
      const t = terminals.get(mm[1]);
      if (!t) fail(404, '终端不存在');
      const b = await readBody(req);
      // {repeat: n}: n back-to-back writes of data (1–1000), as a program that
      // prints the same frame n times.
      // {every: ms}: keep writing data from a timer in this process until a
      // call with every: 0, so the gaps do not depend on HTTP latency.
      const repeat = b.repeat === undefined ? 1 : b.repeat;
      if (!Number.isInteger(repeat) || repeat < 1 || repeat > 1000) fail(400, 'repeat 必须是 1–1000 的整数');
      if (b.every !== undefined && b.repeat !== undefined) fail(400, 'repeat 和 every 不能同时使用');
      if (b.every !== undefined) {
        const every = Number(b.every);
        if (!Number.isFinite(every) || every < 0) fail(400, 'every 必须是非负毫秒数');
        clearInterval(t.ticker);
        t.ticker = every > 0 ? setInterval(() => { if (t.alive && terminals.get(t.id) === t) m.termOut(t, String(b.data || '')); else clearInterval(t.ticker); }, every) : null;
        sendJSON(res, 200, { total: t.total, every });
        return true;
      }
      for (let i = 0; i < repeat; i++) m.termOut(t, String(b.data || ''));
      sendJSON(res, 200, { total: t.total });
      return true;
    }
    if ((mm = p.match(/^\/__mock\/agents\/([\w-]+)\/members$/)) && method === 'POST') {
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      const b = await readBody(req);
      if (!Array.isArray(b.members) || b.members.length > 40) fail(400, 'members 必须是最多 40 条成员摘要');
      const ids = new Set();
      for (const member of b.members) {
        if (!member || typeof member.id !== 'string' || !/^[\w-]+$/.test(member.id) || ids.has(member.id)) fail(400, '成员 id 必须唯一且只含字母、数字、下划线或连字符');
        ids.add(member.id);
      }
      const members = b.members.map((member) => ({ depth: 1, status: 'complete', cli: a.cli, now: '', started: new Date().toISOString(), ended: '',
        usage: { context: 1000, window: 200000, percent: 0, compactions: 0 }, changes: [], steps: [], process: [], dispatch: member.name || '', ...member }));
      a.members = [a.members[0], ...members];
      a.leader = true;
      bumpAgent(a.run);
      sendJSON(res, 200, { ok: true, count: members.length });
      return true;
    }
    if ((mm = p.match(/^\/__mock\/agents\/([\w-]+)\/member$/)) && method === 'POST') {
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      const b = await readBody(req);
      if (!['active', 'waiting', 'done', 'complete', 'pending', 'stopped'].includes(b.status)) fail(400, 'status 无效');
      let m = a.members[1];
      if (!m) {
        m = { id: 'child-' + randomBytes(2).toString('hex'), name: b.name || '子任务', depth: 1, status: b.status, cli: a.cli,
          now: '', started: new Date().toISOString(), ended: '', usage: { context: 1000, window: 200000, percent: 0, compactions: 0 }, changes: [], steps: [] };
        a.members.push(m);
      }
      m.status = b.status;
      m.ended = b.status === 'active' || b.status === 'waiting' || b.status === 'pending' ? '' : new Date().toISOString();
      m.now = b.now || m.now;
      bumpAgent(a.run);
      sendJSON(res, 200, { id: m.id, name: m.name, depth: m.depth, status: m.status, cli: m.cli, now: m.now, started: m.started, ended: m.ended, usage: m.usage, changes: m.changes.length, ask: false, steps: m.steps });
      return true;
    }
    // FT52-02 (internal/server/agent_tooldrift.go): the mock's Agents carry no launch record.
    if (p === '/api/agents/tool-drift' && method === 'GET') { sendJSON(res, 200, { switches: {}, agents: [] }); return true; }
    // FT13-01 「打断」 (internal/server/agent_interrupt.go): Esc only for a
    // working claude/codex run; the interrupted turn ends done(interrupted).
    if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/interrupt$/)) && method === 'POST') {
      const a = agents.get(mm[1]);
      if (!a) fail(404, '没有这个 Agent');
      if (a.engine !== 'claude' && a.engine !== 'codex') fail(409, '这个 CLI 的打断键还没有核对过，请在它的终端里打断');
      const v = stateView(a);
      const base = { run: a.run, ws: a.ws, held: 0 };
      if (v.state !== 'working') return sendJSON(res, 200, { ...base, sent: false, stopped: false, reason: 'not_working', state: v.state, interrupted: v.interrupted }) || true;
      const t = terminals.get(a.terminal);
      if (t) t.input = Buffer.concat([t.input, Buffer.from('\x1b')]);
      a.override = { state: 'done', upstream: false, interrupted: true };
      m.bumpAgent(a.run);
      return sendJSON(res, 200, { ...base, held: agentSummary(a).queued, sent: true, stopped: true, state: 'done', interrupted: true, turnStartedAt: v.stateStartedAt }) || true;
    }
    if (p === '/__mock/presence' && method === 'GET') { sendJSON(res, 200, presence); return true; }
    // FT84-01/FT87-01: extra lead changes (any path) and the run's commits.
    if ((mm = p.match(/^\/__mock\/agents\/([\w-]+)\/files$/)) && method === 'POST') {
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      const b = await readBody(req);
      for (const c of b.changes || []) a.members[0].changes.push({ kind: 'update', added: 1, removed: 0, edits: 1, at: new Date().toISOString(), ...c });
      if (b.commits) { a.commits = b.commits; a.commitsEarlier = !!b.earlier; }
      if (b.commitGroups) a.commitGroups = b.commitGroups; // FT175-01: a workspace-root lead, per repository
      if ('commitsError' in b) a.commitsError = b.commitsError; // loomd: commits.error when the reflog cannot be read
      m.bumpAgent(a.run);
      sendJSON(res, 200, { ok: true });
      return true;
    }
    if ((mm = p.match(/^\/__mock\/agents\/([\w-]+)\/state$/)) && method === 'POST') {
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      const b = await readBody(req);
      // reply: the finished turn's answer gist loomd puts on the card (FT61-01).
      if (b.reply !== undefined && typeof b.reply !== 'string') fail(400, 'reply 必须是字符串');
      // ask: the lead's question as loomd reports it; null clears. {text,
      // options} asks a new question (FT61-02); {at, changedSince} alone moves
      // the current one to that time with loomd's count (FT44-01).
      if (b.ask !== undefined && b.ask !== null) {
        const { text, options, at, changedSince, ...rest } = b.ask;
        const asks = text !== undefined || options !== undefined;
        if (Object.keys(rest).length) fail(400, 'ask 只接受 text、options、at、changedSince');
        if (asks && !(typeof text === 'string' && Array.isArray(options) && options.every((o) => typeof o === 'string'))) fail(400, 'ask 形状不对');
        if (at !== undefined && Number.isNaN(Date.parse(at))) fail(400, 'ask.at 不是时间');
        if (changedSince !== undefined && !(Number.isInteger(changedSince) && changedSince >= 0)) fail(400, 'ask.changedSince 必须是非负整数');
        if (!asks && at === undefined) fail(400, 'ask 要么带 text 和 options，要么带 at');
      }
      if (b.ask !== undefined) {
        const base = b.ask?.text !== undefined || !a.ask
          ? { questionID: 'mock-q-' + a.run + '-' + Date.now(), agent: '', kind: 'question', text: '要把 skip_time 默认值改成 5 吗？', options: ['改', '不改'], at: new Date().toISOString() }
          : a.ask;
        a.ask = b.ask ? { ...base, ...b.ask } : null;
      }
      // continueError: {status, reason} of loomd's errorContinueView.
      if (b.continueError !== undefined && !(['sent', 'needs-you', 'failed', 'quota', 'stopped'].includes(b.continueError?.status) && typeof b.continueError.reason === 'string')) fail(400, 'continueError 形状不对');
      a.override = b.state ? { state: b.state, upstream: !!b.upstream, interrupted: !!b.interrupted, quota: !!b.quota, quotaResetsAt: b.quotaResetsAt || '', failKind: b.failKind, failNote: b.failNote, resetsClock: b.resetsClock, error: b.error, resumeText: b.resumeText, continueError: b.continueError, ...(b.reply ? { reply: b.reply } : {}) } : null;
      // A new override is a new error identity (loomd keys claims by errorAt).
      if (a._st && b.state === 'error') a._st.state = null;
      m.bumpAgent(a.run);
      m.pumpQueue(a.run); // a settled card delivers its queue, as loomd's loop does
      sendJSON(res, 200, stateView(a));
      return true;
    }
    // Patch the waiting question's fields (index/count of a several-question
    // request, FT76-04); null removes a field.
    if ((mm = p.match(/^\/__mock\/agents\/([\w-]+)\/ask$/)) && method === 'POST') {
      const a = agents.get(mm[1]);
      if (!a?.ask) fail(404, '没有待答问题');
      for (const [k, v] of Object.entries(await readBody(req))) { if (v === null) delete a.ask[k]; else a.ask[k] = v; }
      m.bumpAgent(a.run);
      sendJSON(res, 200, a.ask);
      return true;
    }
    // v1.40 plan as loomd reports it ({items:[{text,status}], done, total}); null clears.
    if ((mm = p.match(/^\/__mock\/agents\/([\w-]+)\/plan$/)) && method === 'POST') {
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      const { plan } = await readBody(req);
      const okItem = (i) => i && typeof i.text === 'string' && ['pending', 'in_progress', 'done'].includes(i.status);
      // loomd: total/done count every step, items holds at most the first 50.
      if (plan !== null && !(plan && Array.isArray(plan.items) && plan.items.length <= 50 && plan.items.every(okItem) && Number.isInteger(plan.done) && Number.isInteger(plan.total)
        && plan.total >= plan.items.length && plan.done >= 0 && plan.done <= plan.total)) fail(400, 'plan 形状不对');
      a.plan = plan ? { ...plan, updated: new Date().toISOString() } : null;
      m.bumpAgent(a.run);
      sendJSON(res, 200, { plan: a.plan });
      return true;
    }
    if ((mm = p.match(/^\/__mock\/agents\/([\w-]+)\/fallback$/)) && method === 'POST') { // the lead's model_fallback record (FT150-01)
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      a.fallback = (await readBody(req)).fallback || null;
      m.bumpAgent(a.run);
      sendJSON(res, 200, {});
      return true;
    }
    // FT50-03: {path, cwd, items} as loomd records it after Argo confirmed
    // Claude's directory trust (internal/server/trust_notice.go).
    if ((mm = p.match(/^\/__mock\/agents\/([\w-]+)\/trust$/)) && method === 'POST') {
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      const b = await readBody(req);
      a.trustBroken = b.broken === true; // the record exists but cannot be read (loomd: card {broken:true}, GET 500)
      if (a.trustBroken) { m.bumpAgent(a.run); sendJSON(res, 200, { broken: true }); return true; }
      if (!Array.isArray(b.items) || !b.items.length) fail(400, 'items 必须是非空数组');
      a.trust = { path: String(b.path || ''), cwd: String(b.cwd || b.path || ''), at: new Date().toISOString(), items: b.items, seen: false };
      a.trustSeenCalls = 0;
      m.bumpAgent(a.run);
      sendJSON(res, 200, a.trust);
      return true;
    }
    if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/trust-notice$/)) && method === 'GET') {
      const a = agents.get(mm[1]);
      if (a?.trustBroken) fail(500, 'Agent 记录读取失败：/state/runs/x/trust-notice.json；文件原样保留，修好或从备份放回后自动恢复');
      if (!a?.trust) fail(404, '这个 Agent 没有目录信任提示');
      sendJSON(res, 200, a.trust);
      return true;
    }
    if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/trust-notice\/seen$/)) && method === 'POST') {
      const a = agents.get(mm[1]);
      if (!a?.trust) fail(404, '这个 Agent 没有目录信任提示');
      a.trust.seen = true;
      a.trustSeenCalls = (a.trustSeenCalls || 0) + 1;
      m.bumpAgent(a.run);
      sendJSON(res, 200, { ok: true });
      return true;
    }
    if ((mm = p.match(/^\/__mock\/agents\/([\w-]+)\/trust-seen$/)) && method === 'GET') {
      sendJSON(res, 200, { calls: agents.get(mm[1])?.trustSeenCalls || 0 });
      return true;
    }
    if ((mm = p.match(/^\/__mock\/agents\/([\w-]+)\/cache$/)) && method === 'POST') { // statusLine prompt_cache, as loomd's card carries it
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      const b = await readBody(req);
      a.members[0].usage = { ...a.members[0].usage, cache: b.cache || undefined };
      m.bumpAgent(a.run);
      sendJSON(res, 200, a.members[0].usage);
      return true;
    }
    // FT4-04: the launch's permission level as loomd derives it.
    if ((mm = p.match(/^\/__mock\/agents\/([\w-]+)\/permission$/)) && method === 'POST') {
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      const b = await readBody(req);
      a.permission = b.permission || '';
      a.permissionArgs = Array.isArray(b.args) ? b.args : [];
      a.permissionAllowed = Array.isArray(b.allowed) ? b.allowed : [];
      a.permissionFrom = b.from || 'profile';
      m.bumpAgent(a.run);
      sendJSON(res, 200, { ok: true });
      return true;
    }
    // FT4-01/03: a permission ask with its risk and the run's effects
    // (newest first), as loomd's teamView/agentCard carry them.
    if ((mm = p.match(/^\/__mock\/agents\/([\w-]+)\/effects$/)) && method === 'POST') {
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      const b = await readBody(req);
      if (b.ask !== undefined) a.ask = b.ask;
      a.effects = Array.isArray(b.effects) ? b.effects : [];
      m.bumpAgent(a.run);
      sendJSON(res, 200, { ok: true });
      return true;
    }
    if ((mm = p.match(/^\/__mock\/agents\/([\w-]+)\/usage$/)) && method === 'POST') { // the lead's context occupancy (FT7-02)
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      a.members[0].usage = { ...a.members[0].usage, ...(await readBody(req)) };
      m.bumpAgent(a.run);
      sendJSON(res, 200, a.members[0].usage);
      return true;
    }
    if ((mm = p.match(/^\/__mock\/agents\/([\w-]+)\/say$/)) && method === 'POST') { // transcript-only update
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      const b = await readBody(req);
      const lead = a.members[0];
      const nativeId = b.nativeId === null || b.nativeId === '' ? '' : (typeof b.nativeId === 'string' ? b.nativeId : `mock-${a.run}-m${++sayNo}`);
      const msg = { type: 'message', at: new Date().toISOString(), role: b.role === 'user' ? 'user' : 'assistant', text: String(b.text || '') };
      if (nativeId) msg.nativeId = nativeId;
      if (b.compact) msg.compact = true;
      if (b.tool) msg.tool = true;
      lead.process.push(msg);
      m.bumpAgent(a.run);
      sendJSON(res, 200, { process: lead.process });
      return true;
    }
    // loomd's redact.Text (internal/redact) for page text; the mock keeps one
    // of its rules. /__mock/redact {fail} makes it answer 500 like a loomd
    // that cannot redact.
    if (p === '/api/redact' && method === 'POST') {
      const b = await readBody(req);
      if (typeof b.text !== 'string') fail(400, '请求无效：需要 {text}');
      if (redactFail) fail(500, redactFail);
      const text = b.text.replace(/\bsk-[A-Za-z0-9_-]{16,}/g, '***');
      sendJSON(res, 200, { text, masked: text !== b.text });
      return true;
    }
    if (p === '/__mock/redact' && method === 'POST') { redactFail = (await readBody(req)).fail || ''; sendJSON(res, 200, {}); return true; }
    if ((mm = p.match(/^\/__mock\/agents\/([\w-]+)\/turn$/)) && method === 'POST') { // one trusted user prompt + its terminal boundary
      const a = agents.get(mm[1]);
      if (!a) fail(404, 'Agent 不存在');
      const b = await readBody(req);
      const t = terminals.get(a.terminal);
      if (!t) fail(409, 'Agent 的终端已关闭');
      const text = String(b.text || '');
      const nativeId = typeof b.nativeId === 'string' && b.nativeId ? b.nativeId : `mock-${a.run}-turn${++sayNo}`;
      const lead = a.members[0];
      lead.process.push({ type: 'message', at: new Date().toISOString(), role: 'user', text, nativeId });
      termOut(t, `\r\n\x1b[35m❯\x1b[0m ${text.replace(/\r?\n/g, '\r\n  ')}\r\n`);
      if (b.reply) termOut(t, String(b.reply).replace(/\r?\n/g, '\r\n') + '\r\n');
      m.bumpAgent(a.run);
      sendJSON(res, 200, { nativeId });
      return true;
    }
    if (p === '/__mock/ui/emit' && method === 'POST') { const b = await readBody(req); sendJSON(res, 200, emitUi(b)); return true; }
    if (p === '/__mock/ui/acks' && method === 'GET') { sendJSON(res, 200, uiAcks); return true; }
    return false;
  }

  function ws(req, conn, url) {
    const p = url.pathname;
    let mm;
    if ((mm = p.match(/^\/api\/terminals\/([\w-]+)\/io$/)) && url.searchParams.get('flow') === '1') {
      const t = terminals.get(mm[1]);
      if (!t) { conn.close(4004); return true; }
      flowIo(t, conn, url);
      return true;
    }
    return false;
  }
  // The "ui" feed of the window socket (mock-events.mjs).
  function uiFeed(conn, { ws }) {
    const w = workspaces().find((x) => x.id === ws);
    if (!w) { conn.close(4004); return; }
    if (!uiConns.has(w.id)) uiConns.set(w.id, new Set());
    uiConns.get(w.id).add(conn);
    conn.sendJSON({ type: 'hello', ackTimeoutMs: 10000 });
    // Client messages, like internal/uibus: only present and leave count.
    conn.on('text', (s) => { let m; try { m = JSON.parse(s); } catch { return; } if (m?.type === 'present' || m?.type === 'leave') presence.push(m.type); });
    conn.on('close', () => uiConns.get(w.id)?.delete(conn));
  }
  return { api, ws, uiFeed, capabilities, flowIo };
}
