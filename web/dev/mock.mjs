#!/usr/bin/env node
// Loom dev mock: implements the web-facing part of docs/api.md (v1 … v1.5,
// minus the endpoints v1.5 removed) on top of a real directory tree, so the
// web UI can be developed and tested without loomd. Node 22, no dependencies.
// Uses the git CLI for git facts (like loomd does).
//
//   node web/dev/mock.mjs --home /tmp/loom-home [--port 0] [--token HEX] [--fast]
//        [--vscode-tar /tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz | --vscode-dir <extracted dir>]
//
// With --vscode-tar/--vscode-dir it runs a real openvscode-server (Loom's own
// data dirs under --home, unix socket in a private temp dir) and reverse
// proxies /vscode/** (HTTP and WebSocket) to it; without, /vscode/ serves a
// tiny stand-in page. Prints `LOOM_MOCK {"port":..,"token":..,"url":..}` when ready.
// Mock-only debug routes live under /__mock/ and need auth like everything else.
import http from 'node:http';
import net from 'node:net';
import fs from 'node:fs';
import path from 'node:path';
import os from 'node:os';
import { randomBytes, timingSafeEqual, createHash } from 'node:crypto';
import { spawn, spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { acceptUpgrade, rejectUpgrade } from './ws.mjs';
import { createReviewMock } from './mock-review.mjs'; // bridge review/pickedAgent (web/docs/review.md)
import { createForkMock } from './mock-fork.mjs'; // v1.20 fork an agent
import { browserHttp, browserFeed } from './mock-browser.mjs'; // v1.8 browser pane: the "browser" feed
import { serveEvents } from './mock-events.mjs'; // GET /api/events: the window socket
import { installMisc } from './mock-misc.mjs'; // v1.10 web misc: flow io, agent states, tasks, ui events, paste-image
import { createUploadMock } from './mock-upload.mjs'; // v1.17 POST /api/upload (+ /api/paste-image alias) and /__mock/uploads
import { installExtra } from './mock-extra.mjs'; // v1.26–v1.34 routes the page calls (ports, quick commands, checkpoints, usage, …)
import { phoneHttp, macEventsWs } from './mock-phone.mjs'; // phone input and Mac activity

// ---------- config ----------
const args = Object.fromEntries(process.argv.slice(2).reduce((acc, a, i, all) => {
  if (a.startsWith('--')) acc.push([a.slice(2), all[i + 1] && !all[i + 1].startsWith('--') ? all[i + 1] : '1']);
  return acc;
}, []));
const HOME = fs.realpathSync(args.home || os.homedir());
const WEB = fs.realpathSync(args.web || process.env.LOOM_E2E_WEB_ROOT || path.join(path.dirname(fileURLToPath(import.meta.url)), '..'));
const TOKEN = args.token || randomBytes(32).toString('hex');
const CONFIG = path.join(HOME, '.config', 'loom');
const STATE = path.join(HOME, '.local', 'state', 'loom');
const WS_FILE = path.join(CONFIG, 'workspaces.json');
const STARTED = Date.now();
const CSP = "default-src 'self'; frame-src 'self'; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; connect-src 'self' ws://127.0.0.1:* ws://localhost:*";
const REPLAY = 1 << 20;
const FAST = !!args.fast;
let PORT = 0;

// ---------- small helpers ----------
class HttpError extends Error { constructor(status, msg) { super(msg); this.status = status; } }
const fail = (status, msg) => { throw new HttpError(status, msg); };
const id = (n = 8) => randomBytes(n).toString('hex');
const nowIso = () => new Date().toISOString();
// Child processes must not inherit the session of whatever terminal started
// the mock (Orca / VS Code integrated terminals export hook endpoints/tokens).
function cleanEnv(extra = {}) {
  const env = {};
  for (const [k, v] of Object.entries(process.env)) {
    if (/^(ORCA_|VSCODE_|ELECTRON_|TERM_PROGRAM|AGENTDESK_|LOOM_)/.test(k)) continue;
    if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY)$/.test(k)) continue;
    env[k] = v;
  }
  return { ...env, HOME, XDG_CONFIG_HOME: path.join(HOME, '.config'), XDG_CACHE_HOME: path.join(HOME, '.cache'), XDG_DATA_HOME: path.join(HOME, '.local', 'share'), XDG_STATE_HOME: path.join(HOME, '.local', 'state'), ...extra };
}
function git(cwd, argv, input) {
  const r = spawnSync('git', argv, { cwd, input, encoding: 'utf8', maxBuffer: 64 << 20, env: cleanEnv() });
  return { ok: r.status === 0, out: r.stdout || '', err: (r.stderr || '').trim(), status: r.status };
}
function within(p, root) { return p === root || p.startsWith(root.endsWith('/') ? root : root + '/'); }

// ---------- auth (docs/api.md 「Transport and auth」 + v1.1 cookie name) ----------
const tokenBuf = Buffer.from(TOKEN);
function tokenOk(t) {
  if (typeof t !== 'string') return false;
  const b = Buffer.from(t);
  return b.length === tokenBuf.length && timingSafeEqual(b, tokenBuf);
}
function cookieName(req) {
  const host = req.headers.host || '';
  const m = host.match(/:(\d+)$/);
  return m ? `loom_${m[1]}` : 'loom';
}
function cookieToken(req) {
  const want = cookieName(req);
  for (const part of (req.headers.cookie || '').split(';')) {
    const [k, ...v] = part.trim().split('=');
    if (k === want) return v.join('=');
  }
  return null;
}
// The cookie holds a browser session id, never the token (audit M2), and is
// only taken with the browser's fetch metadata for this origin (a WebSocket
// handshake may lack it). Changes and WebSockets also need the page key that
// the ?t= redirect hands over in its fragment (BG10-01).
const sessions = new Map(); // session id → {page, editor, media} keys (the editor's/media's are not the page's, SEC-L5)
function sessionId(req, ws) {
  const site = req.headers['sec-fetch-site'];
  if (site === undefined ? !ws : !['same-origin', 'none'].includes(site)) return null;
  const id = cookieToken(req);
  return typeof id === 'string' && sessions.has(id) ? id : null;
}
// The editor carries the key in its path instead: /vscode/~<page key>/… (BG27-01).
const VSCODE_KEYED = /^\/vscode\/~([^/]*)(\/.*)?$/;
function pageKeyOk(req, url, id, ws) {
  const key = isVscode(url) ? VSCODE_KEYED.exec(url.pathname)?.[1] : ws ? url.searchParams.get('pk') : req.headers['x-loom-session'];
  return typeof key === 'string' && key === sessions.get(id)?.[isVscode(url) ? 'editor' : 'page'];
}
function headerHas(value, token) {
  const want = token.toLowerCase();
  const list = Array.isArray(value) ? value : [value];
  return list.some((v) => String(v || '').split(',').some((part) => part.trim().toLowerCase() === want));
}
function singleSegmentBetween(p, prefix, suffix) {
  if (!p.startsWith(prefix) || !p.endsWith(suffix)) return false;
  const seg = p.slice(prefix.length, p.length - suffix.length);
  return !!seg && seg !== '.' && seg !== '..' && !seg.includes('/');
}
function mediaSubresourceAllowed(req) {
  if (req.method !== 'GET' && req.method !== 'HEAD') return false;
  const rawPath = String(req.url || '').split(/[?#]/, 1)[0];
  if (!rawPath || rawPath[0] !== '/' || /%(?:2f|5c|2e|00)/i.test(rawPath)) return false;
  let pathname;
  try { pathname = decodeURIComponent(rawPath); } catch { return false; }
  if (!pathname || pathname[0] !== '/' || (pathname.length > 1 && pathname.endsWith('/')) || path.posix.normalize(pathname) !== pathname || /[\\\x00]/.test(pathname)) return false;
  let leaf = pathname;
  if (pathname.startsWith('/api/hosts/')) {
    const tail = pathname.slice('/api/hosts/'.length);
    const slash = tail.indexOf('/');
    const hostSeg = slash >= 0 ? tail.slice(0, slash) : '';
    const rest = slash >= 0 ? tail.slice(slash + 1) : '';
    if (!hostSeg || hostSeg === '.' || hostSeg === '..' || !rest) return false;
    leaf = '/api/' + rest;
  }
  if (leaf === '/api/image' || leaf === '/api/artifact' || leaf === '/api/files/mermaid.js') return true;
  if (singleSegmentBetween(leaf, '/api/terminals/', '/chat/image') || singleSegmentBetween(leaf, '/api/checkpoints/', '/image')) return true;
  if (leaf === '/api/review/events' || leaf === '/api/cleanup/events') {
    return headerHas(req.headers.accept, 'text/event-stream');
  }
  return false;
}
function mediaKeyOk(url, id) {
  const mk = url.searchParams.get('mk');
  return typeof mk === 'string' && mk.length > 0 && mk === sessions.get(id)?.media;
}
function hostOk(req) {
  const host = req.headers.host || '';
  const name = host.startsWith('[') ? host.slice(0, host.indexOf(']') + 1) : host.split(':')[0];
  return ['127.0.0.1', 'localhost', '[::1]'].includes(name);
}
// Returns null when allowed, else [status, message].
function authorize(req, url, { ws = false, strictOrigin = false } = {}) {
  if (!hostOk(req)) return [403, 'Host 不是本机'];
  const bearer = (req.headers.authorization || '').match(/^Bearer (.+)$/)?.[1];
  const viaBearer = tokenOk(bearer);
  const session = viaBearer ? null : sessionId(req, ws);
  const keyed = !!session && pageKeyOk(req, url, session, ws);
  const origin = req.headers.origin;
  if (origin !== undefined && origin !== `http://${req.headers.host}`) return [403, 'Origin 不匹配'];
  if (strictOrigin && origin === undefined) return [403, '缺少 Origin'];
  if (session && isVscode(url) && !keyed) return [401, '缺少页面密钥'];
  // ?t= is only the token link (SEC-L5): no WebSocket or API request takes it.
  if (ws) return viaBearer || keyed ? null : [401, '需要访问口令'];
  if (['POST', 'PUT', 'DELETE', 'PATCH'].includes(req.method)) return viaBearer || keyed ? null : [401, session ? '缺少页面密钥' : '需要访问口令'];
  if (viaBearer) return null;
  if (!session) return [401, '需要访问口令'];
  if (url.pathname.startsWith('/api/')) {
    if (keyed) return null;
    if (mediaSubresourceAllowed(req) && mediaKeyOk(url, session)) return null;
    return [401, '缺少页面密钥'];
  }
  return null;
}

function absoluteDirectoryPath(p, what) {
  if (typeof p !== 'string' || !path.isAbsolute(p)) fail(400, `${what}必须是绝对路径`);
  return path.normalize(p).replace(/\/$/, '') || '/';
}
function resolveDirectory(p, what) {
  const selected = absoluteDirectoryPath(p, what);
  let stat;
  try { stat = fs.statSync(selected); } catch (e) { fail(400, `目录不可用：${selected}：${e.message}`); }
  if (!stat.isDirectory()) fail(400, `不是目录：${selected}`);
  return selected;
}

// ---------- workspaces ----------
let workspaces = [], projects = [], projectLayout = {groups: [], pinnedProjects: [], pinnedWorkspaces: []};
try {
  const saved = JSON.parse(fs.readFileSync(WS_FILE, 'utf8'));
  if (saved.version !== 3) throw new Error(`不支持的项目数据版本：${saved.version}；需要版本 3，旧文件保持原样`);
  workspaces = saved.workspaces || [];
  projects = saved.projects || [];
  projectLayout = {groups: saved.groups || [], pinnedProjects: saved.pinnedProjects || [], pinnedWorkspaces: saved.pinnedWorkspaces || []};
} catch (e) { if (e.code !== 'ENOENT') throw e; }
function saveWorkspaces(nextWorkspaces = workspaces, nextProjects = projects) {
  fs.mkdirSync(CONFIG, { recursive: true, mode: 0o700 });
  const temp = WS_FILE + '.tmp';
  try {
    fs.writeFileSync(temp, JSON.stringify({version: 3, projects: nextProjects, workspaces: nextWorkspaces, ...projectLayout}, null, 2), { mode: 0o600 });
    fs.renameSync(temp, WS_FILE);
  } finally { fs.rmSync(temp, {force: true}); }
  workspaces = nextWorkspaces; projects = nextProjects;
}
function projectOf(projectId) {
  const p = projects.find(p => p.id === projectId);
  if (!p) fail(404, '项目不存在');
  return p;
}
// Workspace create/update bodies are strict, like loomd's decodeStrict.
function rejectUnknown(body, known) {
  for (const key of Object.keys(body || {})) if (!known.includes(key)) fail(400, `请求无效：不支持的字段 ${key}`);
}
function cleanName(name) {
  if (typeof name !== 'string' || !name.trim() || [...name.trim()].length > 100 || /[\x00-\x1f\x7f]/.test(name)) fail(400, '名称不能为空、过长或包含控制字符');
  return name.trim();
}
function currentProjectLayout() {
  const projectIds = new Set(projects.map(p => p.id)), workspaceIds = new Set(workspaces.map(w => w.id));
  const claimed = new Set(), seen = new Set();
  const groups = projectLayout.groups.filter(g => g && g.id && !seen.has(g.id) && seen.add(g.id)).map(g => ({...g, projectIds: (g.projectIds || []).filter(id => projectIds.has(id) && !claimed.has(id) && claimed.add(id))}));
  const pinnedProjects = (projectLayout.pinnedProjects || []).filter((id, i, all) => projectIds.has(id) && all.indexOf(id) === i);
  return {groups, pinnedProjects, pinnedWorkspaces: projectLayout.pinnedWorkspaces.filter((id, i, all) => workspaceIds.has(id) && all.indexOf(id) === i)};
}
function saveProjectLayout(next) {
  projectLayout = {groups: next.groups || [], pinnedProjects: next.pinnedProjects || [], pinnedWorkspaces: next.pinnedWorkspaces || []};
  saveWorkspaces();
  return currentProjectLayout();
}
function detachLayoutProject(projectId) {
  projectLayout.groups = projectLayout.groups.map(g => ({...g, projectIds: (g.projectIds || []).filter(id => id !== projectId)}));
}
function gitHead(dir) {
  const b = git(dir, ['rev-parse', '--abbrev-ref', 'HEAD']);
  return b.ok ? b.out.trim() : null;
}
function rootName(p) {
  const base = path.basename(p), parent = path.basename(path.dirname(p));
  if (base === 'main') return parent;
  if (parent === 'worktrees') return path.basename(path.dirname(path.dirname(p)));
  if (parent.endsWith('-worktrees')) return parent.slice(0, -10);
  return base;
}
function manualRoot(p) {
  const top = git(p, ['rev-parse', '--show-toplevel']);
  if (!top.ok || path.resolve(top.out.trim()) !== path.resolve(p)) return { path: p, name: path.basename(p), kind: 'folder', repo: '', git: null };
  const gitDir = git(p, ['rev-parse', '--absolute-git-dir']).out.trim();
  const common = path.resolve(p, git(p, ['rev-parse', '--git-common-dir']).out.trim());
  const linked = path.resolve(gitDir) !== common;
  const primary = linked && path.basename(common) === '.git' ? path.dirname(common) : p;
  const hasWorktrees = fs.existsSync(path.join(common, 'worktrees'));
  const label = (linked || hasWorktrees) && path.basename(primary) === 'main' ? path.basename(path.dirname(primary)) : path.basename(primary);
  const worktree = linked ? path.basename(p) : undefined;
  return { path: p, name: label + (linked ? ' · ' + worktree : ''), kind: linked ? 'worktree' : hasWorktrees ? 'main' : 'repo', worktree, repo: primary, git: { branch: gitHead(p), dirty: null } };
}
function viewWorkspace(w) {
  const p = projectOf(w.projectId);
  const roots = p.roots.map(saved => {
    const branch = gitHead(saved.path);
    return {...saved, git: branch === null ? null : {branch, dirty: null}};
  });
  const tasks = [...new Set(roots.filter(r => r.kind === 'worktree' && r.worktree).map(r => r.worktree))].sort().map(name => ({ name, roots: roots.filter(r => r.kind === 'worktree' && r.worktree === name).map(r => r.path), retired: (p.hiddenTasks || []).includes(name), ...(p.taskRequirements?.[name] ? { requirement: p.taskRequirements[name] } : {}) }));
  const byPath = new Map(p.roots.map(r => [r.path, r.path]));
  const focus = Array.isArray(w.focus) ? w.focus.filter(path => byPath.has(path)) : [];
  return { id: w.id, projectId: w.projectId, name: w.name, path: p.path, focus, roots, tasks, updated: w.updated, details: wsDetails(w) };
}
function mockSameDir(a, b) {
  if (path.resolve(a) === path.resolve(b)) return true;
  try { return fs.realpathSync(a) === fs.realpathSync(b); } catch { return false; }
}
function mockProjectRoot(project, raw) {
  const selected = absoluteDirectoryPath(raw, '根目录');
  const root = project.roots.find(r => mockSameDir(r.path, selected));
  if (!root) fail(400, `目录未登记在项目中：${selected}`);
  return root;
}
function mockPathWithin(root, candidate) {
  if (!candidate) return false;
  const canonical = p => { try { return fs.realpathSync(p); } catch { return path.resolve(p); } };
  const r = canonical(root), c = canonical(candidate);
  return c === r || r === path.sep || c.startsWith(r + path.sep);
}
function mockProjectRootRemovalPlan(project, root) {
  const kept = project.roots.filter(r => r !== root), defaultRemoved = mockSameDir(project.path, root.path);
  const affected = workspaces.filter(w => w.projectId === project.id && (w.focus || []).includes(root.path));
  const tasks = [], taskIndex = new Map();
  for (const w of workspaces.filter(w => w.projectId === project.id)) {
    for (const task of viewWorkspace(w).tasks) for (const taskRoot of task.roots) {
      const derived = mockSameDir(taskRoot, root.path);
      if (!derived && !mockPathWithin(root.path, taskRoot)) continue;
      const key = task.name + '\0' + taskRoot;
      if (!taskIndex.has(key)) { taskIndex.set(key, tasks.length); tasks.push({name: task.name, path: taskRoot, context: 'task:' + task.name, retained: !derived || undefined, workspaces: []}); }
      if (derived) tasks[taskIndex.get(key)].retained = undefined;
      tasks[taskIndex.get(key)].workspaces.push({id: w.id, name: w.name});
    }
  }
  const active = [...terminals.values()].filter(t => t.alive && (mockPathWithin(root.path, t.cwd) || mockPathWithin(root.path, t.cwdNow)));
  const writers = [...new Set(active.map(t => t.title || t.id))].sort();
  const focus = workspaces.filter(w => w.projectId === project.id).map(w => ({id: w.id, focus: w.focus || []}));
  const token = createHash('sha256').update(JSON.stringify({project, focus, tasks, terminals: active.map(t => [t.id, t.cwd, t.cwdNow, t.context])})).digest('hex');
  return {
    projectId: project.id, path: root.path, context: 'root:' + root.path,
    defaultPath: project.path, nextDefaultPath: defaultRemoved ? (kept[0]?.path || '') : project.path,
    workspaces: affected.map(w => ({id: w.id, name: w.name, focus: w.focus.filter(p => p !== root.path)})),
    tasks, terminals: active.map(viewTerminal), writers, token,
  };
}
// WN: the list marker and the note/link validation mirror internal/workspace.
function wsDetails(w) {
  return { notes: typeof w.notes === 'string' && w.notes !== '', links: Array.isArray(w.links) ? w.links.length : 0 };
}
function cleanWsNote(text) {
  if (typeof text !== 'string') fail(400, '需要备注文字');
  const t = text.replace(/\r\n/g, '\n').trim();
  if ([...t].length > 20000) fail(400, `备注最多 20000 个字`);
  if (/[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f]/.test(t)) fail(400, '备注里有控制字符');
  return t;
}
function cleanWsLink(body) {
  rejectUnknown(body, ['kind', 'title', 'url']);
  if (!['requirement', 'mr', 'doc'].includes(body.kind)) fail(400, '链接类型必须是 requirement、mr 或 doc');
  const title = typeof body.title === 'string' ? body.title.trim() : '';
  if (!title || [...title].length > 100 || /[\u0000-\u001f\u007f]/.test(title)) fail(400, '链接标题为 1–100 个字');
  const url = typeof body.url === 'string' ? body.url.trim() : '';
  let u;
  try { u = new URL(url); } catch { fail(400, '链接需要是 http(s) 网址'); }
  if (!['http:', 'https:'].includes(u.protocol) || !u.host || url.length > 2000 || /[ \t\n\r\u0000-\u001f\u007f]/.test(url)) fail(400, '链接需要是 http(s) 网址');
  return { kind: body.kind, title, url };
}
function wsDetailsRevision(w) {
  return createHash('sha256').update(JSON.stringify({notes: w.notes || '', links: Array.isArray(w.links) ? w.links : []})).digest('hex');
}
function wsDetailsSnapshot(w) {
  return {text: w.notes || '', links: Array.isArray(w.links) ? w.links : [], revision: wsDetailsRevision(w), details: wsDetails(w)};
}
function wsDetailsBody(w) {
  return {ok: true, ...wsDetailsSnapshot(w)};
}
function wsDetailsMatch(req, res, w) {
  const revision = req.headers['if-match'];
  if (!revision) {
    sendJSON(res, 428, {error: '需要 If-Match 携带读取详情时返回的 revision；明确覆盖使用 If-Match: *', code: 'revision_required'});
    return false;
  }
  if (revision !== '*' && revision !== wsDetailsRevision(w)) {
    sendJSON(res, 409, {error: '工作区备注或链接在你打开后被修改，请载入最新或明确覆盖', code: 'details_changed', current: wsDetailsSnapshot(w)});
    return false;
  }
  return true;
}
const rootPaths = w => projectOf(w.projectId).roots.map(r => r.path);
const storedRoot = p => { const {git, ...root} = manualRoot(p); return root; };
function getWs(wsId) {
  const w = workspaces.find(x => x.id === wsId);
  if (!w) fail(404, '工作区不存在');
  return w;
}
// Repeated `roots=<path>` values preserve complete directory names.
function scopeRoots(w, param) {
  const all = rootPaths(w);
  if (!param.length) return all;
  const byClean = new Map(all.map(p => [path.resolve(p), p]));
  return [...new Set(param.map(p => {
    if (!p || !path.isAbsolute(p)) fail(403, `不是该工作区的根目录：${p}`);
    const stored = all.includes(p) ? p : byClean.get(path.resolve(p));
    if (!stored) fail(403, `不是该工作区的根目录：${p}`);
    return stored;
  }))];
}
const branchOk = (b) => typeof b === 'string' && b && !b.startsWith('-') && spawnSync('git', ['check-ref-format', '--branch', b]).status === 0;
function createWorktrees(roots, wt) {
  if (!branchOk(wt.branch)) fail(400, '分支名不合法');
  if (wt.base !== undefined && !branchOk(wt.base)) fail(400, '基线分支名不合法');
  for (const b of Object.values(wt.bases || {})) if (b && !branchOk(b)) fail(400, '基线分支名不合法');
  const done = [];
  const out = [];
  const rollback = () => {
    for (const d of done.reverse()) {
      git(d.repo, ['worktree', 'remove', '--force', d.dest]);
      if (d.newBranch) git(d.repo, ['branch', '-D', wt.branch]);
    }
  };
  for (const root of roots) {
    if (!git(root, ['rev-parse', '--show-toplevel']).ok) { out.push(root); continue; }
    const slug = wt.branch.replaceAll('/', '-');
    const dest = path.basename(root) === 'main' ? path.join(path.dirname(root), 'worktrees', slug) : `${root}-worktrees/${slug}`;
    if (fs.existsSync(dest)) { rollback(); fail(409, `目标目录已存在：${dest}`); }
    fs.mkdirSync(path.dirname(dest), { recursive: true });
    const exists = git(root, ['rev-parse', '--verify', '--quiet', `refs/heads/${wt.branch}`]).ok;
    const r = exists ? git(root, ['worktree', 'add', dest, wt.branch]) : git(root, ['worktree', 'add', '-b', wt.branch, dest, wt.bases?.[root] || wt.base || 'HEAD']);
    if (!r.ok) { rollback(); fail(400, `创建 worktree 失败（${path.basename(root)}）：${r.err}`); }
    done.push({ repo: root, dest, newBranch: !exists });
    out.push(fs.realpathSync(dest));
  }
  return out;
}
// ---------- path checks ----------
// Resolve symlinks and require the result inside one of the workspace roots.
const realRoots = w => rootPaths(w).flatMap(r => { try { return [fs.realpathSync(r)]; } catch { return []; } });
function resolveIn(w, p) {
  if (typeof p !== 'string' || !path.isAbsolute(p)) fail(400, '路径必须是绝对路径');
  const norm = path.resolve(p);
  let real;
  try { real = fs.realpathSync(norm); }
  catch {
    let dir = path.dirname(norm);
    while (!fs.existsSync(dir) && dir !== '/') dir = path.dirname(dir);
    const rd = fs.realpathSync(dir);
    if (!realRoots(w).some(r => within(rd, r))) fail(403, '路径不在工作区内');
    fail(404, '文件不存在');
  }
  const roots = realRoots(w);
  const root = roots.filter((r) => within(real, r)).sort((a, b) => b.length - a.length)[0];
  if (!root) fail(403, '路径不在工作区内');
  return { real, root };
}

// ---------- git ----------
function gitStatus(root) {
  const r = git(root, ['status', '--porcelain=v2', '-z', '--branch', '--untracked-files=all']);
  if (!r.ok) return null;
  const out = { root, branch: '', ahead: 0, behind: 0, unpushed: 0, files: [] };
  let upstream = false;
  const recs = r.out.split('\0');
  for (let i = 0; i < recs.length; i++) {
    const rec = recs[i];
    if (!rec) continue;
    if (rec.startsWith('# branch.head ')) out.branch = rec.slice(14);
    else if (rec.startsWith('# branch.upstream ')) upstream = true;
    else if (rec.startsWith('# branch.ab ')) { const [a, b] = rec.slice(12).split(' '); out.ahead = +a; out.behind = -b; }
    else if (rec.startsWith('? ')) out.files.push({ path: path.join(root, rec.slice(2)), status: '?', staged: false });
    else if (rec[0] === '1' || rec[0] === '2' || rec[0] === 'u') {
      const parts = rec.split(' ');
      const xy = parts[1];
      const nameIdx = rec[0] === '1' ? 8 : rec[0] === '2' ? 9 : 10;
      const p = parts.slice(nameIdx).join(' ');
      if (rec[0] === '2') i++;
      let st;
      if (rec[0] === 'u') st = 'U';
      else { const c = xy[1] !== '.' ? xy[1] : xy[0]; st = c === 'T' ? 'M' : c === 'C' ? 'A' : c; }
      out.files.push({ path: path.join(root, p), status: st, staged: rec[0] !== 'u' && xy[0] !== '.' && xy[1] === '.' });
    }
  }
  out.conflicts = out.files.filter((f) => f.status === 'U').length;
  const op = gitOperation(root);
  if (op) out.operation = op;
  // WF-18, same rule as loomd: ahead with an upstream, else HEAD's commits on
  // no remote-tracking branch (0 without remote refs).
  if (upstream) out.unpushed = out.ahead;
  else if (out.branch && out.branch !== '(detached)' && git(root, ['for-each-ref', '--count=1', 'refs/remotes/']).out.trim()) {
    out.unpushed = +git(root, ['rev-list', '--count', 'HEAD', '--not', '--remotes']).out.trim() || 0;
  }
  return out;
}

// BG35-01: gitx.PlanAbort — changes the abort discards that the operation
// itself does not touch.
function abortRoot(ws, root, kind) {
  if (!['rebase', 'merge', 'cherry-pick', 'revert', 'am'].includes(kind)) fail(400, '不支持的 git 操作');
  return scopeRoots(getWs(ws), [root])[0];
}
function abortPlan(root, op) {
  const list = (args) => git(root, ['-c', 'core.quotePath=false', ...args]).out.split('\0').filter(Boolean);
  const lost = list(op.kind === 'rebase' ? ['diff', '--name-only', '-z', 'HEAD'] : ['diff', '--cached', '--name-only', '-z', 'HEAD']);
  const head = { merge: 'HEAD...MERGE_HEAD', 'cherry-pick': 'CHERRY_PICK_HEAD', revert: 'REVERT_HEAD', rebase: 'REBASE_HEAD' }[op.kind];
  const own = !head ? [] : op.kind === 'merge' ? list(['diff', '--name-only', '-z', head]) : list(['diff', '--name-only', '-z', head + '^', head]);
  return { backup: [...new Set(lost)].filter((p) => !own.includes(p)), unstaged: op.kind === 'rebase' };
}

// FT30-01: the operation stopped half way, as gitx.ReadOperation reads it.
function gitOperation(root) {
  const r = git(root, ['rev-parse', '--absolute-git-dir']);
  if (!r.ok) return null;
  const dir = r.out.trim();
  const has = (n) => fs.existsSync(path.join(dir, n));
  const num = (n) => { try { return +fs.readFileSync(path.join(dir, n), 'utf8').trim() || 0; } catch { return 0; } };
  const progress = (kind, a, b) => ({ kind, ...(num(a) ? { step: num(a) } : {}), ...(num(b) ? { total: num(b) } : {}) });
  if (has('rebase-merge')) return progress('rebase', 'rebase-merge/msgnum', 'rebase-merge/end');
  if (has('rebase-apply')) return progress(has('rebase-apply/applying') ? 'am' : 'rebase', 'rebase-apply/next', 'rebase-apply/last');
  for (const [file, kind] of [['MERGE_HEAD', 'merge'], ['CHERRY_PICK_HEAD', 'cherry-pick'], ['REVERT_HEAD', 'revert']]) if (has(file)) return { kind };
  return null;
}

// ---------- watch: only {type:"git", root} pushes remain (v1.5) ----------
const watchSubs = new Map(); // root -> {conns:Set, watcher, timer}
function watchRoot(root, conn) {
  let s = watchSubs.get(root);
  if (!s) {
    s = { conns: new Set(), watcher: null, timer: null };
    const gd = git(root, ['rev-parse', '--absolute-git-dir']);
    if (gd.ok) {
      try {
        s.watcher = fs.watch(gd.out.trim(), (ev, name) => {
          if (name !== 'HEAD' && name !== 'index') return;
          clearTimeout(s.timer);
          s.timer = setTimeout(() => { for (const c of s.conns) c.sendJSON({ type: 'git', root }); }, 300);
        });
      } catch { /* not watchable */ }
    }
    watchSubs.set(root, s);
  }
  s.conns.add(conn);
  conn.on('close', () => {
    s.conns.delete(conn);
    if (!s.conns.size) { s.watcher?.close(); clearTimeout(s.timer); watchSubs.delete(root); } // release when unsubscribed
  });
}

// ---------- terminals (fake PTY host) ----------
const terminals = new Map();
const PROFILES = [
  { name: 'claude', engine: 'claude', command: 'claude', available: true, label: 'Claude Code' },
  { name: 'codex', engine: 'codex', command: 'codex', available: true, label: 'Codex' },
  { name: 'mycc', engine: 'claude', command: 'mycc', available: true, label: 'Kiro CC' },
  // FT8-03: a wrapper that hard-codes the bypass (like the real dscc) cannot take a lower level.
  { name: 'dscc', engine: 'claude', command: 'dscc', available: true, label: 'DSCC', fixedPermission: 'DSCC 启动时自带 --dangerously-skip-permissions，选低权限档不会生效；请换用 claude 或 codex 本身' },
  { name: 'gemcc', engine: 'claude', command: 'gemcc', available: true, label: 'Gemini CC' },
  { name: 'altcc', engine: 'claude', command: 'altcc', available: false, label: 'Doubao CC' },
  { name: 'traexcc', engine: 'claude', command: 'traexcc', available: true, label: 'traexcc' },
  { name: 'codex-alt', engine: 'codex', command: 'codex-alt', available: true, label: 'Codex Alt' },
  { name: 'traex', engine: 'other', command: 'traex', available: true, label: 'TraeX' },
  { name: 'gemini', engine: 'other', command: 'gemini', available: true, label: 'Gemini' },
];
const C = { reset: '\x1b[0m', green: '\x1b[32m', blue: '\x1b[34m', dim: '\x1b[2m', bold: '\x1b[1m', cyan: '\x1b[36m', yellow: '\x1b[33m', red: '\x1b[31m', magenta: '\x1b[35m' };

// The rail indexes only what the user actually sent. These are the harness
// user records the native providers exclude; unknown tags stay real.
const HARNESS_TAGS = new Set(['agent-message', 'bash-input', 'bash-stderr', 'bash-stdout', 'command-args', 'command-message', 'command-name',
  'cross-session-message', 'environment_context', 'fork-boilerplate', 'local-command-caveat', 'local-command-stderr', 'local-command-stdout',
  'mcp-polling-update', 'mcp-resource-update', 'send_user_message_question_reply', 'system-reminder', 'task-notification', 'teammate-message',
  'user-memory-input', 'user-prompt-submit-hook', 'user_instructions']);
const HARNESS_PREFIXES = ['<channel source=', '[request interrupted', 'a message arrived from ', 'another claude session sent a message',
  'no response requested.', 'caveat: the messages below were generated by the user while running local commands',
  'this session is being continued from a previous conversation'];
function harnessInjected(text) {
  const head = String(text || '').trimStart().slice(0, 256).toLowerCase();
  if (!head) return false;
  const m = head.match(/^<([a-z0-9_-]+)(?:[ >\t\n\r])/);
  if (m && HARNESS_TAGS.has(m[1])) return true;
  return HARNESS_PREFIXES.some((p) => head.startsWith(p));
}
function nativeUserTurns(a) {
  return (a.members[0]?.process || [])
    .filter((m) => m.type === 'message' && m.role === 'user' && m.nativeId && !m.tool && !m.compact && !harnessInjected(m.text))
    .map((m) => ({ nativeId: m.nativeId, at: m.at, text: m.text }));
}

function viewTerminal(t) {
  const v = { id: t.id, ws: t.ws, title: t.title, pinned: !!t.pinned, cwd: t.cwd, cwdNow: t.cwdNow, context: t.context, command: t.command, cols: t.cols, rows: t.rows,
    alive: t.alive, exitCode: t.exitCode, created: t.created };
  if (t.agent) {
    const a = agents.get(t.agent.run);
    v.agent = { run: t.agent.run, profile: t.agent.profile, engine: t.agent.engine, created: a?.created || t.created, status: a?.status || 'unknown', ask: a?.ask || null, ...(a?.fork ? { fork: a.fork.run } : {}) };
  }
  return v;
}
function termOut(t, s) {
  const b = Buffer.from(s, 'utf8');
  t.total = (t.total || 0) + b.length; // stream offset (v1.10 snapshot/since)
  t.buffer = Buffer.concat([t.buffer, b]);
  if (t.buffer.length > REPLAY) t.buffer = t.buffer.subarray(t.buffer.length - REPLAY);
  for (const c of t.conns) c.sendBinary(b);
}
function setTitle(t, title) {
  t.title = title;
  for (const c of t.conns) c.sendJSON({ type: 'title', title });
  if (t.agent) bumpAgent(t.agent.run);
}
const tilde = (p) => (p.startsWith(HOME) ? '~' + p.slice(HOME.length) : p);
function prompt(t) {
  if (t.agent) return termOut(t, `\r\n${C.magenta}❯${C.reset} `);
  termOut(t, `${C.green}${C.bold}${os.userInfo().username}@mock${C.reset}:${C.blue}${tilde(t.cwdNow)}${C.reset}$ `);
}
function createTerminal(w, { cwd, command, cols, rows, title, agent, context }) {
  const { real } = resolveIn(w, cwd || projectOf(w.projectId).path);
  if (!fs.statSync(real).isDirectory()) fail(400, 'cwd 必须是目录');
  if (context !== undefined && (typeof context !== 'string' || context.length > 4096)) fail(400, 'context 必须是字符串');
  const autoTitle = title || (agent ? agent.label : `bash — ${rootName(real)}`);
  const t = { id: id(6), ws: w.id, cwd: real, cwdNow: real, context: context || '', command: command || ['/bin/bash', '-l'], cols: cols | 0 || 80, rows: rows | 0 || 24,
    title: autoTitle, autoTitle, pinned: !!title, alive: true, exitCode: null,
    created: nowIso(), buffer: Buffer.alloc(0), conns: new Set(), line: '', paste: null, input: Buffer.alloc(0), agent: agent || null };
  terminals.set(t.id, t);
  if (agent) {
    // real agent CLIs (Claude Code, Codex) turn on bracketed paste
    termOut(t, `\x1b[?2004h${C.bold}${C.yellow}✻${C.reset} ${C.bold}${agent.label}${C.reset} ${C.dim}(mock agent · ${agent.run})${C.reset}\r\n${C.dim}  cwd: ${tilde(t.cwd)}${C.reset}\r\n`);
  }
  prompt(t);
  return t;
}
function endTerminal(t, code) {
  if (!t.alive) return;
  t.alive = false; t.exitCode = code;
  for (const c of t.conns) c.sendJSON({ type: 'exit', code });
  if (t.agent) { const a = agents.get(t.agent.run); if (a) { a.status = 'stopped'; clearTimers(a); bumpAgent(a.run); } }
}
function runLine(t, line) {
  termOut(t, '\r\n');
  if (t.agent) return agentInput(t, line);
  const [cmd, ...rest] = line.trim().split(/\s+/);
  const argStr = line.trim().slice(cmd?.length || 0).trim();
  switch (cmd) {
    case undefined: case '': break;
    case 'echo': termOut(t, argStr.replace(/^(['"])(.*)\1$/, '$2') + '\r\n'); break;
    case 'pwd': termOut(t, t.cwdNow + '\r\n'); break;
    case 'ls': {
      try {
        const names = fs.readdirSync(t.cwdNow, { withFileTypes: true }).filter((e) => !e.name.startsWith('.'))
          .map((e) => (e.isDirectory() ? `${C.blue}${e.name}/${C.reset}` : e.name));
        termOut(t, names.join('  ') + '\r\n');
      } catch (e) { termOut(t, `ls: ${e.message}\r\n`); }
      break;
    }
    case 'cd': {
      const dest = path.resolve(t.cwdNow, rest[0] || HOME);
      try { if (fs.statSync(dest).isDirectory()) t.cwdNow = fs.realpathSync(dest); else termOut(t, `cd: 不是目录: ${rest[0]}\r\n`); }
      catch { termOut(t, `cd: 没有那个目录: ${rest[0]}\r\n`); }
      break;
    }
    case 'bp': termOut(t, rest[0] === 'off' ? '\x1b[?2004l' : '\x1b[?2004h'); break; // toggle bracketed paste like readline does
    case 'flood': { // v1.7 output flood check: `flood <MiB>`
      const mib = Math.min(Number(rest[0]) || 8, 64);
      const line = 'x'.repeat(99) + '\r\n';
      const chunk = line.repeat(640); // ~64 KiB
      let left = Math.ceil((mib << 20) / chunk.length);
      const pump = () => { if (!t.alive || left-- <= 0) { termOut(t, 'flood done\r\n'); prompt(t); return; } termOut(t, chunk); setImmediate(pump); };
      pump();
      return;
    }
    case 'clear': termOut(t, '\x1b[H\x1b[2J'); break;
    case 'exit': endTerminal(t, Number(rest[0]) || 0); termOut(t, '\r\n[进程已退出]\r\n'); return;
    case 'help': termOut(t, 'mock shell: echo pwd ls cd bp clear flood links exit\r\n'); break;
    case 'links': {
      // Synthetic terminal-link fixture: one bare URL, one OSC 8 link with a
      // Chinese label, one long wrapped OSC 8 link, and an ordinary path.
      // Percent escapes and query/fragment stay byte-for-byte in the target.
      termOut(t, 'BARE https://example.test/a%20b?x=%2F%25&y=1#frag%2F\r\n');
      termOut(t, 'LONG https://example.test/' + 'seg%2F'.repeat(14) + '?q=%2F#f%2F\r\n');
      termOut(t, 'OSC \x1b]8;;https://example.test/osc%2Ftarget?q=%2F#z\x1b\\中文链接\x1b]8;;\x1b\\\r\n');
      termOut(t, 'UNSAFE \x1b]8;;javascript:alert(1)\x1b\\坏链接\x1b]8;;\x1b\\\r\n');
      termOut(t, 'UPPER \x1b]8;;HTTP://Example.TEST/UP%2F?x=%2F#F\x1b\\大写目标\x1b]8;;\x1b\\\r\n');
      termOut(t, 'UPBARE HTTP://Example.TEST/Bare%2F?x=%2F#F\r\n');
      termOut(t, 'WRAP \x1b]8;;https://example.test/wrap?x=%2F&y=%25\x1b\\' + '长标签'.repeat(80) + '\x1b]8;;\x1b\\\r\n');
      termOut(t, 'PATH cmd/server/main.go:1\r\n');
      break;
    }
    default: termOut(t, `mock-shell: 未找到命令: ${cmd}\r\n`);
  }
  prompt(t);
}
function termInput(t, data) {
  t.input = Buffer.concat([t.input, Buffer.from(data)]);
  if (!t.alive) return;
  let s = Buffer.from(data).toString('utf8');
  while (s.length) {
    if (t.paste !== null) {
      const end = s.indexOf('\x1b[201~');
      if (end < 0) { t.paste += s; s = ''; break; }
      t.paste += s.slice(0, end); s = s.slice(end + 6);
      const pasted = t.paste; t.paste = null;
      t.line += pasted;
      termOut(t, pasted.replace(/\r?\n/g, '\r\n'));
      continue;
    }
    if (s.startsWith('\x1b[200~')) { t.paste = ''; s = s.slice(6); continue; }
    const ch = s[0];
    if (ch === '\x1b') { const m = s.match(/^\x1b(\[[0-9;?]*[ -/]*[@-~]|O.|.)/); s = s.slice(m ? m[0].length : 1); continue; }
    s = s.slice(1);
    // Like the real CLIs' question dialogs (WF-09): a number key picks that
    // option at once.
    const ask = t.agent && !t.line && agents.get(t.agent.run)?.ask;
    if (ask?.options?.length && ch >= '1' && ch <= String(Math.min(9, ask.options.length))) { termOut(t, '\r\n'); agentInput(t, ask.options[ch - 1]); continue; }
    if (ch === '\r') { const line = t.line; t.line = ''; runLine(t, line); }
    else if (ch === '\x7f' || ch === '\b') { if (t.line) { t.line = [...t.line].slice(0, -1).join(''); termOut(t, '\b \b'); } }
    else if (ch === '\x03') { t.line = ''; termOut(t, '^C\r\n'); prompt(t); }
    else if (ch === '\x04') { if (!t.line) { endTerminal(t, 0); termOut(t, '\r\n[进程已退出]\r\n'); return; } }
    else if (ch === '\x0c') { termOut(t, '\x1b[H\x1b[2J'); prompt(t); termOut(t, t.line); }
    else if (ch >= ' ' || ch === '\t' || ch === '\n') { t.line += ch; termOut(t, ch === '\n' ? '\r\n' : ch); }
  }
}

// ---------- agents (simulated teams) ----------
const agents = new Map(); // run -> agent state
const agentSubs = new Set(); // "agents" feed subscriptions (every workspace, OR-014)
function clearTimers(a) { for (const tm of a.timers) clearTimeout(tm); a.timers = []; }
function bumpAgent(run) {
  const a = agents.get(run);
  if (!a) return;
  a.revision++; a.updated = nowIso();
  for (const c of agentSubs) c.sendJSON({ run, ws: a.ws, revision: a.revision });
}
function step(m, text) { m.now = text; m.steps.push({ at: nowIso(), role: 'step', text }); m.process.push({ type: 'step', at: nowIso(), text }); }
let saySeq = 0;
// Native identities mirror loomd's process items, so the web rail indexes
// real message entries instead of guessing them from terminal output.
function say(m, role, text) { m.process.push({ type: 'message', at: nowIso(), role, text, nativeId: `${m.id}-m${++saySeq}` }); }
function change(a, m, file, kind, added, removed) {
  const c = { path: file, kind, added, removed, edits: 1, at: nowIso() };
  const prev = m.changes.findIndex((x) => x.path === file);
  if (prev >= 0) { c.edits = m.changes[prev].edits + 1; c.added += m.changes[prev].added; c.removed += m.changes[prev].removed; m.changes.splice(prev, 1); }
  m.changes.unshift(c);
}
function listFiles(root) {
  const r = git(root, ['ls-files', '-co', '--exclude-standard', '-z']);
  if (r.ok) return r.out.split('\0').filter(Boolean).map((f) => path.join(root, f));
  return [];
}
const editable = (dir) => listFiles(dir).filter((f) => /\.(go|js|ts|md|py)$/.test(f));
function startAgent(w, cwd, profile, context, fork = null) {
  const p = PROFILES.find((x) => x.name === profile);
  if (!p) fail(400, '未知的 Agent 配置');
  if (!p.available) fail(400, `${p.label} 在开发机上不可用`);
  // cli_more 缺口 6: another engine is an Agent run too, like loomd.
  const run = 'run-' + id(4);
  const t = createTerminal(w, { cwd, command: [p.command], context, agent: { run, profile: p.name, engine: p.engine, label: p.label } });
  // A freshly launched CLI is idle (it can take a prompt), not working.
  const lead = { id: 'sess-' + run, name: p.label, depth: 0, cli: p.name, status: 'complete', now: '等待任务', started: nowIso(), ended: nowIso(), steps: [], process: [], changes: [], dispatch: '', usage: { context: 12000, window: 200000, percent: 6, compactions: 0, ...(p.engine === 'claude' ? { model: 'claude-opus-4-1' } : {}) } };
  const a = { run, ws: w.id, terminal: t.id, profile: p.name, engine: p.engine, cli: p.name, label: p.label, status: 'complete', ask: null,
    revision: 1, created: t.created, updated: nowIso(), started: nowIso(), cwd: t.cwd, members: [lead], tasks: [], timers: [], title: '', autoTitle: '', fork };
  agents.set(run, a);
  bumpAgent(run);
  return t;
}
// The fake agent CLI: the first line becomes the task title; it then spins up a
// sub agent, edits a real file in its cwd and asks the user a question.
function agentInput(t, line) {
  const a = agents.get(t.agent.run);
  const text = line.trim();
  if (!text) return prompt(t);
  const lead = a.members[0];
  say(lead, 'user', text);
  if (a.ask) {
    termOut(t, `${C.cyan}●${C.reset} 收到回答：${text.replace(/\r?\n/g, '\r\n  ')}\r\n`);
    a.ask = null; a.status = 'active'; lead.status = 'active';
    step(lead, '根据回答继续修改');
    bumpAgent(a.run);
    a.timers.push(setTimeout(() => {
      const files = editable(a.cwd);
      const second = files[1] || files[0];
      if (second) {
        try { fs.appendFileSync(second, '\n// loom mock agent follow-up\n'); } catch { /* ignore */ }
        change(a, lead, second, 'update', 1, 0);
        step(lead, `修改 ${path.basename(second)}`);
        termOut(t, `${C.yellow}●${C.reset} Update(${path.relative(a.cwd, second)})\r\n`);
      }
      a.status = 'complete'; lead.status = 'complete'; lead.ended = nowIso(); step(lead, '任务完成');
      say(lead, 'assistant', '已完成全部修改。');
      termOut(t, `${C.green}●${C.reset} 任务完成\r\n`); prompt(t); bumpAgent(a.run); pumpQueue(a.run);
    }, FAST ? 300 : 1500));
    return;
  }
  if (!a.autoTitle) { a.autoTitle = text.split('\n')[0].slice(0, 60); if (!a.title) setTitle(t, a.autoTitle); }
  // latestTitle mirrors internal/server latestTitle (FT67-03): the newest instruction's title.
  a.latestTitle = text.split('\n')[0].slice(0, 60);
  termOut(t, `${C.cyan}●${C.reset} 正在处理：${text.replace(/\r?\n/g, '\r\n  ')}\r\n`);
  step(lead, `阅读需求：${text.slice(0, 40)}`);
  bumpAgent(a.run);
  const d = FAST ? 150 : 1200;
  const file = editable(a.cwd)[0] || path.join(a.cwd, 'NOTES.md');
  a.timers.push(setTimeout(() => {
    const m = { id: 'm-' + id(3), name: 'explorer', depth: 1, cli: a.cli, status: 'active', now: '', started: nowIso(), ended: null, steps: [], process: [], changes: [], dispatch: `调研：${text}`, usage: { context: 3000, window: 200000, percent: 1, compactions: 0 } };
    say(m, 'user', m.dispatch);
    step(m, `Read ${path.relative(a.cwd, file)}`);
    a.members.push(m);
    step(lead, '派出子 Agent explorer');
    a.tasks.push({ id: 't1', title: '调研相关代码', status: 'active', owner: m.id });
    termOut(t, `${C.dim}  ⎿ 子 Agent explorer 已启动${C.reset}\r\n`);
    bumpAgent(a.run);
  }, d));
  a.timers.push(setTimeout(() => {
    // The explorer this turn pushed, not the first one: several prompts on
    // the same Agent accumulate members, and a stale active child would keep
    // the sidebar spinner on after the lead asked its question.
    const m = a.members[a.members.length - 1];
    step(m, `Edit ${path.relative(a.cwd, file)}`);
    say(m, 'assistant', `在 ${path.basename(file)} 末尾加了一行说明。`);
    try { fs.appendFileSync(file, `\n// loom mock agent: ${text.slice(0, 40).replace(/\n/g, ' ')}\n`); } catch { /* ignore */ }
    change(a, m, file, 'update', 1, 0);
    change(a, lead, file, 'update', 1, 0);
    m.status = 'complete'; m.ended = nowIso();
    a.tasks[0].status = 'complete';
    step(lead, `修改 ${path.basename(file)}`);
    termOut(t, `${C.yellow}●${C.reset} Update(${path.relative(a.cwd, file)})\r\n`);
    bumpAgent(a.run);
  }, d * 2));
  a.timers.push(setTimeout(() => {
    a.status = 'waiting'; lead.status = 'waiting';
    a.ask = { questionID: 'mock-q-' + a.run, agent: '', kind: 'question', text: '要把同样的改动也应用到其他仓库吗？', options: ['是', '否'], optionNotes: ['把这次改动同步到 web 和 tools', ''], at: nowIso() };
    step(lead, '等待用户回答');
    termOut(t, `\r\n${C.yellow}?${C.reset} ${a.ask.text} ${C.dim}(是/否)${C.reset}`);
    prompt(t);
    bumpAgent(a.run);
  }, d * 3));
}
// Card state as loomd derives it (internal/agent/state): the overview and the
// badge count these, not the raw status.
const MOCK_STATE = { waiting: ['waiting', '等你回答', 4], error: ['error', '出错', 3], complete: ['done', '已完成', 2], active: ['working', '运行中', 1] };
function agentSummary(a) {
  const [state, stateText, attention] = MOCK_STATE[a.status] || ['done', '空闲', 0];
  return { state, stateText, attention, run: a.run, ws: a.ws, context: terminals.get(a.terminal)?.context || '', terminal: a.terminal, profile: a.profile, engine: a.engine, status: a.status, title: a.title || a.autoTitle || a.label, latestTitle: a.latestTitle || '',
    ...(a.leader ? { leader: true } : {}),
    // loomd's card carries the lead's usage (agentCard.Usage) too.
    activity: a.members[0].now, ask: a.ask, usage: a.members[0].usage, members: a.members.slice(1).map(memberView), tasks: a.tasks.length, created: a.created, updated: a.updated, queued: queueItems(a.run).length,
    // FT4-04: the launch's permission level (absent for engines without one).
    ...(a.permission ? { permission: a.permission, permissionArgs: a.permissionArgs || [], permissionFrom: a.permissionFrom || 'profile', ...(a.permissionAllowed?.length ? { permissionAllowed: a.permissionAllowed } : {}) } : {}),
    // FT4-03 (agent_view.go summarize): the latest three destructive effects.
    ...((a.effects || []).some((e) => e.kind === 'destructive') ? { risky: (a.effects || []).filter((e) => e.kind === 'destructive').slice(0, 3) } : {}),
    ...(a.fork ? { fork: { run: a.fork.run, title: agents.get(a.fork.run)?.title || a.fork.title } } : {}),
    ...(a.plan ? { plan: a.plan } : {}),
    ...(a.trustBroken ? { trustNotice: { broken: true } } : a.trust && !a.trust.seen ? { trustNotice: trustCounts(a.trust) } : {}),
    ...(a.cleared ? { cleared: a.cleared } : {}) };
}
// FT50-03 card summary of an unseen trust notice (internal/server/trust_notice.go counts).
function trustCounts(n) {
  const key = { hook: 'hooks', mcp: 'mcp', plugin: 'plugins', command: 'commands', env: 'env', permission: 'permissions' };
  const c = {};
  for (const it of n.items) { const k = key[it.kind] || 'unread'; c[k] = (c[k] || 0) + 1; }
  return c;
}

// ---------- v1.22 #6: message queue (mirrors internal/server/queue.go) ----------
const agentLoose = new Map(); // run -> /api/review/agent-loose answer (FT174-02)
const agentRepos = new Map(); // run -> /api/review/agent-repos list (FT174-01)
const sentSums = new Map(); // run -> /api/review/sent answer (FT71-03)
const agentQueues = new Map(); // run -> [{id, text, submit, source, created}]
const queueClean = (s) => String(s ?? '').replace(/\r\n?/g, '\n').replace(/[\u0000-\u0008\u000b-\u001f\u007f-\u009f]/g, '');
const queueItems = (run) => agentQueues.get(run) || [];
const queueState = (a) => {
  // loomd holds the queue on the card state; a test override is that state.
  if (a?.override?.state) return a.override.state;
  const s = a?.status;
  return s === 'waiting' ? 'waiting' : s === 'active' || s === 'pending' ? 'working' : s === 'error' ? 'error' : 'done';
};
function terminalHold(a) {
  if (!a) return 'Agent 不存在';
  const t = terminals.get(a.terminal);
  if (!t) return 'Agent 的终端已关闭';
  if (!t.alive) return 'Agent 的终端已退出';
  return '';
}
function queueHold(a) {
  const hard = terminalHold(a);
  if (hard) return hard;
  const s = queueState(a);
  if (s === 'working') return 'Agent 正在工作，完成后按顺序送达';
  if (s === 'waiting') return 'Agent 在等你回答，回答后它继续工作，完成后再送达';
  if (s === 'error') return 'Agent 出错停下了，点「立即发送」或「续跑」';
  return '';
}
function queueView(run) {
  const items = queueItems(run).slice();
  return { run, state: queueState(agents.get(run)), hold: items.length ? queueHold(agents.get(run)) : '', items };
}
function pasteInto(t, it) { termInput(t, Buffer.from('\x1b[200~' + it.text + '\x1b[201~' + (it.submit ? '\r' : ''), 'utf8')); }
// Send every queued message up to and including the first with Enter.
function pumpQueue(run) {
  const a = agents.get(run), t = a && terminals.get(a.terminal);
  if (!t || !t.alive || queueHold(a)) return 0;
  const q = queueItems(run);
  let n = 0;
  while (q.length) {
    const it = q.shift();
    pasteInto(t, it);
    n++;
    if (it.submit) break;
  }
  if (n) bumpAgent(run);
  return n;
}
function queueItem(text, submit, source) { return { id: id(6), text, submit: !!submit, source: source || undefined, created: nowIso() }; }
function memberView(m) {
  return { id: m.id, name: m.name, depth: m.depth, status: m.status, cli: m.cli, now: m.now, started: m.started, ended: m.ended,
    usage: m.usage, changes: m.changes.length, ask: false, steps: m.steps,
    ...(m.task ? { task: m.task } : {}), ...(m.parentId !== undefined ? { parentId: m.parentId } : {}),
    ...(m.role ? { role: m.role } : {}), ...(m.model ? { model: m.model } : {}),
    ...(m.profile ? { profile: m.profile } : {}), ...(m.engine ? { engine: m.engine } : {}),
    ...(m.activity ? { activity: m.activity } : {}) };
}
// FT84-01 like loomd's scopePaths: in the run's checkout or not, and whether
// HEAD has the file (the mock's agents work in one git checkout).
function scoped(a, c) {
  let dir = path.dirname(c.path);
  while (!fs.existsSync(dir) && dir !== '/') dir = path.dirname(dir);
  const top = git(dir, ['rev-parse', '--show-toplevel']);
  if (!top.ok) return { ...c, scope: 'outside', head: false };
  const root = top.out.trim(), checkout = git(a.cwd, ['rev-parse', '--show-toplevel']).out.trim();
  return { ...c, scope: root === checkout ? 'checkout' : 'repo', head: git(root, ['cat-file', '-e', 'HEAD:' + path.relative(root, c.path)]).ok };
}
function agentView(a) {
  const lead = a.members[0];
  const files = new Map();
  for (const m of a.members) for (const c of m.changes) {
    const f = files.get(c.path) || { path: c.path, rel: path.relative(a.cwd, c.path), kind: c.kind, added: 0, removed: 0, owners: [], at: c.at };
    f.added = Math.max(f.added, c.added); f.removed = Math.max(f.removed, c.removed);
    // Mirror loomd's fileView.At: the latest edit wins.
    if (c.at && (!f.at || c.at > f.at)) f.at = c.at;
    if (!f.owners.some((o) => o.id === m.id)) f.owners.push({ id: m.id, name: m.name, cli: m.cli });
    if (c.savedAt) f.savedAt = c.savedAt; // FT50-02: loomd's user save after the run started
    files.set(c.path, f);
  }
  return { process: lead.process || [], userTurns: nativeUserTurns(a), run: a.run, terminal: a.terminal, ws: a.ws, cwd: a.cwd,
    id: lead.id, title: a.title || a.autoTitle || a.label, latestTitle: a.latestTitle || '', engine: a.engine, profile: a.profile, cli: a.cli,
    ...(a.leader ? { leader: true } : {}),
    status: a.status, started: a.started, ended: lead.ended, seen: a.updated, usage: lead.usage, now: lead.now,
    steps: lead.steps || [], members: a.members.slice(1).map(memberView), tasks: a.tasks,
    done: a.tasks.filter((t) => t.status === 'complete').length, files: files.size,
    changes: [...files.values()].map((c) => scoped(a, c)), conflicts: [], overlaps: [],
    commits: a.commitGroups ? { repo: '', items: [], groups: a.commitGroups } : a.commits || a.commitsError ? { repo: a.cwd, items: a.commits || [], earlier: !!a.commitsEarlier, ...(a.commitsError ? { error: a.commitsError } : {}) } : undefined,
    asks: a.ask ? [{ run: a.run, agent: '', name: lead.name, ...a.ask }] : [], effects: a.effects || [], warnings: [],
    ...(a.env ? { env: a.env } : {}),
    fallback: a.fallback || undefined, ...(a.cleared ? { cleared: a.cleared } : {}), revision: String(a.revision), updated: a.updated, ...(a.plan ? { plan: a.plan } : {}) };
}

// ---------- code index status (v1.2; the mock only simulates progress) ----------
const indexState = new Map(); // root -> {total, symbols, t0}
function indexStatus(root) {
  let s = indexState.get(root);
  if (!s) { const total = listFiles(root).length; s = { total, symbols: total * 7, t0: Date.now() }; indexState.set(root, s); }
  const span = FAST ? 600 : 3000;
  const k = Math.min(1, (Date.now() - s.t0) / span);
  const done = Math.round(s.total * k);
  const ready = k >= 1;
  return { root, state: ready ? 'ready' : 'indexing', files: done, symbols: Math.round(s.symbols * k), done, total: s.total, updated: nowIso(), ms: ready ? span : Date.now() - s.t0 };
}

// ---------- VS Code (v1.5): url, server, reverse proxy ----------
const VSC_VERSION = 'v1.109.5';
const VSC_SHA = { x64: 'b433bf4f0227321a7014d8460d10a8f958adc0f45aa79bd889e84e65e8f88363', arm64: '36d9c14036489b63de84ebace837fcacf7e60e669a0dc715802c5443684ea4dc' };
const REAL_VSCODE = !!(args['vscode-tar'] || args['vscode-dir']);
const NO_EDITOR = !!args['no-editor'];
const tmpDirs = [];
let vsc = null; // {proc, sock, ready}
const vscodeTargets = new Map(); // "folder:<p>" | "workspace:<file>" -> {ws, context, folders, workspaceFile, window}
let mockWindowSeq = 0;
let mockConnectionSeq = 0;
function vscodeHome() {
  if (args['vscode-dir']) return fs.realpathSync(args['vscode-dir']);
  const tar = args['vscode-tar'];
  const arch = os.arch() === 'arm64' ? 'arm64' : 'x64';
  const sum = createHash('sha256').update(fs.readFileSync(tar)).digest('hex');
  if (sum !== VSC_SHA[arch]) throw new Error(`openvscode-server 压缩包 sha256 不符：${sum}`);
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-mock-ovs-'));
  tmpDirs.push(dir);
  const r = spawnSync('tar', ['xzf', tar, '-C', dir], { stdio: 'inherit' });
  if (r.status !== 0) throw new Error('解压 openvscode-server 失败');
  return path.join(dir, `openvscode-server-${VSC_VERSION}-linux-${arch}`);
}
const VSC_SETTINGS = { // docs/api.md v1.5 defaults, plus: hide the chat side bar a fresh 1.109 opens
  'workbench.secondarySideBar.defaultVisibility': 'hidden',
  'workbench.colorTheme': 'Default Dark Modern', 'telemetry.telemetryLevel': 'off', 'workbench.startupEditor': 'none',
  'workbench.tips.enabled': false, 'security.workspace.trust.enabled': false, 'editor.fontSize': 13,
  'editor.fontFamily': 'SF Mono, Menlo, Monaco, monospace', 'git.autofetch': false, 'extensions.autoCheckUpdates': false,
};
function ensureVscode() {
  if (vsc) return vsc.ready;
  const home = vscodeHome();
  const sockDir = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-mock-vsc-'));
  fs.chmodSync(sockDir, 0o700);
  tmpDirs.push(sockDir);
  const sock = path.join(sockDir, 'server.sock');
  const data = path.join(HOME, '.local', 'share', 'loom', 'vscode-data');
  for (const d of ['server', 'user', 'extensions']) fs.mkdirSync(path.join(data, d), { recursive: true, mode: 0o700 });
  // Default settings, written once and left alone afterwards. openvscode-server
  // v1.109.5 reads <user-data-dir>/Machine/settings.json (machine scope) and
  // <user-data-dir>/User/settings.json (theme and other UI-scope keys only
  // take effect from the latter), not <user-data-dir>/data/Machine as docs/api.md says.
  for (const rel of [['user', 'Machine'], ['user', 'User']]) {
    const f = path.join(data, ...rel, 'settings.json');
    if (!fs.existsSync(f)) { fs.mkdirSync(path.dirname(f), { recursive: true }); fs.writeFileSync(f, JSON.stringify(VSC_SETTINGS, null, 2)); }
  }
  const proc = spawn(path.join(home, 'bin', 'openvscode-server'), [
    '--socket-path', sock, '--without-connection-token', '--server-base-path', '/vscode',
    '--server-data-dir', path.join(data, 'server'), '--user-data-dir', path.join(data, 'user'), '--extensions-dir', path.join(data, 'extensions'),
    '--accept-server-license-terms', '--telemetry-level', 'off',
    // the trust setting alone races the workbench start for .code-workspace windows (Restricted Mode + trust dialog)
    '--disable-workspace-trust',
  ], { env: cleanEnv(), stdio: ['ignore', 'ignore', 'pipe'], detached: true }); // own process group: stop() kills the whole tree
  proc.stderr.on('data', (d) => { if (args.verbose) process.stderr.write('[vscode] ' + d); });
  proc.on('exit', (c) => { if (vsc?.proc === proc && !stopping) { console.error('openvscode-server exited', c); vsc = null; } });
  const ready = (async () => {
    for (let i = 0; i < 300; i++) {
      if (fs.existsSync(sock)) {
        const ok = await new Promise((r) => { const s = net.connect(sock, () => { s.end(); r(true); }); s.on('error', () => r(false)); });
        if (ok) return;
      }
      await new Promise((r) => setTimeout(r, 100));
    }
    throw new Error('openvscode-server 没有就绪');
  })();
  vsc = { proc, sock, ready };
  return ready;
}
// unkeyVscode drops the key segment, like loomd: VS Code runs under
// /vscode and learns the keyed prefix from X-Forwarded-Prefix.
function unkeyVscode(req, url) {
  const m = VSCODE_KEYED.exec(url.pathname);
  if (!m) return '';
  url.pathname = '/vscode' + (m[2] || '/');
  req.url = url.pathname + url.search;
  return '/vscode/~' + m[1];
}
// Never forward Loom's own credentials to VS Code.
function stripCredentials(cookie) {
  return (cookie || '').split(';').map((s) => s.trim()).filter((s) => s && !/^loom(_\d+)?=/.test(s)).join('; ');
}
function vscodeEntry(url) {
  if (url.pathname !== '/vscode/' && url.pathname !== '/vscode') return null;
  const folder = url.searchParams.get('folder');
  const wsf = url.searchParams.get('workspace');
  return vscodeTargets.get(folder ? 'folder:' + folder : wsf ? 'workspace:' + wsf : '') || null;
}
// The loom-bridge extension of that window says hello a moment after the workbench loads.
function windowWillOpen(target) {
  if (!target) return;
  setTimeout(() => setWindow(target.ws, { window: target.window, context: target.context, workspaceFile: target.workspaceFile || '', folders: target.folders }), REAL_VSCODE ? 2500 : 300);
}
async function proxyHttp(req, res, url, prefix) {
  windowWillOpen(vscodeEntry(url));
  if (!REAL_VSCODE) {
    if (url.pathname !== '/vscode/') fail(404, '未找到');
    const t = vscodeEntry(url);
    res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' });
    return res.end(`<!doctype html><meta charset="utf-8"><title>VS Code (mock)</title><body style="margin:0;background:#1f1f1f;color:#ccc;font:13px sans-serif"><div class="monaco-workbench" style="padding:16px">mock VS Code · ${(t?.folders || []).map((f) => f.replace(/[<>&]/g, '')).join(', ')}</div>`);
  }
  await ensureVscode();
  const headers = { ...req.headers };
  delete headers.authorization;
  delete headers['x-forwarded-prefix'];
  if (prefix) headers['x-forwarded-prefix'] = prefix;
  const ck = stripCredentials(headers.cookie);
  if (ck) headers.cookie = ck; else delete headers.cookie;
  await new Promise((resolve) => {
    const p = http.request({ socketPath: vsc.sock, method: req.method, path: req.url, headers }, (pr) => {
      res.writeHead(pr.statusCode, pr.headers);
      pr.pipe(res);
      pr.on('end', resolve);
    });
    p.on('error', (e) => { if (!res.headersSent) sendJSON(res, 502, { error: 'VS Code 不可用：' + e.message }); else res.end(); resolve(); });
    req.pipe(p);
  });
}
async function proxyUpgrade(req, socket, head, prefix) {
  try { await ensureVscode(); } catch (e) { return rejectUpgrade(socket, 502, e.message); }
  const up = net.connect(vsc.sock);
  const lines = [`${req.method} ${req.url} HTTP/1.1`];
  for (let i = 0; i < req.rawHeaders.length; i += 2) {
    const k = req.rawHeaders[i], v = req.rawHeaders[i + 1];
    if (/^(authorization|x-forwarded-prefix)$/i.test(k)) continue;
    if (/^cookie$/i.test(k)) { const c = stripCredentials(v); if (c) lines.push(`${k}: ${c}`); continue; }
    lines.push(`${k}: ${v}`);
  }
  if (prefix) lines.push(`X-Forwarded-Prefix: ${prefix}`);
  up.on('connect', () => {
    up.write(lines.join('\r\n') + '\r\n\r\n');
    if (head?.length) up.write(head);
    socket.pipe(up); up.pipe(socket);
  });
  const kill = () => { socket.destroy(); up.destroy(); };
  up.on('error', kill); socket.on('error', kill); up.on('close', () => socket.destroy()); socket.on('close', () => up.destroy());
}
function vscodeUrl(w, context, roots, frame) {
  if (typeof context !== 'string' || !context) fail(400, '缺少 context');
  if (!roots.length) fail(400, '缺少 roots');
  if (typeof frame !== 'string' || !/^[A-Za-z0-9_-]{1,64}$/.test(frame)) fail(400, 'frame 参数不合法');
  const names = new Map(viewWorkspace(w).roots.map((r) => [r.path, r.name]));
  const dir = path.join(STATE, 'vscode', 'workspaces');
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  const file = path.join(dir, `${w.id}-${createHash('sha256').update(context + '\0' + frame).digest('hex').slice(0, 20)}.code-workspace`);
  const folders = roots.map(p => path.resolve(p));
  fs.writeFileSync(file, JSON.stringify({ folders: roots.map((p, i) => ({ path: folders[i], name: names.get(p) || path.basename(p) })), settings: {} }, null, 2), { mode: 0o600 });
  const window = `window-${++mockWindowSeq}`;
  vscodeTargets.set('workspace:' + file, { ws: w.id, context, folders, workspaceFile: file, window });
  return { url: `/vscode/?workspace=${encodeURIComponent(file)}`, scope: file, folders, ready: vscodeReady, since: mockConnectionSeq };
}
let vscodeReady = true; // GET /api/vscode/url's `ready` (N13); POST /__mock/vscode/ready flips it
let vscodeUrlError = ''; // ERR-#3: POST /__mock/vscode/url-error {error} makes GET /api/vscode/url fail
// ---------- page <-> loomd bridge (v1.5) ----------
const bridgeConns = new Map(); // wsId -> Set(conn)
const windows = new Map();     // wsId -> Map(windowID -> window)
const editorContexts = new Map(); // [ws, window] -> latest reference actually injected by that native source
// BG103-02: every status/close the page asked for, and roots whose window
// says clean on status but still has unsaved changes when asked to close.
const editorActions = [], closeRefused = new Set();
const bridgeLog = new Map();   // wsId -> [messages the page sent]
const windowList = (wsId) => [...(windows.get(wsId) || new Map()).values()];
const sameFolders = (a, b) => Array.isArray(a) && Array.isArray(b) && a.length === b.length && [...a].sort().every((p, i) => p === [...b].sort()[i]);
function pushWindows(wsId) { const online = windowList(wsId).filter((w) => w.online !== false); for (const c of bridgeConns.get(wsId) || []) c.sendJSON({ type: 'windows', windows: online }); }
function setWindow(wsId, win) {
  if (!windows.has(wsId)) windows.set(wsId, new Map());
  const all = windows.get(wsId);
  let target = win?.window ? all.get(win.window) : [...all.values()].find((x) => x.context === win?.context);
  if (!win) return;
  if (!target) {
    if (!win.window) return;
    target = { window: win.window, context: win.context, workspaceFile: '', folders: [], online: true, seq: ++mockConnectionSeq };
    all.set(target.window, target);
  }
  if (win.context) target.context = win.context;
  if (win.workspaceFile) target.workspaceFile = win.workspaceFile;
  if (Array.isArray(win.folders) && win.folders.length) target.folders = win.folders;
  if (win.host) target.host = win.host; // loomd's hello host id and connection seq (E-01)
  if (Number.isInteger(win.seq)) { target.seq = win.seq; mockConnectionSeq = Math.max(mockConnectionSeq, win.seq); }
  target.online = win.online !== false;
  pushWindows(wsId);
}
function windowFor(wsId, context, window, folders) {
  for (const win of windows.get(wsId)?.values() || []) {
    if (win.online === false) continue;
    if (win.context !== context) continue;
    if (window && win.window !== window) continue;
    if (folders && !sameFolders(win.folders, folders)) continue;
    return win;
  }
  return null;
}
function bridgeFromPage(w, conn, s) {
  let m; try { m = JSON.parse(s); } catch { return; }
  if (review.bridge(w, conn, m)) return;
  if (m?.type === 'saveAll') { // v1.17: loomd asks every VS Code window of the workspace to save; no reply
    if (!bridgeLog.has(w.id)) bridgeLog.set(w.id, []);
    bridgeLog.get(w.id).push({ type: 'saveAll', context: m.context, at: Date.now(), delivered: true });
    return;
  }
  if (m?.type === 'changed' && typeof m.repo === 'string') m.path = m.repo; // v1.10 {type:"changed", context, repo}
  if (!m || !['open', 'diff', 'reveal', 'changed'].includes(m.type) || typeof m.context !== 'string' || typeof m.path !== 'string') return conn.sendJSON({ type: 'error', error: '消息格式不对' });
  const entry = { type: m.type, context: m.context, path: m.path, line: m.line, column: m.column, preview: m.preview, markdown: m.markdown, at: Date.now(), delivered: false };
  if (!bridgeLog.has(w.id)) bridgeLog.set(w.id, []);
  bridgeLog.get(w.id).push(entry);
  try { resolveIn(w, m.path); } catch (e) { entry.error = e.message; return conn.sendJSON({ type: 'error', error: e.message }); }
  if (!windowFor(w.id, m.context, m.window, m.folders)) { entry.error = 'offline'; return conn.sendJSON({ type: 'error', error: '该上下文的 VS Code 还没打开' }); }
  entry.window = m.window;
  entry.delivered = true; // loomd would forward it to the extension window here
}

const uploads = createUploadMock({ home: HOME, sendJSON, fail });
const forks = createForkMock({ agents, terminals, PROFILES, startAgent, getWs, termInput, viewTerminal, readBody, sendJSON, fail, fast: FAST, bumpAgent });
const review = createReviewMock({ scopeRoots, bridgeLog, windowOnline: (wsId, ctx, window, folders) => !!windowFor(wsId, ctx, window, folders) });
const ext = { capabilities: () => [], http: async () => false };

// ---------- HTTP routing ----------
const MIME = { '.html': 'text/html; charset=utf-8', '.js': 'text/javascript; charset=utf-8', '.mjs': 'text/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8', '.svg': 'image/svg+xml', '.png': 'image/png', '.json': 'application/json', '.ttf': 'font/ttf',
  '.woff2': 'font/woff2', '.woff': 'font/woff', '.txt': 'text/plain; charset=utf-8', '.md': 'text/plain; charset=utf-8' };
function baseHeaders(res) {
  res.setHeader('Content-Security-Policy', CSP);
  res.setHeader('X-Content-Type-Options', 'nosniff');
  res.setHeader('Referrer-Policy', 'no-referrer');
  res.setHeader('X-Frame-Options', 'DENY');
}
function sendJSON(res, status, body) {
  const s = JSON.stringify(body);
  res.writeHead(status, { 'Content-Type': 'application/json; charset=utf-8', 'Cache-Control': 'no-store', 'Content-Length': Buffer.byteLength(s) });
  res.end(s);
}
// "repo" | "worktree" | "" from a directory's own .git (like loomd's browse).
function checkoutKind(dir) {
  let st;
  try { st = fs.lstatSync(path.join(dir, '.git')); } catch { return ''; }
  if (st.isDirectory()) return 'repo';
  try { const line = fs.readFileSync(path.join(dir, '.git'), 'utf8').split('\n')[0].trim(); if (line.startsWith('gitdir:') && line.includes('/worktrees/')) return 'worktree'; } catch { /* unreadable */ }
  return 'repo';
}
async function readBody(req) {
  const chunks = []; let size = 0;
  for await (const c of req) { size += c.length; if (size > 8 << 20) fail(413, '请求体过大'); chunks.push(c); }
  if (!size) return {};
  try { return JSON.parse(Buffer.concat(chunks).toString('utf8')); } catch { fail(400, '请求体不是合法 JSON'); }
}
async function serveStatic(req, res, url) {
  let rel = decodeURIComponent(url.pathname);
  if (rel === '/' || rel === '') rel = '/index.html';
  const p = path.resolve(WEB, '.' + rel);
  if (!within(p, WEB) || path.relative(WEB, p).split(path.sep)[0] === 'dev') fail(404, '未找到');
  let real;
  try { real = fs.realpathSync(p); } catch { fail(404, '未找到'); }
  if (!within(real, WEB) || !fs.statSync(real).isFile()) fail(404, '未找到');
  res.writeHead(200, { 'Content-Type': MIME[path.extname(real)] || 'application/octet-stream', 'Cache-Control': rel.startsWith('/vendor/') ? 'max-age=3600' : 'no-cache' });
  if (rel === '/index.html') {
    // loomd writes its boot data into the page (docs/api.md 「首屏数据内联」);
    // the same fields the mock's /api/health reports.
    const caps = misc.capabilities();
    const data = JSON.stringify({ capabilities: caps, host: 'mock-devbox', vscode: !NO_EDITOR, warnings: [] }).replace(/</g, '\\u003c');
    res.end(fs.readFileSync(real, 'utf8')
      .replace('<!--loom:boot-->', `<script type="application/json" id="loom-boot">${data}</script>`)
      .replace(/<link [^>]*\bdata-cap="([^"]+)"[^>]*>\n?/g, (m, cap) => (caps.includes(cap) ? m : '')));
    return;
  }
  fs.createReadStream(real).pipe(res);
}

// Slow-link behaviours for the request-limit e2e (POST /__mock/behave): the next
// matching request is answered late, in a drip, or never.
//   {method, path, kind: 'silent', times}            no response at all (a lost request)
//   {method, path, kind: 'drip', seconds, bytesPerSec} headers now, the body at that rate
//   {method, path, kind: 'delay', seconds}           the handler runs after that long
//   {method, path, kind: 'error', status, body}      answered with that loomd error body (err_proto)
const behaviours = [];
const napMs = (ms) => new Promise((r) => setTimeout(r, ms));
async function behave(req, res, url) {
  const i = behaviours.findIndex((b) => b.method === req.method && b.path === url.pathname && b.times > 0);
  if (i < 0) return false;
  const b = behaviours[i];
  b.times -= 1;
  if (b.kind === 'silent') { req.resume(); return true; }
  if (b.kind === 'error') { req.resume(); sendJSON(res, b.status || 500, b.body); return true; }
  if (b.kind === 'drip') {
    res.writeHead(200, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' });
    res.write('{"pad":"');
    for (let sent = 0; sent < b.seconds; sent++) {
      await napMs(1000);
      if (res.destroyed) return true;
      res.write('x'.repeat(b.bytesPerSec));
    }
    res.end('"}');
    return true;
  }
  if (b.kind === 'delay') await napMs(b.seconds * 1000);
  return false;
}
// Per-terminal delay before the io WebSocket upgrade is accepted (POST /__mock/io-delay {ms, ids: {id: ms}}).
const mockTps = { gatewayMetricsURL: '' };
const mockGatewayRefusals = [
  { address: '192.0.2.10', counts: { tls: 17, no_header: 19, malformed: 19 }, total: 55, firstAgo: 120000, lastAgo: 20000, banned: true },
  { address: '127.0.0.1', counts: { no_header: 2 }, total: 2, firstAgo: 3600000, lastAgo: 3000000, banned: false },
];
let mockDropsUnreadable = null; // BG380-01, set by POST /__mock/gateway/disconnects
const ioDelay = { ms: 0, ids: new Map(), held: new Set(), pending: new Map() };
const ioDelayFor = (url) => {
  const mm = /^\/api\/terminals\/([\w-]+)\/io$/.exec(url.pathname);
  return mm ? (ioDelay.ids.get(mm[1]) ?? ioDelay.ms) : 0;
};

let uiAgentTools = true; // PUT /api/ui/settings
const continueSettings = { plan: false, planLimit: 3, errors: false }; // GET/PUT /api/agents/continue/settings
const continueView = () => ({ ...continueSettings, defaults: { plan: false, planLimit: 3, errors: false } });
const gitSettings = { fastForwardLocalMain: false }; // GET/PUT /api/git/settings (WF-FF)
const gitSettingsView = () => ({ ...gitSettings, defaults: { fastForwardLocalMain: false } });
const autoManageSettings = { enabled: true }; // GET/PUT /api/agents/auto-manage/settings
const autoManageSettingsView = () => ({ ...autoManageSettings, defaults: { enabled: true } });
const tpsSettings = { gatewayMetricsURL: '' }; // GET/PUT /api/tps/settings
let manualZone = '', observedZone = ''; // PUT /api/timezone; the page's last reported zone
async function api(req, res, url) {
  const m = req.method;
  const p = url.pathname;
  if (!p.startsWith('/__mock/') && behaviours.length && await behave(req, res, url)) return;
  if (p === '/__mock/behave' && m === 'POST') {
    const b = await readBody(req);
    behaviours.push({ times: 1, ...b });
    return sendJSON(res, 200, { pending: behaviours.length });
  }
  // A terminal process changed its title (OSC 0/2): the io stream carries it as {type:"title"}.
  let titled;
  if ((titled = p.match(/^\/__mock\/terminals\/([\w-]+)\/title$/)) && m === 'POST') {
    const t = terminals.get(titled[1]);
    if (!t) fail(404, '终端不存在');
    setTitle(t, String((await readBody(req)).title ?? ''));
    return sendJSON(res, 200, { title: t.title });
  }
  // FT64-04: the `env` difference GET /api/agents/{run} reports for a run.
  let enved;
  if ((enved = p.match(/^\/__mock\/agents\/([\w-]+)\/env$/)) && m === 'POST') {
    const a = agents.get(enved[1]);
    if (!a) fail(404, 'Agent 不存在');
    a.env = (await readBody(req)).env || null;
    a.revision++;
    return sendJSON(res, 200, { ok: true });
  }
  // FT118-04: as if the Agent ran /clear (loomd: SessionStart source=clear → `cleared`).
  if ((titled = p.match(/^\/__mock\/agents\/([\w-]+)\/clear$/)) && m === 'POST') {
    const a = agents.get(titled[1]);
    if (!a) fail(404, 'Agent 不存在');
    a.cleared = nowIso();
    bumpAgent(a.run);
    return sendJSON(res, 200, { cleared: a.cleared });
  }
  if (p === '/__mock/io-delay' && m === 'POST') {
    const b = await readBody(req);
    ioDelay.ms = b.ms | 0;
    ioDelay.ids = new Map(Object.entries(b.ids || {}).map(([k, v]) => [k, v | 0]));
    ioDelay.held = new Set(b.hold || []);
    for (const [socket, { id, resume }] of ioDelay.pending) if (!ioDelay.held.has(id)) { ioDelay.pending.delete(socket); resume(); }
    return sendJSON(res, 200, { ms: ioDelay.ms, ids: Object.fromEntries(ioDelay.ids) });
  }
  if (p === '/api/network/proxy') {
    if (m === 'GET') return sendJSON(res, 200, { mode: 'env', proxy: '', hasPassword: false, noProxyMode: 'append', noProxy: [], envNoProxy: [], effectiveNoProxy: [], effectiveProxy: '', effectiveSource: 'none', effectiveVia: '直连', envSource: 'shell', terminals: false, terminalDirect: ['localhost', '127.0.0.1', '::1'], configPath: path.join(CONFIG, 'config.json') });
    if (m === 'PUT') {
      const b = await readBody(req);
      if (!['env', 'custom', 'off'].includes(b.mode)) fail(400, '代理模式必须是 env、custom 或 off');
      return sendJSON(res, 200, { ...b, hasPassword: false, envNoProxy: [], effectiveNoProxy: b.noProxy || [], effectiveProxy: b.mode === 'custom' ? b.proxy : '', effectiveSource: b.mode === 'custom' ? 'config' : 'none', effectiveVia: '直连', configPath: path.join(CONFIG, 'config.json') });
    }
  }
  if (p === '/api/network/proxy/test' && m === 'POST') return sendJSON(res, 200, { ok: true, ms: 1, via: 'direct', source: 'none', status: 200 });
  // Live meter (internal/tpsmeter History): an idle hour, so the status bar's
  // live suffix and the usage panel's live section have an answer.
  if (p === '/api/tps/history' && m === 'GET') {
    const now = Date.now(), n = 60, zeros = () => Array(n).fill(0);
    return sendJSON(res, 200, { now: new Date(now).toISOString(), start: new Date(now - n * 60e3).toISOString(), step: 60, total: zeros(), lines: [],
      stats: {}, speeds: [], rate: { rate: 0, estimated: 0, inFlight: 0 },
      usage: { input: zeros(), output: zeros(), cacheRead: zeros(), cacheWrite: zeros(), requests: zeros(), ttft: zeros(), ttftRequests: zeros() } });
  }
  // U163 S6 calibration setting (internal/tpsmeter/http.go, gateway.go Validate).
  if (p === '/api/tps/settings' && m === 'GET') return sendJSON(res, 200, { gatewayMetricsURL: mockTps.gatewayMetricsURL });
  if (p === '/api/tps/settings' && m === 'PUT') {
    const b = await readBody(req);
    const url = String(b?.gatewayMetricsURL || '').trim();
    if (url) {
      let u = null;
      try { u = new URL(url); } catch { /* invalid */ }
      if (!u || !['http:', 'https:'].includes(u.protocol) || !u.host) fail(400, '网关指标地址必须是 http:// 或 https:// 开头的完整地址');
      if (u.username || u.password) fail(400, '网关指标地址不能包含账号或密码；/metrics 不需要凭据');
    }
    mockTps.gatewayMetricsURL = url;
    return sendJSON(res, 200, { gatewayMetricsURL: url });
  }
  // WF-FF: settings-sync reads this host-owned switch when a settings page opens.
  if (p === '/api/git/settings' && m === 'GET') {
    return sendJSON(res, 200, { fastForwardLocalMain: false, defaults: { fastForwardLocalMain: false } });
  }
  // UD-11: the gateway's refused sources (internal/gateway/http.go). One
  // banned scanner like the audit's, one quiet probe.
  if (p === '/api/gateway/refusals' && m === 'GET') {
    const now = Date.now();
    return sendJSON(res, 200, { enabled: true, listen: '0.0.0.0:6780', failLimit: 20, tlsFailLimit: 60, failWindowSeconds: 60, banSeconds: 600,
      sources: mockGatewayRefusals.map((s) => ({ ...s, first: new Date(now - s.firstAgo).toISOString(), last: new Date(now - s.lastAgo).toISOString(),
        banned: s.banned, bannedUntil: s.banned ? new Date(now + 8 * 60000).toISOString() : undefined })) });
  }
  // BG380-01: POST /__mock/gateway/disconnects {unreadable, notSaved} makes
  // the log below unreadable, as loomd reports it.
  if (p === '/__mock/gateway/disconnects' && m === 'POST') { mockDropsUnreadable = await readBody(req); return sendJSON(res, 200, {}); }
  // UD-08: the Macs' recent drops (internal/gateway/disconnects.go): a
  // lid-closed night and a Wi-Fi switch the gateway had not noticed.
  if (p === '/api/gateway/disconnects' && m === 'GET') {
    const now = Date.now();
    const drop = (agoMs, offlineMs, rest) => ({ device: 'dev1', name: 'MacBook Pro', at: new Date(now - agoMs - offlineMs).toISOString(),
      back: new Date(now - agoMs).toISOString(), offlineMs, macAt: now - agoMs - offlineMs, ...rest });
    if (mockDropsUnreadable) return sendJSON(res, 200, { enabled: true, disconnects: [], ...mockDropsUnreadable });
    return sendJSON(res, 200, { enabled: true, disconnects: [
      drop(60000, 4000, { reason: 'network', cause: 'probe_timeout', detail: '探活 3 秒无响应，正在重建连接' }),
      drop(3600000, 1803000, { reason: 'sleep', cause: 'heartbeat_timeout', sleptMs: 1770000, server: 'heartbeat_timeout', detail: '心跳超时：35 秒没有收到开发机的消息' }),
    ] });
  }
  if (p === '/api/gateway/unban' && m === 'POST') {
    const b = await readBody(req);
    const s = mockGatewayRefusals.find((x) => x.address === b.address);
    if (!s || !s.banned) fail(404, '这个地址没有被封禁');
    s.banned = false;
    return sendJSON(res, 200, { unbanned: s.address });
  }
  // internal/ide's daemon settings and internal/artifact's list are consulted
  // before the v1.10 misc hook, whose generic /api/agents/{id} route would
  // otherwise swallow the settings name.
  // BG202-01: the confirm-before-edit setting is gone; writing it is refused.
  if (p === '/api/agents/settings' && m === 'PUT') fail(400, '「Agent 改文件前要我确认」已去掉：改文件由 Claude 自己的权限模式确认，Argo 不在编辑器里替你接受');
  // FT77-03: mock roots have no CLAUDE.md-only rules (real loomd: e2e-agent-kit).
  if (p === '/api/agents/codex-rules' && m === 'GET') {
    if (!url.searchParams.get('ws') || !url.searchParams.get('dir')) return sendJSON(res, 400, { error: '需要 ws 和 dir' });
    return sendJSON(res, 200, { files: [] });
  }
  // FT169-01 「为 Agent 自动注册界面工具」, like loomd's toolsettings store.
  if (p === '/api/ui/settings') {
    if (m === 'GET') return sendJSON(res, 200, { agentTools: uiAgentTools });
    if (m === 'PUT') {
      const b = await readBody(req);
      if (typeof b.agentTools !== 'boolean') return sendJSON(res, 400, { error: '需要 agentTools' });
      uiAgentTools = b.agentTools;
      return sendJSON(res, 200, { agentTools: uiAgentTools });
    }
  }
  if (p === '/api/agents/auto-manage/settings') {
    if (m === 'GET') return sendJSON(res, 200, autoManageSettingsView());
    if (m === 'PUT') {
      const b = await readBody(req);
      if (typeof b.enabled !== 'boolean') fail(400, '需要 enabled');
      autoManageSettings.enabled = b.enabled;
      return sendJSON(res, 200, autoManageSettingsView());
    }
  }
  // FT77-02: the built-in lead prompt, read-only here (real loomd: e2e-agent-kit).
  if (p === '/api/agents/lead-prompt' && m === 'GET') {
    const text = '你是 Argo 里的主 Agent（LD，团队负责人）。';
    return sendJSON(res, 200, { source: 'builtin', path: '/home/dev/.config/loom/lead.md', text, raw: text, chars: [...text].length, revision: '' });
  }
  const manualContext = m === 'POST' ? p.match(/^\/api\/agents\/([\w-]+)\/ide\/manual-context$/) : null;
  if (manualContext) {
    const b = await readBody(req);
    if (!b || typeof b.ws !== 'string' || !b.ws || typeof b.context !== 'string' || !b.context) fail(400, '需要工作区和上下文');
    const a = agents.get(manualContext[1]), t = a && terminals.get(a.terminal);
    if (!a || a.engine !== 'claude' || a.ws !== b.ws || t?.context !== b.context) fail(404, 'Agent IDE 会话不属于当前上下文');
    try { resolveIn(getWs(b.ws), b.path); } catch { fail(403, '路径不在 Agent 工作区根目录内'); }
    if (b.source) {
      if (b.source.ws !== b.ws || !windowFor(b.ws, b.source.context, b.source.window, b.source.folders) || !b.source.folders.some(r => within(fs.realpathSync(b.path), fs.realpathSync(r)))) fail(403, '代码来源不属于当前工作区编辑器');
    }
    a.manualContext = true;
    return sendJSON(res, 200, { manualContext: true });
  }
  if (p === '/api/artifacts' && m === 'GET') {
    getWs(url.searchParams.get('ws'));
    return sendJSON(res, 200, []);
  }
  // internal/ext/psm: the switcher's offline service catalog (empty fixture).
  if (p === '/api/ext/example/psm' && m === 'GET') {
    return sendJSON(res, 200, { enabled: ext.capabilities().includes('ext'), services: [] });
  }
  const followPath = m === 'PUT' ? p.match(/^\/api\/agents\/([\w-]+)\/follow$/) : null;
  if (followPath) {
    if (!agents.has(followPath[1])) fail(404, 'Agent 不存在');
    const b = await readBody(req);
    if (typeof b.on !== 'boolean') fail(400, '需要 on');
    return sendJSON(res, 200, { on: b.on });
  }
  if (await extra.api(req, res, url)) return;
  if (await misc.api(req, res, url)) return;
  const q = (k) => url.searchParams.get(k);
  let mm;
  if (p === '/api/runtime/herdr-core' && m === 'GET') return sendJSON(res, 200, { running: true, version: '0.1.22', owned: true });
  if (p === '/api/health' && m === 'GET') return sendJSON(res, 200, { version: 'mock-1.5', uptime: Math.round((Date.now() - STARTED) / 1000), rg: true, user: os.userInfo().username, host: 'mock-devbox', home: HOME, vscode: !NO_EDITOR, capabilities: [...(NO_EDITOR ? [] : ['editor']), 'agents.await-viewer', 'agents.opening-images', ...ext.capabilities()] });
  if (p === '/api/agent-approvals' && m === 'GET') return sendJSON(res, 200, { items: [] });
  // 设置 › Agent 的 CLI 环境变量体检（cmd/loomd/doctor_cli_env.go）：mock 主机的设置文件没有问题。
  if (p === '/api/doctor/cli-env' && m === 'GET') return sendJSON(res, 200, { files: [], checked: 0 });
  if (p === '/api/project-layout' && m === 'GET') return sendJSON(res, 200, currentProjectLayout());
  if (p === '/api/project-groups' && m === 'POST') {
    const b = await readBody(req); rejectUnknown(b, ['name', 'projectId']);
    if (b.projectId) projectOf(b.projectId);
    const layout = currentProjectLayout();
    for (const g of layout.groups) g.projectIds = g.projectIds.filter(id => id !== b.projectId);
    layout.groups.push({id: id(8), name: cleanName(b.name), projectIds: b.projectId ? [b.projectId] : []});
    return sendJSON(res, 200, saveProjectLayout(layout));
  }
  if (p === '/api/project-groups/order' && m === 'PUT') {
    const b = await readBody(req); rejectUnknown(b, ['ids']);
    const layout = currentProjectLayout();
    if (!Array.isArray(b.ids) || b.ids.length !== layout.groups.length || new Set(b.ids).size !== b.ids.length || b.ids.some(id => !layout.groups.some(g => g.id === id))) fail(400, '项目组顺序必须包含全部项目组且无重复');
    layout.groups = b.ids.map(id => layout.groups.find(g => g.id === id));
    return sendJSON(res, 200, saveProjectLayout(layout));
  }
  if ((mm = p.match(/^\/api\/project-groups\/([\w-]+)$/))) {
    const layout = currentProjectLayout(), index = layout.groups.findIndex(g => g.id === mm[1]);
    if (index < 0) fail(404, '项目组不存在');
    if (m === 'PUT') {
      const b = await readBody(req); rejectUnknown(b, ['name', 'collapsed']);
      if (b.name === undefined && b.collapsed === undefined) fail(400, '需要项目组名称或折叠状态');
      if (b.name !== undefined) layout.groups[index].name = cleanName(b.name);
      if (b.collapsed !== undefined) { if (typeof b.collapsed !== 'boolean') fail(400, 'collapsed 必须是布尔值'); layout.groups[index].collapsed = b.collapsed; }
      return sendJSON(res, 200, saveProjectLayout(layout));
    }
    if (m === 'DELETE') { layout.groups.splice(index, 1); return sendJSON(res, 200, saveProjectLayout(layout)); }
  }
  if ((mm = p.match(/^\/api\/projects\/([\w-]+)\/group$/)) && m === 'PUT') {
    const b = await readBody(req); rejectUnknown(b, ['groupId']); projectOf(mm[1]);
    const layout = currentProjectLayout();
    if (b.groupId && !layout.groups.some(g => g.id === b.groupId)) fail(404, '项目组不存在');
    for (const g of layout.groups) g.projectIds = g.projectIds.filter(id => id !== mm[1]);
    if (b.groupId) layout.groups.find(g => g.id === b.groupId).projectIds.push(mm[1]);
    return sendJSON(res, 200, saveProjectLayout(layout));
  }
  if ((mm = p.match(/^\/api\/projects\/([\w-]+)\/pin$/)) && m === 'PUT') {
    const b = await readBody(req); rejectUnknown(b, ['pinned', 'beforeId']); projectOf(mm[1]);
    if (typeof b.pinned !== 'boolean') fail(400, '需要 pinned');
    const layout = currentProjectLayout();
    if (b.beforeId === mm[1]) fail(400, '项目不能排到自身之前');
    if (b.pinned && b.beforeId && !layout.pinnedProjects.includes(b.beforeId)) fail(400, '目标项目未置顶');
    layout.pinnedProjects = layout.pinnedProjects.filter(id => id !== mm[1]);
    if (b.pinned) {
      const at = b.beforeId ? layout.pinnedProjects.indexOf(b.beforeId) : layout.pinnedProjects.length;
      layout.pinnedProjects.splice(at, 0, mm[1]);
    }
    return sendJSON(res, 200, saveProjectLayout(layout));
  }
  if ((mm = p.match(/^\/api\/workspaces\/([\w-]+)\/pin$/)) && m === 'PUT') {
    const b = await readBody(req); rejectUnknown(b, ['pinned', 'beforeId']); getWs(mm[1]);
    if (typeof b.pinned !== 'boolean') fail(400, '需要 pinned');
    const layout = currentProjectLayout();
    if (b.beforeId === mm[1]) fail(400, '工作区不能排到自身之前');
    if (b.pinned && b.beforeId && !layout.pinnedWorkspaces.includes(b.beforeId)) fail(400, '目标工作区未固定');
    layout.pinnedWorkspaces = layout.pinnedWorkspaces.filter(id => id !== mm[1]);
    if (b.pinned) {
      const at = b.beforeId ? layout.pinnedWorkspaces.indexOf(b.beforeId) : layout.pinnedWorkspaces.length;
      layout.pinnedWorkspaces.splice(at, 0, mm[1]);
    }
    return sendJSON(res, 200, saveProjectLayout(layout));
  }
  if (p === '/api/projects' && m === 'GET') return sendJSON(res, 200, projects);
  if (p === '/api/projects' && m === 'POST') {
    const b = await readBody(req);
    const selected = resolveDirectory(b.path, '项目目录');
    const project = {id: id(8), name: cleanName(b.name), path: selected, roots: [storedRoot(selected)]};
    const workspace = {id: id(8), projectId: project.id, name: 'default', updated: nowIso()};
    saveWorkspaces([...workspaces, workspace], [...projects, project]);
    return sendJSON(res, 200, {project, workspace: viewWorkspace(workspace)});
  }
  if ((mm = p.match(/^\/api\/projects\/([\w-]+)\/roots\/remove-plan$/)) && m === 'GET') {
    const project = projectOf(mm[1]), root = mockProjectRoot(project, url.searchParams.get('path'));
    return sendJSON(res, 200, mockProjectRootRemovalPlan(project, root));
  }
  if ((mm = p.match(/^\/api\/projects\/([\w-]+)\/roots\/remove$/)) && m === 'POST') {
    const b = await readBody(req), project = projectOf(mm[1]), root = mockProjectRoot(project, b?.path);
    if (!b.plan) fail(400, '解除登记前必须读取影响计划并携带 plan');
    const plan = mockProjectRootRemovalPlan(project, root);
    if (b.plan !== plan.token) return sendJSON(res, 409, {error: '项目目录或活跃写入者在确认后有变化，请重新确认', code: 'plan_changed', plan});
    if (plan.writers.length) return sendJSON(res, 409, {error: '还有活跃写入者，请先结束对应终端、Agent 或任务', code: 'root_writers', plan});
    const next = {...project, roots: project.roots.filter(r => r !== root), path: plan.nextDefaultPath};
    const nextWorkspaces = workspaces.map(w => w.projectId !== project.id || !(w.focus || []).includes(root.path) ? w : {...w, focus: w.focus.filter(p => p !== root.path)});
    saveWorkspaces(nextWorkspaces, projects.map(p => p === project ? next : p));
    return sendJSON(res, 200, next);
  }
  if ((mm = p.match(/^\/api\/projects\/([\w-]+)\/roots$/)) && m === 'POST') {
    const b = await readBody(req);
    if (Array.isArray(b?.paths)) {
      // W-01 batch: every path is validated before the one save (like loomd).
      let project = projectOf(mm[1]);
      const selectedRoots = [], additions = [];
      for (const raw of b.paths) {
        const selected = absoluteDirectoryPath(raw, '根目录');
        resolveDirectory(selected, '根目录');
        const real = fs.realpathSync(selected);
        const prior = [...project.roots, ...additions].find(r => r.path === raw || path.resolve(r.path) === selected || (() => { try { return fs.realpathSync(r.path) === real; } catch { return false; } })());
        if (prior) { selectedRoots.push(prior.path); continue; }
        const root = storedRoot(selected);
        if ([...project.roots, ...additions].some(previous => previous.name === root.name)) root.name = root.path;
        additions.push(root); selectedRoots.push(root.path);
      }
      if (additions.length) {
        const next = {...project, roots: [...project.roots, ...additions]};
        saveWorkspaces(workspaces, projects.map(x => x === project ? next : x));
        project = next;
      }
      return sendJSON(res, 200, {...project, selectedRoot: selectedRoots[0], selectedRoots});
    }
    const project = projectOf(mm[1]);
    const selected = absoluteDirectoryPath(b?.path, '根目录');
    const exact = project.roots.find(r => r.path === b.path) || project.roots.find(r => path.resolve(r.path) === selected);
    if (exact) return sendJSON(res, 200, {...project, selectedRoot: exact.path});
    resolveDirectory(selected, '根目录');
    const real = fs.realpathSync(selected);
    const alias = project.roots.find(r => { try { return fs.realpathSync(r.path) === real; } catch { return false; } });
    if (alias) return sendJSON(res, 200, {...project, selectedRoot: alias.path});
    const root = storedRoot(selected);
    if (project.roots.some(previous => previous.name === root.name)) root.name = root.path;
    const next = {...project, roots: [...project.roots, root]};
    saveWorkspaces(workspaces, projects.map(p => p === project ? next : p));
    return sendJSON(res, 200, {...next, selectedRoot: selected});
  }
  if ((mm = p.match(/^\/api\/projects\/([\w-]+)$/))) {
    const project = projectOf(mm[1]);
    if (m === 'PUT') {
      const b = await readBody(req);
      let selected = project.path;
      if (b.path !== undefined) {
        const clean = absoluteDirectoryPath(b.path, '默认目录');
        const root = project.roots.find(r => r.path === b.path) || project.roots.find(r => path.resolve(r.path) === clean);
        if (!root) fail(400, '默认目录必须先加入项目');
        selected = root.path;
      }
      const next = {...project, path: selected, ...(b.name !== undefined ? {name: cleanName(b.name)} : {})};
      saveWorkspaces(workspaces, projects.map(p => p === project ? next : p));
      return sendJSON(res, 200, next);
    }
    if (m === 'DELETE') {
      if (workspaces.some(w => w.projectId === project.id)) fail(409, '请先删除项目中的工作区');
      detachLayoutProject(project.id);
      saveWorkspaces(workspaces, projects.filter(p => p !== project));
      return sendJSON(res, 200, {ok: true});
    }
  }
  if (p === '/api/workspaces' && m === 'GET') return sendJSON(res, 200, workspaces.map(viewWorkspace));
  if (p === '/api/workspaces' && m === 'POST') {
    const b = await readBody(req);
    rejectUnknown(b, ['name', 'projectId']);
    const project = b.projectId ? projectOf(b.projectId) : null;
    if (!project) fail(400, '缺少 projectId');
    const w = {id: id(8), projectId: project.id, name: cleanName(b.name), updated: nowIso()};
    saveWorkspaces([...workspaces, w]);
    return sendJSON(res, 200, viewWorkspace(w));
  }
  if ((mm = p.match(/^\/api\/workspaces\/([\w-]+)$/))) {
    const w = getWs(mm[1]);
    if (m === 'PUT') {
      const b = await readBody(req);
      rejectUnknown(b, ['name', 'focus']);
      if (b.name === undefined && b.focus === undefined) fail(400, '需要工作区名称或关注仓库');
      const next = {...w, ...(b.name !== undefined ? {name: cleanName(b.name)} : {}), updated: nowIso()};
      if (b.focus !== undefined) {
        if (!Array.isArray(b.focus)) fail(400, 'focus 必须是数组');
        const allowed = new Set(projectOf(w.projectId).roots.map(r => r.path));
        const seen = new Set();
        next.focus = [];
        for (const path of b.focus) {
          if (typeof path !== 'string' || !allowed.has(path)) fail(400, `关注仓库必须来自项目目录：${path}`);
          if (!seen.has(path)) { seen.add(path); next.focus.push(path); }
        }
      }
      saveWorkspaces(workspaces.map(old => old === w ? next : old));
      return sendJSON(res, 200, viewWorkspace(next));
    }
    if (m === 'DELETE') {
      projectLayout.pinnedWorkspaces = projectLayout.pinnedWorkspaces.filter(id => id !== w.id);
      saveWorkspaces(workspaces.filter(x => x !== w));
      return sendJSON(res, 200, {ok: true});
    }
  }
  // WN: workspace details (note + links), same shapes as loomd.
  if ((mm = p.match(/^\/api\/workspaces\/([\w-]+)\/(notes|links)$/))) {
    const w = getWs(mm[1]), what = mm[2];
    if (what === 'notes') {
      if (m === 'GET') return sendJSON(res, 200, {text: w.notes || '', revision: wsDetailsRevision(w)});
      if (m === 'PUT') {
        const b = await readBody(req);
        rejectUnknown(b, ['text']);
        const text = cleanWsNote(b.text);
        if (!wsDetailsMatch(req, res, w)) return;
        const next = {...w, notes: text, updated: nowIso()};
        saveWorkspaces(workspaces.map(old => old === w ? next : old));
        return sendJSON(res, 200, wsDetailsBody(next));
      }
    } else {
      if (m === 'GET') return sendJSON(res, 200, {links: Array.isArray(w.links) ? w.links : [], revision: wsDetailsRevision(w)});
      if (m === 'POST') {
        const link = cleanWsLink(await readBody(req));
        if ((w.links || []).length >= 50) fail(400, '一个工作区最多 50 个链接');
        if (!wsDetailsMatch(req, res, w)) return;
        const next = {...w, links: [...(w.links || []), {id: id(8), ...link}], updated: nowIso()};
        saveWorkspaces(workspaces.map(old => old === w ? next : old));
        return sendJSON(res, 200, wsDetailsBody(next));
      }
    }
  }
  if ((mm = p.match(/^\/api\/workspaces\/([\w-]+)\/links\/([\w-]+)$/)) && m === 'DELETE') {
    const w = getWs(mm[1]);
    if (!wsDetailsMatch(req, res, w)) return;
    if (!(w.links || []).some(l => l.id === mm[2])) fail(404, '链接不存在');
    const next = {...w, links: (w.links || []).filter(l => l.id !== mm[2]), updated: nowIso()};
    saveWorkspaces(workspaces.map(old => old === w ? next : old));
    return sendJSON(res, 200, wsDetailsBody(next));
  }
  // FT123-01: the mock has no Orca on its host.
  if (p === '/api/orca/candidates' && m === 'GET') return sendJSON(res, 200, { candidates: [] });
  if (p === '/api/browse' && m === 'GET') {
    const dir = q('path') || HOME;
    if (!path.isAbsolute(dir)) fail(403, '浏览目录必须是绝对路径');
    const selected = absoluteDirectoryPath(dir, '浏览目录');
    let children;
    try { children = fs.readdirSync(selected, {withFileTypes:true}); }
    catch (e) { fail(e.code === 'ENOENT' ? 404 : e.code === 'EACCES' ? 403 : e.code === 'ENOTDIR' ? 400 : 500, e.message); }
    const entries = children
      .filter((e) => e.isDirectory() || (e.isSymbolicLink() && (() => { try { return fs.statSync(path.join(selected, e.name)).isDirectory(); } catch { return false; } })()))
      .map((e) => { const p2 = path.join(selected, e.name), kind = checkoutKind(p2); return { name: e.name, path: p2, dir: true, git: !!kind, ...(kind === 'worktree' ? { worktree: true } : {}) }; })
      .sort((a, b) => (a.name.startsWith('.') - b.name.startsWith('.')) || a.name.localeCompare(b.name, undefined, { sensitivity: 'base' }));
    const out = { path: selected, parent: selected === '/' ? '' : path.dirname(selected), git: !!checkoutKind(selected), entries };
    if (q('repos') === '1') {
      // D65 like loomd: repositories here and one level down, never linked worktrees.
      out.repos = [];
      for (const e of entries) {
        if (e.git) { if (!e.worktree) out.repos.push({ name: e.name, path: e.path }); continue; }
        if (e.name.startsWith('.') || e.name === 'node_modules') continue;
        let kids = [];
        try { kids = fs.readdirSync(e.path, { withFileTypes: true }); } catch { /* unreadable */ }
        for (const c of kids) {
          if (c.name.startsWith('.') || !c.isDirectory()) continue;
          const kind = checkoutKind(path.join(e.path, c.name));
          if (kind === 'repo') out.repos.push({ name: e.name + '/' + c.name, path: path.join(e.path, c.name) });
          // FT106-01: repos/<repo>/main, offered as <repo>.
          else if (!kind && e.name === 'repos' && checkoutKind(path.join(e.path, c.name, 'main')) === 'repo') out.repos.push({ name: c.name, path: path.join(e.path, c.name, 'main') });
        }
      }
      out.reposTruncated = false;
    }
    return sendJSON(res, 200, out);
  }
  if (p === '/api/stat' && m === 'GET') {
    const w = getWs(q('ws'));
    const { real } = resolveIn(w, q('path'));
    const st = fs.statSync(real);
    return sendJSON(res, 200, { path: real, dir: st.isDirectory(), size: st.size, mtime: Math.trunc(st.mtimeMs) });
  }
  if (p === '/api/stats' && m === 'GET') {
    // TM-14: like loomd, 1–64 paths in order, null for missing or refused.
    const w = getWs(q('ws'));
    const paths = url.searchParams.getAll('path');
    if (!paths.length || paths.length > 64) return sendJSON(res, 400, { error: 'need 1 to 64 path parameters' });
    return sendJSON(res, 200, { items: paths.map((one) => {
      try { const { real } = resolveIn(w, one); const st = fs.statSync(real); return { path: real, dir: st.isDirectory(), size: st.size, mtime: Math.trunc(st.mtimeMs) }; } catch { return null; }
    }) });
  }
  // FT71-03, internal/review touched.go: loomd counts the open threads last
  // sent to the run with 让 Agent 改 by whether their lines changed since; the
  // mock answers what POST /__mock/review/sent {run, sum} seeded.
  // FT174-01, internal/review agentrepos.go: the repositories a run worked
  // in, most changed files first; seeded by POST /__mock/review/agent-repos.
  // FT174-02, internal/review loose.go: files a workspace-root run left at
  // its cwd; a delete takes only a listed name (409 otherwise).
  if (p === '/__mock/review/agent-loose' && m === 'POST') { const b = await readBody(req); agentLoose.set(b.run, b.list); return sendJSON(res, 200, {}); }
  if (p === '/api/review/agent-loose' && m === 'GET') {
    getWs(q('ws'));
    if (!/^[A-Za-z0-9._-]{1,128}$/.test(q('run') || '')) return sendJSON(res, 400, { error: 'run 不合法' });
    return sendJSON(res, 200, agentLoose.get(q('run')) || { dir: '', files: [] });
  }
  if (p === '/api/review/agent-loose/delete' && m === 'POST') {
    const b = await readBody(req);
    const list = agentLoose.get(b.run);
    if (!b.name || /[/\0]/.test(b.name) || b.name === '.' || b.name === '..') return sendJSON(res, 400, { error: '文件名不合法' });
    if (!list || !list.files.some((f) => f.name === b.name)) return sendJSON(res, 409, { error: '这个文件已不在列表里（之后改动过，或不是这个 Agent 留下的），没有删除' });
    list.files = list.files.filter((f) => f.name !== b.name);
    return sendJSON(res, 200, { removed: b.name });
  }
  if (p === '/__mock/review/agent-repos' && m === 'POST') { const b = await readBody(req); agentRepos.set(b.run, b.repos); return sendJSON(res, 200, {}); }
  if (p === '/api/review/agent-repos' && m === 'GET') {
    getWs(q('ws'));
    if (!/^[A-Za-z0-9._-]{1,128}$/.test(q('run') || '')) return sendJSON(res, 400, { error: 'run 不合法' });
    return sendJSON(res, 200, { repos: agentRepos.get(q('run')) || [] });
  }
  if (p === '/__mock/review/sent' && m === 'POST') { const b = await readBody(req); sentSums.set(b.run, b.sum); return sendJSON(res, 200, {}); }
  if (p === '/api/review/sent' && m === 'GET') {
    getWs(q('ws'));
    if (!/^[A-Za-z0-9._-]{1,128}$/.test(q('run') || '')) return sendJSON(res, 400, { error: 'run 不合法' });
    return sendJSON(res, 200, sentSums.get(q('run')) || { total: 0, changed: 0, unchanged: 0, untouched: [] });
  }
  if (p === '/api/review/default-base' && m === 'GET') {
    // FT71-01, internal/review DefaultBaseOf: a task worktree's own base, else
    // the default branch. Like loomd, the repo must be one of ws's roots.
    const w = getWs(q('ws'));
    const repo = q('repo');
    if (!repo || !scopeRoots(w, [repo]).length) return sendJSON(res, 400, { error: 'repo 不在工作区内' });
    const task = repo.includes('/worktrees/');
    const ref = task ? 'integrate/argo-next' : 'main';
    return sendJSON(res, 200, { ref, source: task ? 'task' : 'main', label: `${ref}（${task ? '任务创建时的基准' : '默认分支'}）` });
  }
  if (p === '/api/git/status' && m === 'GET') {
    const w = getWs(q('ws'));
    return sendJSON(res, 200, scopeRoots(w, url.searchParams.getAll('roots')).map((r) => gitStatus(fs.realpathSync(r))).filter(Boolean));
  }
  if (p === '/api/git/abort' && m === 'GET') {
    const root = abortRoot(q('ws'), q('root'), q('kind'));
    const op = gitOperation(root);
    if (!op || op.kind !== q('kind')) return sendJSON(res, 409, { error: '仓库已不在这个操作中', code: 'operation_changed', operation: op });
    return sendJSON(res, 200, abortPlan(root, op));
  }
  if (p === '/api/git/abort' && m === 'POST') {
    const b = await readBody(req);
    const root = abortRoot(b?.ws, b?.root, b?.kind);
    if (!Array.isArray(b.backup)) fail(400, '缺少 backup：先读取中止计划');
    const op = gitOperation(root);
    if (!op || op.kind !== b.kind) return sendJSON(res, 409, { error: '仓库已不在这个操作中', code: 'operation_changed', operation: op });
    const plan = abortPlan(root, op);
    if ([...plan.backup].sort().join('\0') !== [...b.backup].sort().join('\0')) return sendJSON(res, 409, { error: '要备份的改动已变化，请重新确认', code: 'plan_changed', plan });
    const out = {};
    if (plan.backup.length) {
      // gitx.Backup: HEAD + the work tree content of the paths, on a temp index.
      const env = { ...cleanEnv(), GIT_INDEX_FILE: path.join(fs.mkdtempSync(path.join(os.tmpdir(), 'mock-backup-')), 'index'), GIT_AUTHOR_NAME: 'Argo', GIT_AUTHOR_EMAIL: 'argo@localhost', GIT_COMMITTER_NAME: 'Argo', GIT_COMMITTER_EMAIL: 'argo@localhost' };
      const run = (args, input) => { const r = spawnSync('git', args, { cwd: root, env, input, encoding: 'utf8' }); if (r.status !== 0) fail(409, '备份失败，没有中止：' + r.stderr); return r.stdout.trim(); };
      run(['read-tree', 'HEAD']);
      run(['update-index', '--add', '--remove', '-z', '--stdin'], plan.backup.join('\0') + '\0');
      const commit = run(['commit-tree', run(['write-tree']), '-p', 'HEAD', '-m', 'mock backup']);
      const ref = 'refs/argo/abort-backup/' + process.hrtime.bigint();
      run(['update-ref', ref, commit]);
      out.backup = { ref, paths: plan.backup };
    }
    const r = git(root, [b.kind, '--abort']);
    if (!r.ok) return sendJSON(res, 409, { error: '中止失败：' + (r.err || ''), backup: out.backup });
    return sendJSON(res, 200, { ...out, operation: gitOperation(root) });
  }
  if (p === '/api/git/abort/restore' && m === 'POST') {
    const b = await readBody(req);
    const w = getWs(b?.ws);
    const [root] = scopeRoots(w, [b?.root]);
    if (!/^refs\/argo\/abort-backup\/\d+$/.test(b?.ref || '')) fail(400, '不是中止前的备份');
    const paths = git(root, ['diff-tree', '-r', '-z', '--name-only', '--no-commit-id', b.ref + '^', b.ref]).out.split('\0').filter(Boolean);
    const dirty = git(root, ['--literal-pathspecs', 'status', '--porcelain', '--', ...paths]).out.split('\n').filter(Boolean).map((l) => l.slice(3));
    if (dirty.length) return sendJSON(res, 409, { error: '这些文件在中止之后又有改动', code: 'restore_conflict', paths: dirty });
    const diff = git(root, ['diff', '--binary', b.ref + '^', b.ref]).out;
    const r = git(root, ['apply'], diff);
    if (!r.ok) fail(500, r.err);
    return sendJSON(res, 200, { restored: paths });
  }
  if (p === '/api/index/status' && m === 'GET') {
    const w = getWs(q('ws'));
    return sendJSON(res, 200, scopeRoots(w, url.searchParams.getAll('roots')).map(indexStatus));
  }
  if (p === '/api/vscode/url' && m === 'GET') {
    if (vscodeUrlError) fail(500, vscodeUrlError);
    const w = getWs(q('ws'));
    return sendJSON(res, 200, vscodeUrl(w, q('context'), scopeRoots(w, url.searchParams.getAll('roots')), q('frame')));
  }
  if (p === '/api/vscode/context' && m === 'POST') {
    const b = await readBody(req);
    if (!b || !['selection', 'file'].includes(b.mode) || !b.context || !b.window || !Array.isArray(b.folders) || !b.folders.length || typeof b.path !== 'string' || !path.isAbsolute(b.path)) fail(400, '需要代码上下文、绝对路径、连接和目录');
    const w = getWs(b.ws), win = windowFor(b.ws, b.context, b.window, b.folders);
    if (!win) fail(409, '该上下文的 VS Code 还没打开');
    const { real } = resolveIn(w, b.path);
    if (!win.folders.some((f) => within(real, fs.realpathSync(f)))) fail(403, '路径不在工作区根目录内');
    const ref = editorContexts.get(JSON.stringify([b.ws, b.window]));
    if (!ref || ref.path !== b.path || b.version > 0 && ref.version !== b.version) fail(409, '代码上下文已变化，请重新选择');
    if (ref.dirty) fail(409, 'Mock 未提供这个编辑器的完整未保存缓冲区');
    const snapshot = { path: ref.path, mode: b.mode, version: ref.version || 0, dirty: false, language: ref.language || '', text: '' };
    if (b.mode === 'selection') {
      if (!ref.text || Buffer.byteLength(ref.text) > 64 * 1024 || ref.text.includes('\0')) fail(409, '编辑器返回的代码上下文无效');
      for (const field of ['startLine', 'endLine', 'selectionEndLine', 'startCharacter', 'endCharacter']) {
        if ((ref[field] || 0) !== (b[field] || 0)) fail(409, '选区已变化，请重新选择');
        snapshot[field] = ref[field] || 0;
      }
      snapshot.text = ref.text;
    }
    return sendJSON(res, 200, snapshot);
  }
  if (p === '/api/vscode/editor' && m === 'POST') {
    const b = await readBody(req);
    if (!['status', 'close'].includes(b.action)) fail(400, '需要 status/close 操作');
    getWs(b.ws);
    if (!windowFor(b.ws, b.context, b.window, b.folders)) fail(409, '该上下文的 VS Code 还没打开');
    editorActions.push({ action: b.action, folders: b.folders });
    if (b.action === 'close' && b.folders.some((f) => closeRefused.has(f))) return sendJSON(res, 200, { dirty: 1, closed: false });
    const dirty = editorContexts.get(JSON.stringify([b.ws, b.window]))?.dirty ? 1 : 0;
    return sendJSON(res, 200, { dirty, appearance: b.appearance, closed: b.action === 'close' && dirty === 0 });
  }
  if (p === '/__mock/editor/close-refuse' && m === 'POST') {
    const b = await readBody(req);
    if (typeof b.root !== 'string' || !b.root) fail(400, '需要 root');
    closeRefused.add(b.root);
    return sendJSON(res, 200, {});
  }
  if (p === '/__mock/editor/actions' && m === 'GET') return sendJSON(res, 200, editorActions);
  if (p === '/api/terminals' && m === 'GET') {
    const wsId = q('ws'), ctx = q('context');
    return sendJSON(res, 200, [...terminals.values()].filter((t) => (!wsId || t.ws === wsId) && (ctx === null || t.context === ctx)).map(viewTerminal));
  }
  if (p === '/api/terminals' && m === 'POST') return sendJSON(res, 200, viewTerminal(startTerminal(await readBody(req))));
  if ((mm = p.match(/^\/api\/terminals\/([\w-]+)\/(chat|user-turns)$/)) && m === 'GET') {
    const t = terminals.get(mm[1]);
    if (!t) fail(404, '终端不存在');
    const waiting = '正在等待会话记录';
    if (mm[2] === 'user-turns') return sendJSON(res, 200, { waiting, userTurns: [] });
    return sendJSON(res, 200, { waiting, items: [], alive: t.alive, run: t.agent?.run });
  }
  if ((mm = p.match(/^\/api\/terminals\/([\w-]+)$/))) {
    const t = terminals.get(mm[1]);
    if (!t) fail(404, '终端不存在');
    if (m === 'DELETE') {
      endTerminal(t, 129); for (const c of t.conns) c.close(4004); terminals.delete(t.id);
      if (t.agent) { const a = agents.get(t.agent.run); if (a) { clearTimers(a); agents.delete(a.run); for (const c of agentSubs) c.sendJSON({ run: a.run, ws: a.ws, revision: a.revision + 1, removed: true }); } }
      return sendJSON(res, 200, {});
    }
    if (m === 'PUT') {
      const b = await readBody(req);
      if (typeof b.title !== 'string') fail(400, '需要 title');
      const next = b.title.trim().slice(0, 120);
      t.pinned = next !== '';
      // Same contract as ptyd rename: an empty title restores the automatic one.
      setTitle(t, next || t.autoTitle);
      for (const c of agentSubs) c.sendJSON({ run: '', ws: t.ws, terminal: t.id, title: t.title, pinned: t.pinned });
      return sendJSON(res, 200, viewTerminal(t));
    }
    if (m === 'GET') return sendJSON(res, 200, viewTerminal(t));
  }
  if ((mm = p.match(/^\/api\/terminals\/([\w-]+)\/input$/)) && m === 'POST') {
    const t = terminals.get(mm[1]);
    if (!t) fail(404, '终端不存在');
    const b = await readBody(req);
    if (typeof b.data !== 'string') fail(400, 'data 必须是字符串');
    if (!t.alive) fail(409, '终端已退出');
    // loomd refuses a raw page write into an Agent CLI (BG196-03).
    if (b.program && t.agent) fail(409, 'Agent 终端不接受页面直接写入；请用「发给 Agent」发送');
    termInput(t, Buffer.from(b.data, 'utf8'));
    return sendJSON(res, 200, {});
  }
  if (p === '/api/agents/profiles' && m === 'GET') return sendJSON(res, 200, PROFILES.map(({ name, engine, command, available, fixedPermission }) => ({ name, engine, command, path: `/home/dev/.local/bin/${command}`, version: engine === 'claude' ? '2.1.0 (Claude Code)' : engine === 'codex' ? 'codex-cli 0.151.0' : '1.0.0', available, source: available ? 'detected' : 'config', hidden: false, ...(fixedPermission ? { fixedPermission } : {}) }))); // v1.21: a not-installed CLI is listed only when configured
  if (p === '/api/launches' && m === 'GET') return sendJSON(res, 200, []); // FT72-02: the mock's worktrees have no initialisation to wait for
  if (p === '/api/agents' && m === 'GET') {
    const wsId = q('ws');
    return sendJSON(res, 200, [...agents.values()].filter((a) => !wsId || a.ws === wsId).map(agentSummary));
  }
  if (p === '/api/agents' && m === 'POST') {
    const b = await readBody(req);
    const w = getWs(b.ws);
    // Mirrors providers.LaunchAutonomy: full is the default and is not sent;
    // a lower level needs a CLI that can apply it and no Leader.
    const level = b.autonomy || '';
    if (level && !['workspace-shell', 'workspace', 'readonly'].includes(level)) fail(400, `未知的权限档 "${level}"`);
    const prof = PROFILES.find((x) => x.name === b.profile);
    if (level && prof && (prof.engine === 'other' || prof.fixedPermission)) fail(400, prof.fixedPermission || `${prof.label} 不支持选择权限档（仅 Claude 系与 Codex 系）`);
    if (level && b.leader) fail(400, '团队 Leader 只能以「完全自主」启动');
    const t = startAgent(w, b.cwd, b.profile, b.context);
    const a = t.agent && agents.get(t.agent.run);
    if (a && level) a.autonomy = level;
    return sendJSON(res, 200, viewTerminal(t));
  }
  if ((mm = p.match(/^\/api\/agents\/([\w-]+)$/)) && m === 'GET') {
    const a = agents.get(mm[1]);
    if (!a) fail(404, 'Agent 不存在');
    return sendJSON(res, 200, agentView(a));
  }
  if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/members\/([\w-]+)$/)) && m === 'GET') {
    const a = agents.get(mm[1]);
    const mem = a?.members.find((x) => x.id === mm[2]);
    if (!mem) fail(404, '成员不存在');
    return sendJSON(res, 200, { ...memberView(mem), lead: mem.id === a.members[0].id, dispatch: mem.dispatch, process: mem.process, changes: mem.changes.map((c) => scoped(a, c)) });
  }
  // Mirrors internal/server/agent_reply.go + agent_reply_keys.go: one exact
  // waiting question; an option is sent as its number key.
  if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/reply$/)) && m === 'POST') {
    const a = agents.get(mm[1]), b = await readBody(req), t = a && terminals.get(a.terminal);
    if (!a) fail(404, 'Agent 不存在');
    if (!t?.alive || b.terminal !== a.terminal || !a.ask || b.questionID !== a.ask.questionID || (b.agent || '') !== (a.ask.agent || '')) fail(409, '这个问题已结束、已提交回复或已被新的问题替代；回复未发送，请保留文本并查看当前问题');
    const i = (a.ask.options || []).indexOf(b.text);
    termInput(t, i >= 0 && i < 9 ? String(i + 1) : '\x1b[200~' + b.text + '\x1b[201~\r');
    return sendJSON(res, 200, { id: b.questionID, status: 'sent' });
  }
  // ---- v1.22 #6: agent message queue (GET/POST/PUT/DELETE) ----
  if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/queue$/))) {
    const run = mm[1], a = agents.get(run);
    if (!a) fail(404, 'Agent 不存在');
    if (m === 'GET') return sendJSON(res, 200, queueView(run));
    if (m === 'DELETE') {
      // Like loomd (BG76-02): only the ids the page confirmed are withdrawn.
      const b = await readBody(req);
      if (!Array.isArray(b?.ids)) fail(400, '缺少 ids');
      agentQueues.set(run, queueItems(run).filter((x) => !b.ids.includes(x.id)));
      bumpAgent(run);
      return sendJSON(res, 200, queueView(run));
    }
    if (m === 'PUT') {
      const b = await readBody(req);
      const q = queueItems(run);
      const by = new Map(q.map((x) => [x.id, x]));
      const out = Array.isArray(b.order) ? b.order.map((x) => by.get(x)) : [];
      if (out.length !== q.length || out.some((x) => !x) || new Set(b.order).size !== b.order.length) fail(409, '排队消息已经变了，请刷新后再排序');
      agentQueues.set(run, out);
      bumpAgent(run);
      return sendJSON(res, 200, queueView(run));
    }
    if (m === 'POST') {
      const b = await readBody(req);
      if (typeof b.text !== 'string') fail(400, '缺少 text');
      const text = queueClean(b.text);
      if (!text.trim()) fail(400, '消息内容为空');
      if (Buffer.byteLength(text) > (256 << 10)) fail(400, '消息超过 256 KiB');
      if (b.when !== undefined && !['auto', 'queue', 'now'].includes(b.when)) fail(400, 'when 只能 auto、queue 或 now');
      const when = b.when || 'auto', it = queueItem(text, b.submit, b.source), q = queueItems(run);
      if ((when === 'auto' && !q.length && !queueHold(a)) || when === 'now') {
        // "now" overrides the state holds, never a gone terminal (queue.go:
        // only target.hold refuses a direct write).
        const hold = when === 'now' ? terminalHold(a) : queueHold(a);
        if (hold) fail(409, hold + '，没有写入');
        pasteInto(terminals.get(a.terminal), it);
        return sendJSON(res, 200, { delivered: true, queue: queueView(run) });
      }
      if (q.length >= 100) fail(400, '排队消息已满（100 条）');
      q.push(it);
      agentQueues.set(run, q);
      bumpAgent(run);
      pumpQueue(run); // queued explicitly while idle goes out at once
      return sendJSON(res, 200, { delivered: false, item: it, queue: queueView(run) });
    }
  }
  // FT100-05: loomd types `/model X`, waits for Claude Code's answer, then
  // claims 续跑 (internal/server/agent_model.go). The mock answers at once.
  if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/model$/)) && m === 'POST') {
    const a = agents.get(mm[1]);
    if (!a) fail(404, 'Agent 不存在');
    const b = await readBody(req);
    const id = typeof b.model === 'string' ? b.model.trim() : '';
    if (!/^[\w.:/@[\]-]{1,80}$/.test(id)) fail(400, '模型名只能是字母、数字和 . : / @ [ ] - _，最长 80 个字符');
    if (terminalHold(a)) fail(409, terminalHold(a) + '，没有写入');
    const t = terminals.get(a.terminal);
    pasteInto(t, queueItem('/model ' + id, true, 'model'));
    const text = a.override?.resumeText;
    if (text) pasteInto(t, queueItem(text, true, 'resume'));
    return sendJSON(res, 200, { switched: true, message: `Set model to \`${id}\` and saved as your default for new sessions`, resume: { sent: !!text, reason: text ? 'ok' : 'failed' } });
  }
  if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/queue\/flush$/)) && m === 'POST') {
    const run = mm[1], a = agents.get(run);
    if (!a) fail(404, 'Agent 不存在');
    if (queueHold(a)) fail(409, queueHold(a) + '，没有写入');
    const q = queueItems(run), t = terminals.get(a.terminal);
    while (q.length) pasteInto(t, q.shift());
    bumpAgent(run);
    return sendJSON(res, 200, { delivered: true, queue: queueView(run) });
  }
  if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/queue\/([\w-]+)\/send$/)) && m === 'POST') {
    const run = mm[1], a = agents.get(run);
    if (!a) fail(404, 'Agent 不存在');
    if (queueHold(a)) fail(409, queueHold(a) + '，没有写入');
    const q = queueItems(run), i = q.findIndex((x) => x.id === mm[2]);
    if (i < 0) fail(404, '这条排队消息不存在（可能已经送达）');
    pasteInto(terminals.get(a.terminal), q.splice(i, 1)[0]);
    bumpAgent(run);
    return sendJSON(res, 200, { delivered: true, queue: queueView(run) });
  }
  if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/queue\/([\w-]+)$/))) {
    const run = mm[1], a = agents.get(run);
    if (!a) fail(404, 'Agent 不存在');
    const q = queueItems(run), i = q.findIndex((x) => x.id === mm[2]);
    if (i < 0) fail(404, '这条排队消息不存在（可能已经送达）');
    if (m === 'PUT') {
      const b = await readBody(req);
      if (b.text !== undefined) {
        const text = queueClean(b.text);
        if (!text.trim()) fail(400, '消息内容为空');
        q[i].text = text;
      }
      if (b.submit !== undefined) q[i].submit = !!b.submit;
    } else if (m === 'DELETE') q.splice(i, 1);
    else fail(405, '不支持的方法');
    bumpAgent(run);
    return sendJSON(res, 200, queueView(run));
  }
  if (await uploads(req, res, url)) return;
  if (await forks.api(req, res, url)) return;
  if (await ext.http(req, res, url)) return;
  // ---- mock-only debugging helpers for the e2e driver ----
  if ((mm = p.match(/^\/__mock\/terminals\/([\w-]+)\/input-log$/)) && m === 'GET') {
    const t = terminals.get(mm[1]);
    if (!t) fail(404, '终端不存在');
    return sendJSON(res, 200, { data: t.input.toString('utf8'), output: t.buffer.toString('utf8') });
  }
  // The terminal's process exits (an agent CLI that crashed or quit).
  if ((mm = p.match(/^\/__mock\/terminals\/([\w-]+)\/exit$/)) && m === 'POST') {
    const t = terminals.get(mm[1]);
    if (!t) fail(404, '终端不存在');
    endTerminal(t, 1);
    return sendJSON(res, 200, {});
  }
  // Geometry history recorded by the ptyd stream contract: a replay is written
  // once per segment so xterm can be resized between them. The e2e driver uses
  // this to assert the real number of writes instead of assuming zero resizes.
  if ((mm = p.match(/^\/__mock\/terminals\/([\w-]+)\/sizes$/)) && m === 'GET') {
    const t = terminals.get(mm[1]);
    if (!t) fail(404, '终端不存在');
    return sendJSON(res, 200, { sizes: t.sizes || [], total: t.total || 0 });
  }
  // 性能诊断: store the page's report where the real loomd does (<state>/diag).
  if (p === '/api/diag/perf' && m === 'POST') {
    const b = await readBody(req);
    if (!b || typeof b !== 'object' || Array.isArray(b)) fail(400, '诊断数据必须是 JSON 对象');
    const dir = path.join(HOME, '.local', 'state', 'loom', 'diag');
    fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
    const stamp = new Date().toISOString().replace(/\D/g, '').slice(0, 14);
    let file = path.join(dir, `perf-${stamp}.json`);
    for (let i = 2; fs.existsSync(file); i++) file = path.join(dir, `perf-${stamp}-${i}.json`); // never overwrite, like loomd
    const text = JSON.stringify({ savedAt: nowIso(), server: { mock: true }, client: b }, null, 2);
    fs.writeFileSync(file, text, { mode: 0o600 });
    return sendJSON(res, 200, { path: file, bytes: Buffer.byteLength(text), text });
  }
  if (p === '/__mock/bridge/inject' && m === 'POST') { // loomd → page message, as if an extension sent it
    const b = await readBody(req);
    getWs(b.ws);
    const msg = b.msg || {};
    // Test helper for loomd → page messages: fill the native window identity
    // when the e2e driver only names a context. The real extension always
    // sends window/folders; pickAgent is a bridge request and needs them too.
    // pickAgent is a bridge request from a real VS Code window, so it always
    // carries context/window/folders. The e2e driver may leave them out;
    // resolve them against an online window like the extension would.
    if (msg.type === 'pickAgent' && typeof msg.context !== 'string') {
      const win = [...(windows.get(b.ws)?.values() || [])].find((w) => w.online !== false);
      if (win) msg.context = win.context;
    }
    if ((msg.type === 'send' || msg.type === 'selection' || msg.type === 'code_context' || msg.type === 'pickAgent') && (!msg.window || !msg.folders)) {
      const win = windowFor(b.ws, msg.context);
      if (win) { msg.window = win.window; msg.folders = win.folders; }
    }
    if (['send', 'selection', 'code_context'].includes(msg.type) && windowFor(b.ws, msg.context, msg.window, msg.folders)) {
      editorContexts.set(JSON.stringify([b.ws, msg.window]), { ...msg, folders: [...msg.folders] });
    }
    const conns = [...(bridgeConns.get(b.ws) || [])];
    for (const c of conns) c.sendJSON(msg);
    return sendJSON(res, 200, { delivered: conns.length, window: msg.window || null });
  }
  if (p === '/__mock/vscode/url-error' && m === 'POST') { vscodeUrlError = String((await readBody(req)).error || ''); return sendJSON(res, 200, { error: vscodeUrlError }); }
  if (p === '/__mock/vscode/ready' && m === 'POST') { vscodeReady = (await readBody(req)).ready !== false; return sendJSON(res, 200, { ready: vscodeReady }); }
  if (p === '/__mock/events/stats' && m === 'GET') return sendJSON(res, 200, eventStats);
  if (p === '/__mock/bridge/log' && m === 'GET') return sendJSON(res, 200, { log: bridgeLog.get(q('ws')) || [], windows: windowList(q('ws')) });
  if (p === '/__mock/bridge/windows' && m === 'POST') { const b = await readBody(req); const current = windowFor(b.ws, b.context, b.window); setWindow(b.ws, { window: b.window || current?.window || `window-${++mockWindowSeq}`, context: b.context, workspaceFile: b.workspaceFile || current?.workspaceFile || '', folders: b.folders || current?.folders || [], online: b.online !== false, host: b.host, seq: b.seq }); return sendJSON(res, 200, { window: b.window || current?.window || null, online: b.online !== false }); }
  if (await browserHttp(req, res, url, { readBody, sendJSON, fail })) return;
  if (await phoneHttp(req, res, url, { readBody, sendJSON, fail })) return;
  // Settings groups that loomd always serves (docs/api.md v1.39, v1.45, v1.46): the
  // page reads them whenever the settings page opens. Empty defaults.
  if (p === '/api/storage' && m === 'GET') return sendJSON(res, 200, {
    items: [{ id: 'sessions', path: path.join(HOME, 'sessions'), files: 2, bytes: 15360 }],
  });
  if (p === '/api/notify/targets' && m === 'GET') return sendJSON(res, 200, { publicUrl: '', targets: [] });
  if (p === '/api/notify/status' && m === 'GET') return sendJSON(res, 200, { present: false, away: false, targets: [] });
  // usertz (US-07): the page's reported zone is the effective one; the
  // terminal's zoned-time hints (FT91-01) read it on hover.
  if (p === '/api/timezone' && m === 'GET') {
    const tz = url.searchParams.get('tz') || '';
    if (tz) observedZone = tz;
    if (manualZone) return sendJSON(res, 200, { timezone: manualZone, source: 'manual', manual: manualZone, observed: tz || undefined, host: 'UTC' });
    return sendJSON(res, 200, tz ? { timezone: tz, source: 'page', observed: tz, host: 'UTC' } : { timezone: 'UTC', source: 'host', host: 'UTC' });
  }
  // Settings pins a zone ('' follows the page again), as usertz.SetManual.
  if (p === '/api/timezone' && m === 'PUT') {
    const b = await readBody(req);
    if (typeof b?.manual !== 'string') fail(400, 'manual 必须是字符串');
    if (b.manual && !Intl.supportedValuesOf('timeZone').includes(b.manual) && b.manual !== 'UTC') fail(400, `未知时区 ${b.manual}`);
    manualZone = b.manual;
    if (manualZone) return sendJSON(res, 200, { timezone: manualZone, source: 'manual', manual: manualZone, observed: observedZone || undefined, host: 'UTC' });
    return sendJSON(res, 200, observedZone ? { timezone: observedZone, source: 'page', observed: observedZone, host: 'UTC' } : { timezone: 'UTC', source: 'host', host: 'UTC' });
  }
  // Settings → Agent token-speed gateway calibration (U163 S6); empty = off.
  if (p === '/api/tps/settings' && m === 'GET') return sendJSON(res, 200, tpsSettings);
  if (p === '/api/tps/settings' && m === 'PUT') {
    const b = await readBody(req);
    if (typeof b.gatewayMetricsURL !== 'string') fail(400, '设置必须是 JSON 对象');
    tpsSettings.gatewayMetricsURL = b.gatewayMetricsURL.trim();
    return sendJSON(res, 200, tpsSettings);
  }
  // FT128-03: the page reads this after every new task worktree. The mock
  // has no repositories to compare, so it says there is nothing to set up.
  if (p === '/api/worktree-setup/hint' && m === 'GET') {
    const path = url.searchParams.get('path') || '';
    if (!path.startsWith('/')) fail(400, 'path 必须是绝对路径');
    return sendJSON(res, 200, { repo: path, show: false, reason: 'nothing' });
  }
  if (p === '/api/agents/continue/settings' && m === 'GET') return sendJSON(res, 200, continueView());
  if (p === '/api/git/settings' && m === 'GET') return sendJSON(res, 200, gitSettingsView());
  if (p === '/api/git/settings' && m === 'PUT') {
    const b = await readBody(req);
    if (typeof b.fastForwardLocalMain !== 'boolean') fail(400, '需要 fastForwardLocalMain');
    gitSettings.fastForwardLocalMain = b.fastForwardLocalMain;
    return sendJSON(res, 200, gitSettingsView());
  }
  // internal/digest Report with nothing in it: the page reads yesterday's once
  // a day (WF-19 「昨天没做完」).
  if (p === '/api/digest' && m === 'GET') return sendJSON(res, 200, { from: url.searchParams.get('from') || '', to: url.searchParams.get('to') || '', timezone: 'Asia/Shanghai', generatedAt: new Date().toISOString(), workspaces: [], usage: {}, todos: [] });
  if (p === '/api/digest/settings' && m === 'GET') return sendJSON(res, 200, { enabled: false, time: '19:00', targets: [], onlyWhenContent: true, timezone: 'Asia/Shanghai', lastOk: false });
  if (p === '/api/agents/continue/settings' && m === 'PUT') {
    const b = await readBody(req);
    if (typeof b.plan === 'boolean') continueSettings.plan = b.plan;
    if (Number.isInteger(b.planLimit)) continueSettings.planLimit = b.planLimit;
    if (typeof b.errors === 'boolean') continueSettings.errors = b.errors;
    return sendJSON(res, 200, continueView());
  }
  fail(404, '接口不存在');
}

// ---------- WebSocket routes ----------
// POST /api/terminals and the create socket (N8) share this; refusals throw.
function startTerminal(b) {
  const w = getWs(b.ws);
  if (b.command !== undefined && (!Array.isArray(b.command) || !b.command.every((x) => typeof x === 'string'))) fail(400, 'command 必须是字符串数组');
  let cwd = b.cwd;
  const source = terminals.get(b.sourceTerminal);
  if (source?.ws === w.id) {
    cwd = source.cwd;
    try { const current = resolveIn(w, source.cwdNow).real; if (fs.statSync(current).isDirectory()) cwd = current; } catch { /* source cwd outside workspace or unavailable */ }
  }
  return createTerminal(w, { cwd, command: b.command, cols: b.cols, rows: b.rows, context: b.context, title: typeof b.title === 'string' ? b.title.slice(0, 120) : undefined });
}
function attachIO(t, conn) {
  if (t.buffer.length) conn.sendBinary(t.buffer);
  conn.sendJSON({ type: 'title', title: t.title });
  if (!t.alive) conn.sendJSON({ type: 'exit', code: t.exitCode });
  t.conns.add(conn);
  conn.on('close', () => t.conns.delete(conn));
  conn.on('binary', (b) => termInput(t, b));
  conn.on('text', (s) => {
    let o; try { o = JSON.parse(s); } catch { return; }
    if (o.type === 'resize' && o.cols > 0 && o.rows > 0) { t.cols = Math.min(o.cols | 0, 1000); t.rows = Math.min(o.rows | 0, 500); }
  });
}
// loomd's create socket: created frame, then the io stream; the terminal is
// closed again when the socket ends before the page's {type:"created"} ack.
function createIO(conn, url) {
  const q = Object.fromEntries(url.searchParams);
  let t;
  try {
    const num = (k) => (q[k] === undefined ? undefined : Number(q[k]));
    t = startTerminal({ ws: q.ws, cwd: q.cwd, sourceTerminal: q.sourceTerminal, context: q.context, title: q.title, cols: num('cols'), rows: num('rows') });
  } catch (e) {
    const status = e instanceof HttpError ? e.status : 500;
    conn.sendJSON({ type: 'error', status, error: e.message });
    return conn.close(4000 + status);
  }
  let acked = false;
  conn.on('text', (s) => { if (s === '{"type":"created"}') acked = true; });
  conn.on('close', () => {
    if (acked || !terminals.has(t.id)) return;
    endTerminal(t, 129); for (const c of t.conns) c.close(4004); terminals.delete(t.id);
  });
  conn.sendJSON({ type: 'created', terminal: viewTerminal(t) });
  if (url.searchParams.get('flow') === '1') misc.flowIo(t, conn, url); else attachIO(t, conn);
}
function wsRoute(req, conn, url) {
  if (url.pathname === '/api/terminals/new/io') return createIO(conn, url);
  if (misc.ws(req, conn, url)) return;
  const p = url.pathname;
  let mm;
  if (p === '/api/events') return serveEvents(conn, eventFeeds, eventStats);
  if ((mm = p.match(/^\/api\/terminals\/([\w-]+)\/io$/))) {
    const t = terminals.get(mm[1]);
    if (!t) return conn.close(4004);
    return attachIO(t, conn);
  }
  if (macEventsWs(url, conn)) return;
  conn.close(4004);
}

// The feeds of the window socket. Each takes a virtual connection and the
// subscribe frame ({ws, roots, …}) and answers like the per-feed socket of the
// same name did; refusing is conn.close(4004) (unknown workspace) or 4003.
const eventStats = { sockets: 0, subscribes: 0, unsubscribes: 0 };
const eventFeeds = {
  // An empty review store emits no records, but accepts live draft reports.
  'review-debates': Object.assign(() => {}, { window: true }),
  // Agent events of every workspace (a window feed: subscribed without ws).
  agents: Object.assign((conn) => {
    agentSubs.add(conn);
    conn.on('close', () => agentSubs.delete(conn));
  }, { window: true }),
  watch(conn, { ws, roots = [] }) {
    const w = workspaces.find((x) => x.id === ws);
    if (!w) return conn.close(4004);
    let scope;
    try { scope = scopeRoots(w, roots); } catch { return conn.close(4003); }
    for (const r of scope) watchRoot(r, conn);
  },
  bridge(conn, { ws }) {
    const w = workspaces.find((x) => x.id === ws);
    if (!w) return conn.close(4004);
    if (!bridgeConns.has(w.id)) bridgeConns.set(w.id, new Set());
    bridgeConns.get(w.id).add(conn);
    conn.sendJSON({ type: 'windows', windows: windowList(w.id) });
    conn.on('text', (s) => bridgeFromPage(w, conn, s));
    conn.on('close', () => bridgeConns.get(w.id)?.delete(conn));
  },
  browser: browserFeed,
  ui: (conn, params) => misc.uiFeed(conn, params),
};

const misc = installMisc({ extraCapabilities: () => [...(NO_EDITOR ? [] : ['editor']), 'agents.await-viewer', 'agents.opening-images', ...ext.capabilities()], terminals, agents, getWs, fail, sendJSON, readBody, viewTerminal, agentSummary, agentView, viewWorkspace, workspaces: () => workspaces, saveWorkspaces, projectOf, storedRoot, projects: () => projects,
  createWorktrees, git, gitStatus, termInput, termOut, bumpAgent, pumpQueue, harnessInjected, HOME, CONFIG, PROFILES });
// v1.22 「续跑」 (internal/server/agent_resume.go claimResume): one write per
// error identity, the card's resume sentence through the paste path.
function resumeAgent(a, id) {
  if (queueState(a) !== 'error') return { sent: false, reason: 'not-error', message: '现在不是出错状态' };
  if (a._resumed && a._resumed === id) return { sent: false, reason: 'duplicate', error: id };
  const hold = terminalHold(a);
  if (hold) return { sent: false, reason: 'exited', message: hold };
  pasteInto(terminals.get(a.terminal), queueItem(a.override?.resumeText || '继续', true, 'resume'));
  a._resumed = id;
  return { sent: true, reason: 'ok', error: id };
}
const extra = installExtra({ resumeAgent, fail, sendJSON, readBody, HOME, CONFIG, STATE, agents, terminals, getWs, projectOf, projects: () => projects,
  workspaces: () => workspaces, viewWorkspace, PROFILES, viewTerminal, startAgent, createTerminal, agentView, agentSummary, bumpAgent, resolveIn });

// ---------- server ----------
const isVscode = (url) => url.pathname === '/vscode' || url.pathname.startsWith('/vscode/');
const server = http.createServer(async (req, res) => {
  const url = new URL(req.url, 'http://local');
  if (!isVscode(url)) baseHeaders(res); // /vscode/** keeps VS Code's own headers (v1.5)
  try {
    if (url.pathname === '/' && url.searchParams.has('t') && req.method === 'GET') {
      if (!hostOk(req)) fail(403, 'Host 不是本机');
      if (!tokenOk(url.searchParams.get('t'))) fail(401, '访问口令错误');
      let id = sessionId(req, false);
      const headers = {};
      if (!id) {
        id = randomBytes(32).toString('hex');
        sessions.set(id, { page: randomBytes(32).toString('hex'), editor: randomBytes(32).toString('hex'), media: randomBytes(32).toString('hex') });
        headers['Set-Cookie'] = `${cookieName(req)}=${id}; HttpOnly; SameSite=Strict; Path=/`;
      }
      const rest = new URLSearchParams(url.search);
      rest.delete('t');
      const keys = sessions.get(id);
      headers.Location = '/' + (rest.size ? '?' + rest : '') + '#loom-key=' + keys.page + '&loom-editor=' + keys.editor;
      res.writeHead(303, headers);
      return res.end();
    }
    const denied = authorize(req, url);
    if (denied) fail(...denied);
    if (url.pathname === '/api/auth/editor-key' && req.method === 'POST') { // BG69-02, like loomd's guard
      const id = sessionId(req, false);
      if (!id) fail(400, '编辑器密钥只给浏览器会话');
      return sendJSON(res, 200, { key: sessions.get(id).editor });
    }
    if (url.pathname === '/api/auth/media-key' && req.method === 'POST') {
      const id = sessionId(req, false);
      if (!id) fail(400, '媒体密钥只给浏览器会话');
      return sendJSON(res, 200, { key: sessions.get(id).media });
    }
    if (isVscode(url)) return await proxyHttp(req, res, url, unkeyVscode(req, url));
    if (url.pathname.startsWith('/api/') || url.pathname.startsWith('/__mock/')) return await api(req, res, url);
    if (req.method !== 'GET' && req.method !== 'HEAD') fail(405, '不支持的方法');
    return await serveStatic(req, res, url);
  } catch (e) {
    const status = e instanceof HttpError ? e.status : 500;
    if (!(e instanceof HttpError)) console.error(e);
    if (!res.headersSent) sendJSON(res, status, { error: e instanceof HttpError ? e.message : `内部错误：${e.message}` });
    else res.end();
  }
});
server.on('upgrade', (req, socket, head) => {
  const url = new URL(req.url, 'http://local');
  const vs = isVscode(url);
  const denied = authorize(req, url, { ws: true, strictOrigin: vs }); // VS Code upgrades must carry Origin == http://<Host>
  if (denied) return rejectUpgrade(socket, ...denied);
  if (vs) {
    if (!REAL_VSCODE) return rejectUpgrade(socket, 404, '未找到');
    return proxyUpgrade(req, socket, head, unkeyVscode(req, url));
  }
  const accept = () => {
    const conn = acceptUpgrade(req, socket, head);
    if (conn) wsRoute(req, conn, url);
  };
  const late = ioDelayFor(url);
  const resume = () => {
    if (socket.destroyed) return;
    if (late > 0) setTimeout(() => { if (!socket.destroyed) accept(); }, late); else accept();
  };
  const id = /^\/api\/terminals\/([\w-]+)\/io$/.exec(url.pathname)?.[1];
  if (ioDelay.held.has(id)) {
    ioDelay.pending.set(socket, { id, resume });
    socket.once('close', () => ioDelay.pending.delete(socket));
  } else resume();
});
server.listen(Number(args.port) || 0, '127.0.0.1', () => {
  PORT = server.address().port;
  console.log('LOOM_MOCK ' + JSON.stringify({ port: PORT, token: TOKEN, url: `http://127.0.0.1:${PORT}/?t=${TOKEN}`, home: HOME }));
  if (REAL_VSCODE && args['vscode-eager']) ensureVscode().catch((e) => console.error(e.message));
});
let stopping = false;
function stop() {
  if (stopping) return;
  stopping = true;
  server.close();
  for (const s of watchSubs.values()) s.watcher?.close();
  const group = (sig) => { try { process.kill(-vsc.proc.pid, sig); } catch { /* gone */ } };
  if (vsc?.proc) group('SIGTERM');
  setTimeout(() => {
    if (vsc?.proc) group('SIGKILL');
    for (const d of tmpDirs) fs.rmSync(d, { recursive: true, force: true });
    process.exit(0);
  }, vsc ? 800 : 0);
}
process.on('SIGTERM', stop);
process.on('SIGINT', stop);
