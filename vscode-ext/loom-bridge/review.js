// review: the 分支对比 view in Source Control, search in the compared
// version, review comments (VS Code comments API) and MR mode (api.md
// v1.9, v1.10, v1.11, v1.12). Data comes from loomd's /api/review/*
// through review-client; pure logic lives in review-model.
'use strict';

const vscode = require('vscode');
const fs = require('fs');
const path = require('path');
const crypto = require('crypto');
const model = require('./review-model');
const nav = require('./review-nav');
const imageDiff = require('./image-diff');
const { createClient } = require('./review-client');

const CANON_CACHE_MAX = 512;

function cacheSet(cache, key, val) {
  if (!cache) return;
  if (cache.has(key)) cache.delete(key);
  cache.set(key, val);
  while (cache.size > CANON_CACHE_MAX) cache.delete(cache.keys().next().value);
}

// resolveCanonicalDir resolves an absolute directory path via fs.realpathSync
// with a bounded LRU cache. On ENOENT/ENOTDIR (e.g. deleted git: paths) it
// walks up path.dirname without negative-caching missing segments so the
// symlinked workspace root is still canonicalized. Synthetic or non-absolute
// paths fall back cleanly.
function resolveCanonicalDir(p, cache) {
  if (typeof p !== 'string' || !p || !path.isAbsolute(p)) return p;
  const norm = p.replace(/\/+$/, '') || '/';
  let cur = norm;
  const tail = [];
  while (true) {
    if (cache && cache.has(cur)) {
      const hit = cache.get(cur);
      cache.delete(cur);
      cache.set(cur, hit);
      return tail.length ? path.join(hit, ...tail.reverse()) : hit;
    }
    try {
      const real = fs.realpathSync(cur);
      cacheSet(cache, cur, real);
      return tail.length ? path.join(real, ...tail.reverse()) : real;
    } catch (err) {
      if (err && (err.code === 'ENOENT' || err.code === 'ENOTDIR')) {
        const parent = path.dirname(cur);
        if (parent === cur) return norm;
        tail.push(path.basename(cur));
        cur = parent;
        continue;
      }
      return norm;
    }
  }
}

// canonicalFile resolves only path.dirname(p) so tracked intra-repo file
// symlinks keep their repository-relative path while symlinked workspace roots
// canonicalize to match loomd's realpaths.
function canonicalFile(p, cache) {
  if (typeof p !== 'string' || !p || !path.isAbsolute(p)) return p;
  const norm = p.replace(/\/+$/, '') || '/';
  const dir = path.dirname(norm);
  if (dir === norm) return norm;
  return path.join(resolveCanonicalDir(dir, cache), path.basename(norm));
}

const VIEW_ID = 'loom.review';
const MR_POLL = 60 * 1000;
const NOTES_DEBOUNCE = 300; // reviewNotes pushes of one burst → one read
const PICK_TIMEOUT = 2 * 60 * 1000;
const DELIVERY_TIMEOUT = 2 * 60 * 1000;
const OPEN_ALL_ASK = 50; // 「全部打开」 above this many files asks first (RV-17)
const REFRESH_DEBOUNCE = 1000; // first change → refresh
const REFRESH_GAP = 2000; // automatic refreshes start at least this far apart
const FILTER_DEBOUNCE = 120; // coalesce tree rebuilds while typing in the filter box

function errText(err) {
  return String((err && err.message) || err);
}

function showError(what, err) {
  vscode.window.showErrorMessage(`Argo：${what}失败：${errText(err)}`);
}

// mrFixText is 「把未解决评论交给 Agent」 for MR threads (v1.11 format);
// local notes get their text from loomd (notes/send mode fix).
function mrFixText(threads, repo, instruction, mrUrl) {
  const out = [instruction || '请按这些评审意见修改，改完告诉我', ''];
  for (const t of threads) {
    const last = t.comments[t.comments.length - 1] || { author: '', body: '' };
    out.push(`File: ${model.joinPath(repo, t.path)}`, `Lines: ${model.linesLabel(t)}`, `Comment: ${last.author}: ${last.body}`, '');
  }
  if (mrUrl) out.push(`MR: ${mrUrl}`);
  return out.join('\n');
}

// repoTitle names a repository in a list: its last two path segments.
function repoTitle(repo) {
  return repo ? String(repo).replace(/\/+$/, '').split('/').slice(-2).join('/') : 'MR（没有本地仓库）';
}

class ReviewView {
  constructor(deps) {
    this.deps = deps; // {call, post, uriFor, gitAPI, log}
    this.client = createClient(deps.call);
    this.target = { kind: 'worktree' };
    this.repos = null; // null: every folder of the window
    this.groups = []; // [{repo, name, compare, files, totals, unchanged, viewed:Set, error}]
    this.notes = []; // local threads of the groups' repositories
    this.mr = null; // model.mrSummary of the opened MR
    this.mrData = { inline: [], general: [], reviews: [] };
    this.mrError = '';
    this.mrUpdated = false;
    this.mrAt = 0; // when mrData was last fetched; shown in the view
    this.mrIdentity = ''; // server account scope of mrData
    this.mrSeq = 0; // changes when the opened MR changes
    this.mrReq = 0; // newest MR read/poll ownership
    this.mrScopeLost = false; // last read could not prove the account
    this.pollSeq = 0; // newest poll wins
    this.openSeq = 0; // newest user MR/target open wins
    this.editorSeq = 0; // newest file/comment navigation owns the editor
    this.notesSeq = 0;
    this.notesForceRender = false;
    this.disposed = false;
    this.error = '';
    this.loading = false;
    this.layout = 'tree';
    this.filter = '';
    this.showUnchanged = false;
    this.changed = new vscode.EventEmitter();
    this.onDidChangeTreeData = this.changed.event;
    this.ui = new Map(); // `${doc uri}#${kind}:${id}` -> vscode CommentThread
    this.uiInfo = new WeakMap(); // vscode CommentThread -> {kind:'note'|'mr', id}
    this.picks = new Map(); // requestId -> {resolve, timer}
    this.deliveries = new Map(); // requestId -> terminal delivery waiting for the page result
    this.git = null;
    this.mrTimer = null;
    this.notesTimer = null; // a reviewNotes push waiting to be read
    this.refreshTimer = null;
    this.filterTimer = null;
    this.groupsKeyCache = null; // { ref, key }
    this.notesKeyCache = null; // { ref, key }
    this.docNotesCache = null; // { ref, list, byDoc }
    this.mrInlineCache = null; // { ref, repo, byDoc }
    this.refreshing = false; // an automatic refresh is reading
    this.refreshAgain = false; // a change arrived while it read
    this.refreshAt = 0; // when the last automatic refresh started
    this.watchKey = null; // repos last sent in reviewWatch (JSON), null = none
    this.watched = [];
    this.seq = 0;
    this.started = false;
    this.mrOpening = 0;
    this.pendingNote = null; // { id, entry } waiting for openFromPage to finish loading
    this.canonCache = new Map();
    this.lastWorkingUri = null; // last ordinary working-tree file opened by review
    this.pendingReturnUri = null; // intended return target retained across a native failure
    this.reviewTabs = new Set(); // diff tab signatures opened by review
    this.reviewSnapshots = new Set(); // read-only git snapshot tabs opened by review
    this.current = null; // {repo, path} of the file review opened last (RV-15)
    this.currentNote = null; // id of the comment the keyboard went to last
    this.noteScope = { resolved: false, others: false }; // 「评论」 group (RV-12)
  }

  // ---- data ----

  canonicalDir(p) {
    return resolveCanonicalDir(p, this.canonCache);
  }

  canonicalFile(p) {
    return canonicalFile(p, this.canonCache);
  }

  clearCanonCache() {
    this.canonCache.clear();
    this.docNotesCache = null;
    this.mrInlineCache = null;
  }

  cancelPendingRefresh() {
    if (this.refreshTimer) {
      clearTimeout(this.refreshTimer);
      this.refreshTimer = null;
    }
    this.refreshAgain = false;
  }

  gitRepoFor(git, repo) {
    if (!git || !repo) return null;
    const list = git.repositories || [];
    const exact = list.find((r) => r && r.rootUri && r.rootUri.fsPath === repo);
    if (exact) return exact;
    const want = this.canonicalDir(repo);
    return list.find((r) => r && r.rootUri && r.rootUri.fsPath && this.canonicalDir(r.rootUri.fsPath) === want) || null;
  }

  folders() {
    return (vscode.workspace.workspaceFolders || []).map((f) => f.uri.fsPath);
  }

  repoList() {
    return this.repos || this.folders();
  }

  compares() {
    return this.groups.filter((g) => g.compare).map((g) => g.compare);
  }

  // mrCompare is the opened MR's comparison in the view, null until loaded.
  mrCompare() {
    if (!this.mr) return null;
    const mrCanon = this.mr.repo ? this.canonicalDir(this.mr.repo) : '';
    const g = this.groups.find((x) => x.compare && x.compare.kind === 'mr'
      && (x.repo === this.mr.repo || (mrCanon && this.canonicalDir(x.repo) === mrCanon)));
    return g ? g.compare : null;
  }

  // mrDrafts are the local notes that may go to the opened MR (RV-14).
  mrDrafts() {
    const cmp = this.mrCompare();
    return this.notes.filter((n) => !model.publishBlock(n, this.mr, cmp));
  }

  note(id) {
    return this.notes.find((n) => n.id === id);
  }

  async gitApi() {
    if (!this.git) this.git = await this.deps.gitAPI();
    return this.git;
  }

  async setTarget(target, repos) {
    this.started = true;
    this.pendingNote = null;
    this.cancelPendingRefresh();
    this.openSeq++;
    this.editorSeq++;
    this.mrSeq++; this.mrReq++; this.pollSeq++;
    this.target = target || { kind: 'worktree' };
    this.repos = Array.isArray(repos) && repos.length ? repos : null;
    if (this.target.kind !== 'mr') {
      this.mr = null;
      this.mrData = { inline: [], general: [], reviews: [] };
      this.mrError = '';
      this.mrAt = 0;
      this.mrIdentity = '';
      this.mrScopeLost = false;
    }
    this.mrUpdated = false;
    this.setMrContext();
    await this.refresh();
  }

  // setMrContext exposes the MR state to menus: an MR is open, its repository
  // is checked out locally, and the local commits are missing.
  setMrContext() {
    const mr = this.mr;
    vscode.commands.executeCommand('setContext', 'loom.review.mr', !!mr);
    vscode.commands.executeCommand('setContext', 'loom.review.mrLocal', !!(mr && mr.repo));
    vscode.commands.executeCommand('setContext', 'loom.review.mrNeedFetch', !!(mr && mr.needFetch));
  }

  // refresh(force) reloads the comparison and, for an MR, its comments.
  // force is the explicit user refresh: it bypasses the backend read cache.
  // Automatic refreshes (saving a file, a change on disk, the MR poll) use
  // the short TTL cache. quiet keeps the current list on screen while it
  // reads and repaints only when something changed.
  async refresh(force = false, quiet = false) {
    this.started = true;
    if (force) this.clearCanonCache();
    const seq = ++this.seq;
    if (!quiet) {
      this.loading = true;
      this.error = '';
      this.changed.fire();
    }
    const groups = [];
    const seen = new Set();
    const mrNoLocal = this.target.kind === 'mr' && (!this.mr || !this.mr.repo || this.mr.needFetch);
    if (!mrNoLocal) {
      const spec = model.specParams(this.target);
      await Promise.all(this.repoList().map(async (repo) => {
        const g = { repo, name: path.basename(repo), files: [], unchanged: [], viewed: new Set() };
        try {
          const res = await this.client.files(repo, spec, this.showUnchanged);
          g.compare = res.compare;
          g.repo = res.compare.repo;
          g.name = path.basename(g.repo);
          g.files = res.files || [];
          g.totals = res.totals;
          g.unchanged = res.unchanged || [];
          if (!this.mr || this.mr.repo !== g.repo) {
            const v = await this.client.viewed(g.repo, g.compare.head);
            for (const p of (v && v.paths) || []) g.viewed.add(p);
          }
        } catch (err) {
          g.error = errText(err);
        }
        groups.push(g);
      }));
    }
    if (seq !== this.seq) return;
    groups.sort((a, b) => a.repo.localeCompare(b.repo));
    const next = groups.filter((g) => (seen.has(g.repo) ? false : seen.add(g.repo)));
    const nextKey = model.groupsKey(next);
    const prevKey = this.groupsKeyCache && this.groupsKeyCache.ref === this.groups
      ? this.groupsKeyCache.key
      : model.groupsKey(this.groups);
    const still = quiet && !this.loading && nextKey === prevKey;
    this.groups = next;
    this.groupsKeyCache = { ref: next, key: nextKey };
    const tasks = [];
    let mrLoaded = false;
    if (this.mr) tasks.push(this.loadMR(force, { deferRender: true }).then((ok) => { mrLoaded = ok === true; }));
    tasks.push(this.loadNotes(quiet, { deferRender: true }));
    const results = await Promise.all(tasks);
    if (this.disposed || seq !== this.seq) return;
    this.loading = false;
    this.scheduleMRPoll();
    this.syncWatch();
    this.setNavContext();
    const notesChanged = results[results.length - 1] === true;
    if (mrLoaded || notesChanged) {
      this.changed.fire();
      this.renderComments();
    } else if (!quiet || !still) {
      this.changed.fire();
    }
    if (this.pendingNote && this.pendingNote.entry === this.openSeq) {
      const pendingId = this.pendingNote.id;
      this.pendingNote = null;
      this.revealNote(pendingId);
    }
  }

  // loadMR applies only the newest read for the currently opened MR. A failed
  // or unconfirmed read clears the previous account's comments; a late
  // response for an older MR/request is ignored before every mutation.
  async loadMR(force = false, { deferRender = false } = {}) {
    const mr = this.mr;
    if (!mr) return false;
    const gen = this.mrSeq;
    const req = ++this.mrReq;
    const current = () => !this.disposed && this.mr === mr && this.mrSeq === gen && this.mrReq === req;
    this.mrError = '';
    const commentsReq = Promise.resolve().then(() => this.client.mrComments(mr.url, { refresh: force }));
    const reviewReq = mr.repo
      ? Promise.resolve().then(() => this.client.mrFileReview(mr.url, { refresh: force }))
      : null;
    const [commentsRes, reviewRes] = reviewReq
      ? await Promise.allSettled([commentsReq, reviewReq])
      : [await commentsReq.then((value) => ({ status: 'fulfilled', value }), (reason) => ({ status: 'rejected', reason })), null];
    if (!current()) return false;
    if (commentsRes.status === 'rejected') {
      // A failed read can not prove the account scope: drop previous-account
      // comments instead of keeping them as live data.
      this.clearMRLive(errText(commentsRes.reason));
      return false;
    }
    const rawComments = commentsRes.value;
    const id = rawComments && typeof rawComments.identity === 'string' ? rawComments.identity : '';
    if (!id) {
      this.clearMRLive('无法确认代码托管工具账号身份，请刷新重试');
      return false;
    }
    let viewed = null;
    if (reviewRes) {
      if (reviewRes.status === 'rejected') {
        // The second read failed (identity changed/unavailable or a real
        // error): the preceding comments can no longer be proven live.
        this.clearMRLive(`MR 已看文件读取失败：${errText(reviewRes.reason)}`);
        this.deps.log(`mr file-review: ${errText(reviewRes.reason)}`);
        return false;
      }
      const rawReview = reviewRes.value;
      const reviewId = rawReview && typeof rawReview.identity === 'string' ? rawReview.identity : '';
      if (!reviewId || reviewId !== id) {
        // A second read in the same load changed or lost the account: the
        // comments accepted a moment ago are no longer this account's data.
        this.clearMRLive('无法确认代码托管工具账号身份，请刷新重试');
        return false;
      }
      viewed = model.mrViewed(rawReview);
    }
    if (this.mrIdentity && id !== this.mrIdentity) this.mrData = { inline: [], general: [], reviews: [] };
    this.mrIdentity = id;
    this.mrScopeLost = false;
    this.mrData = model.mrThreads(rawComments);
    this.mrAt = Date.now();
    if (viewed) {
      for (const g of this.groups) {
        if (g.repo !== mr.repo) continue;
        g.viewed = new Set();
        for (const p of viewed) g.viewed.add(p);
      }
      this.groupsKeyCache = null;
    }
    if (current() && !deferRender) { this.changed.fire(); this.renderComments(); }
    return true;
  }

  // clearViewed drops read marks that can no longer be attributed to the
  // current account/read.
  clearViewed(mr) {
    let cleared = false;
    for (const g of this.groups) {
      if (mr && g.repo === mr.repo) {
        g.viewed = new Set();
        cleared = true;
      }
    }
    if (cleared) this.groupsKeyCache = null;
  }

  // clearMRLive drops every MR-backed display value when a read can no
  // longer prove the current account. Local draft notes stay untouched; write
  // controls are blocked by mrScopeLost until a coherent refresh succeeds.
  clearMRLive(message) {
    this.mrData = { inline: [], general: [], reviews: [] };
    this.mrIdentity = '';
    this.mrAt = 0;
    this.mrError = message;
    this.mrScopeLost = true;
    this.clearViewed(this.mr);
    this.changed.fire();
    this.renderComments();
  }

  // loadNotes reads the threads of every repository of the view and of
  // the window (comments work in plain editors too).
  async loadNotes(quiet = false, { deferRender = false } = {}) {
    const seq = ++this.notesSeq;
    if (!quiet) this.notesForceRender = true;
    const repos = this.knownRepos();
    const perRepo = await Promise.all(repos.map(async (repo) => {
      try {
        return (await this.client.notes(repo, this.ontoOf(repo))) || [];
      } catch (err) {
        this.deps.log(`notes ${repo}: ${errText(err)}`);
        return [];
      }
    }));
    if (this.disposed || seq !== this.notesSeq) return false;
    const seenIds = new Set();
    const all = [];
    for (const list of perRepo) {
      for (const n of list) {
        if (n && n.id !== undefined) {
          if (seenIds.has(n.id)) continue;
          seenIds.add(n.id);
        }
        all.push(n);
      }
    }
    const force = this.notesForceRender;
    this.notesForceRender = false;
    const nextKey = JSON.stringify(all);
    const prevKey = quiet && !force
      ? (this.notesKeyCache && this.notesKeyCache.ref === this.notes ? this.notesKeyCache.key : JSON.stringify(this.notes))
      : null;
    const same = quiet && !force && nextKey === prevKey;
    this.notes = all;
    this.notesKeyCache = { ref: all, key: nextKey };
    this.docNotesCache = null;
    if (!same) {
      this.setNavContext();
      if (!deferRender) {
        this.changed.fire();
        this.renderComments();
      }
      return true;
    }
    return false;
  }

  // scheduleRefresh runs one quiet refresh REFRESH_DEBOUNCE after the first
  // change (a save, a reviewChanged push); later changes join it. While an
  // Agent keeps writing, refreshes start at most every REFRESH_GAP.
  scheduleRefresh() {
    if (this.disposed) return;
    if (this.view && !this.view.visible) return;
    if (!this.compares().some((c) => model.liveCompare(c))) return;
    if (this.refreshTimer) return;
    const wait = Math.max(REFRESH_DEBOUNCE, this.refreshAt + REFRESH_GAP - Date.now());
    this.refreshTimer = setTimeout(() => {
      this.refreshTimer = null;
      this.autoRefresh();
    }, wait);
  }

  async autoRefresh() {
    if (this.disposed) return;
    if (this.view && !this.view.visible) {
      this.refreshAgain = false;
      return;
    }
    if (this.refreshing) {
      this.refreshAgain = true;
      return;
    }
    this.refreshing = true;
    this.refreshAt = Date.now();
    try {
      await this.refresh(false, true);
    } finally {
      this.refreshing = false;
    }
    if (this.refreshAgain) {
      this.refreshAgain = false;
      if (!this.disposed && !(this.view && !this.view.visible)) this.scheduleRefresh();
    }
  }

  // syncWatch tells loomd which repositories to push changes for: those of
  // the live comparisons while the view is visible, none otherwise (WF-06).
  // resend repeats a non-empty request (loomd forgot it on a reconnect).
  syncWatch(resend = false) {
    const visible = !!(this.view && this.view.visible) && !this.disposed;
    const repos = visible ? model.watchRepos(this.groups) : [];
    const key = JSON.stringify(repos);
    if (key === (this.watchKey === null ? '[]' : this.watchKey) && !(resend && repos.length)) return;
    this.watched = repos;
    this.watchKey = repos.length ? key : null;
    this.deps.post({ type: 'reviewWatch', repos }); // not connected: onConnected sends it
  }

  // onConnected: the bridge (re)connected. Changes made while it was down
  // produced no push, so a watched view refreshes once.
  onConnected() {
    this.syncWatch(true);
    if (this.watchKey !== null) this.scheduleRefresh();
    // Thread changes while the bridge was down were not pushed (RV-05).
    this.reloadNotesSoon();
  }

  // onRepoChanged handles loomd's {type:"reviewChanged", repo}.
  onRepoChanged(repo) {
    const canon = typeof repo === 'string' && repo ? this.canonicalDir(repo) : '';
    if (this.watched.some((w) => w === repo || (canon && this.canonicalDir(w) === canon))) {
      this.scheduleRefresh();
    }
  }

  // onVisible: the view was shown or hidden. Shown again, a change made
  // while it was hidden is picked up by one quiet refresh.
  onVisible() {
    const was = this.watchKey !== null;
    this.syncWatch();
    this.scheduleMRPoll();
    if (this.view && !this.view.visible) {
      this.cancelPendingRefresh();
      return;
    }
    if (!was && this.watchKey !== null && !this.loading && !this.mrOpening) this.scheduleRefresh();
  }

  // onDidSaveDocument scopes save-triggered work: when visible, only refresh
  // if the saved file lives inside a live-compared repository; otherwise only
  // reload notes when the saved document actually carries a note.
  onDidSaveDocument(doc) {
    if (this.disposed || !doc || !doc.uri) return;
    const scheme = doc.uri.scheme;
    if (scheme !== 'file' && scheme !== 'vscode-remote') return;
    const raw = doc.uri.fsPath;
    if (!raw) return;
    let canon = null;
    const getCanon = () => (canon === null ? (canon = this.canonicalFile(raw)) : canon);
    const visible = !this.view || !!this.view.visible;
    if (visible) {
      const liveRepos = model.watchRepos(this.groups);
      if (liveRepos.some((r) => model.relPath(r, raw) !== null || model.relPath(this.canonicalDir(r), getCanon()) !== null)) {
        this.scheduleRefresh();
        return;
      }
    }
    if (this.notes.length) {
      const c = getCanon();
      const hasNote = this.notes.some((n) => {
        const abs = model.joinPath(n.repo, n.path);
        return abs === raw || abs === c || this.canonicalFile(abs) === c;
      });
      if (hasNote) this.reloadNotesSoon();
    }
  }

  // onNotesChanged handles loomd's {type:"reviewNotes", repo, change} (RV-05).
  // A resync has no repository: events were lost, so every thread is re-read.
  // Otherwise one burst in a known repository is one quiet re-read.
  onNotesChanged(repo, change) {
    if (change === 'resync') {
      this.reloadNotesSoon();
      return;
    }
    if (typeof repo !== 'string' || !repo) return;
    const canon = this.canonicalDir(repo);
    if (this.knownRepos().some((r) => r === canon || canon.startsWith(r + path.sep))) this.reloadNotesSoon();
  }

  reloadNotesSoon() {
    if (this.notesTimer) return;
    this.notesTimer = setTimeout(() => {
      this.notesTimer = null;
      if (!this.disposed) this.loadNotes(true);
    }, NOTES_DEBOUNCE);
  }

  scheduleMRPoll() {
    clearInterval(this.mrTimer);
    this.mrTimer = null;
    const mr = this.mr;
    const gen = this.mrSeq;
    if (!mr || !mr.head) return;
    if (this.view && !this.view.visible) return;
    this.mrTimer = setInterval(() => this.pollMR(mr, gen), MR_POLL);
  }

  // pollMR applies only a response for the still-current MR/generation. A
  // failed or unconfirmed poll clears comments and viewed marks for view.
  async pollMR(mr, gen) {
    const poll = ++this.pollSeq;
    const req = this.mrReq;
    const current = () => this.mr === mr && this.mrSeq === gen && this.mrReq === req && this.pollSeq === poll;
    if (!current()) return;
    try {
      const raw = await this.client.mrGet(mr.url);
      if (!current()) return;
      const id = raw && typeof raw.identity === 'string' ? raw.identity : '';
      if (!id || (this.mrIdentity && id !== this.mrIdentity)) {
        // Newer identity evidence invalidates an earlier comments read that
        // is still in flight; it must not repopulate the cleared view.
        this.mrReq++;
        this.failMRPoll('无法确认代码托管工具账号身份，请刷新重试');
        return;
      }
      const head = model.mrHead(raw);
      if (head && head !== mr.head && !this.mrUpdated) {
        this.mrUpdated = true;
        this.changed.fire();
        const pick = await vscode.window.showInformationMessage('Argo：MR 已更新（有新提交）', '刷新');
        if (pick && current()) await this.openMR(mr.url);
      }
    } catch (err) {
      if (!current()) return;
      this.mrReq++;
      this.failMRPoll(`MR 更新失败：${errText(err)}`);
      this.deps.log(`mr get: ${errText(err)}`);
    }
  }

  // failMRPoll handles a poll that could not prove the current account/read:
  // previous comments and viewed marks are removed, the view shows an error,
  // and the comment UI is repainted.
  failMRPoll(message) {
    this.clearMRLive(message);
  }

  dispose() {
    this.disposed = true;
    this.editorSeq++;
    this.notesSeq++;
    this.openSeq++; this.mrSeq++; this.mrReq++; this.pollSeq++;
    this.pendingNote = null;
    this.clearCanonCache();
    clearInterval(this.mrTimer);
    clearTimeout(this.notesTimer);
    clearTimeout(this.refreshTimer);
    clearTimeout(this.filterTimer);
    if (this.watchKey !== null) this.deps.post({ type: 'reviewWatch', repos: [] });
    this.watchKey = null;
    for (const p of this.picks.values()) {
      clearTimeout(p.timer);
      p.resolve?.(null);
    }
    this.picks.clear();
    for (const p of this.deliveries.values()) {
      clearTimeout(p.timer);
      p.reject(new Error('审阅视图已关闭'));
    }
    this.deliveries.clear();
    for (const t of this.ui.values()) t.dispose();
    this.ui.clear();
    this.reviewTabs.clear();
    this.reviewSnapshots.clear();
    this.changed?.dispose?.();
  }

  // ---- URIs ----

  fileUri(repo, rel) {
    return this.deps.uriFor(model.joinPath(repo, rel));
  }

  async resources(group, file) {
    const git = await this.gitApi();
    // FT174-01: a repository the Agent reached from a workspace root may lie
    // below the folders' scan depth; git: URIs need it opened in VS Code's
    // git (as openChanges does).
    let r = this.gitRepoFor(git, group.repo);
    if (!r && git.openRepository) {
      r = (await git.openRepository(this.deps.uriFor(group.repo))) || this.gitRepoFor(git, group.repo);
    }
    const gitRoot = (r && r.rootUri && r.rootUri.fsPath) || group.repo;
    return model.diffResources(group.compare, file, (rel) => this.fileUri(gitRoot, rel), (u, ref) => git.toGitUri(u, ref));
  }

  // ---- tree ----

  getTreeItem(el) {
    return el.item;
  }

  getChildren(el) {
    if (!el) return this.rootItems();
    return el.children ? el.children() : [];
  }

  node(item, children, extra) {
    return Object.assign({ item, children }, extra);
  }

  info(label, icon, tooltip) {
    const it = new vscode.TreeItem(label);
    it.iconPath = new vscode.ThemeIcon(icon);
    if (tooltip) it.tooltip = tooltip;
    return this.node(it);
  }

  rootItems() {
    const out = [];
    const first = this.compares()[0];
    const ok = this.groups.filter((g) => g.compare);
    const sum = model.sumTotals(ok);
    const target = new vscode.TreeItem(`对象：${model.targetLabel(this.target, first)}`);
    target.id = 'loom.review.target';
    target.iconPath = new vscode.ThemeIcon('git-compare');
    target.description = first ? `${model.compareEnds(this.target, first)} · ${sum.files} 个文件` : '点击选择审阅范围';
    target.tooltip = first
      ? `${model.viewTitle(this.target, first, sum)}\n点击切换对象：未提交改动 / 本分支 / Agent 改动 / MR`
      : '点击选择审阅范围：未提交改动 / 本分支 / Agent 改动 / MR';
    target.command = { command: 'loom.review.pickTarget', title: '选择审阅范围' };
    out.push(this.node(target));
    if (this.mr) out.push(...this.mrItems());
    if (this.loading) {
      out.push(this.info('正在加载…', 'loading~spin'));
      return out;
    }
    if (this.error) out.push(this.info(this.error, 'error', this.error));
    for (const g of this.groups.filter((x) => x.error)) out.push(this.info(`${g.name}：${g.error}`, 'error', g.error));
    if (ok.length) {
      const total = new vscode.TreeItem(model.formatCount(sum));
      total.id = 'loom.review.totals';
      total.iconPath = new vscode.ThemeIcon('diff');
      const left = this.target.kind === 'agent' ? model.leftOut(ok) : [];
      const look = nav.viewedCount(ok);
      const gen = sum.generated.files ? ` · 生成 +${sum.generated.added} −${sum.generated.removed}` : '';
      total.description = `正式 +${sum.prod.added} −${sum.prod.removed} · 测试 +${sum.test.added} −${sum.test.removed}${gen}${look.total ? ` · 已看 ${look.viewed}/${look.total}` : ''}${left.map((x) => ` · ${x.text}`).join('')}`;
      total.tooltip = [`正式：${model.formatCount(sum.prod)}`, `测试：${model.formatCount(sum.test)}`, `生成：${model.formatCount(sum.generated)}`]
        .concat(this.target.kind === 'agent' ? [model.AGENT_SCOPE] : [])
        .concat(left.map((x) => x.why))
        .concat(ok.length > 1 ? ok.map((g) => {
          const t = model.sumTotals([g]);
          return `${g.name}：${model.formatCount(t)}（正式 +${t.prod.added} −${t.prod.removed}，测试 +${t.test.added} −${t.test.removed}）`;
        }) : []).join('\n');
      out.push(this.node(total));
    }
    if (ok.length === 1) {
      out.push(...this.fileItems(ok[0]));
    } else {
      for (const g of ok) {
        const t = model.sumTotals([g]);
        const it = new vscode.TreeItem(g.name, vscode.TreeItemCollapsibleState.Expanded);
        it.id = `repo:${g.repo}`;
        it.iconPath = new vscode.ThemeIcon('repo');
        it.description = `${model.compareEnds(this.target, g.compare)} · ${model.formatCount(t)}`;
        it.tooltip = g.repo;
        out.push(this.node(it, () => this.fileItems(g)));
      }
    }
    if (this.notes.length) {
      // RV-12: by default the open comments on the compared files; the
      // rest stays one click away (评论显示范围…).
      // The counts are of every comment; the list may show fewer.
      const shown = this.visibleNotes();
      const open = this.notes.filter((n) => n.status !== 'resolved').length;
      const unread = this.notes.filter((n) => n.unread).length;
      const unsent = this.notes.filter(model.unsent).length;
      const hidden = this.notes.length - shown.length;
      const it = new vscode.TreeItem('评论', vscode.TreeItemCollapsibleState.Expanded);
      it.id = 'loom.review.comments';
      it.iconPath = new vscode.ThemeIcon('comment-discussion');
      it.description = `${open} 条未解决${unsent ? ` · ${unsent} 条未发送` : ''}${unread ? ` · ${unread} 条新回答` : ''}${hidden ? ` · 列出 ${shown.length} 条` : ''}`;
      it.tooltip = `${nav.noteScopeText(this.noteScope)}${hidden ? `\n另有 ${hidden} 条（已解决或在其它文件上）没有列出，点标题栏「…」里的「评论显示范围…」查看` : ''}`;
      it.contextValue = 'loomComments';
      out.push(this.node(it, () => (shown.length ? this.noteFileItems(shown)
        : [this.info('当前范围里没有评论', 'info'), this.scopeItem()])));
    }
    return out;
  }

  mrItems() {
    const mr = this.mr;
    const out = [];
    const title = new vscode.TreeItem(`${mr.number ? `MR !${mr.number} · ` : 'MR · '}${mr.title || mr.url}`);
    title.id = 'loom.review.mr';
    title.iconPath = new vscode.ThemeIcon('git-pull-request');
    title.description = [mr.author, mr.state, mr.source && mr.target ? `${mr.source} → ${mr.target}` : '',
      this.mrAt ? model.updatedText(this.mrAt) : ''].filter(Boolean).join(' · ');
    title.tooltip = `${mr.url}\n点击在浏览器打开`;
    title.command = { command: 'loom.review.openMRLink', title: '在浏览器打开' };
    out.push(this.node(title));
    const meta = [mr.checks ? `检查 ${mr.checks}` : '', mr.reviewStatus ? `评审 ${mr.reviewStatus}` : '',
      mr.reviewers.length ? `评审人 ${mr.reviewers.join('、')}` : ''].filter(Boolean);
    if (meta.length) out.push(this.info(meta.join(' · '), mr.checks === 'failed' ? 'error' : 'checklist'));
    if (!mr.repo) {
      const it = new vscode.TreeItem('没有找到这个 MR 的本地仓库，只显示讨论');
      it.iconPath = new vscode.ThemeIcon('warning');
      it.description = '选择本地仓库…';
      it.tooltip = '选择一个本地检出，按 git remote 匹配这个 MR 的仓库';
      it.command = { command: 'loom.review.pickMRRepo', title: '选择本地仓库' };
      out.push(this.node(it));
    }
    if (mr.needFetch) {
      const it = new vscode.TreeItem('本地缺少 MR 提交');
      it.iconPath = new vscode.ThemeIcon('cloud-download');
      it.description = '拉取并打开';
      it.tooltip = '拉取 MR 的源分支和目标分支（只更新远程跟踪引用，不动工作树和暂存区）';
      it.command = { command: 'loom.review.fetchMR', title: '拉取并打开 MR' };
      out.push(this.node(it));
    }
    if (this.mrUpdated) {
      const it = new vscode.TreeItem('MR 已更新（有新提交）');
      it.iconPath = new vscode.ThemeIcon('refresh');
      it.description = '刷新审阅';
      it.command = { command: 'loom.review.openMRAgain', title: '刷新 MR' };
      out.push(this.node(it));
    }
    if (this.mrError) out.push(this.info(`MR 评论更新失败：${this.mrError}${this.mrAt ? ` · 显示 ${model.updatedText(this.mrAt)}的数据` : ''}`, 'error', this.mrError));
    const drafts = this.mrDrafts();
    if (drafts.length) {
      const it = new vscode.TreeItem('提交评审…');
      it.id = 'loom.review.submit';
      it.iconPath = new vscode.ThemeIcon('check-all');
      it.description = `${drafts.length} 条本 MR 上的本地评论，提交后会在 MR 上公开`;
      it.tooltip = '选择本地草稿并在 Codebase 的 MR 上发布；只有点确认后才会对外写入一次。';
      it.command = { command: 'loom.review.submitReview', title: '提交评审到 MR' };
      out.push(this.node(it));
    }
    const general = this.mrData.general.concat(this.mrData.reviews.filter((r) => r.body.trim()));
    if (general.length) {
      const it = new vscode.TreeItem('MR 讨论', vscode.TreeItemCollapsibleState.Collapsed);
      it.id = 'loom.review.mrGeneral';
      it.iconPath = new vscode.ThemeIcon('comment-discussion');
      it.description = `${general.length} 条`;
      out.push(this.node(it, () => general.map((t) => this.mrGeneralItem(t))));
    }
    return out;
  }

  mrGeneralItem(t) {
    const review = !t.comments;
    const first = review ? t : t.comments[0] || { author: '', body: '' };
    const it = new vscode.TreeItem(`${first.author}：${first.body.split('\n')[0]}`.slice(0, 120));
    it.id = `mrGeneral:${t.id}`;
    it.iconPath = new vscode.ThemeIcon(review ? 'eye' : t.status === 'resolved' ? 'pass' : 'comment');
    it.description = review ? `评审 ${t.status}` : `${t.status === 'resolved' ? '已解决' : '未解决'} · ${t.comments.length} 条`;
    const md = new vscode.MarkdownString((review ? [t] : t.comments).map((c) => `**${c.author}** ${c.at}\n\n${c.body}`).join('\n\n---\n\n'));
    it.tooltip = md;
    it.contextValue = review ? 'mrReview' : `mrGeneral ${t.status === 'resolved' ? 'resolved' : 'unresolved'}`;
    return this.node(it, undefined, { mrThread: review ? undefined : t });
  }

  fileItems(group) {
    const counts = this.commentCounts(group.repo);
    const files = model.fileEntries(group, { filter: this.filter, showUnchanged: this.showUnchanged, commented: counts, untouched: nav.untouchedPaths(this.notes, group.repo) });
    if (!files.length) return [this.info(this.filter ? '没有匹配过滤条件的文件' : '没有改动', 'info')];
    // FT71-02: lock files, vendored and generated code fold at the end
    // (open when the filter asks for them); they stay in the list.
    const gen = files.filter((f) => f.generated);
    const out = model.buildTree(files.filter((f) => !f.generated), this.layout).map((n) => this.treeNode(group, n, counts));
    if (gen.length) {
      const asked = model.parseFilter(this.filter).is.includes('generated');
      const it = new vscode.TreeItem('生成的文件', asked ? vscode.TreeItemCollapsibleState.Expanded : vscode.TreeItemCollapsibleState.Collapsed);
      it.id = `generated:${group.repo}`;
      it.iconPath = new vscode.ThemeIcon('gear');
      const add = gen.reduce((n, f) => n + (f.added || 0), 0), rm = gen.reduce((n, f) => n + (f.removed || 0), 0);
      it.description = `${gen.length} 个 · +${add} −${rm}`;
      it.tooltip = '锁文件、vendor 与生成代码（.gitattributes 的 linguist-generated / -diff，固定名单，或文件头写明 Code generated … DO NOT EDIT）。不计入「已看」，「下一个未看」跳过它们。';
      out.push(this.node(it, () => model.buildTree(gen, 'flat').map((n) => this.treeNode(group, n, counts))));
    }
    return out;
  }

  treeNode(group, n, counts) {
    if (n.kind === 'dir') {
      const it = new vscode.TreeItem(n.name, vscode.TreeItemCollapsibleState.Collapsed);
      it.id = `dir:${group.repo}:${n.path}`;
      it.iconPath = vscode.ThemeIcon.Folder;
      const total = typeof n.fileCount === 'number' ? n.fileCount : model.countFiles(n.children);
      it.description = `${total}`;
      return this.node(it, () => n.children.map((c) => this.treeNode(group, c, counts)));
    }
    const f = n.file;
    const it = new vscode.TreeItem(n.name);
    it.id = `file:${group.repo}:${f.path}:${this.layout}`;
    it.resourceUri = this.fileUri(group.repo, f.path);
    if (f.unchanged) {
      it.description = '未改动';
    } else {
      const stat = f.binary ? '二进制' : `+${f.added || 0} −${f.removed || 0}`;
      const src = model.sourceTags(f); // FT50-02
      // FT10-03: other Agents that changed the file while this one did.
      const also = (f.alsoBy || []).map((a) => a.title || 'Agent').join('、');
      it.description = `${f.status}${f.oldPath ? ` ← ${f.oldPath}` : ''} ${stat}${f.test ? ' · 测试' : ''}${f.generated ? ' · 生成' : ''}${src.tags.map((x) => ` · ${x}`).join('')}${also ? ` · 也被 ${also} 改过` : ''}`;
      it.tooltip = `${f.path}\n${f.status} ${stat}${f.generated ? '（生成）' : f.test ? '（测试）' : '（正式）'}`
        + src.why.map((x) => '\n' + x).join('')
        + (also ? `\n${also} 在这个 Agent 开始之后也改过这个文件（它开始时还没有这个 Agent 的改动），后写的可能覆盖了先写的` : '');
      // Viewed marks are kept by blob, so a file that is gone has none.
      if (f.status !== 'D') {
        it.checkboxState = { state: group.viewed.has(f.path) ? vscode.TreeItemCheckboxState.Checked : vscode.TreeItemCheckboxState.Unchecked, tooltip: '已看' };
      }
    }
    const said = (counts || this.commentCounts(group.repo)).get(f.path);
    if (said) it.description = `${it.description || ''} · ${said} 条评论`.replace(/^ · /, '');
    it.contextValue = 'loomReviewFile';
    it.command = { command: 'loom.review.openFile', title: '打开对比', arguments: [group.repo, f.path] };
    return this.node(it, undefined, { group, file: f });
  }

  // ontoOf is the compared head commit of repo (RV-09: comments written on
  // an older commit are shown on it), undefined for the working tree.
  ontoOf(repo) {
    const want = this.canonicalDir(repo);
    const g = this.groups.find((x) => x.compare && (x.repo === repo || x.repo === want || this.canonicalDir(x.repo) === want));
    return g && /^[0-9a-f]{40}$/.test(g.compare.head || '') ? g.compare.head : undefined;
  }

  // docNotes are the threads to draw on documents: every thread on its own
  // version, plus a copy at the compared head for one written on an older
  // commit whose code is still found there (model.ontoCopy).
  docNotes() {
    return this.notes.concat(this.notes.map(model.ontoCopy).filter(Boolean));
  }

  docNotesIndex() {
    const cache = this.docNotesCache;
    if (cache && cache.ref === this.notes && cache.len === this.notes.length) {
      let same = true;
      for (let i = 0; i < cache.len; i++) {
        if (cache.snapshot[i] !== this.notes[i]) { same = false; break; }
      }
      if (same) return cache;
    }
    const list = this.docNotes();
    const byDoc = new Map();
    for (let i = 0; i < list.length; i++) {
      const n = list[i];
      const k = `${model.joinPath(this.canonicalDir(n.repo), n.path)}\0${n.ref || ''}`;
      let bucket = byDoc.get(k);
      if (!bucket) { bucket = []; byDoc.set(k, bucket); }
      bucket.push(n);
    }
    this.docNotesCache = { ref: this.notes, len: this.notes.length, snapshot: this.notes.slice(), list, byDoc };
    return this.docNotesCache;
  }

  // visibleNotes are the comments the 「评论」 group lists (RV-12).
  visibleNotes() {
    return nav.notesInView(this.notes, this.groups, this.noteScope, this.filter);
  }

  scopeItem() {
    const it = new vscode.TreeItem('评论显示范围…');
    it.iconPath = new vscode.ThemeIcon('filter');
    it.command = { command: 'loom.review.noteScope', title: '评论显示范围' };
    return this.node(it);
  }

  noteFileItems(list) {
    const byFile = new Map();
    for (const n of list) {
      const key = model.joinPath(n.repo, n.path);
      if (!byFile.has(key)) byFile.set(key, []);
      byFile.get(key).push(n);
    }
    return [...byFile.entries()].sort((a, b) => a[0].localeCompare(b[0])).map(([abs, list]) => {
      const n0 = list[0];
      const it = new vscode.TreeItem(this.groups.length > 1 ? `${path.basename(n0.repo)}/${n0.path}` : n0.path, vscode.TreeItemCollapsibleState.Expanded);
      it.id = `notes:${abs}`;
      it.resourceUri = this.fileUri(n0.repo, n0.path);
      it.description = `${list.filter((n) => n.status !== 'resolved').length} 条未解决`;
      const sorted = list.slice().sort((a, b) => a.startLine - b.startLine);
      return this.node(it, () => sorted.map((n) => this.noteItem(n)));
    });
  }

  noteItem(n) {
    const it = new vscode.TreeItem(`${model.linesLabel(n)}：${(n.messages[0] || { body: '' }).body.split('\n')[0]}`.slice(0, 120));
    it.id = `note:${n.id}`;
    it.iconPath = new vscode.ThemeIcon(n.status === 'resolved' ? 'pass' : n.unread ? 'circle-filled' : n.status === 'answered' ? 'comment-discussion' : 'comment');
    it.description = model.noteLabel(n);
    it.contextValue = model.noteContext(n, this.mr, this.mrCompare());
    it.command = { command: 'loom.review.revealNote', title: '定位评论', arguments: [n.id] };
    return this.node(it, undefined, { noteId: n.id });
  }

  // ---- commands: files ----

  findFile(repo, rel) {
    const g = this.groups.find((x) => x.repo === repo && x.compare);
    if (!g) return null;
    const f = (g.files || []).find((x) => x.path === rel) || ((g.unchanged || []).includes(rel) ? { path: rel, status: '', unchanged: true } : null);
    return f && { group: g, file: f };
  }

  diffTitle(group, rel) {
    return model.diffTitle(this.target, group.compare, rel);
  }

  async openFile(repo, rel) {
    const hit = this.findFile(repo, rel);
    if (!hit || this.disposed) return;
    const seq = ++this.editorSeq;
    const current = () => seq === this.editorSeq && !this.disposed;
    this.current = { repo: hit.group.repo, path: rel };
    try {
      const [here, left, right] = await this.resources(hit.group, hit.file);
      if (!current()) return;
      this.pendingReturnUri = null; // a newly chosen review file owns the next return
      if (here && hit.file.status !== 'D') this.lastWorkingUri = here;
      // An image opens the visual comparison tab (side-by-side, overlay
      // slider, difference highlight) instead of the native binary diff.
      // Added and deleted images keep the same tab with one side missing.
      if (imageDiff.isImagePath(rel) && !hit.file.unchanged) {
        await this.deps.openImageDiff({ left, right, title: this.diffTitle(hit.group, rel), path: rel,
          missingBefore: '对比基准里没有这个文件', missingAfter: '这个文件已删除' });
        return;
      }
      if (left && right && !hit.file.unchanged) {
        await vscode.commands.executeCommand('vscode.diff', left, right, this.diffTitle(hit.group, rel), { preview: true });
        if (!current()) return;
        const tab = vscode.window.tabGroups?.activeTabGroup?.activeTab;
        if (tab?.input instanceof vscode.TabInputTextDiff) this.reviewTabs.add(this.tabKey(tab.input));
      } else {
        await vscode.commands.executeCommand('vscode.open', right || left || here, { preview: true });
        if (!current()) return;
        const tab = vscode.window.tabGroups?.activeTabGroup?.activeTab;
        if (tab?.input instanceof vscode.TabInputText && tab.input.uri.scheme === 'git') this.reviewSnapshots.add(tab.input.uri.toString());
      }
    } catch (err) {
      if (current()) showError('打开对比', err);
    }
  }

  tabKey(input) { return `${input?.original?.toString() || ''}|${input?.modified?.toString() || ''}`; }

  pruneClosedTabs() {
    if (!this.reviewTabs.size && !this.reviewSnapshots.size) return;
    const groups = vscode.window.tabGroups?.all;
    if (!Array.isArray(groups)) return;
    const liveDiffs = new Set();
    const liveSnaps = new Set();
    const Diff = vscode.TabInputTextDiff;
    const Text = vscode.TabInputText;
    for (const group of groups) {
      for (const tab of group?.tabs || []) {
        const input = tab?.input;
        if (Diff && input instanceof Diff) liveDiffs.add(this.tabKey(input));
        else if (Text && input instanceof Text && input.uri?.scheme === 'git') liveSnaps.add(input.uri.toString());
      }
    }
    for (const k of this.reviewTabs) if (!liveDiffs.has(k)) this.reviewTabs.delete(k);
    for (const k of this.reviewSnapshots) if (!liveSnaps.has(k)) this.reviewSnapshots.delete(k);
  }
  // Only a genuine native FileNotFound means a deleted counterpart. EACCES,
  // provider or IO errors must reach the caller and keep the page's review
  // state instead of being treated as "missing file".
  async uriExists(uri) {
    try {
      await vscode.workspace.fs.stat(uri);
      return true;
    } catch (err) {
      if (err?.code === 'FileNotFound') return false;
      throw err;
    }
  }

  // workingUri maps a diff side back to the editable working-tree file. A
  // git: URI points at a commit/index snapshot; its query carries the path.
  workingUri(uri) {
    if (!uri) return null;
    if (uri.scheme === 'git') {
      try {
        const q = JSON.parse(uri.query || '{}');
        if (typeof q.path === 'string' && q.path.startsWith('/')) return this.deps.uriFor(q.path);
      } catch { /* fall through */ }
      return null;
    }
    return uri;
  }

  // backToCode is the page's explicit「代码」action after a successful ACK.
  // It closes only a review-owned diff or read-only git snapshot, then opens
  // the intended working-tree file when one exists. User/restored text
  // editors (including untitled/remote buffers), dirty buffers, image/PDF
  // previews and untracked diffs are left in place.
  async backToCode() {
    const tab = vscode.window.tabGroups?.activeTabGroup?.activeTab;
    const input = tab?.input;
    const Diff = vscode.TabInputTextDiff;
    const Text = vscode.TabInputText;
    const preferred = this.pendingReturnUri;
    if (preferred) {
      // A previous attempt closed the review-owned tab but failed on the
      // native file operation. Retry must return the same reviewed file, not
      // whichever ordinary editor became active after the close.
      if (await this.uriExists(preferred)) {
        try {
          const doc = await vscode.workspace.openTextDocument(preferred);
          await vscode.window.showTextDocument(doc, { preview: false, preserveFocus: false });
          this.lastWorkingUri = preferred;
          this.pendingReturnUri = null;
          return { ok: true, opened: true, retry: true, path: preferred.fsPath };
        } catch (err) {
          return { ok: false, error: String((err && err.message) || err) };
        }
      }
      this.pendingReturnUri = null;
    }
    let target = null;
    let activeText = false;
    let closed = false;
    let kept = false;
    if (Diff && input instanceof Diff) {
      const key = this.tabKey(input);
      if (this.reviewTabs.has(key)) {
        target = this.workingUri(input.modified) || this.workingUri(input.original);
        const didClose = await vscode.window.tabGroups.close(tab);
        if (!didClose) return { ok: false, error: '对比标签没有关闭（可能未保存），请处理后重试' };
        this.reviewTabs.delete(key);
        this.pendingReturnUri = target;
        closed = true;
      } else {
        kept = true; // a user diff opened outside review is not ours to close
      }
    } else if (Text && input instanceof Text) {
      const uri = input.uri;
      if (uri.scheme === 'git') {
        const snapKey = uri.toString();
        if (this.reviewSnapshots.has(snapKey)) {
          // A historical snapshot of a deleted file must not resurrect its
          // git path. Keep the prior ordinary target exactly as normal D does.
          target = preferred || this.lastWorkingUri;
          const didClose = await vscode.window.tabGroups.close(tab);
          if (!didClose) return { ok: false, error: '历史对比标签没有关闭，请处理后重试' };
          this.reviewSnapshots.delete(snapKey);
          // A retry after a native failure must return that same intended
          // file, not whichever ordinary editor the close revealed.
          if (target) this.pendingReturnUri = target;
          closed = true;
        } else {
          kept = true;
        }
      } else {
        // An already-open ordinary text buffer: focus it without a
        // filesystem-provider existence check (untitled/remote included).
        target = uri;
        activeText = true;
        this.pendingReturnUri = null;
      }
    } else if (input !== undefined) {
      kept = true; // native preview/webview/custom editor: preserve it
    }
    if (!target && !kept) target = preferred || this.lastWorkingUri;
    if (target && !activeText && !(await this.uriExists(target))) target = null;
    if (!target) {
      await vscode.commands.executeCommand('workbench.action.focusActiveEditorGroup');
      return { ok: true, opened: false, closed, kept, missing: true };
    }
    try {
      const doc = await vscode.workspace.openTextDocument(target);
      await vscode.window.showTextDocument(doc, { preview: false, preserveFocus: false });
      if (!activeText) this.lastWorkingUri = target;
      this.pendingReturnUri = null;
      return { ok: true, opened: true, closed, kept, path: target.fsPath };
    } catch (err) {
      return { ok: false, error: String((err && err.message) || err) };
    }
  }

  async openAll() {
    const items = [];
    let order = nav.fileOrder(this.groups, { filter: this.filter, layout: this.layout, notes: this.notes }).filter((e) => !e.file.binary);
    if (order.length > OPEN_ALL_ASK) {
      // RV-17: hundreds of diffs in one editor are slow to open and hard to
      // follow; offer the ones still to look at first.
      const todo = order.filter(nav.needsLook);
      const pick = await vscode.window.showQuickPick([
        { label: `只打开未看的 ${todo.length} 个文件`, todo: true },
        { label: `全部 ${order.length} 个文件` },
      ], { placeHolder: `有 ${order.length} 个文件，全部打开会比较慢` });
      if (!pick) return;
      if (pick.todo) order = todo;
    }
    try {
      for (const e of order) items.push(await this.resources(e.group, e.file));
    } catch (err) {
      showError('打开多文件对比', err);
      return;
    }
    if (!items.length) {
      vscode.window.showInformationMessage('Argo：没有可打开的改动');
      return;
    }
    await vscode.commands.executeCommand('vscode.changes', `Argo 审阅：${model.targetLabel(this.target, this.compares()[0])}`, items);
  }

  async setViewed(el, checked) {
    const { group: g, file: f } = el || {};
    if (!g || !f) return;
    const had = g.viewed.has(f.path);
    if (checked) g.viewed.add(f.path);
    else g.viewed.delete(f.path);
    this.groupsKeyCache = null;
    this.changed.fire();
    try {
      await this.client.setViewed(g.repo, g.compare.head, f.path, checked);
      if (this.mr && this.mr.repo === g.repo) await this.client.mrSetFileReview(this.mr.url, [f.path], checked);
    } catch (err) {
      if (had) g.viewed.add(f.path);
      else g.viewed.delete(f.path);
      this.groupsKeyCache = null;
      this.changed.fire();
      showError('标记已看', err);
    }
  }

  // ---- keyboard (RV-15) ----

  // setNavContext enables the keyboard commands while there is something
  // to go to: files of a loaded comparison, comments.
  setNavContext() {
    vscode.commands.executeCommand('setContext', 'loom.review.ready', this.groups.some((g) => g.compare && (g.files || []).length));
    vscode.commands.executeCommand('setContext', 'loom.review.hasNotes', this.notes.length > 0);
  }

  commentCounts(repo) {
    return nav.commentCounts(this.notes, repo);
  }

  // currentFile is the review file in the active editor (a review diff or
  // the plain file), else the one review opened last.
  currentFile() {
    const input = vscode.window.tabGroups?.activeTabGroup?.activeTab?.input;
    let uri = null;
    if (vscode.TabInputTextDiff && input instanceof vscode.TabInputTextDiff) uri = this.workingUri(input.modified) || this.workingUri(input.original);
    else if (vscode.TabInputText && input instanceof vscode.TabInputText) uri = this.workingUri(input.uri);
    if (uri && uri.fsPath) {
      const abs = this.canonicalFile(uri.fsPath);
      for (const g of this.groups) {
        if (!g.compare) continue;
        const rel = model.relPath(g.repo, uri.fsPath) || model.relPath(this.canonicalDir(g.repo), abs);
        if (rel && (g.files || []).some((f) => f.path === rel)) return { repo: g.repo, path: rel };
      }
    }
    return this.current;
  }

  // nextFile opens the next (dir 1) or previous file still to look at, in
  // the view's order across repositories.
  async nextFile(dir = 1, from = this.currentFile(), precomputedOrder = null) {
    const order = precomputedOrder || nav.fileOrder(this.groups, { filter: this.filter, layout: this.layout, notes: this.notes });
    if (!order.length) {
      vscode.window.showInformationMessage('Argo：审阅视图里没有改动的文件');
      return;
    }
    const e = nav.nextUnviewed(order, from, dir);
    if (!e) {
      vscode.window.showInformationMessage(`Argo：${order.length} 个文件都已看过`);
      return;
    }
    await this.openFile(e.repo, e.path);
  }

  // markViewedAndNext marks the current file 「已看」 and opens the next one.
  async markViewedAndNext() {
    const cur = this.currentFile();
    const groups = this.groups;
    const filter = this.filter;
    const layout = this.layout;
    const notes = this.notes;
    const order = nav.fileOrder(groups, { filter, layout, notes });
    const e = cur && order.find((x) => x.repo === cur.repo && x.path === cur.path);
    if (e && nav.needsLook(e)) {
      await this.setViewed({ group: e.group, file: e.file }, true);
    }
    const viewFilter = this.filter && /\bis:(?:unviewed|viewed)\b/i.test(this.filter);
    const sameInputs = this.groups === groups && this.filter === filter && this.layout === layout && this.notes === notes;
    await this.nextFile(1, cur, sameInputs && !viewFilter ? order : null);
  }

  // nextComment goes to the next (dir 1) or previous open comment of the
  // 「评论」 group, across files: from the cursor, or the last one visited.
  async nextComment(dir = 1) {
    const list = nav.noteOrder(this.visibleNotes());
    if (!list.length) {
      vscode.window.showInformationMessage('Argo：没有未解决的评论');
      return;
    }
    const cur = { id: this.currentNote };
    const ed = vscode.window.activeTextEditor;
    const info = ed && this.docInfo(ed.document);
    if (info) Object.assign(cur, { abs: info.abs, line: ed.selection.active.line + 1 });
    const n = nav.nextNote(list, cur, dir);
    if (n) await this.revealNote(n.id);
  }

  // setNoteScope picks what the 「评论」 group lists (RV-12).
  async setNoteScope() {
    const items = [
      { label: '显示已解决的评论', key: 'resolved', picked: !!this.noteScope.resolved },
      { label: '显示其它文件上的评论', description: '不在当前对比里的文件', key: 'others', picked: !!this.noteScope.others },
    ];
    const picks = await vscode.window.showQuickPick(items, { canPickMany: true, placeHolder: '评论列表默认只显示当前对比文件上未解决的评论' });
    if (!picks) return;
    this.noteScope = { resolved: picks.some((p) => p.key === 'resolved'), others: picks.some((p) => p.key === 'others') };
    this.changed.fire();
  }

  async search() {
    const groups = this.groups.filter((g) => g.compare);
    if (!groups.length) return;
    const committed = groups.filter((g) => g.compare.head);
    if (!committed.length) {
      // The compared version is the working tree: VS Code's own search.
      await vscode.commands.executeCommand('workbench.action.findInFiles');
      return;
    }
    const names = committed.map((g) => g.compare.headRef || model.shortRef(g.compare.head)).join('、');
    const q = await vscode.window.showInputBox({ prompt: `在 ${names} 中搜索（不区分大小写，按字面匹配）` });
    if (!q) return;
    const picks = [];
    let truncated = false;
    try {
      const results = await Promise.all(committed.map((g) => this.client.grep(g.repo, g.compare.head, q)));
      for (let i = 0; i < committed.length; i++) {
        const g = committed[i];
        const res = results[i];
        truncated = truncated || !!res.truncated;
        for (const m of res.matches || []) {
          picks.push({ label: `${committed.length > 1 ? g.name + '/' : ''}${m.path}:${m.line}`, description: String(m.text || '').trim().slice(0, 200), group: g, match: m });
        }
      }
    } catch (err) {
      showError('搜索', err);
      return;
    }
    if (!picks.length) {
      vscode.window.showInformationMessage(`Argo：没有找到「${q}」`);
      return;
    }
    const pick = await vscode.window.showQuickPick(picks, { placeHolder: `${picks.length} 条结果${truncated ? '（已截断）' : ''}`, matchOnDescription: true });
    if (!pick) return;
    const git = await this.gitApi();
    let r = this.gitRepoFor(git, pick.group.repo);
    if (!r && git.openRepository) {
      r = (await git.openRepository(this.deps.uriFor(pick.group.repo))) || this.gitRepoFor(git, pick.group.repo);
    }
    const gitRoot = (r && r.rootUri && r.rootUri.fsPath) || pick.group.repo;
    const uri = git.toGitUri(this.fileUri(gitRoot, pick.match.path), pick.group.compare.head);
    const pos = new vscode.Position(Math.max(0, pick.match.line - 1), 0);
    await vscode.window.showTextDocument(uri, { selection: new vscode.Range(pos, pos), preview: true });
  }

  async refNames(repo) {
    try {
      const git = await this.gitApi();
      const r = this.gitRepoFor(git, repo)
        || (typeof git.getRepository === 'function' && (git.getRepository(vscode.Uri.file(repo)) || git.getRepository(this.deps.uriFor(repo))));
      if (!r) return [];
      const refs = typeof r.getRefs === 'function' ? await r.getRefs({}) : r.state.refs;
      const kinds = ['分支', '远程分支', '标签'];
      return (refs || []).filter((x) => x.name).map((x) => ({ label: x.name, description: kinds[x.type] || '' }));
    } catch (err) {
      this.deps.log(`refs ${repo}: ${errText(err)}`);
      return [];
    }
  }

  async pickRef(repo, placeHolder, defaultLabel) {
    const items = [];
    if (defaultLabel) items.push({ label: defaultLabel.label, description: defaultLabel.description, value: '' });
    items.push(...(await this.refNames(repo)).map((x) => Object.assign(x, { value: x.label })));
    items.push({ label: '$(edit) 输入引用或提交…', manual: true });
    const p = await vscode.window.showQuickPick(items, { placeHolder, matchOnDescription: true });
    if (!p) return undefined;
    if (p.manual) {
      const v = await vscode.window.showInputBox({ prompt: placeHolder });
      return v === undefined ? undefined : v.trim();
    }
    return p.value;
  }

  async pickRepo() {
    const repos = this.folders();
    if (repos.length <= 1) return repos[0];
    const p = await vscode.window.showQuickPick(repos.map((r) => ({ label: path.basename(r), description: r, repo: r })), { placeHolder: '选择仓库' });
    return p && p.repo;
  }

  async pickTarget() {
    const pick = await vscode.window.showQuickPick([
      { label: '$(edit) 未提交改动', description: 'HEAD → 当前工作区（含暂存区）', kind: 'worktree' },
      { label: '$(git-branch) 本分支', description: '本分支相对基准（默认 origin/HEAD）', kind: 'branch' },
      { label: '$(hubot) Agent 改动', description: '这个 Agent 开始工作时的提交 → 当前工作区', kind: 'agent' },
      { label: '$(git-pull-request) MR', description: '粘贴 MR 链接，自动匹配本地仓库和 base/head', kind: 'mr' },
      { label: '$(history) 上次审阅之后', description: '上次标「已看」或「让 Agent 改」时的工作区 → 现在', kind: 'since' },
      { label: '$(git-compare) 任意两个引用', description: '分支、提交或标签之间直接对比（WF-13）', kind: 'refs' },
    ], { placeHolder: '选择要审阅的对象' });
    if (!pick) return;
    if (pick.kind === 'worktree') return this.setTarget({ kind: 'worktree' });
    if (pick.kind === 'since') return this.setTarget({ kind: 'since' });
    if (pick.kind === 'mr') return this.openMR();
    if (pick.kind === 'agent') {
      const target = await this.pickAgent('compare');
      if (!target) return;
      if (!target.run) {
        vscode.window.showWarningMessage('Argo：选中的不是 Argo 托管的 Agent，无法确定它的改动');
        return;
      }
      return this.setTarget({ kind: 'agent', run: String(target.run), title: target.name ? String(target.name) : undefined });
    }
    const repo = await this.pickRepo();
    if (!repo) return;
    if (pick.kind === 'refs') {
      const base = await this.pickRef(repo, '基准（base）：分支、提交或标签');
      if (!base) return;
      const head = await this.pickRef(repo, `对比（head）：与 ${base} 对比`, { label: 'HEAD', description: '当前检出的提交' });
      if (head === undefined) return;
      return this.setTarget({ kind: 'refs', base, head: head || 'HEAD' }, [repo]);
    }
    // FT71-01: name the default the comparison will really use.
    const d = await this.client.defaultBase(repo).catch(() => null);
    const base = await this.pickRef(repo, '基准', { label: '$(star) 默认基准', description: d && d.label ? d.label : 'origin/HEAD 指向的分支，没有就 main/master' });
    if (base === undefined) return;
    const scope = await vscode.window.showQuickPick([
      { label: '含未提交改动', description: '基准 → 当前工作区', committed: false },
      { label: '只看已提交', description: '基准的 merge-base → 本地 HEAD', committed: true },
    ], { placeHolder: '范围' });
    if (!scope) return;
    return this.setTarget({ kind: 'branch', base: base || undefined, committed: scope.committed || undefined }, base ? [repo] : null);
  }

  async openMR(input, repoHint, fetch) {
    const entry = ++this.openSeq;
    this.pendingNote = null;
    let mr = input;
    if (!mr) {
      mr = await vscode.window.showInputBox({
        prompt: '粘贴 MR 链接或 仓库!编号；会自动匹配本地仓库和 base/head',
        validateInput: (v) => (/^https:\/\/[A-Za-z0-9.-]+\/\S+\/(?:merge_requests|pull)\/\d+\/?$/.test(v.trim()) || /^[\w.\-/]+![1-9]\d*$/.test(v.trim())
          ? '' : '只接受 https://…/merge_requests/N（或 /pull/N）链接或 仓库!编号'),
      });
      if (!mr) return;
      if (entry !== this.openSeq) return;
    }
    this.started = true;
    this.cancelPendingRefresh();
    this.mrOpening++;
    let opened;
    try {
      opened = await this.client.openMR(mr.trim(), repoHint, fetch);
    } catch (err) {
      if (entry === this.openSeq) showError(fetch ? '拉取并打开 MR' : '打开 MR', err);
      return;
    } finally {
      this.mrOpening--;
    }
    if (entry !== this.openSeq || this.disposed) return;
    this.editorSeq++;
    this.mrSeq++; this.mrReq++; this.pollSeq++;
    this.mr = model.mrSummary(opened);
    this.mrIdentity = typeof opened.identity === 'string' ? opened.identity : '';
    this.mrData = { inline: [], general: [], reviews: [] };
    this.mrError = '';
    this.mrAt = 0;
    this.mrScopeLost = false;
    const spec = this.mr.spec;
    const target = spec ? { kind: 'mr', base: spec.base, head: spec.head, mr: this.mr.url, title: this.mr.title } : { kind: 'mr', mr: this.mr.url, title: this.mr.title };
    this.target = target;
    this.repos = this.mr.repo ? [this.mr.repo] : null;
    this.mrUpdated = false;
    this.setMrContext();
    // Opening an MR is explicit: read its current comments rather than the
    // last cached copy.
    await this.refresh(true);
  }

  // pickMRRepo opens the same MR against a locally chosen checkout when the
  // automatic remote match found none.
  async pickMRRepo() {
    if (!this.mr) return;
    const repo = await this.pickRepo();
    if (!repo) return;
    return this.openMR(this.mr.url, repo);
  }

  setFilterText(v, { debounce = false } = {}) {
    this.filter = String(v || '').trim();
    if (this.view) this.view.description = this.filter ? `过滤：${this.filter}` : '';
    vscode.commands.executeCommand('setContext', 'loom.review.filtered', !!this.filter);
    clearTimeout(this.filterTimer);
    this.filterTimer = null;
    if (debounce) {
      this.filterTimer = setTimeout(() => {
        this.filterTimer = null;
        if (!this.disposed) this.changed.fire();
      }, FILTER_DEBOUNCE);
    } else {
      this.changed.fire();
    }
  }

  // setFilter filters while typing (RV-16); Esc puts the previous filter
  // back. Besides path words: is:unviewed / is:viewed / is:commented /
  // is:untouched / is:prod / is:test, status:A|M|D|R.
  setFilter() {
    const was = this.filter;
    const box = vscode.window.createInputBox();
    box.value = this.filter;
    box.prompt = '按路径过滤（空格分隔多个词）；还可以用 is:unviewed、is:commented、is:untouched（发给 Agent 后代码没动的评论）、is:prod、is:test、is:generated、status:AMD。留空清除';
    box.placeholder = '例如 handler is:unviewed';
    let done = false;
    box.onDidChangeValue((v) => this.setFilterText(v, { debounce: true }));
    box.onDidAccept(() => {
      done = true;
      if (this.filterTimer) {
        clearTimeout(this.filterTimer);
        this.filterTimer = null;
        if (!this.disposed) this.changed.fire();
      }
      box.hide();
    });
    box.onDidHide(() => {
      if (!done) this.setFilterText(was);
      else if (this.filterTimer) {
        clearTimeout(this.filterTimer);
        this.filterTimer = null;
        if (!this.disposed) this.changed.fire();
      }
      box.dispose();
    });
    box.show();
  }

  toggleLayout() {
    this.layout = this.layout === 'tree' ? 'flat' : 'tree';
    vscode.commands.executeCommand('setContext', 'loom.review.flat', this.layout === 'flat');
    this.changed.fire();
  }

  toggleUnchanged() {
    this.showUnchanged = !this.showUnchanged;
    vscode.commands.executeCommand('setContext', 'loom.review.showUnchanged', this.showUnchanged);
    return this.refresh();
  }

  // ---- comments ----

  knownRepos() {
    const out = new Set(this.groups.filter((g) => g.compare).map((g) => this.canonicalDir(g.repo)));
    if (this.git) {
      for (const r of this.git.repositories || []) {
        if (r && r.rootUri && r.rootUri.fsPath) out.add(this.canonicalDir(r.rootUri.fsPath));
      }
    }
    return [...out];
  }

  // docInfo maps a document to {abs, repo, rel, ref, side}: git: documents
  // are a commit's version, file documents the working tree. Paths are
  // canonicalized against symlinked workspace roots while CommentThreads stay
  // anchored to the original doc.uri.
  docInfo(doc, repos, compares) {
    const uri = doc.uri;
    let abs;
    let ref = '';
    if (uri.scheme === 'git') {
      try {
        const q = JSON.parse(uri.query);
        abs = q.path;
        ref = q.ref || '';
      } catch (err) {
        return null;
      }
      if (!ref || ref === '~' || ref === 'HEAD~' || /^~\d*$/.test(ref)) return null; // index versions
    } else if (uri.scheme === 'file' || uri.scheme === 'vscode-remote') {
      abs = uri.fsPath;
    } else {
      return null;
    }
    if (typeof abs !== 'string' || !abs) return null;
    const canonAbs = this.canonicalFile(abs);
    const list = repos ? repos.map((r) => this.canonicalDir(r)) : this.knownRepos();
    const repo = model.repoOf(list, canonAbs);
    if (!repo) return null;
    return { abs: canonAbs, repo, rel: model.relPath(repo, canonAbs), ref, side: model.docSide(ref, compares || this.compares()) };
  }

  provideCommentingRanges(doc) {
    if (doc.lineCount === 0 || !this.docInfo(doc)) return [];
    return [new vscode.Range(0, 0, doc.lineCount - 1, 0)];
  }

  // submit is the comment widget's primary action (Cmd+Enter): a new
  // thread, a reply on a local thread, or a reply on an MR thread.
  async submit(reply) {
    const text = reply && reply.text && reply.text.trim();
    if (!text) return;
    const ui = reply.thread;
    const known = this.uiInfo.get(ui);
    try {
      if (known && known.kind === 'note') {
        const n = await this.client.reply(known.id, text);
        // RV-04: a follow-up in a thread that went to an Agent goes to it.
        if (n && model.followTarget(n)) this.followUp(n);
      } else if (known && known.kind === 'mr') {
        if (!this.mr) throw new Error('没有打开的 MR');
        await this.client.mrReply(this.mr.url, known.id, text);
        await this.loadMR();
      } else {
        await this.createFrom(ui, text);
      }
    } catch (err) {
      showError('评论', err);
      return;
    }
    await this.loadNotes();
  }

  // createFrom stores the comment typed into a new thread widget.
  async createFrom(ui, text) {
    const doc = vscode.workspace.textDocuments.find((d) => d.uri.toString() === ui.uri.toString()) || await vscode.workspace.openTextDocument(ui.uri);
    const info = this.docInfo(doc);
    if (!info) throw new Error('这个文件不在 Argo 工作区的仓库里');
    const lines = model.selectionLines(ui.range || new vscode.Range(0, 0, 0, 0));
    const mr = this.mr && this.canonicalDir(this.mr.repo) === info.repo ? this.mr : null;
    const note = await this.client.createNote(model.newNoteBody(info, lines, text, mr));
    ui.dispose();
    return note;
  }

  // submitAndAsk is the comment widget's 「评论并问 Agent」 (RV-03): the new
  // thread is stored and then goes through 「问 Agent」.
  async submitAndAsk(reply) {
    const text = reply && reply.text && reply.text.trim();
    if (!text || this.uiInfo.get(reply.thread)) return;
    let note;
    try {
      note = await this.createFrom(reply.thread, text);
    } catch (err) {
      showError('评论', err);
      return;
    }
    await this.loadNotes();
    if (note && note.id) await this.ask(note.id);
  }

  docRange(doc, startLine, endLine) {
    const s = Math.min(Math.max(0, startLine - 1), Math.max(0, doc.lineCount - 1));
    const e = Math.min(Math.max(s, endLine - 1), Math.max(0, doc.lineCount - 1));
    return new vscode.Range(s, 0, e, doc.lineCount ? doc.lineAt(e).text.length : 0);
  }

  noteRange(doc, n) {
    return n.outdated ? this.docRange(doc, 1, 1) : this.docRange(doc, n.startLine, n.endLine);
  }

  putNoteThread(doc, docUri, n, mr, mrCompare, seen) {
    // RV-08: an outdated thread no longer sits on lines that now hold
    // other code: it moves to the top of the file and shows the code it
    // was written on.
    const range = this.noteRange(doc, n);
    const key = `${docUri}#note:${n.id}`;
    if (seen) seen.add(key);
    const label = model.noteLabel(n);
    const contextValue = model.noteContext(n, mr, mrCompare);
    const state = n.status === 'resolved' ? vscode.CommentThreadState.Resolved : vscode.CommentThreadState.Unresolved;
    const code = n.outdated ? model.anchorBlock(n) : '';
    const msgs = n.messages || [];
    const sig = JSON.stringify([
      range.start.line, range.start.character, range.end.line, range.end.character,
      label, contextValue, state, code,
      msgs.map((m) => [m.author || '', m.cliName || '', String(m.body || ''), m.at || '']),
    ]);
    let ui = this.ui.get(key);
    let info;
    if (!ui) {
      ui = this.controller.createCommentThread(doc.uri, range, []);
      info = { kind: 'note', id: n.id, sig: '' };
      this.uiInfo.set(ui, info);
      this.ui.set(key, ui);
    } else {
      info = this.uiInfo.get(ui);
      if (!info) {
        info = { kind: 'note', id: n.id, sig: '' };
        this.uiInfo.set(ui, info);
      }
      if (info.sig === sig) return;
    }
    ui.range = range;
    ui.canReply = true;
    ui.label = label;
    ui.contextValue = contextValue;
    ui.state = state;
    if (ui.comments.length === 0) {
      ui.collapsibleState = n.status === 'resolved' ? vscode.CommentThreadCollapsibleState.Collapsed : vscode.CommentThreadCollapsibleState.Expanded;
    }
    const rendered = msgs.map((m, i) => this.comment(m, `${n.id}:${i}`));
    ui.comments = code ? [{ body: new vscode.MarkdownString(code), mode: vscode.CommentMode.Preview, author: { name: '原代码' }, contextValue: `${n.id}:anchor` }].concat(rendered) : rendered;
    info.sig = sig;
  }

  putMrThread(doc, docUri, t, seen) {
    const range = this.docRange(doc, t.startLine, t.endLine);
    const key = `${docUri}#mr:${t.id}`;
    if (seen) seen.add(key);
    const label = `MR · ${t.status === 'resolved' ? '已解决' : '未解决'}${t.outdated ? ' · 已过时' : ''}`;
    const contextValue = `mrThread ${t.status === 'resolved' ? 'resolved' : 'unresolved'}`;
    const state = t.status === 'resolved' ? vscode.CommentThreadState.Resolved : vscode.CommentThreadState.Unresolved;
    const comments = t.comments || [];
    const sig = JSON.stringify([
      range.start.line, range.start.character, range.end.line, range.end.character,
      label, contextValue, state,
      comments.map((c) => [c.author || '', String(c.body || ''), c.at || '']),
    ]);
    let ui = this.ui.get(key);
    let info;
    if (!ui) {
      ui = this.controller.createCommentThread(doc.uri, range, []);
      info = { kind: 'mr', id: t.id, sig: '' };
      this.uiInfo.set(ui, info);
      this.ui.set(key, ui);
    } else {
      info = this.uiInfo.get(ui);
      if (!info) {
        info = { kind: 'mr', id: t.id, sig: '' };
        this.uiInfo.set(ui, info);
      }
      if (info.sig === sig) return;
    }
    ui.range = range;
    ui.canReply = true;
    ui.label = label;
    ui.contextValue = contextValue;
    ui.state = state;
    if (ui.comments.length === 0) {
      ui.collapsibleState = t.status === 'resolved' ? vscode.CommentThreadCollapsibleState.Collapsed : vscode.CommentThreadCollapsibleState.Expanded;
    }
    ui.comments = comments.map((c) => ({
      body: new vscode.MarkdownString(c.body), mode: vscode.CommentMode.Preview, author: { name: c.author },
      label: 'MR', timestamp: c.at ? new Date(c.at) : undefined,
    }));
    info.sig = sig;
  }

  disposeDocumentComments(doc) {
    if (!doc || !doc.uri || !this.ui.size) return;
    const prefix = `${doc.uri.toString()}#`;
    for (const [key, ui] of this.ui) {
      if (key.startsWith(prefix)) {
        ui.dispose();
        this.ui.delete(key);
      }
    }
  }

  mrInlineIndex(mr, mrInline) {
    if (!mr || !mr.repo || !mrInline.length) return null;
    const mrCanon = this.canonicalDir(mr.repo);
    const cache = this.mrInlineCache;
    if (cache && cache.ref === mrInline && cache.repo === mrCanon && cache.len === mrInline.length) return cache.byDoc;
    const byDoc = new Map();
    for (const t of mrInline) {
      const k = `${model.joinPath(mrCanon, t.path)}\0${t.side}`;
      let list = byDoc.get(k);
      if (!list) { list = []; byDoc.set(k, list); }
      list.push(t);
    }
    this.mrInlineCache = { ref: mrInline, repo: mrCanon, len: mrInline.length, byDoc };
    return byDoc;
  }

  renderDocumentComments(doc) {
    if (!this.controller || !doc || !doc.uri) return;
    const mr = this.mr;
    const mrInline = mr ? this.mrData.inline : [];
    if (!this.notes.length && !mrInline.length) {
      this.disposeDocumentComments(doc);
      return;
    }
    const info = this.docInfo(doc);
    if (!info) {
      this.disposeDocumentComments(doc);
      return;
    }
    const docUri = doc.uri.toString();
    const prefix = `${docUri}#`;
    const seen = new Set();
    const mrCompare = this.mrCompare();
    const docNotes = this.notes.length ? this.docNotesIndex().byDoc.get(`${info.abs}\0${info.ref || ''}`) : null;
    if (docNotes) {
      for (const n of docNotes) {
        this.putNoteThread(doc, docUri, n, mr, mrCompare, seen);
      }
    }
    if (mr && mr.repo && this.canonicalDir(mr.repo) === info.repo && mrInline.length) {
      const g = this.groups.find((x) => x.compare && (x.repo === mr.repo || this.canonicalDir(x.repo) === info.repo));
      const onVersion = g && ((info.side === 'old' && info.ref === g.compare.base) || (info.side === 'new' && info.ref === g.compare.head));
      if (onVersion) {
        const docMr = this.mrInlineIndex(mr, mrInline)?.get(`${info.abs}\0${info.side}`);
        if (docMr) {
          for (const t of docMr) this.putMrThread(doc, docUri, t, seen);
        }
      }
    }
    for (const [key, ui] of this.ui) {
      if (key.startsWith(prefix) && !seen.has(key)) {
        ui.dispose();
        this.ui.delete(key);
      }
    }
  }

  renderComments() {
    if (!this.controller) return;
    const mr = this.mr;
    const mrInline = mr ? this.mrData.inline : [];
    if (!this.notes.length && !mrInline.length) {
      if (this.ui.size) {
        for (const ui of this.ui.values()) ui.dispose();
        this.ui.clear();
      }
      return;
    }
    const notesByDoc = this.notes.length ? this.docNotesIndex().byDoc : new Map();
    const mrCanonRepo = mr && mr.repo ? this.canonicalDir(mr.repo) : '';
    const mrGroup = mr && mrInline.length ? this.groups.find((x) => x.compare && (x.repo === mr.repo || (mrCanonRepo && this.canonicalDir(x.repo) === mrCanonRepo))) : null;
    const mrByDoc = mrGroup ? this.mrInlineIndex(mr, mrInline) : null;
    const repos = this.knownRepos();
    const compares = this.compares();
    const mrCompare = this.mrCompare();
    const seen = new Set();
    for (const doc of vscode.workspace.textDocuments) {
      const info = this.docInfo(doc, repos, compares);
      if (!info) continue;
      const docUri = doc.uri.toString();
      const docNotes = notesByDoc.get(`${info.abs}\0${info.ref || ''}`);
      if (docNotes) {
        for (const n of docNotes) this.putNoteThread(doc, docUri, n, mr, mrCompare, seen);
      }
      if (mrByDoc && mrCanonRepo === info.repo) {
        const onVersion = (info.side === 'old' && info.ref === mrGroup.compare.base) || (info.side === 'new' && info.ref === mrGroup.compare.head);
        if (onVersion) {
          const docMr = mrByDoc.get(`${info.abs}\0${info.side}`);
          if (docMr) {
            for (const t of docMr) this.putMrThread(doc, docUri, t, seen);
          }
        }
      }
    }
    for (const [key, ui] of this.ui) {
      if (!seen.has(key)) {
        ui.dispose();
        this.ui.delete(key);
      }
    }
  }

  comment(m, id) {
    const a = model.messageAuthor(m);
    return {
      body: new vscode.MarkdownString(String(m.body || '')),
      mode: vscode.CommentMode.Preview,
      author: { name: a.name },
      label: a.agent ? 'Agent' : undefined,
      timestamp: m.at ? new Date(m.at) : undefined,
      contextValue: id,
    };
  }

  // notesOf resolves a command argument: a comment thread, a tree element
  // or a note id.
  notesOf(arg) {
    if (arg && typeof arg === 'object') {
      const known = this.uiInfo.get(arg);
      if (known && known.kind === 'note') return [this.note(known.id)].filter(Boolean);
      if (arg.noteId) return [this.note(arg.noteId)].filter(Boolean);
    }
    if (typeof arg === 'string') return [this.note(arg)].filter(Boolean);
    return [];
  }

  mrThreadOf(arg) {
    if (arg && typeof arg === 'object') {
      if (arg.mrThread) return arg.mrThread;
      const known = this.uiInfo.get(arg);
      if (known && known.kind === 'mr') return this.mrData.inline.find((t) => t.id === known.id);
    }
    return null;
  }

  // pickAgent asks the Loom page which Agent to use (it knows the
  // terminals); without a page only a new read-only answer is possible.
  pickAgent(purpose, repo, prefer) {
    const requestId = crypto.randomBytes(8).toString('hex');
    return new Promise((resolve) => {
      const timer = setTimeout(() => {
        this.picks.delete(requestId);
        vscode.window.showWarningMessage('Argo：没有等到选择 Agent 的结果');
        resolve(null);
      }, PICK_TIMEOUT);
      this.picks.set(requestId, { resolve, timer, purpose });
      if (!this.deps.post(model.pickAgentMessage(requestId, purpose, repo, prefer))) {
        this.onPicked({ requestId, error: '未连接到 Argo' });
      }
    }).then((target) => (target ? Object.assign({ requestId }, target) : null));
  }

  // onPicked handles {type:"pickedAgent", requestId, target|null, error?}.
  async onPicked(msg) {
    const p = this.picks.get(msg.requestId);
    if (!p) return;
    this.picks.delete(msg.requestId);
    clearTimeout(p.timer);
    if (!msg.error) {
      // {skip:true}: the user skipped this repository (purpose handoff).
      p.resolve(msg.target && typeof msg.target === 'object' ? msg.target : null);
      return;
    }
    if (p.purpose !== 'ask') {
      vscode.window.showErrorMessage(`Argo：无法选择 Agent：${msg.error}`);
      p.resolve(null);
      return;
    }
    const cli = vscode.workspace.getConfiguration('loom.review').get('answerCli') || 'claude';
    const pick = await vscode.window.showWarningMessage(`Argo：${msg.error}。可以新开一个只读解答（${cli}）。`, '新开只读解答');
    p.resolve(pick ? { kind: 'new', cli } : null);
  }

  deliverToPage(requestId, target, text) {
    return new Promise((resolve, reject) => {
      if (this.deliveries.has(requestId)) {
        reject(new Error('requestId 已用于另一项投递'));
        return;
      }
      const timer = setTimeout(() => {
        this.deliveries.delete(requestId);
        reject(new Error('没有等到页面的投递结果'));
      }, DELIVERY_TIMEOUT);
      this.deliveries.set(requestId, { resolve, reject, timer });
      let posted;
      try {
        posted = this.deps.post(model.agentTextMessage(requestId, target, text));
      } catch (err) {
        clearTimeout(timer);
        this.deliveries.delete(requestId);
        reject(err);
        return;
      }
      if (!posted) {
        clearTimeout(timer);
        this.deliveries.delete(requestId);
        reject(new Error('未连接到 Argo'));
      }
    });
  }

  // onAgentTextResult handles the page's {type:"agentTextResult", requestId,
  // ok, error?}. Only the matching in-flight delivery can be confirmed.
  onAgentTextResult(msg) {
    const p = this.deliveries.get(msg.requestId);
    if (!p) return;
    this.deliveries.delete(msg.requestId);
    clearTimeout(p.timer);
    if (msg.ok === true) p.resolve();
    else p.reject(new Error(typeof msg.error === 'string' && msg.error ? msg.error : '页面投递失败'));
  }

  async sendNotes(list, mode, target, instruction, follow = false) {
    let st;
    try {
      st = model.sendTarget(target);
      if (mode === 'fix' && st.target === 'new') throw new Error('让 Agent 改需要选择一个 Agent 终端');
      const { requestId } = target;
      if (st.target === 'terminal') {
        if (typeof requestId !== 'string' || !requestId) throw new Error('终端发送缺少 requestId');
        st.requestId = requestId;
      }
      const res = await this.client.send(list.map((n) => n.id), mode, st, instruction);
      if (st.target === 'terminal') {
        const t = Object.assign({}, target);
        delete t.requestId;
        await this.deliverToPage(requestId, t, res.text);
        try {
          await this.client.confirmSent(requestId);
        } catch (err) {
          throw new Error(`页面已投递，但确认发送状态失败：${errText(err)}`);
        }
        vscode.window.showInformationMessage(`Argo：${follow ? '已追问' : '已发给'} ${target.name || 'Agent'}`);
      } else {
        vscode.window.showInformationMessage(`Argo：已新开只读解答${res.task && res.task.name ? `「${res.task.name}」` : ''}，回答会写回评论`);
      }
    } catch (err) {
      if (!this.disposed) showError('发送', err);
      return;
    }
    await this.loadNotes();
  }

  // ask: the picker preselects the thread's previous target (RV-04).
  async ask(arg) {
    const list = this.notesOf(arg);
    if (!list.length) return;
    const target = await this.pickAgent('ask', list[0].repo, model.followTarget(list[0]));
    if (target) await this.sendNotes(list, 'ask', target);
  }

  // followUp sends the user's reply in a thread that went to an Agent to the
  // same Agent (RV-04): the page answers at once while it is alive, and
  // asks only when it is gone.
  async followUp(note) {
    const prev = model.followTarget(note);
    if (!prev) return;
    const target = await this.pickAgent('followup', note.repo, prev);
    if (target) await this.sendNotes([note], 'ask', target, undefined, true);
  }

  // since opens 「上次审阅之后」 of repo (or of every repository of the window).
  showSince(arg) {
    const n = this.notesOf(arg)[0];
    return this.setTarget({ kind: 'since' }, n ? [n.repo] : null);
  }

  // reanchor puts an outdated thread on the lines selected in its file now
  // (RV-08).
  async reanchor(arg) {
    const n = this.notesOf(arg)[0];
    if (!n) return;
    const ed = vscode.window.activeTextEditor;
    const info = ed && this.docInfo(ed.document);
    if (!ed || !info || info.abs !== this.canonicalFile(model.joinPath(n.repo, n.path)) || (info.ref || '') !== (n.ref || '')) {
      vscode.window.showWarningMessage(`Argo：先在 ${n.path} 里选中这条评论现在对应的代码，再点「挂到选中的代码」`);
      return;
    }
    const lines = model.selectionLines(ed.selection);
    try {
      await this.client.updateNote(n.id, { reanchor: { startLine: lines.startLine, endLine: lines.endLine } });
    } catch (err) {
      showError('重新挂载评论', err);
      return;
    }
    await this.loadNotes();
  }

  async fix(arg) {
    const list = this.notesOf(arg);
    if (!list.length) return;
    const target = await this.pickAgent('fix', list[0].repo, model.followTarget(list[0]));
    if (!target) return;
    const instruction = await vscode.window.showInputBox({ prompt: '附一句指令', value: '请按这些评审意见修改，改完告诉我' });
    if (instruction === undefined) return;
    await this.sendNotes(list, 'fix', target, instruction);
  }

  // handUnresolved hands the chosen unresolved comments over per repository
  // (RV-02): each repository's comments go to the Agent picked for that
  // repository; the page offers only its Agents, or an explicit choice /
  // skip when it has none. Cancelling one choice stops the rest.
  async handUnresolved() {
    const mr = this.mr;
    const gen = this.mrSeq;
    const notes = this.notes.filter((n) => n.status !== 'resolved').map((n) => ({
      label: `${n.path}:${model.linesLabel(n)}`, description: model.noteLabel(n), detail: (n.messages[0] || { body: '' }).body, picked: true, note: n, repo: n.repo,
    }));
    const mrOpen = mr ? this.mrData.inline.filter((t) => t.status !== 'resolved').map((t) => ({
      label: `$(git-pull-request) ${t.path}:${model.linesLabel(t)}`, description: 'MR', detail: (t.comments[t.comments.length - 1] || { body: '' }).body, picked: true, mrThread: t, repo: mr.repo || '',
    })) : [];
    if (!notes.length && !mrOpen.length) {
      vscode.window.showInformationMessage('Argo：没有未解决的评论');
      return;
    }
    const items = [];
    for (const g of model.notesByRepo(notes.concat(mrOpen))) {
      items.push({ label: repoTitle(g.repo), kind: vscode.QuickPickItemKind.Separator }, ...g.notes);
    }
    const picks = await vscode.window.showQuickPick(items, { canPickMany: true, placeHolder: '选择要交给 Agent 的评论（按仓库分别发给各自的 Agent）' });
    if (!picks || !picks.length || this.disposed) return;
    const instruction = await vscode.window.showInputBox({ prompt: '附一句指令', value: '请按这些评审意见修改，改完告诉我' });
    if (instruction === undefined || this.disposed) return;
    const skipped = [];
    for (const g of model.notesByRepo(picks)) {
      if (this.disposed) break;
      const target = await this.pickAgent('handoff', g.repo);
      if (!target || this.disposed) break;
      if (target.skip) {
        skipped.push(`${repoTitle(g.repo)} 的 ${g.notes.length} 条`);
        continue;
      }
      const local = g.notes.filter((p) => p.note).map((p) => p.note);
      const remote = g.notes.filter((p) => p.mrThread).map((p) => p.mrThread);
      if (local.length) await this.sendNotes(local, 'fix', target, instruction);
      if (!remote.length) continue;
      if (!mr || this.disposed || this.mr !== mr || this.mrSeq !== gen || this.mrScopeLost) {
        vscode.window.showWarningMessage('Argo：MR 已切换、关闭或账号身份变化，已取消发送 MR 评论');
        break;
      }
      const t = Object.assign({}, target);
      delete t.requestId;
      if (!this.deps.post(model.agentTextMessage(target.requestId, t, mrFixText(remote, mr.repo, instruction, mr.url)))) {
        vscode.window.showErrorMessage('Argo：未连接到 Argo');
      }
    }
    if (skipped.length) vscode.window.showInformationMessage(`Argo：已跳过 ${skipped.join('、')}评论`);
  }

  async act(list, fn, label) {
    if (!list.length) return;
    try {
      for (const n of list) await fn(n);
    } catch (err) {
      showError(label, err);
    }
    await this.loadNotes();
  }

  resolve(arg, resolved) {
    return this.act(this.notesOf(arg), (n) => this.client.updateNote(n.id, { resolved }), resolved ? '标记解决' : '重新打开');
  }

  async remove(arg) {
    const list = this.notesOf(arg);
    if (!list.length) return;
    const ok = await vscode.window.showWarningMessage('删除这条评论（含全部回复）？', { modal: true }, '删除');
    if (ok === '删除') await this.act(list, (n) => this.client.deleteNote(n.id), '删除');
  }

  markRead(arg) {
    return this.act(this.notesOf(arg).filter((n) => n.unread), (n) => this.client.updateNote(n.id, { read: true }), '标记已读');
  }

  mrReady(what) {
    if (!this.mr) return false;
    if (this.mrScopeLost) {
      vscode.window.showWarningMessage(`Argo：账号身份不可确认，请刷新后再${what}`);
      return false;
    }
    if (this.mrUpdated) {
      vscode.window.showWarningMessage(`Argo：MR 已更新，请先刷新再${what}`);
      return false;
    }
    if (!this.mr.head) {
      vscode.window.showWarningMessage('Argo：无法确认 MR 的 head 提交，不能发布');
      return false;
    }
    return true;
  }

  // mrWrite runs one MR publish at a time (BG1-01): a second click while
  // one is in flight, its dialogs included, says so instead of writing.
  async mrWrite(fn) {
    if (this.mrWriting) {
      vscode.window.showInformationMessage('Argo：正在提交到 MR，请等它结束');
      return;
    }
    this.mrWriting = true;
    try {
      await fn();
    } finally {
      this.mrWriting = false;
    }
  }

  // publishedText says what a submit did; already = published earlier.
  publishedText(res, what) {
    const already = (res && Array.isArray(res.already) && res.already.length) || 0;
    const now = res && Array.isArray(res.published) ? res.published.length : 0;
    return `Argo：已${what} ${now} 条评论${already ? `，另有 ${already} 条此前已发布，没有重复发` : ''}`;
  }

  mrStillValid(mr, gen, what, { requireHead = true } = {}) {
    if (this.disposed) return false;
    if (!this.mr || this.mr !== mr || this.mrSeq !== gen) {
      vscode.window.showWarningMessage(`Argo：MR 已切换或关闭，已取消${what}`);
      return false;
    }
    if (this.mrScopeLost) {
      vscode.window.showWarningMessage(`Argo：账号身份不可确认，请刷新后再${what}`);
      return false;
    }
    if (this.mrUpdated) {
      vscode.window.showWarningMessage(`Argo：MR 已更新，请先刷新再${what}`);
      return false;
    }
    if (requireHead && !mr.head) {
      vscode.window.showWarningMessage('Argo：无法确认 MR 的 head 提交，不能发布');
      return false;
    }
    return true;
  }

  publish(arg) {
    return this.mrWrite(() => this.publishNow(arg));
  }

  async publishNow(arg) {
    if (!this.mrReady('发布')) return;
    const mr = this.mr;
    const gen = this.mrSeq;
    const list = this.notesOf(arg);
    if (!list.length) return;
    const cmp = this.mrCompare();
    for (const n of list) {
      const why = model.publishBlock(n, mr, cmp);
      if (why) {
        vscode.window.showWarningMessage(`Argo：${model.publishLine(n)} 不能发布到 MR：${why}`);
        return;
      }
    }
    const ok = await vscode.window.showWarningMessage(
      `把这条评论发布到 MR「${mr.title || mr.url}」？发布后其他评审者可见。`,
      { modal: true, detail: list.map(model.publishLine).join('\n') }, '发布');
    if (ok !== '发布') return;
    if (!this.mrStillValid(mr, gen, '发布')) return;
    const cmpNow = this.mrCompare();
    for (const n of list) {
      const why = model.publishBlock(n, mr, cmpNow);
      if (why) {
        vscode.window.showWarningMessage(`Argo：${model.publishLine(n)} 不能发布到 MR：${why}`);
        return;
      }
    }
    // One note is a review of one: the same checked path as 「提交评审」.
    try {
      const res = await this.client.mrSubmit(mr.url, mr.head, list.map((n) => n.id));
      vscode.window.showInformationMessage(this.publishedText(res, '发布'));
    } catch (err) {
      showError('发布到 MR', err);
    }
    await Promise.all([this.loadMR(), this.loadNotes()]);
  }

  submitReview() {
    return this.mrWrite(() => this.submitReviewNow());
  }

  async submitReviewNow() {
    if (!this.mrReady('提交')) return;
    const mr = this.mr;
    const gen = this.mrSeq;
    // RV-14: only notes written on this MR's head / merge base, none
    // preselected; the confirmation lists every one that goes public.
    const drafts = this.mrDrafts();
    if (!drafts.length) {
      vscode.window.showInformationMessage('Argo：没有在这个 MR 版本上写的本地评论可提交');
      return;
    }
    const picks = await vscode.window.showQuickPick(drafts.map((n) => ({
      label: `${n.path}:${model.linesLabel(n)}`, detail: (n.messages[0] || { body: '' }).body, picked: false, note: n,
    })), { canPickMany: true, placeHolder: '选择要提交到 MR 的评论（只列出在本 MR 版本上写的；提交后会公开）' });
    if (!picks || !picks.length) return;
    if (!this.mrStillValid(mr, gen, '提交')) return;
    const cmpAfterPick = this.mrCompare();
    for (const p of picks) {
      const why = model.publishBlock(p.note, mr, cmpAfterPick);
      if (why) {
        vscode.window.showWarningMessage(`Argo：${model.publishLine(p.note)} 不能发布到 MR：${why}`);
        return;
      }
    }
    const ok = await vscode.window.showWarningMessage(
      `把下面 ${picks.length} 条评论作为公开评论提交到 MR「${mr.title || mr.url}」？其它评审者会看到；只有点「提交评审」才会写入一次。`,
      { modal: true, detail: picks.map((p) => model.publishLine(p.note)).join('\n') }, '提交评审');
    if (ok !== '提交评审') return;
    if (!this.mrStillValid(mr, gen, '提交')) return;
    const cmpNow = this.mrCompare();
    for (const p of picks) {
      const why = model.publishBlock(p.note, mr, cmpNow);
      if (why) {
        vscode.window.showWarningMessage(`Argo：${model.publishLine(p.note)} 不能发布到 MR：${why}`);
        return;
      }
    }
    try {
      const res = await this.client.mrSubmit(mr.url, mr.head, picks.map((p) => p.note.id));
      vscode.window.showInformationMessage(this.publishedText(res, '提交'));
    } catch (err) {
      showError('提交评审', err);
    }
    await Promise.all([this.loadMR(), this.loadNotes()]);
  }

  async mrReplyGeneral(arg) {
    const t = this.mrThreadOf(arg);
    const mr = this.mr;
    const gen = this.mrSeq;
    if (!t || !mr) return;
    if (!this.mrStillValid(mr, gen, '回复', { requireHead: false })) return;
    const body = await vscode.window.showInputBox({ prompt: '回复这条 MR 讨论（发布到 MR）' });
    if (!body || !body.trim()) return;
    if (!this.mrStillValid(mr, gen, '回复', { requireHead: false })) return;
    try {
      await this.client.mrReply(mr.url, t.id, body.trim());
    } catch (err) {
      showError('回复 MR', err);
      return;
    }
    await this.loadMR();
  }

  async mrResolve(arg, resolved) {
    const t = this.mrThreadOf(arg);
    if (!t || !this.mr) return;
    try {
      await this.client.mrResolve(this.mr.url, t.id, resolved);
    } catch (err) {
      showError(resolved ? '在 MR 上标记解决' : '在 MR 上重新打开', err);
      return;
    }
    await this.loadMR();
  }

  async revealNote(id) {
    const n = this.note(id);
    if (!n || this.disposed) return;
    const seq = ++this.editorSeq;
    const current = () => seq === this.editorSeq && !this.disposed;
    let uri = this.fileUri(n.repo, n.path);
    try {
      if (n.ref) {
        const git = await this.gitApi();
        if (!current()) return;
        let r = this.gitRepoFor(git, n.repo);
        if (!r && git.openRepository) {
          r = (await git.openRepository(this.deps.uriFor(n.repo))) || this.gitRepoFor(git, n.repo);
          if (!current()) return;
        }
        const gitRoot = (r && r.rootUri && r.rootUri.fsPath) || n.repo;
        uri = git.toGitUri(this.fileUri(gitRoot, n.path), n.ref);
      } else {
        const r = this.git ? this.gitRepoFor(this.git, n.repo) : null;
        if (r && r.rootUri && r.rootUri.fsPath) uri = this.fileUri(r.rootUri.fsPath, n.path);
      }
      const doc = await vscode.workspace.openTextDocument(uri);
      if (!current()) return;
      const range = this.noteRange(doc, n);
      await vscode.window.showTextDocument(doc, { selection: new vscode.Range(range.start, range.start), preview: true });
      if (!current()) return;
    } catch (err) {
      if (current()) showError('定位评论', err);
      return;
    }
    this.currentNote = id;
    this.renderComments();
    for (const [key, ui] of this.ui) if (key.endsWith(`#note:${id}`)) ui.collapsibleState = vscode.CommentThreadCollapsibleState.Expanded;
    if (n.unread) await this.markRead(n.id);
  }

  // openFromPage handles the page's {type:"review", …} (relayed by loomd).
  async openFromPage(msg) {
    const target = model.normalizeTarget(msg);
    if (target.kind === 'mr') {
      if (!target.mr) throw new Error('缺少 mr');
      this.openMR(target.mr, msg.repo);
      vscode.commands.executeCommand(`${VIEW_ID}.focus`);
      return { ok: true };
    }
    // FT71-03: the session pane's 「未改」 opens the review filtered to the
    // comments the Agent left alone; FT126-03 and FT71-03 reveal one note.
    if (typeof msg.filter === 'string') this.setFilterText(msg.filter.slice(0, 200));
    const noteId = typeof msg.note === 'string' && msg.note ? msg.note : '';
    const opened = this.setTarget(target, msg.repo ? [msg.repo] : null);
    const entry = this.openSeq;
    const seq = this.seq;
    if (noteId) {
      this.pendingNote = { id: noteId, entry };
      opened.then(() => {
        if (this.disposed) return;
        if (this.openSeq !== entry || this.seq !== seq) return;
        if (!this.pendingNote || this.pendingNote.entry !== entry || this.pendingNote.id !== noteId) return;
        this.pendingNote = null;
        this.revealNote(noteId);
      }, () => {});
    }
    vscode.commands.executeCommand(`${VIEW_ID}.focus`);
    return { ok: true };
  }
}

// activate registers the view, the comment controller and the commands.
// deps: {call(method, path, body) → Promise, post(msg) → bool, uriFor(path) → Uri, gitAPI(), log(msg)}.
function activate(context, deps) {
  const rv = new ReviewView(deps);
  const view = vscode.window.createTreeView(VIEW_ID, { treeDataProvider: rv, showCollapseAll: true, manageCheckboxStateManually: true });
  rv.view = view;
  context.subscriptions.push(view, { dispose: () => rv.dispose() });
  context.subscriptions.push(view.onDidChangeCheckboxState((e) => {
    for (const [el, state] of e.items) rv.setViewed(el, state === vscode.TreeItemCheckboxState.Checked);
  }));
  const controller = vscode.comments.createCommentController(VIEW_ID, 'Argo 审阅');
  controller.commentingRangeProvider = { provideCommentingRanges: (doc) => rv.provideCommentingRanges(doc) };
  controller.options = { prompt: '写评论或提问（Cmd+Enter 提交）', placeHolder: '这段是做什么的？' };
  rv.controller = controller;
  context.subscriptions.push(controller);

  const focus = () => vscode.commands.executeCommand(`${VIEW_ID}.focus`);
  const commands = {
    'loom.review.compareBranch': async () => {
      await focus();
      await rv.pickTarget();
    },
    'loom.review.openMR': async () => {
      await focus();
      await rv.openMR();
    },
    'loom.review.pickTarget': () => rv.pickTarget(),
    'loom.review.refresh': () => rv.refresh(true),
    'loom.review.openAll': () => rv.openAll(),
    'loom.review.openFile': (repo, rel) => rv.openFile(repo, rel),
    'loom.review.search': () => rv.search(),
    'loom.review.filter': () => rv.setFilter(),
    'loom.review.clearFilter': () => rv.setFilterText(''),
    'loom.review.layoutFlat': () => rv.toggleLayout(),
    'loom.review.layoutTree': () => rv.toggleLayout(),
    'loom.review.showUnchanged': () => rv.toggleUnchanged(),
    'loom.review.hideUnchanged': () => rv.toggleUnchanged(),
    'loom.review.fetchMR': () => rv.mr && rv.openMR(rv.mr.url, rv.mr.repo || undefined, true),
    'loom.review.openMRAgain': () => rv.mr && rv.openMR(rv.mr.url, rv.mr.repo || undefined),
    'loom.review.pickMRRepo': () => rv.pickMRRepo(),
    'loom.review.openMRLink': () => rv.mr && rv.mr.url && vscode.env.openExternal(vscode.Uri.parse(rv.mr.url)),
    'loom.review.submitReview': () => rv.submitReview(),
    'loom.review.handUnresolved': () => rv.handUnresolved(),
    'loom.review.revealNote': (id) => rv.revealNote(id),
    'loom.review.createComment': (reply) => rv.submit(reply),
    'loom.review.replyComment': (reply) => rv.submit(reply),
    'loom.review.ask': (t) => rv.ask(t),
    'loom.review.since': (t) => rv.showSince(t),
    'loom.review.reanchor': (t) => rv.reanchor(t),
    'loom.review.fix': (t) => rv.fix(t),
    'loom.review.resolve': (t) => rv.resolve(t, true),
    'loom.review.unresolve': (t) => rv.resolve(t, false),
    'loom.review.delete': (t) => rv.remove(t),
    'loom.review.publish': (t) => rv.publish(t),
    'loom.review.markRead': (t) => rv.markRead(t),
    'loom.review.mrReply': (t) => rv.mrReplyGeneral(t),
    'loom.review.mrResolve': (t) => rv.mrResolve(t, true),
    'loom.review.mrUnresolve': (t) => rv.mrResolve(t, false),
    'loom.review.mrReplyComment': (reply) => rv.submit(reply),
    'loom.review.createAndAsk': (reply) => rv.submitAndAsk(reply),
    'loom.review.nextFile': () => rv.nextFile(1),
    'loom.review.prevFile': () => rv.nextFile(-1),
    'loom.review.markViewedAndNext': () => rv.markViewedAndNext(),
    'loom.review.nextNote': () => rv.nextComment(1),
    'loom.review.prevNote': () => rv.nextComment(-1),
    'loom.review.noteScope': () => rv.setNoteScope(),
  };
  for (const [id, fn] of Object.entries(commands)) {
    context.subscriptions.push(vscode.commands.registerCommand(id, fn));
  }
  context.subscriptions.push(vscode.workspace.onDidOpenTextDocument((doc) => rv.renderDocumentComments(doc)));
  context.subscriptions.push(vscode.workspace.onDidCloseTextDocument((doc) => rv.disposeDocumentComments(doc)));
  if (vscode.window.tabGroups?.onDidChangeTabs) {
    context.subscriptions.push(vscode.window.tabGroups.onDidChangeTabs(() => rv.pruneClosedTabs()));
  }
  if (vscode.workspace.onDidChangeWorkspaceFolders) {
    context.subscriptions.push(vscode.workspace.onDidChangeWorkspaceFolders(() => rv.clearCanonCache()));
  }
  context.subscriptions.push(vscode.workspace.onDidSaveTextDocument((doc) => rv.onDidSaveDocument(doc)));
  context.subscriptions.push(vscode.window.onDidChangeWindowState((s) => {
    if (s.focused) loadNotesSoon();
  }));
  vscode.commands.executeCommand('setContext', 'loom.review.mr', false);
  // The first load waits until the view is shown (it runs git in loomd);
  // comments in plain editors work once the git extension is up.
  let notesTimer = null;
  const loadNotesSoon = () => {
    clearTimeout(notesTimer);
    notesTimer = setTimeout(() => rv.loadNotes(true), 500);
  };
  context.subscriptions.push({ dispose: () => clearTimeout(notesTimer) });
  rv.gitApi().then((git) => {
    if (rv.disposed) return;
    context.subscriptions.push(git.onDidOpenRepository(loadNotesSoon));
    loadNotesSoon();
  }, (err) => deps.log(`git: ${errText(err)}`));
  const start = () => {
    if (rv.started || !view.visible) return;
    rv.started = true;
    rv.refresh();
  };
  context.subscriptions.push(view.onDidChangeVisibility(() => {
    const first = !rv.started;
    start();
    if (!first) rv.onVisible();
  }));
  start();
  return rv;
}

module.exports = { activate, ReviewView, mrFixText, resolveCanonicalDir, canonicalFile };
