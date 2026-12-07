// node --test vscode-ext/loom-bridge/test — 审阅视图的产品逻辑，用最小假 VS Code
// 宿主跑真实 ReviewView（不启动 VS Code、不访问用户配置或真实 Codebase）。
'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const fsp = require('node:fs/promises');
const os = require('node:os');
const Module = require('node:module');
const path = require('node:path');
const { EventEmitter: NodeEventEmitter } = require('node:events');
const model = require('../review-model');

function fakeVscode() {
  class EventEmitter {
    constructor() { this.fns = []; }
    get event() { return (fn) => { this.fns.push(fn); return { dispose: () => {} }; }; }
    fire(x) { for (const fn of this.fns) fn(x); }
  }
  class TreeItem {
    constructor(label, collapsibleState) { this.label = label; this.collapsibleState = collapsibleState; }
  }
  class ThemeIcon { constructor(id) { this.id = id; } }
  const v = {
    EventEmitter, TreeItem, ThemeIcon,
    TreeItemCollapsibleState: { None: 0, Collapsed: 1, Expanded: 2 },
    QuickPickItemKind: { Separator: -1, Default: 0 },
    TreeItemCheckboxState: { Checked: 1, Unchecked: 0 },
    CommentMode: { Preview: 0 },
    CommentThreadState: { Resolved: 1, Unresolved: 0 },
    CommentThreadCollapsibleState: { Collapsed: 0, Expanded: 1 },
    MarkdownString: class { constructor(s) { this.value = s; } },
    Range: class { constructor(a, b, c, d) {
      if (typeof a === 'number') { this.start = { line: a, character: b }; this.end = { line: c, character: d }; }
      else { this.start = a; this.end = b; }
    } },
    Position: class { constructor(line, character) { this.line = line; this.character = character; } },
    Uri: { file: (p) => ({ fsPath: p, toString: () => 'file://' + p }) },
    commands: { executeCommand: async () => {}, registerCommand: () => ({ dispose: () => {} }) },
    comments: { createCommentController: () => ({ createCommentThread: () => ({}), dispose() {} }) },
    env: { openExternal: async () => {} },
    workspace: {
      workspaceFolders: [{ uri: { fsPath: '/w/r' } }],
      textDocuments: [],
      onDidOpenTextDocument: () => ({ dispose() {} }),
      onDidCloseTextDocument: () => ({ dispose() {} }),
      onDidSaveTextDocument: () => ({ dispose() {} }),
      getConfiguration: () => ({ get: () => '' }),
    },
    window: {
      picks: [], warnings: [], infos: [], errors: [],
      pickResult: undefined,
      warningAnswer: undefined,
      inputResult: undefined,
      async showQuickPick(items) { this.picks.push(items); return this.pickResult; },
      async showWarningMessage(msg, opts, ...items) { this.warnings.push({ msg, opts, items }); return this.warningAnswer; },
      async showInformationMessage(...a) { this.infos.push(a); },
      async showErrorMessage(...a) { this.errors.push(a); },
      async showInputBox() { return this.inputResult; },
      createTreeView: () => ({ dispose() {}, onDidChangeVisibility: () => ({ dispose() {} }), onDidChangeCheckboxState: () => ({ dispose() {} }) }),
      onDidChangeWindowState: () => ({ dispose() {} }),
    },
  };
  return v;
}

function loadReview(vscode) {
  const orig = Module._load;
  Module._load = function (req, ...rest) { return req === 'vscode' ? vscode : orig.call(this, req, ...rest); };
  try {
    for (const k of Object.keys(require.cache)) if (k.includes(`${path.sep}loom-bridge${path.sep}review`)) delete require.cache[k];
    return require('../review');
  } finally { Module._load = orig; }
}

const deps = () => ({
  call: async () => ({}),
  post: () => true,
  uriFor: (p) => ({ fsPath: p, toString: () => 'file://' + p }),
  gitAPI: async () => ({ toGitUri: (u, ref) => ({ toString: () => `git:${u}@${ref}` }) }),
  log: () => {},
});

function view(host) {
  const vscode = host || fakeVscode();
  const { ReviewView } = loadReview(vscode);
  const rv = new ReviewView(deps());
  return { vscode, rv };
}

test('the review target menu offers six understandable objects: 上次审阅之后 (RV-01) and any two refs (WF-13) last', async () => {
  const { vscode, rv } = view();
  await rv.pickTarget();
  assert.deepEqual(vscode.window.picks[0].map((i) => i.label), [
    '$(edit) 未提交改动', '$(git-branch) 本分支', '$(hubot) Agent 改动', '$(git-pull-request) MR', '$(history) 上次审阅之后', '$(git-compare) 任意两个引用',
  ]);
});

test('任意两个引用 asks for base, then head (default HEAD), and opens a refs comparison', async () => {
  const { vscode, rv } = view();
  const targets = [];
  rv.setTarget = async (t, repos) => { targets.push({ t, repos }); };
  rv.refNames = async () => [{ label: 'main', description: '分支' }, { label: 'v1.0', description: '标签' }];
  const answers = [
    (items) => items.find((i) => i.kind === 'refs'),
    (items) => items.find((i) => i.label === 'v1.0'),
    (items) => items[0],
  ];
  vscode.window.showQuickPick = async function (items) { this.picks.push(items); return answers.shift()(items); };
  await rv.pickTarget();
  assert.deepEqual(targets, [{ t: { kind: 'refs', base: 'v1.0', head: 'HEAD' }, repos: ['/w/r'] }]);
  assert.equal(vscode.window.picks[2][0].label, 'HEAD', 'head defaults to HEAD');
  assert.ok(!vscode.window.picks[1].some((i) => i.value === ''), 'base has no implicit default');
  // Cancelling the base picker opens nothing.
  vscode.window.showQuickPick = async (items) => (items.some((i) => i.kind === 'refs') ? items.find((i) => i.kind === 'refs') : undefined);
  await rv.pickTarget();
  assert.equal(targets.length, 1);
});

test('header names the object, both comparison ends and the file count', () => {
  const { rv } = view();
  rv.target = { kind: 'branch', base: 'main' };
  rv.groups = [{
    repo: '/w/r', name: 'r',
    compare: { kind: 'branch', repo: '/w/r', baseRef: 'origin/main', base: 'b'.repeat(40), headRef: '', head: '' },
    totals: { files: 2, added: 3, removed: 1, prod: { files: 1, added: 3, removed: 1 }, test: { files: 1, added: 0, removed: 0 } },
    files: [], unchanged: [], viewed: new Set(),
  }];
  const items = rv.rootItems().map((n) => n.item);
  assert.equal(items[0].label, '对象：本分支（相对 main）');
  assert.equal(items[0].description, 'origin/main → 工作区 · 2 个文件');
  const target = items.find((n) => n.label === '对象：本分支（相对 main）');
  assert.match(target.tooltip, /本分支（相对 main） · origin\/main → 工作区 · 2 个文件/);
  assert.equal(rv.diffTitle(rv.groups[0], 'src/app.go'), 'app.go — 本分支（相对 main）（origin/main → 工作区）');
});

test('MR items use plain language for fetch and local repository', () => {
  const { rv } = view();
  const now = new Date(2026, 10, 1, 9, 4, 5).getTime();
  rv.mr = {
    number: 11, title: '发票汇总', url: 'https://code.example.com/ad/x/merge_requests/11',
    author: 'dev', state: 'opened', source: 'feat', target: 'master', reviewers: [],
    repo: '/w/r', needFetch: true,
  };
  rv.mrAt = now;
  rv.mrData = { inline: [], general: [], reviews: [] };
  // A note written on this MR's head (RV-14: only those are offered).
  rv.groups = [{ repo: '/w/r', compare: { kind: 'mr', repo: '/w/r', base: 'b'.repeat(40), head: 'h'.repeat(40) } }];
  rv.mr.head = 'h'.repeat(40);
  rv.notes = [{ id: 'n1', repo: '/w/r', status: 'pending', messages: [{ body: '这里' }], startLine: 1, endLine: 1, side: 'new', ref: 'h'.repeat(40), mr: { url: rv.mr.url } }];
  let items = rv.mrItems().map((n) => n.item);
  const title = items[0];
  assert.equal(title.label, 'MR !11 · 发票汇总');
  assert.match(title.description, /09:04:05 更新/);
  const fetch = items.find((n) => n.label === '本地缺少 MR 提交');
  assert.equal(fetch.description, '拉取并打开');
  assert.equal(fetch.command.command, 'loom.review.fetchMR');
  const submit = items.find((n) => n.label === '提交评审…');
  assert.match(submit.description, /公开/);
  assert.equal(submit.command.command, 'loom.review.submitReview');

  rv.mr = { ...rv.mr, repo: '', needFetch: false };
  items = rv.mrItems().map((n) => n.item);
  const pick = items.find((n) => String(n.label).includes('没有找到这个 MR 的本地仓库'));
  assert.equal(pick.description, '选择本地仓库…');
  assert.equal(pick.command.command, 'loom.review.pickMRRepo');
});

test('a failed MR refresh clears previous comments; explicit refresh bypasses the cache', async () => {
  const { rv } = view();
  rv.mr = { url: 'https://code.example.com/ad/x/merge_requests/11', repo: '/w/r' };
  rv.groups = [{ repo: '/w/r', viewed: new Set() }];
  rv.mrData = { inline: [{ id: 'old' }], general: [], reviews: [] };
  const opts = [];
  rv.client.mrComments = async (_url, o) => { opts.push(o); throw new Error('网络错误'); };
  rv.client.mrFileReview = async () => ({ files: [] });
  await rv.loadMR(true);
  assert.equal(opts[0].refresh, true);
  assert.match(rv.mrError, /网络错误/);
  assert.equal(rv.mrData.inline.length, 0, 'comments from an unproven account must be cleared');
  // The next success replaces them and records the update time.
  rv.client.mrComments = async () => ({ identity: 'scope-a', data: { threads: [], review_notes: [] } });
  rv.client.mrFileReview = async () => ({ identity: 'scope-a', files: [] });
  await rv.loadMR(false);
  assert.equal(rv.mrError, '');
  assert.equal(rv.mrData.inline.length, 0);
  assert.ok(rv.mrAt > 0);
});

// An opened MR !11 with its comparison loaded: head H, merge base B.
const MR_URL = 'https://code.example.com/ad/x/merge_requests/11';
const H = 'h'.repeat(40), B = 'b'.repeat(40), OLD = 'o'.repeat(40);
function openedMR(rv) {
  rv.mr = { url: MR_URL, title: '发票', head: H, repo: '/w/r', reviewers: [] };
  rv.mrData = { inline: [], general: [], reviews: [] };
  rv.groups = [{ repo: '/w/r', compare: { kind: 'mr', repo: '/w/r', base: B, head: H }, files: [], unchanged: [], viewed: new Set() }];
}
const mrNote = (id, extra) => ({ id, repo: '/w/r', path: 'src/a.go', status: 'pending', messages: [{ body: id }], startLine: 4, endLine: 4, side: 'new', ref: H, mr: { url: MR_URL }, ...extra });

test('publishing a comment asks first and only writes after the user confirms', async () => {
  const { vscode, rv } = view();
  openedMR(rv);
  rv.notes = [mrNote('n1', { messages: [{ body: '这里\n第二行' }] })];
  let published = 0, sent = null;
  rv.client.mrSubmit = async (url, head, ids) => { published++; sent = { url, head, ids }; return {}; };
  rv.loadMR = async () => {};
  rv.loadNotes = async () => {};
  rv.renderComments = () => {};
  await rv.publish('n1');
  assert.equal(published, 0, 'no write without an explicit confirmation');
  assert.equal(vscode.window.warnings.at(-1).opts.modal, true);
  assert.match(vscode.window.warnings.at(-1).msg, /其他评审者可见/);
  assert.equal(vscode.window.warnings.at(-1).opts.detail, 'src/a.go:4　这里', 'the confirmation shows what goes public');
  vscode.window.warningAnswer = '发布';
  await rv.publish('n1');
  assert.equal(published, 1);
  assert.deepEqual(sent, { url: MR_URL, head: H, ids: ['n1'] }, 'one note goes through the checked submit path (RP-1)');
  assert.equal(rv.client.mrComment, undefined, 'no raw comment call is left in the client');
});

// RV-14: 「提交评审」 offers only notes written on this MR's head / merge
// base, picks none by default and lists each one in the confirmation.
test('submit review offers only this MR version notes, unpicked, and lists them before writing', async () => {
  const { vscode, rv } = view();
  openedMR(rv);
  rv.notes = [
    mrNote('head', { messages: [{ body: '命名不清楚' }] }),
    mrNote('base', { side: 'old', ref: B, startLine: 1, endLine: 2, messages: [{ body: '旧逻辑' }] }),
    mrNote('worktree', { ref: '' }),
    mrNote('private', { mr: undefined, messages: [{ body: '这是啥？' }] }),
    mrNote('otherMR', { mr: { url: 'https://code.example.com/ad/x/merge_requests/12' } }),
    mrNote('oldHead', { ref: OLD }),
    mrNote('otherRepo', { repo: '/w/o' }),
    mrNote('done', { mr: { url: MR_URL, published: true } }),
  ];
  const submit = rv.mrItems().map((n) => n.item).find((i) => i.label === '提交评审…');
  assert.match(submit.description, /^2 条/);
  let sent = null;
  rv.client.mrSubmit = async (url, head, ids) => { sent = { url, head, ids }; return {}; };
  rv.loadMR = async () => {};
  rv.loadNotes = async () => {};
  vscode.window.pickResult = undefined;
  await rv.submitReview();
  const items = vscode.window.picks.at(-1);
  assert.deepEqual(items.map((i) => i.note.id), ['head', 'base']);
  assert.ok(items.every((i) => !i.picked), 'nothing is preselected');
  vscode.window.pickResult = items;
  await rv.submitReview();
  assert.equal(sent, null, 'no write before the confirmation');
  const w = vscode.window.warnings.at(-1);
  assert.equal(w.opts.modal, true);
  assert.equal(w.opts.detail, 'src/a.go:4　命名不清楚\nsrc/a.go:1-2 (旧版本)　旧逻辑');
  vscode.window.warningAnswer = '提交评审';
  await rv.submitReview();
  assert.deepEqual(sent, { url: MR_URL, head: H, ids: ['head', 'base'] });
});

// BG1-01: a second 「提交评审」 or 「发布到 MR」 while one is in flight
// does not start another write.
test('MR publishing does not start again while a submit is in flight', async () => {
  const { vscode, rv } = view();
  openedMR(rv);
  rv.notes = [mrNote('a'), mrNote('b')];
  let calls = 0;
  const pending = [];
  rv.client.mrSubmit = () => { calls++; return new Promise((r) => pending.push(r)); };
  const release = () => { for (const r of pending.splice(0)) r({ published: ['a', 'b'], already: [] }); };
  rv.loadMR = async () => {};
  rv.loadNotes = async () => {};
  rv.renderComments = () => {};
  vscode.window.showQuickPick = async (items) => items;
  vscode.window.warningAnswer = '提交评审';
  const first = rv.submitReview();
  await new Promise((r) => setImmediate(r));
  assert.equal(calls, 1);
  vscode.window.warningAnswer = '发布';
  const again = [rv.submitReview(), rv.publish('a')];
  await new Promise((r) => setImmediate(r));
  release();
  await Promise.all(again);
  assert.equal(calls, 1, 'no second write while the first runs');
  assert.ok(vscode.window.infos.some((i) => /正在提交/.test(i[0])), 'says a submit is running');
  await first;
  vscode.window.warningAnswer = '发布';
  const third = rv.publish('a');
  await new Promise((r) => setImmediate(r));
  release();
  await third;
  assert.equal(calls, 2, 'free again once it ended');
});

test('a note that is not on this MR version cannot be published, and says why', async () => {
  const { vscode, rv } = view();
  openedMR(rv);
  rv.notes = [mrNote('wt', { ref: '' }), mrNote('priv', { mr: undefined })];
  let published = 0;
  rv.client.mrSubmit = async () => { published++; return {}; };
  vscode.window.warningAnswer = '发布';
  for (const id of ['wt', 'priv']) {
    await rv.publish(id);
    assert.ok(!vscode.window.warnings.at(-1).opts || !vscode.window.warnings.at(-1).opts.modal, 'no publish confirmation');
    assert.match(vscode.window.warnings.at(-1).msg, /不能发布到 MR/);
  }
  assert.equal(published, 0);
  assert.ok(!rv.mrItems().some((n) => n.item.label === '提交评审…'), 'no submit entry without publishable notes');
});

// RV-02: unresolved comments are handed over per repository, each group to
// the Agent picked for that repository; a skipped group is not sent.
test('hand unresolved comments over per repository, each to its own Agent', async () => {
  const { vscode, rv } = view();
  rv.notes = [
    { id: 'a1', repo: '/w/a', path: 'x.go', status: 'pending', messages: [{ body: 'A1' }], startLine: 1, endLine: 1, side: 'new' },
    { id: 'b1', repo: '/w/b', path: 'y.go', status: 'pending', messages: [{ body: 'B1' }], startLine: 2, endLine: 2, side: 'new' },
    { id: 'a2', repo: '/w/a', path: 'z.go', status: 'answered', messages: [{ body: 'A2' }], startLine: 3, endLine: 3, side: 'new' },
    { id: 'c1', repo: '/w/c', path: 'q.go', status: 'pending', messages: [{ body: 'C1' }], startLine: 1, endLine: 1, side: 'new' },
    { id: 'r', repo: '/w/a', path: 'r.go', status: 'resolved', messages: [{ body: 'R' }], startLine: 1, endLine: 1, side: 'new' },
  ];
  const asked = [];
  rv.pickAgent = async (purpose, repo) => {
    asked.push([purpose, repo]);
    if (repo === '/w/c') return { requestId: 'q3', skip: true };
    return { requestId: 'q' + asked.length, run: repo === '/w/a' ? 'run-a' : 'run-b' };
  };
  const sends = [];
  rv.sendNotes = async (list, mode, target, instruction) => { sends.push({ ids: list.map((n) => n.id), mode, run: target.run, instruction }); };
  vscode.window.inputResult = '改一下';
  vscode.window.pickResult = undefined;
  await rv.handUnresolved();
  const items = vscode.window.picks.at(-1);
  const sep = vscode.QuickPickItemKind.Separator;
  assert.deepEqual(items.map((i) => (i.kind === sep ? `# ${i.label}` : i.note.id)), ['# w/a', 'a1', 'a2', '# w/b', 'b1', '# w/c', 'c1'], 'sections per repository');
  vscode.window.pickResult = items.filter((i) => i.kind !== sep);
  await rv.handUnresolved();
  assert.deepEqual(asked, [['handoff', '/w/a'], ['handoff', '/w/b'], ['handoff', '/w/c']]);
  assert.deepEqual(sends, [
    { ids: ['a1', 'a2'], mode: 'fix', run: 'run-a', instruction: '改一下' },
    { ids: ['b1'], mode: 'fix', run: 'run-b', instruction: '改一下' },
  ]);
  assert.match(vscode.window.infos.at(-1)[0], /跳过.*w\/c.*1 条/);

  // Cancelling one repository's choice stops there: nothing later is sent.
  asked.length = 0; sends.length = 0;
  rv.pickAgent = async (purpose, repo) => { asked.push([purpose, repo]); return null; };
  await rv.handUnresolved();
  assert.deepEqual(asked, [['handoff', '/w/a']]);
  assert.deepEqual(sends, []);
});

test('a skip answer of the page resolves the pick as skip, not as a target', async () => {
  const { rv } = view();
  rv.deps.post = (m) => { setImmediate(() => rv.onPicked({ requestId: m.requestId, target: { skip: true } })); return true; };
  const got = await rv.pickAgent('handoff', '/w/a');
  assert.equal(got.skip, true);
});

test('MR comments and viewed marks follow the server identity scope', async () => {
  const { rv } = view();
  rv.mr = { url: 'https://code.example.com/ad/x/merge_requests/11', repo: '/w/r', head: 'h'.repeat(40) };
  rv.groups = [{ repo: '/w/r', viewed: new Set(['old.go']) }];
  rv.mrIdentity = 'scope-a';
  rv.mrData = { inline: [{ id: 'old' }], general: [], reviews: [] };
  // A successful read under another scope replaces the previous account's
  // threads instead of merging them.
  rv.client.mrComments = async () => ({ identity: 'scope-b', data: { threads: [], review_notes: [] } });
  rv.client.mrFileReview = async () => ({ identity: 'scope-b', files: [{ path: 'new.go', viewed: true }] });
  await rv.loadMR(false);
  assert.equal(rv.mrIdentity, 'scope-b');
  assert.equal(rv.mrData.inline.length, 0);
  assert.deepEqual([...rv.groups[0].viewed], ['new.go']);
  // A response without a verified scope is not shown as live data.
  rv.client.mrComments = async () => ({ data: { threads: [{ Id: 't', Status: 'open', Comments: [{ Id: 'c', Content: 'x', CreatedBy: { Username: 'u' } }] }], review_notes: [] } });
  rv.client.mrFileReview = async () => ({ files: [{ path: 'old.go', viewed: true }] });
  await rv.loadMR(false);
  assert.equal(rv.mrIdentity, '');
  assert.equal(rv.mrData.inline.length, 0);
  assert.match(rv.mrError, /账号身份/);
  assert.deepEqual([...rv.groups[0].viewed], []);
  // A plain failure also clears comments and viewed marks.
  rv.mrIdentity = 'scope-b';
  rv.mrData = { inline: [{ id: 'x' }], general: [], reviews: [] };
  rv.groups[0].viewed = new Set(['x.go']);
  rv.client.mrComments = async () => { throw new Error('network'); };
  rv.client.mrFileReview = async () => ({ identity: 'scope-b', files: [{ path: 'x.go', viewed: true }] });
  await rv.loadMR(false);
  assert.equal(rv.mrData.inline.length, 0);
  assert.deepEqual([...rv.groups[0].viewed], []);
});

test('poll and comment reads clear live data when the account is unconfirmed', async () => {
  const { rv } = view();
  rv.mr = { url: 'https://code.example.com/ad/x/merge_requests/11', repo: '/w/r', head: 'h'.repeat(40) };
  rv.groups = [{ repo: '/w/r', viewed: new Set(['old.go']) }];
  rv.mrIdentity = 'scope-a';
  rv.mrData = { inline: [{ id: 'old' }], general: [], reviews: [] };
  rv.client.mrGet = async () => { throw new Error('auth status unavailable'); };
  await rv.pollMR(rv.mr, rv.mrSeq);
  assert.equal(rv.mrIdentity, '');
  assert.equal(rv.mrData.inline.length, 0);
  assert.match(rv.mrError, /MR 更新失败/);
  assert.deepEqual([...rv.groups[0].viewed], []);

  rv.mrIdentity = 'scope-a';
  rv.mrData = { inline: [{ id: 'old' }], general: [], reviews: [] };
  rv.groups[0].viewed = new Set(['old.go']);
  rv.client.mrComments = async () => { throw new Error('account unavailable'); };
  rv.client.mrFileReview = async () => { throw new Error('account unavailable'); };
  await rv.loadMR(false);
  assert.equal(rv.mrIdentity, '');
  assert.equal(rv.mrData.inline.length, 0);
  assert.deepEqual([...rv.groups[0].viewed], []);
});

test('a late response for an older MR or an older refresh never repaints', async () => {
  const { rv } = view();
  let resolveOld;
  const old = new Promise((r) => { resolveOld = r; });
  rv.mr = { url: 'https://code.example.com/ad/x/merge_requests/1', repo: '/w/r', head: 'h'.repeat(40) };
  rv.mrSeq = 1;
  rv.mrIdentity = '';
  rv.mrData = { inline: [], general: [], reviews: [] };
  rv.groups = [{ repo: '/w/r', viewed: new Set() }];
  rv.client.mrComments = () => old;
  rv.client.mrFileReview = async () => ({ identity: 'scope-old', files: [] });
  const pending = rv.loadMR(false);
  // Switch to a newer MR and let the old request finish.
  rv.mrSeq = 2;
  rv.mr = { url: 'https://code.example.com/ad/x/merge_requests/2', repo: '/w/r', head: 'h'.repeat(40) };
  rv.mrIdentity = 'scope-b';
  rv.mrData = { inline: [{ id: 'b' }], general: [], reviews: [] };
  resolveOld({ identity: 'scope-old', data: { threads: [{ Id: 'old', Status: 'open', Comments: [] }], review_notes: [] } });
  await pending;
  assert.equal(rv.mrIdentity, 'scope-b');
  assert.equal(rv.mrData.inline[0].id, 'b');

  // Two refreshes of the same MR: the second response wins even when the
  // first resolves later.
  let resolveFirst;
  const first = new Promise((r) => { resolveFirst = r; });
  rv.mr = { url: 'https://code.example.com/ad/x/merge_requests/3', repo: '/w/r', head: 'h'.repeat(40) };
  rv.mrSeq = 3;
  rv.mrReq = 0;
  rv.mrIdentity = '';
  rv.mrData = { inline: [], general: [], reviews: [] };
  let call = 0;
  rv.client.mrComments = () => (++call === 1 ? first : Promise.resolve({ identity: 'scope-2', data: { threads: [], review_notes: [] } }));
  rv.client.mrFileReview = async () => ({ identity: 'scope-2', files: [] });
  const p1 = rv.loadMR(false);
  const p2 = rv.loadMR(false);
  resolveFirst({ identity: 'scope-1', data: { threads: [{ Id: 'first', Status: 'open', Comments: [] }], review_notes: [] } });
  await Promise.all([p1, p2]);
  assert.equal(rv.mrIdentity, 'scope-2');
  assert.equal(rv.mrData.inline.length, 0);
});

test('a file-review identity failure removes the preceding account comments and blocks writes', async () => {
  const { vscode, rv } = view();
  rv.mr = { url: 'https://code.example.com/ad/x/merge_requests/11', repo: '/w/r', head: 'h'.repeat(40) };
  rv.groups = [{ repo: '/w/r', viewed: new Set(['old.go']) }];
  rv.notes = [{ id: 'draft', repo: '/w/r', status: 'pending', messages: [{ body: 'local draft' }], startLine: 1, endLine: 1, side: 'new' }];
  rv.client.mrComments = async () => ({ identity: 'account-A', data: { threads: [{ Id: 'A', Status: 'open', Comments: [{ Id: 'c', Content: 'old account text', CreatedBy: { Username: 'A' } }] }], review_notes: [] } });
  rv.client.mrFileReview = async () => { throw new Error('identity changed'); };
  await rv.loadMR();
  assert.equal(rv.mrIdentity, '');
  assert.equal(rv.mrData.inline.length, 0);
  assert.match(rv.mrError, /已看文件读取失败/);
  assert.equal(rv.mrScopeLost, true);
  assert.deepEqual([...rv.groups[0].viewed], []);
  assert.equal(rv.notes.length, 1, 'local drafts are not account data and stay');
  assert.equal(rv.mrReady('发布'), false);
  assert.match(vscode.window.warnings.at(-1).msg, /账号身份不可确认/);
  // A later coherent explicit refresh clears the lost-scope state.
  rv.client.mrComments = async () => ({ identity: 'account-A', data: { threads: [], review_notes: [] } });
  rv.client.mrFileReview = async () => ({ identity: 'account-A', files: [] });
  await rv.loadMR(true);
  assert.equal(rv.mrScopeLost, false);
  assert.equal(rv.mrError, '');
  assert.equal(rv.mrReady('发布'), true);
});

test('a failing newer poll invalidates an earlier comments request and overlapping polls', async () => {
  const { rv } = view();
  rv.mr = { url: 'https://code.example.com/ad/x/merge_requests/11', repo: '/w/r', head: 'h'.repeat(40) };
  rv.groups = [{ repo: '/w/r', viewed: new Set() }];
  let resolveComments;
  rv.client.mrComments = () => new Promise((r) => { resolveComments = r; });
  rv.client.mrFileReview = async () => ({ identity: 'account-A', files: [] });
  const pending = rv.loadMR();
  rv.client.mrGet = async () => { throw new Error('identity unavailable'); };
  await rv.pollMR(rv.mr, rv.mrSeq);
  resolveComments({ identity: 'account-A', data: { threads: [{ Id: 'A', Status: 'open', Comments: [] }], review_notes: [] } });
  await pending;
  assert.equal(rv.mrIdentity, '');
  assert.equal(rv.mrData.inline.length, 0);
  assert.match(rv.mrError, /MR 更新失败/);

  // A newer poll wins over an older still-pending one.
  rv.mrIdentity = 'account-A';
  rv.mrData = { inline: [{ id: 'old' }], general: [], reviews: [] };
  let resolveOldPoll;
  let call = 0;
  rv.client.mrGet = () => (++call === 1
    ? new Promise((r) => { resolveOldPoll = r; })
    : Promise.reject(new Error('newer poll failed')));
  const oldPoll = rv.pollMR(rv.mr, rv.mrSeq);
  await rv.pollMR(rv.mr, rv.mrSeq);
  resolveOldPoll({ identity: 'account-A', data: {} });
  await oldPoll;
  assert.equal(rv.mrIdentity, '');
  assert.equal(rv.mrData.inline.length, 0);
  assert.match(rv.mrError, /MR 更新失败/);
});

test('openMR resolves only for the newest user entry; a later target or MR wins', async () => {
  const { vscode, rv } = view();
  rv.refresh = async () => {};
  const opened = (n, title) => ({
    ref: { url: `https://code.example.com/ad/x/merge_requests/${n}` },
    info: { title, headCommit: 'h'.repeat(40), sourceBranch: 's', targetBranch: 't' },
    raw: {}, repo: '/w/r', spec: { kind: 'mr', base: 'b', head: 'h' }, identity: title,
  });
  // A pending open, then the user chooses another target.
  let resolveA;
  rv.client.openMR = () => new Promise((r) => { resolveA = r; });
  const pA = rv.openMR('https://code.example.com/ad/x/merge_requests/1', undefined, false);
  await rv.setTarget({ kind: 'worktree' });
  resolveA(opened(1, 'A'));
  await pA;
  assert.equal(rv.target.kind, 'worktree');
  assert.equal(rv.mr, null);

  // Two MR opens: the later one resolves first, the earlier one must not revert.
  let ra, rb;
  let n = 0;
  rv.client.openMR = () => new Promise((r) => { if (++n === 1) ra = r; else rb = r; });
  const pa = rv.openMR('https://code.example.com/ad/x/merge_requests/1', undefined, false);
  const pb = rv.openMR('https://code.example.com/ad/x/merge_requests/2', undefined, false);
  rb(opened(2, 'B'));
  await pb;
  ra(opened(1, 'A'));
  await pa;
  assert.equal(rv.mr.url, 'https://code.example.com/ad/x/merge_requests/2');
  assert.equal(rv.target.mr, 'https://code.example.com/ad/x/merge_requests/2');

  // A stale open failure does not surface after the user moved on.
  let rejectA;
  rv.client.openMR = () => new Promise((_r, reject) => { rejectA = reject; });
  const bad = rv.openMR('https://code.example.com/ad/x/merge_requests/3', undefined, false);
  await rv.setTarget({ kind: 'worktree' });
  rejectA(new Error('stale open failed'));
  await bad;
  assert.equal(vscode.window.errors.length, 0);
});

// ---- WF-06: refresh from disk changes ----

function liveView(files) {
  const { vscode, rv } = view();
  const posts = [];
  rv.deps.post = (m) => { posts.push(m); return true; };
  rv.view = { visible: true };
  rv.target = { kind: 'agent', run: 'run-a' };
  rv.repos = ['/w/r'];
  let reads = 0;
  rv.client.files = async (repo) => {
    reads++;
    return { compare: { kind: 'agent', repo, base: 'b'.repeat(40), headRef: '', head: '', unlisted: 1 }, files: files(), totals: { files: 1, added: 1, removed: 0, prod: { files: 1, added: 1, removed: 0 }, test: { files: 0, added: 0, removed: 0 } } };
  };
  rv.client.viewed = async () => ({ paths: [] });
  rv.client.notes = async () => [];
  rv.renderComments = () => {};
  return { vscode, rv, posts, reads: () => reads };
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

test('a visible live comparison subscribes its repositories; hidden or disposed unsubscribes', async () => {
  const { rv, posts } = liveView(() => []);
  await rv.refresh();
  assert.deepEqual(posts.filter((m) => m.type === 'reviewWatch'), [{ type: 'reviewWatch', repos: ['/w/r'] }]);
  await rv.refresh(); // same repos: no second request
  assert.equal(posts.filter((m) => m.type === 'reviewWatch').length, 1);
  rv.onConnected(); // loomd forgot it: resend
  assert.equal(posts.filter((m) => m.type === 'reviewWatch').length, 2);
  rv.view.visible = false;
  rv.onVisible();
  assert.deepEqual(posts.at(-1), { type: 'reviewWatch', repos: [] });
  rv.view.visible = true;
  rv.onVisible();
  assert.deepEqual(posts.at(-1), { type: 'reviewWatch', repos: ['/w/r'] });
  rv.dispose();
  assert.deepEqual(posts.at(-1), { type: 'reviewWatch', repos: [] });
});

// ---- review_more: keyboard, comment scope, 评论并问 Agent, 全部打开 ----

function navView(opts = {}) {
  const { vscode, rv } = view();
  const g = (repo, paths, viewed = []) => ({ repo, name: path.basename(repo), compare: { kind: 'worktree', repo, base: 'b'.repeat(40), head: '' },
    files: paths.map((p) => ({ path: p, status: 'M', added: 1, removed: 0 })), unchanged: [], viewed: new Set(viewed),
    totals: { files: paths.length, added: 0, removed: 0, prod: {}, test: {} } });
  rv.groups = [g('/w/a', ['src/a.go', 'src/b.go', 'z.go'], ['src/b.go']), g('/w/b', ['x.go'])];
  const opened = [];
  if (!opts.realFiles) rv.openFile = async (repo, rel) => { opened.push(`${repo}:${rel}`); rv.current = { repo, path: rel }; };
  return { vscode, rv, opened };
}

function recordTextDiffs(vscode) {
  const activeTab = {};
  const opened = [];
  vscode.TabInputTextDiff = class { constructor(original, modified) { this.original = original; this.modified = modified; } };
  vscode.window.tabGroups = { activeTabGroup: { activeTab } };
  vscode.commands.executeCommand = async (name, ...args) => {
    if (name !== 'vscode.diff') return;
    opened.push(args);
    activeTab.input = new vscode.TabInputTextDiff(args[0], args[1]);
  };
  return { activeTab, opened };
}

function textResources(p) {
  const uri = (ref = '') => ({ scheme: ref ? 'git' : 'file', fsPath: p, toString: () => ref ? `git:${p}?ref=${ref}` : `file://${p}` });
  return [uri(), uri('base'), uri()];
}

test('RV-15 the keyboard walks the files still to look at, across repositories', async () => {
  const { vscode, rv, opened } = navView();
  await rv.nextFile(1);
  await rv.nextFile(1);
  await rv.nextFile(1);
  await rv.nextFile(1);
  assert.deepEqual(opened, ['/w/a:src/a.go', '/w/a:z.go', '/w/b:x.go', '/w/a:src/a.go'], 'viewed src/b.go is skipped; wraps around');
  await rv.nextFile(-1);
  assert.equal(opened.at(-1), '/w/b:x.go');
  // 标为已看并打开下一个: the mark goes through the same path as the checkbox.
  const marks = [];
  rv.client.setViewed = async (repo, head, p, on) => { marks.push([repo, p, on]); };
  rv.current = { repo: '/w/a', path: 'z.go' };
  await rv.markViewedAndNext();
  assert.deepEqual(marks, [['/w/a', 'z.go', true]]);
  assert.ok(rv.groups[0].viewed.has('z.go'));
  assert.equal(opened.at(-1), '/w/b:x.go');
  const total = rv.rootItems().map((n) => n.item).find((i) => i.id === 'loom.review.totals');
  assert.match(total.description, /已看 2\/4/, 'the totals line shows the progress');
  rv.groups.forEach((g) => g.files.forEach((f) => g.viewed.add(f.path)));
  const before = opened.length;
  await rv.nextFile(1);
  assert.equal(opened.length, before);
  assert.match(String(vscode.window.infos.at(-1)[0]), /都已看过/);
});

test('RV-15 a late resource read cannot replace the newer text diff selection', async () => {
  const { vscode, rv } = navView({ realFiles: true });
  const { activeTab, opened } = recordTextDiffs(vscode);
  let releaseOld;
  const oldRead = new Promise((r) => { releaseOld = r; });
  rv.resources = async (_group, file) => file.path === 'src/a.go' ? oldRead : textResources(`/w/a/${file.path}`);

  const openingOld = rv.openFile('/w/a', 'src/a.go');
  await rv.openFile('/w/a', 'z.go');
  releaseOld(textResources('/w/a/src/a.go'));
  await openingOld;

  assert.deepEqual(opened.map((args) => args[1].fsPath), ['/w/a/z.go'], 'the older selection never opens after the newer one');
  assert.equal(activeTab.input.modified.fsPath, '/w/a/z.go');
  assert.deepEqual(rv.current, { repo: '/w/a', path: 'z.go' }, 'current-file navigation stays on the chosen file');
});

test('RV-15 a disposed review cannot reopen a late text diff over the reopened review', async () => {
  const { vscode, rv } = navView({ realFiles: true });
  const { activeTab, opened } = recordTextDiffs(vscode);
  let releaseOld;
  const oldRead = new Promise((r) => { releaseOld = r; });
  rv.resources = async () => oldRead;

  const openingOld = rv.openFile('/w/a', 'src/a.go');
  rv.dispose();
  const { rv: reopened } = view(vscode);
  reopened.groups = rv.groups;
  reopened.resources = async (_group, file) => textResources(`/w/a/${file.path}`);
  await reopened.openFile('/w/a', 'z.go');
  releaseOld(textResources('/w/a/src/a.go'));
  await openingOld;

  assert.deepEqual(opened.map((args) => args[1].fsPath), ['/w/a/z.go'], 'the disposed instance contributes no late diff tab');
  assert.equal(activeTab.input.modified.fsPath, '/w/a/z.go');
  assert.deepEqual(reopened.current, { repo: '/w/a', path: 'z.go' });
});

test('RV-15 next comment goes across files from the last visited one', async () => {
  const { rv } = navView();
  rv.notes = [
    { id: 'n2', repo: '/w/a', path: 'z.go', startLine: 3, endLine: 3, status: 'pending', messages: [] },
    { id: 'n1', repo: '/w/a', path: 'src/a.go', startLine: 9, endLine: 9, status: 'pending', messages: [] },
    { id: 'n0', repo: '/w/a', path: 'src/a.go', startLine: 1, endLine: 1, status: 'resolved', messages: [] },
  ];
  const shown = [];
  rv.revealNote = async (id) => { shown.push(id); rv.currentNote = id; };
  await rv.nextComment(1);
  await rv.nextComment(1);
  await rv.nextComment(1);
  assert.deepEqual(shown, ['n1', 'n2', 'n1'], 'resolved n0 is not visited; wraps');
  await rv.nextComment(-1);
  assert.equal(shown.at(-1), 'n2');
});

test('RV-15 a late comment document cannot restore an older file and line', async () => {
  const { vscode, rv } = navView();
  rv.notes = [
    { id: 'old', repo: '/w/a', path: 'src/a.go', ref: 'a'.repeat(40), startLine: 3, endLine: 3, status: 'pending', messages: [] },
    { id: 'new', repo: '/w/a', path: 'z.go', startLine: 19, endLine: 19, status: 'pending', messages: [] },
  ];
  rv.git = { toGitUri: (u, ref) => ({ ...u, scheme: 'git', query: JSON.stringify({ path: u.fsPath, ref }), toString: () => `git:${u.fsPath}?ref=${ref}` }) };
  const shown = [];
  vscode.window.showTextDocument = async (doc, opts) => { shown.push({ path: doc.uri.fsPath, line: opts.selection.start.line + 1 }); };
  const document = (uri) => ({ uri, lineCount: 40, lineAt: () => ({ text: 'x' }) });
  let releaseOld, markOldRead, oldUri;
  const oldRead = new Promise((r) => { releaseOld = r; });
  const oldReadStarted = new Promise((r) => { markOldRead = r; });
  vscode.workspace.openTextDocument = (uri) => {
    if (uri.fsPath !== '/w/a/src/a.go') return Promise.resolve(document(uri));
    oldUri = uri;
    markOldRead();
    return oldRead;
  };

  const revealingOld = rv.revealNote('old');
  await oldReadStarted;
  await rv.revealNote('new');
  releaseOld(document(oldUri));
  await revealingOld;

  assert.deepEqual(shown, [{ path: '/w/a/z.go', line: 19 }], 'the older document never restores its file or selection');
  assert.equal(rv.currentNote, 'new', 'next-comment navigation stays on the chosen comment');
});

test('RV-12 the comment list shows open comments on compared files; the rest is one choice away', async () => {
  const { vscode, rv } = navView();
  rv.notes = [
    { id: 'n1', repo: '/w/a', path: 'src/a.go', startLine: 1, endLine: 1, status: 'pending', messages: [{ body: 'q' }] },
    { id: 'n2', repo: '/w/a', path: 'src/a.go', startLine: 2, endLine: 2, status: 'resolved', messages: [{ body: 'old' }] },
    { id: 'n3', repo: '/w/a', path: 'elsewhere.go', startLine: 1, endLine: 1, status: 'pending', sentToAgent: true, messages: [{ body: 'x' }] },
  ];
  const comments = () => rv.rootItems().find((n) => n.item.id === 'loom.review.comments');
  let c = comments();
  assert.equal(c.item.description, '2 条未解决 · 1 条未发送 · 列出 1 条', 'counts are of every comment, the list is scoped');
  const ids = (node) => node.children().flatMap((f) => (f.children ? f.children() : [])).map((x) => x.noteId);
  assert.deepEqual(ids(c), ['n1']);
  vscode.window.pickResult = [{ key: 'resolved' }, { key: 'others' }];
  await rv.setNoteScope();
  c = comments();
  assert.deepEqual(ids(c).sort(), ['n1', 'n2', 'n3']);
  assert.equal(c.item.description, '2 条未解决 · 1 条未发送');
  // A file row counts its open comments.
  const file = rv.fileItems(rv.groups[0]).flatMap((n) => (n.children ? n.children() : [n])).find((n) => n.file && n.file.path === 'src/a.go');
  assert.match(file.item.description, /1 条评论$/);
});

test('RV-03 「评论并问 Agent」 stores the comment, then asks about it', async () => {
  const { vscode, rv } = navView();
  const uri = { scheme: 'file', fsPath: '/w/a/src/a.go', toString: () => 'file:///w/a/src/a.go' };
  vscode.workspace.textDocuments = [{ uri, lineCount: 10, lineAt: () => ({ text: 'x' }) }];
  const made = [];
  rv.client.createNote = async (body) => { made.push(body); return { id: 'n9' }; };
  rv.client.notes = async (repo) => (repo === '/w/a' ? [{ id: 'n9', repo: '/w/a', path: 'src/a.go', startLine: 3, endLine: 3, status: 'pending', messages: [] }] : []);
  const asked = [];
  rv.ask = async (id) => { asked.push(id); };
  let disposed = false;
  await rv.submitAndAsk({ text: ' 这是啥 ', thread: { uri, range: new vscode.Range(2, 0, 2, 0), dispose() { disposed = true; } } });
  assert.equal(made.length, 1);
  assert.equal(made[0].body, '这是啥');
  assert.equal(made[0].startLine, 3);
  assert.ok(disposed, 'the draft widget is replaced by the stored thread');
  assert.deepEqual(asked, ['n9']);
  rv.client.createNote = async () => { throw new Error('坏了'); };
  await rv.submitAndAsk({ text: 'x', thread: { uri, range: new vscode.Range(0, 0, 0, 0), dispose() {} } });
  assert.deepEqual(asked, ['n9'], 'a failed comment is not asked about');
  assert.match(String(vscode.window.errors.at(-1)[0]), /评论失败/);
});

test('RV-17 「全部打开」 on a large review offers the unviewed files first', async () => {
  const { vscode, rv } = navView();
  const many = Array.from({ length: 60 }, (_, i) => `f${String(i).padStart(2, '0')}.go`);
  rv.groups = [Object.assign(rv.groups[0], { files: many.map((p) => ({ path: p, status: 'M' })), viewed: new Set(many.slice(0, 45)) })];
  const calls = [];
  vscode.commands.executeCommand = async (...a) => { calls.push(a); };
  vscode.window.pickResult = undefined;
  await rv.openAll();
  assert.equal(calls.filter((c) => c[0] === 'vscode.changes').length, 0, 'cancelled: nothing opened');
  assert.deepEqual(vscode.window.picks.at(-1).map((p) => p.label), ['只打开未看的 15 个文件', '全部 60 个文件']);
  vscode.window.showQuickPick = async (items) => items[0];
  await rv.openAll();
  assert.equal(calls.find((c) => c[0] === 'vscode.changes')[2].length, 15);
});

test('RV-16 the file filter applies while typing; Esc puts the old one back', () => {
  const { vscode, rv } = navView();
  const handlers = {};
  vscode.window.createInputBox = () => ({
    show() {}, hide() { handlers.hide(); }, dispose() {},
    onDidChangeValue: (fn) => { handlers.change = fn; }, onDidAccept: (fn) => { handlers.accept = fn; }, onDidHide: (fn) => { handlers.hide = fn; },
  });
  rv.filter = 'old';
  rv.setFilter();
  handlers.change('is:unviewed');
  assert.equal(rv.filter, 'is:unviewed', 'applied at once');
  const names = rv.fileItems(rv.groups[0]).flatMap((n) => (n.children ? n.children() : [n])).map((n) => n.file && n.file.path);
  assert.deepEqual(names, ['src/a.go', 'z.go']);
  handlers.hide(); // Esc
  assert.equal(rv.filter, 'old');
  rv.setFilter();
  handlers.change('z');
  handlers.accept();
  assert.equal(rv.filter, 'z');
});

test('menus: MR replies say they are public, keyboard commands have bindings (RV-18, RV-15, RV-03)', () => {
  const pkg = require('../package.json');
  const ctx = pkg.contributes.menus['comments/commentThread/context'];
  const titles = Object.fromEntries(pkg.contributes.commands.map((c) => [c.command, c.title]));
  const local = ctx.find((x) => x.command === 'loom.review.replyComment');
  const mr = ctx.find((x) => x.command === 'loom.review.mrReplyComment');
  assert.match(local.when, /loomNote/);
  assert.match(mr.when, /mrThread/);
  assert.equal(titles['loom.review.mrReplyComment'], '回复到 MR（公开）');
  const ask = ctx.find((x) => x.command === 'loom.review.createAndAsk');
  assert.match(ask.when, /commentThreadIsEmpty/);
  assert.equal(ask.group, 'inline@2', '「评论」 stays the first (Cmd+Enter) action');
  const keys = Object.fromEntries(pkg.contributes.keybindings.map((k) => [k.command, k]));
  for (const id of ['loom.review.nextFile', 'loom.review.prevFile', 'loom.review.markViewedAndNext', 'loom.review.nextNote', 'loom.review.prevNote']) {
    assert.ok(keys[id] && keys[id].when, `${id} has a key with a when clause`);
    assert.ok(!/cmd/.test(keys[id].mac), `${id}: Ctrl+Cmd belongs to Loom's global shortcuts`);
  }
});

test('RV-09 a comment on the previous head is drawn on the compared head', async () => {
  const { vscode, rv } = view();
  const H = 'c'.repeat(40), OLD = 'a1'.repeat(20);
  rv.groups = [{ repo: '/w/r', compare: { kind: 'branch', repo: '/w/r', base: 'b'.repeat(40), head: H, headRef: 'HEAD' }, files: [], unchanged: [], viewed: new Set() }];
  const asked = [];
  rv.client.notes = async (repo, onto) => { asked.push(onto); return [{ id: 'n1', repo, path: 'a.go', ref: OLD, side: 'new', startLine: 3, endLine: 3, status: 'pending', messages: [{ author: 'user', body: 'q' }], onto: { ref: H, startLine: 5, endLine: 5, outdated: false } }]; };
  const threads = [];
  rv.controller = { createCommentThread: (uri, range) => { const t = { uri, range, comments: [], dispose() {} }; threads.push(t); return t; } };
  const doc = (ref) => ({ uri: { scheme: 'git', query: JSON.stringify({ path: '/w/r/a.go', ref }), toString: () => `git:/w/r/a.go?${ref}` }, lineCount: 20, lineAt: () => ({ text: 'x' }) });
  vscode.workspace.textDocuments = [doc(H)];
  await rv.loadNotes();
  assert.deepEqual(asked, [H], 'the compared head is asked for');
  assert.equal(threads.length, 1);
  assert.equal(threads[0].range.start.line, 4, 'drawn on line 5 of the head');
  assert.match(threads[0].label, /写在 a1a1a1a1 上/);
  assert.equal(rv.note('n1').ref, OLD, 'actions still use the stored thread');
});

test('a fixed two-ref comparison does not subscribe', async () => {
  const { rv, posts } = liveView(() => []);
  rv.client.files = async (repo) => ({ compare: { kind: 'refs', repo, base: 'a'.repeat(40), headRef: 'feat', head: 'c'.repeat(40) }, files: [], totals: { files: 0, added: 0, removed: 0, prod: {}, test: {} } });
  await rv.refresh();
  assert.equal(posts.filter((m) => m.type === 'reviewWatch').length, 0);
});

test('pushed changes refresh quietly once per burst, and repaint only on a difference', async () => {
  let list = [{ path: 'a.go', status: 'M', added: 1, removed: 0 }];
  const { rv, reads } = liveView(() => list);
  await rv.refresh();
  const base = reads();
  let fired = 0;
  rv.changed.fire = () => { fired++; };
  let loadingSeen = false;
  const orig = rv.client.files;
  rv.client.files = async (repo) => { if (rv.loading || rv.rootItems().some((n) => n.item.label === '正在加载…')) loadingSeen = true; return orig(repo); };
  rv.onRepoChanged('/w/other'); // not watched: ignored
  for (let i = 0; i < 5; i++) rv.onRepoChanged('/w/r');
  await sleep(1300);
  assert.equal(reads() - base, 1, 'a burst of pushes is one read');
  assert.equal(fired, 0, 'nothing changed: nothing repainted');
  assert.equal(loadingSeen, false, 'an automatic refresh keeps the list on screen');
  list = [{ path: 'a.go', status: 'M', added: 2, removed: 0 }, { path: 'gen.go', status: '?', added: 1, removed: 0, source: 'shell' }];
  rv.onRepoChanged('/w/r');
  await sleep(2200); // REFRESH_GAP after the previous automatic refresh
  assert.equal(reads() - base, 2);
  assert.ok(fired >= 1, 'a different list repaints');
  assert.equal(rv.groups[0].files.length, 2);
});

test('while an Agent keeps writing, automatic refreshes start at least REFRESH_GAP apart', async () => {
  const { rv, reads } = liveView(() => []);
  await rv.refresh();
  const base = reads();
  const t0 = Date.now();
  const stop = setInterval(() => rv.onRepoChanged('/w/r'), 100);
  await sleep(3600);
  clearInterval(stop);
  const n = reads() - base;
  assert.ok(n >= 1 && n <= 2, `${n} reads in ${Date.now() - t0} ms`);
  rv.dispose();
});

test('command changes are tagged and unattributable files counted', () => {
  const { rv } = view();
  rv.target = { kind: 'agent', run: 'run-a' };
  rv.groups = [{
    repo: '/w/r', name: 'r',
    compare: { kind: 'agent', repo: '/w/r', baseRef: 'HEAD', base: 'b'.repeat(40), headRef: '', head: '', unlisted: 2, viaCommits: 3, unknown: 1, truncated: 1 },
    totals: { files: 2, added: 2, removed: 0, prod: { files: 2, added: 2, removed: 0 }, test: { files: 0, added: 0, removed: 0 } },
    files: [{ path: 'a.go', status: 'M', added: 1, removed: 0 }, { path: 'gen.go', status: '?', added: 1, removed: 0, source: 'shell' }],
    unchanged: [], viewed: new Set(),
  }];
  const root = rv.rootItems();
  const total = root.map((n) => n.item).find((it) => it.id === 'loom.review.totals');
  // RF-2/RF-4: each reason a file is left out has its own count and text.
  assert.match(total.description, /· 2 个无法归属 · 3 个随提交进入 · 1 个来源不明 · 1 个超出上限$/);
  assert.match(total.tooltip, /命令（Bash 等）改动/);
  assert.match(total.tooltip, /2 个无法归属：.*其他 Agent/);
  assert.match(total.tooltip, /3 个随提交进入：.*pull/);
  assert.match(total.tooltip, /1 个超出上限：/);
  assert.doesNotMatch(total.tooltip, /1 个超出上限：.*其他 Agent/);
  assert.match(total.tooltip, /1 个来源不明：.*记录读不了的 Agent/); // BG21-01
  const files = rv.fileItems(rv.groups[0]).map((n) => n.item);
  const gen = files.find((it) => it.label === 'gen.go');
  const edit = files.find((it) => it.label === 'a.go');
  // FT50-02: a file only git status brought in says it is not in the Agent's records.
  assert.match(gen.description, /· 不是 Agent 记录的改动$/);
  assert.match(gen.tooltip, /来源：命令改动/);
  assert.match(gen.tooltip, /终端里手敲的改动/);
  assert.doesNotMatch(edit.description, /不是 Agent 记录的改动/);
});

// ---- round 2: RV-01/04/05/07/08 ----

test('上次审阅之后 names when and why the point was taken and is watched like the working tree', async () => {
  const { rv, posts } = liveView(() => [{ path: 'a.go', status: 'M', added: 1, removed: 0 }]);
  rv.target = { kind: 'since' };
  const at = new Date(2026, 10, 5, 21, 7).toISOString();
  rv.client.files = async (repo) => ({ compare: { kind: 'since', repo, base: 'b'.repeat(40), head: '', snapshot: 'c'.repeat(40), since: { at, why: 'fix' } }, files: [], totals: { files: 0, added: 0, removed: 0, prod: {}, test: {} } });
  await rv.refresh();
  const head = rv.rootItems()[0].item;
  assert.equal(head.label, '对象：上次审阅之后');
  assert.equal(head.description, '上次审阅（11-05 21:07 交给 Agent 改） → 工作区 · 0 个文件');
  assert.deepEqual(posts.filter((m) => m.type === 'reviewWatch').at(-1), { type: 'reviewWatch', repos: ['/w/r'] });
});

test('Agent comparison says whether the user\'s earlier changes are excluded; 你也改过 is tagged (RV-07)', () => {
  const { rv } = view();
  rv.target = { kind: 'agent', run: 'r' };
  const g = (inferred) => [{ repo: '/w/r', name: 'r', compare: { kind: 'agent', repo: '/w/r', base: 'b'.repeat(40), head: '', inferred }, totals: { files: 1, added: 1, removed: 0, prod: { files: 1, added: 1, removed: 0 }, test: { files: 0, added: 0, removed: 0 } },
    files: [{ path: 'a.go', status: 'M', added: 1, removed: 0, savedAt: new Date(new Date().setHours(14, 20, 0, 0)).toISOString() }], unchanged: [], viewed: new Set() }];
  rv.groups = g('snapshot');
  assert.match(rv.rootItems()[0].item.description, /^Agent 启动时的工作区 → 当前工作区/);
  rv.groups = g('edit');
  assert.match(rv.rootItems()[0].item.description, /^Agent 首次编辑这个仓库前的工作区 → 当前工作区/); // FT174-01
  rv.groups = g('start');
  assert.match(rv.rootItems()[0].item.description, /基准是推断的.*含开始前未提交内容/);
  const file = rv.fileItems(rv.groups[0]).map((n) => n.item).find((it) => it.label === 'a.go');
  assert.match(file.description, /· 你也改过（14:20）$/); // FT50-02: with the time of the last save
  assert.match(file.tooltip, /你在 Agent 开始之后也在 Argo 编辑器里保存过这个文件（最后一次 14:20）/);
  assert.match(file.tooltip, /终端里手敲的改动 Argo 看不到/);
});

test('Agent comparison tags a file other Agents also changed: 也被 X 改过 (FT10-03)', () => {
  const { rv } = view();
  rv.target = { kind: 'agent', run: 'r' };
  rv.groups = [{ repo: '/w/r', name: 'r', compare: { kind: 'agent', repo: '/w/r', base: 'b'.repeat(40), head: '', inferred: 'snapshot' }, totals: { files: 2, added: 2, removed: 0, prod: { files: 2, added: 2, removed: 0 }, test: { files: 0, added: 0, removed: 0 } },
    files: [{ path: 'a.go', status: 'M', added: 1, removed: 0, alsoBy: [{ run: 'b', ws: 'w', title: '修复 | 登录' }, { run: 'c', ws: 'w', title: '' }] },
      { path: 'b.go', status: 'M', added: 1, removed: 0 }], unchanged: [], viewed: new Set() }];
  const items = rv.fileItems(rv.groups[0]).map((n) => n.item);
  const a = items.find((it) => it.label === 'a.go'), b = items.find((it) => it.label === 'b.go');
  assert.match(a.description, /· 也被 修复 \| 登录、Agent 改过$/);
  assert.match(a.tooltip, /后写的可能覆盖了先写的/);
  assert.doesNotMatch(b.description, /也被/);
});

test('a reviewNotes push re-reads the threads once per burst, only for known repositories (RV-05)', async () => {
  const { rv } = liveView(() => []);
  await rv.refresh();
  let reads = 0;
  rv.client.notes = async () => { reads++; return []; };
  rv.onNotesChanged('/elsewhere');
  for (let i = 0; i < 4; i++) rv.onNotesChanged('/w/r');
  await sleep(500);
  assert.equal(reads, 1);
  rv.onConnected(); // pushes missed while the bridge was down: one re-read
  await sleep(500);
  assert.equal(reads, 2);
  rv.dispose();
});

test('a resync without a repository re-reads every thread', async () => {
  const { rv } = liveView(() => []);
  rv.groups = [{ repo: '/w/r', compare: { kind: 'worktree', repo: '/w/r', base: 'b'.repeat(40), head: '' }, files: [], viewed: new Set() }];
  let reads = 0;
  rv.client.notes = async () => { reads++; return []; };
  rv.onNotesChanged('', 'resync');
  await sleep(500);
  assert.equal(reads, 1);
  rv.dispose();
});

test('terminal delivery confirms the send only after the matching page result', async () => {
  const { rv } = view();
  const order = [];
  rv.client.send = async (_ids, _mode, target) => {
    order.push('prepare');
    assert.equal(target.requestId, 'r1');
    return { text: 'File: a.go' };
  };
  rv.client.confirmSent = async (requestId) => { order.push(`confirm:${requestId}`); };
  rv.loadNotes = async () => { order.push('reload'); };
  rv.deps.post = (m) => {
    order.push('post');
    setImmediate(() => { order.push('page-result'); rv.onAgentTextResult({ requestId: m.requestId, ok: true }); });
    return true;
  };
  await rv.sendNotes([{ id: 'n1' }], 'fix', { requestId: 'r1', run: 'run-1', name: 'Claude' }, '改');
  assert.deepEqual(order, ['prepare', 'post', 'page-result', 'confirm:r1', 'reload']);
});

test('failed page delivery stays unconfirmed and shows an error', async (t) => {
  for (const failure of ['post', 'result']) {
    await t.test(failure, async () => {
      const { vscode, rv } = view();
      let confirms = 0, reloads = 0;
      rv.client.send = async () => ({ text: 'File: a.go' });
      rv.client.confirmSent = async () => { confirms++; };
      rv.loadNotes = async () => { reloads++; };
      rv.deps.post = (m) => {
        if (failure === 'post') return false;
        setImmediate(() => rv.onAgentTextResult({ requestId: m.requestId, ok: false, error: '目标已退出' }));
        return true;
      };
      await rv.sendNotes([{ id: 'n1' }], 'ask', { requestId: 'r1', run: 'run-1' });
      assert.equal(confirms, 0);
      assert.equal(reloads, 0);
      assert.equal(vscode.window.infos.length, 0);
      assert.match(String(vscode.window.errors.at(-1)[0]), failure === 'post' ? /未连接到 Argo/ : /目标已退出/);
    });
  }
});

test('a reply in a thread that went to an Agent is followed up to the same Agent (RV-04)', async () => {
  const { vscode, rv } = view();
  const posts = [];
  rv.deps.post = (m) => {
    posts.push(m);
    if (m.type === 'agentText') setImmediate(() => rv.onAgentTextResult({ requestId: m.requestId, ok: true }));
    return true;
  };
  const note = { id: 'k-1', repo: '/w/r', path: 'a.go', status: 'pending', messages: [], startLine: 1, endLine: 1, side: 'new', sentTo: { run: 'run-7', terminal: 't7', name: 'Claude' } };
  rv.notes = [note];
  const thread = {};
  rv.uiInfo.set(thread, { kind: 'note', id: 'k-1' });
  rv.client.reply = async () => note;
  const sends = [];
  rv.client.send = async (ids, mode, target) => { sends.push({ ids, mode, target }); return { text: 'File: a.go', ids }; };
  rv.client.notes = async () => [note];
  rv.renderComments = () => {};
  await rv.submit({ text: '还有这里', thread });
  const pick = posts.find((m) => m.type === 'pickAgent');
  assert.equal(pick.purpose, 'followup');
  assert.deepEqual(pick.target, { run: 'run-7', terminal: 't7', name: 'Claude' });
  await rv.onPicked({ requestId: pick.requestId, target: { run: 'run-7', name: 'Claude' } });
  await sleep(10);
  assert.deepEqual(sends, [{ ids: ['k-1'], mode: 'ask', target: { target: 'terminal', requestId: pick.requestId, to: { run: 'run-7', name: 'Claude' } } }]);
  assert.equal(posts.at(-1).type, 'agentText');
  assert.match(vscode.window.infos.at(-1)[0], /已追问 Claude/);
  // A thread that never went anywhere stays a local discussion.
  posts.length = 0;
  rv.client.reply = async () => ({ ...note, sentTo: undefined });
  await rv.submit({ text: '自言自语', thread });
  assert.equal(posts.filter((m) => m.type === 'pickAgent').length, 0);
});

test('问 Agent preselects the previous target; the page\'s 新开只读解答 starts a read-only task', async () => {
  const { rv } = view();
  const posts = [];
  rv.deps.post = (m) => { posts.push(m); return true; };
  const note = { id: 'k-2', repo: '/w/r', path: 'a.go', status: 'answered', messages: [], startLine: 1, endLine: 1, side: 'new', sentTo: { cli: 'codex', name: '只读解答（Codex）' } };
  rv.notes = [note];
  const sends = [];
  rv.client.send = async (ids, mode, target) => { sends.push(target); return { text: 'x', ids, task: { name: 't' } }; };
  rv.client.notes = async () => [note];
  rv.renderComments = () => {};
  const asking = rv.ask('k-2');
  const pick = posts.find((m) => m.type === 'pickAgent');
  assert.deepEqual(pick.target, { cli: 'codex', name: '只读解答（Codex）' });
  await rv.onPicked({ requestId: pick.requestId, target: { newTask: { cli: 'codex' }, name: '只读解答（Codex）' } });
  await asking;
  assert.deepEqual(sends, [{ target: 'new', cli: 'codex' }], 'the page answer {newTask} is a read-only task, not a terminal write');
  assert.equal(posts.filter((m) => m.type === 'agentText').length, 0);
});

test('an outdated thread moves to the top of the file and shows the code it was written on (RV-08)', () => {
  const { vscode, rv } = view();
  const created = [];
  rv.controller = { createCommentThread: (uri, range, comments) => { const t = { uri, range, comments }; created.push(t); return t; } };
  const doc = { uri: { toString: () => 'file:///w/r/a.go' }, lineCount: 40, lineAt: (i) => ({ text: `line ${i}` }) };
  vscode.workspace.textDocuments = [doc];
  rv.docInfo = () => ({ abs: '/w/r/a.go', repo: '/w/r', rel: 'a.go', ref: '', side: 'new' });
  const base = { repo: '/w/r', path: 'a.go', side: 'new', ref: '', status: 'pending', messages: [{ author: 'user', body: '这里？' }], anchor: { selected: 'func A() {}' } };
  rv.notes = [{ ...base, id: 'k-old', startLine: 20, endLine: 20, outdated: true }, { ...base, id: 'k-ok', startLine: 12, endLine: 12 }];
  rv.renderComments();
  const old = created.find((t) => t.contextValue && /outdated/.test(t.contextValue));
  const ok = created.find((t) => t !== old);
  assert.equal(old.range.start.line, 0, 'outdated thread is not left on line 20');
  assert.equal(old.comments[0].author.name, '原代码');
  assert.match(old.comments[0].body.value, /func A\(\) \{\}/);
  assert.equal(old.comments[1].body.value, '这里？');
  assert.match(old.label, /已过时（原在第 20 行）/);
  assert.equal(ok.range.start.line, 11);
  assert.equal(ok.comments.length, 1);
});

test('FT71-01: the base picker names the default it will use', async () => {
  const { vscode, rv } = view();
  rv.client.defaultBase = async (repo) => ({ ref: 'integrate/argo-next', source: 'task', label: `integrate/argo-next（任务创建时的基准）@${repo}` });
  rv.refNames = async () => [];
  vscode.window.pickResult = { kind: 'branch' };
  await rv.pickTarget();
  assert.equal(vscode.window.picks[1][0].description, 'integrate/argo-next（任务创建时的基准）@/w/r');
  rv.client.defaultBase = async () => { throw new Error('offline'); };
  vscode.window.picks.length = 0;
  await rv.pickTarget();
  assert.match(vscode.window.picks[1][0].description, /origin\/HEAD/, 'unknown default: the old description');
});

test('FT71-03 the page opens the review on the comments the Agent left alone', async () => {
  const { rv } = navView();
  const notes = [
    { id: 'n1', repo: '/w/a', path: 'src/a.go', startLine: 1, endLine: 1, status: 'pending', sentToAgent: true, touched: 'changed', messages: [{ body: 'a' }] },
    { id: 'n2', repo: '/w/a', path: 'z.go', startLine: 4, endLine: 4, status: 'pending', sentToAgent: true, touched: 'unchanged', messages: [{ body: 'b' }] },
  ];
  const groups = rv.groups;
  rv.refresh = async () => { rv.groups = groups; rv.notes = notes; };
  const shown = [];
  rv.revealNote = async (id) => { shown.push(id); };
  await rv.openFromPage({ type: 'review', context: 'root:/w/a', mode: 'agent', run: 'run-a', repo: '/w/a', filter: 'is:untouched', note: 'n2' });
  await new Promise((r) => setImmediate(r));
  assert.equal(rv.filter, 'is:untouched');
  assert.deepEqual(shown, ['n2'], 'the one untouched comment is revealed once the view loaded');
  const c = rv.rootItems().find((n) => n.item.id === 'loom.review.comments');
  const items = c.children().flatMap((f) => f.children()).map((x) => x.item);
  assert.deepEqual(items.map((i) => i.id), ['note:n2']);
  assert.match(items[0].description, /发出后未改动/);
  assert.deepEqual(require('../review-nav').fileOrder(rv.groups, { filter: rv.filter, notes: rv.notes }).map((e) => e.path), ['z.go'], 'next file follows the filter');
});

test('FT174-01 a repository below the folders is opened in VS Code git before its diff', async () => {
  const { rv } = view();
  const opened = [];
  rv.git = { repositories: [{ rootUri: { fsPath: '/w/r' } }], openRepository: async (u) => { opened.push(u.fsPath); }, toGitUri: (u, ref) => ({ toString: () => `git:${u}@${ref}` }) };
  const group = (repo) => ({ repo, compare: { kind: 'agent', repo, base: 'b'.repeat(40), head: '' } });
  await rv.resources(group('/w/r'), { path: 'a.go', status: 'M' });
  await rv.resources(group('/w/root/repos/pack/main'), { path: 'a.go', status: 'M' });
  assert.deepEqual(opened, ['/w/root/repos/pack/main']);
});

test('FT71-02 generated files sit folded at the end of the list, the totals line names them', () => {
  const { rv } = navView();
  const files = [{ path: 'go.sum', status: 'M', added: 40, removed: 2, generated: true }, { path: 'src/a.go', status: 'M', added: 1, removed: 0 }];
  rv.groups = [{ repo: '/w/a', name: 'a', compare: { kind: 'worktree', repo: '/w/a', base: 'b'.repeat(40), head: '' }, files, unchanged: [], viewed: new Set(),
    totals: { files: 2, added: 41, removed: 2, prod: { files: 1, added: 1, removed: 0 }, test: { files: 0, added: 0, removed: 0 }, generated: { files: 1, added: 40, removed: 2 } } }];
  const items = rv.fileItems(rv.groups[0]);
  assert.equal(items.at(-1).item.label, '生成的文件');
  assert.equal(items.at(-1).item.collapsibleState, 1, 'folded by default');
  assert.equal(items.at(-1).item.description, '1 个 · +40 −2');
  assert.deepEqual(items.at(-1).children().map((n) => n.item.label), ['go.sum']);
  assert.ok(!items.slice(0, -1).some((n) => n.item.label === 'go.sum'));
  const total = rv.rootItems().map((n) => n.item).find((i) => i.id === 'loom.review.totals');
  assert.match(total.description, /正式 \+1 −0 · 测试 \+0 −0 · 生成 \+40 −2 · 已看 0\/1/);
  rv.filter = 'is:generated';
  const only = rv.fileItems(rv.groups[0]);
  assert.equal(only.length, 1);
  assert.equal(only[0].item.collapsibleState, 2, 'expanded when the filter asks for them');
});

test('FT126-03 a page review with a note reveals it once the comparison has loaded', async () => {
  const { rv } = view();
  let loaded;
  rv.refresh = () => new Promise((r) => { loaded = r; });
  const shown = [];
  rv.revealNote = async (id) => { shown.push(id); };
  await rv.openFromPage({ type: 'review', mode: 'agent', run: 'r1', repo: '/w/r', note: 'abc-1' });
  assert.deepEqual(shown, [], 'notes are not read yet');
  loaded();
  await new Promise((r) => setImmediate(r));
  assert.deepEqual(shown, ['abc-1']);
});

test('loadNotes fetches concurrently in repo order, skips quiet unchanged repaints, and preserves forced render across races', async () => {
  const { rv } = navView();
  let navCalls = 0, fireCalls = 0, renderCalls = 0;
  rv.setNavContext = () => { navCalls++; };
  rv.changed.fire = () => { fireCalls++; };
  rv.renderComments = () => { renderCalls++; };

  const noteA = { id: 'a1', repo: '/w/a', path: 'src/a.go', startLine: 1, endLine: 1, status: 'pending', messages: [{ body: 'A' }] };
  const noteB = { id: 'b1', repo: '/w/b', path: 'x.go', startLine: 2, endLine: 2, status: 'pending', messages: [{ body: 'B' }] };
  let resolveA, resolveB;
  rv.client.notes = (repo) => new Promise((r) => {
    if (repo === '/w/a') resolveA = r;
    else resolveB = r;
  });
  const first = rv.loadNotes(false);
  // Resolve repo B before repo A; output must still be in deterministic repo order [A, B].
  resolveB([noteB]);
  resolveA([noteA]);
  await first;
  assert.deepEqual(rv.notes.map((n) => n.id), ['a1', 'b1']);
  assert.deepEqual([navCalls, fireCalls, renderCalls], [1, 1, 1]);

  // Quiet reload with identical notes skips setNavContext, changed.fire, and renderComments.
  rv.client.notes = async (repo) => (repo === '/w/a' ? [noteA] : [noteB]);
  await rv.loadNotes(true);
  assert.deepEqual([navCalls, fireCalls, renderCalls], [1, 1, 1]);

  // Explicit loadNotes(false) raced by a quiet loadNotes(true) with unchanged notes still repaints.
  let resSlowA, resSlowB;
  let round = 0;
  rv.client.notes = (repo) => {
    round++;
    if (round <= 2) return new Promise((r) => { if (repo === '/w/a') resSlowA = r; else resSlowB = r; });
    return Promise.resolve(repo === '/w/a' ? [noteA] : [noteB]);
  };
  const explicit = rv.loadNotes(false);
  const racingQuiet = rv.loadNotes(true);
  await racingQuiet;
  assert.deepEqual([navCalls, fireCalls, renderCalls], [2, 2, 2], 'forced repaint was not lost to racing quiet reload');
  // Late stale response from explicit must be ignored.
  resSlowA([{ ...noteA, id: 'stale' }]);
  resSlowB([]);
  await explicit;
  assert.deepEqual(rv.notes.map((n) => n.id), ['a1', 'b1'], 'stale response aborted');
});

test('fileItems computes commentCounts once per group and treeNode falls back when counts omitted', () => {
  const { rv } = navView();
  rv.groups[0].files.push({ path: 'gen/a.pb.go', status: 'M', added: 1, removed: 0, generated: true });
  rv.notes = [
    { id: 'n1', repo: '/w/a', path: 'src/a.go', startLine: 1, endLine: 1, status: 'pending', messages: [] },
    { id: 'n2', repo: '/w/a', path: 'gen/a.pb.go', startLine: 1, endLine: 1, status: 'pending', messages: [] },
  ];
  let countCalls = 0;
  const orig = rv.commentCounts.bind(rv);
  rv.commentCounts = (repo) => { countCalls++; return orig(repo); };
  const top = rv.fileItems(rv.groups[0]);
  // Expand dir and generated children lazily: commentCounts must still have been called only once.
  const all = [];
  const walk = (nodes) => { for (const n of nodes) { all.push(n); if (n.children) walk(n.children()); } };
  walk(top);
  assert.equal(countCalls, 1, 'commentCounts computed once for whole tree');
  const srcFile = all.find((n) => n.file && n.file.path === 'src/a.go');
  const genFile = all.find((n) => n.file && n.file.path === 'gen/a.pb.go');
  assert.match(srcFile.item.description, /1 条评论$/);
  assert.match(genFile.item.description, /1 条评论$/);
  // Direct treeNode call without counts falls back cleanly.
  const direct = rv.treeNode(rv.groups[0], { kind: 'file', name: 'a.go', path: 'src/a.go', file: rv.groups[0].files[0] });
  assert.equal(countCalls, 2);
  assert.match(direct.item.description, /1 条评论$/);
});

test('renderComments signature-diffs threads, fast-clears when empty, and scopes open/close to one document', () => {
  const { vscode, rv } = view();
  let writes = 0;
  let disposed = [];
  let mdCount = 0;
  const OrigMD = vscode.MarkdownString;
  vscode.MarkdownString = class extends OrigMD { constructor(s) { super(s); mdCount++; } };
  const makeThread = (uri, range, comments) => {
    const state = { uri, range, comments, label: undefined, contextValue: undefined, state: undefined, canReply: undefined, collapsibleState: undefined };
    const t = {
      uri,
      dispose() { disposed.push(t); },
    };
    for (const k of ['range', 'comments', 'label', 'contextValue', 'state', 'canReply', 'collapsibleState']) {
      Object.defineProperty(t, k, {
        get() { return state[k]; },
        set(v) { writes++; state[k] = v; },
        enumerable: true,
      });
    }
    return t;
  };
  rv.controller = { createCommentThread: makeThread };
  const docA = { uri: { scheme: 'file', fsPath: '/w/r/a.go', toString: () => 'file:///w/r/a.go' }, lineCount: 20, lineAt: () => ({ text: 'line text' }) };
  const docB = { uri: { scheme: 'file', fsPath: '/w/r/b.go', toString: () => 'file:///w/r/b.go' }, lineCount: 20, lineAt: () => ({ text: 'line text' }) };
  rv.groups = [{ repo: '/w/r', compare: { kind: 'worktree', repo: '/w/r', base: 'b'.repeat(40), head: '' }, files: [], unchanged: [], viewed: new Set() }];
  rv.notes = [
    { id: 'n1', repo: '/w/r', path: 'a.go', ref: '', side: 'new', startLine: 2, endLine: 2, status: 'pending', messages: [{ author: 'user', body: 'hi', at: '2026-11-01T00:00:00Z' }] },
    { id: 'n2', repo: '/w/r', path: 'b.go', ref: '', side: 'new', startLine: 3, endLine: 3, status: 'pending', messages: [{ author: 'user', body: 'b' }] },
  ];
  vscode.workspace.textDocuments = [docA, docB];
  rv.renderComments();
  assert.equal(rv.ui.size, 2);
  const writesAfterFirst = writes;
  const mdAfterFirst = mdCount;

  // Second render with identical state: zero writes and zero MarkdownString allocations.
  rv.renderComments();
  assert.equal(writes, writesAfterFirst, 'matching sig skips all ui.* writes');
  assert.equal(mdCount, mdAfterFirst, 'matching sig skips MarkdownString allocations');

  // Updating message cliName/body triggers a rewrite only for n1.
  rv.notes[0] = { ...rv.notes[0], messages: [{ author: 'agent:1', cliName: 'codex', body: 'hi', at: '2026-11-01T00:00:00Z' }] };
  rv.renderComments();
  assert.ok(writes > writesAfterFirst, 'changed message updates thread');
  assert.equal(mdCount, mdAfterFirst + 1, 'only changed thread allocates MarkdownString');

  // disposeDocumentComments only removes docA's thread, leaving docB intact.
  rv.disposeDocumentComments(docA);
  assert.equal(rv.ui.size, 1);
  assert.ok(rv.ui.has('file:///w/r/b.go#note:n2'));
  assert.equal(disposed.length, 1);

  // renderDocumentComments restores only docA without touching docB.
  const writesBeforeOpen = writes;
  rv.renderDocumentComments(docA);
  assert.equal(rv.ui.size, 2);
  assert.ok(writes > writesBeforeOpen);
  const writesAfterOpen = writes;
  rv.renderDocumentComments(docB);
  assert.equal(writes, writesAfterOpen, 'unchanged docB skipped on renderDocumentComments');

  // Fast-clear when both notes and MR inline are empty.
  rv.notes = [];
  rv.renderComments();
  assert.equal(rv.ui.size, 0);
  assert.equal(disposed.length, 3);
});

test('BUG-07: publishNow and submitReviewNow abort cleanly if MR scope/head/target changes during dialogs', async () => {
  for (const mutation of ['scopeLost', 'updated', 'clearMR', 'switchMR']) {
    // 1) publishNow: state changes while warning modal is awaiting user click.
    const { vscode, rv } = view();
    openedMR(rv);
    rv.notes = [mrNote('n1')];
    let submits = 0;
    rv.client.mrSubmit = async () => { submits++; return { published: ['n1'], already: [] }; };
    rv.loadMR = async () => {};
    rv.loadNotes = async () => {};
    vscode.window.showWarningMessage = async (msg, opts) => {
      if (opts && opts.modal) {
        if (mutation === 'scopeLost') rv.mrScopeLost = true;
        else if (mutation === 'updated') rv.mrUpdated = true;
        else if (mutation === 'clearMR') { rv.mr = null; rv.mrSeq++; }
        else if (mutation === 'switchMR') { rv.mr = { url: 'https://code.example.com/ad/x/merge_requests/99', repo: '/w/r', head: '9'.repeat(40) }; rv.mrSeq++; }
        return '发布';
      }
      vscode.window.warnings.push({ msg, opts });
      return undefined;
    };
    await rv.publish('n1');
    assert.equal(submits, 0, `publishNow must abort on ${mutation}`);
  }

  // 2) submitReviewNow: state changes during QuickPick OR during modal confirmation.
  for (const stage of ['quickpick', 'modal']) {
    for (const mutation of ['scopeLost', 'updated', 'clearMR', 'switchMR']) {
      const { vscode, rv } = view();
      openedMR(rv);
      rv.notes = [mrNote('n1')];
      let submits = 0;
      let modals = 0;
      rv.client.mrSubmit = async () => { submits++; return { published: ['n1'], already: [] }; };
      rv.loadMR = async () => {};
      rv.loadNotes = async () => {};
      const mutate = () => {
        if (mutation === 'scopeLost') rv.mrScopeLost = true;
        else if (mutation === 'updated') rv.mrUpdated = true;
        else if (mutation === 'clearMR') { rv.mr = null; rv.mrSeq++; }
        else if (mutation === 'switchMR') { rv.mr = { url: 'https://code.example.com/ad/x/merge_requests/99', repo: '/w/r', head: '9'.repeat(40) }; rv.mrSeq++; }
      };
      vscode.window.showQuickPick = async (items) => { if (stage === 'quickpick') mutate(); return items; };
      vscode.window.showWarningMessage = async (msg, opts) => {
        if (opts && opts.modal) {
          modals++;
          if (stage === 'modal') mutate();
          return '提交评审';
        }
        vscode.window.warnings.push({ msg, opts });
        return undefined;
      };
      await rv.submitReview();
      assert.equal(submits, 0, `submitReviewNow (${stage}) must abort on ${mutation}`);
      if (stage === 'quickpick') assert.equal(modals, 0, `submitReviewNow skips modal when ${mutation} happens during QuickPick`);
    }
  }

  // 3) mrReplyGeneral and handUnresolved abort cleanly on MR clear/switch during prompts.
  const { vscode, rv } = view();
  openedMR(rv);
  rv.mrData = { inline: [{ id: 't1', path: 'a.go', startLine: 1, endLine: 1, status: 'open', comments: [{ author: 'u', body: 'fix' }] }], general: [{ id: 'g1', comments: [] }], reviews: [] };
  let replies = 0, posts = 0;
  rv.client.mrReply = async () => { replies++; };
  rv.deps.post = () => { posts++; return true; };
  vscode.window.showInputBox = async () => { rv.mr = null; rv.mrSeq++; return 'reply text'; };
  await rv.mrReplyGeneral({ mrThread: { id: 'g1' } });
  assert.equal(replies, 0, 'mrReplyGeneral aborts when MR cleared during InputBox');

  openedMR(rv);
  rv.mrData = { inline: [{ id: 't1', path: 'a.go', startLine: 1, endLine: 1, status: 'open', comments: [{ author: 'u', body: 'fix' }] }], general: [], reviews: [] };
  vscode.window.showQuickPick = async (items) => items.filter((i) => i.mrThread);
  vscode.window.showInputBox = async () => 'fix it';
  rv.pickAgent = async () => { rv.mr = null; rv.mrSeq++; return { requestId: 'r1', run: 'run-1' }; };
  await rv.handUnresolved();
  assert.equal(posts, 0, 'handUnresolved aborts without TypeError when MR cleared during pickAgent');
});

test('WPBV-08: loadMR runs mrComments and mrFileReview concurrently while preserving identity coherence', async () => {
  const { rv } = view();
  rv.mr = { url: 'https://code.example.com/ad/x/merge_requests/11', repo: '/w/r', head: 'h'.repeat(40) };
  rv.groups = [{ repo: '/w/r', viewed: new Set() }];
  let commentsStarted = false, reviewStarted = false, overlapped = false;
  let resolveComments, resolveReview;
  rv.client.mrComments = () => {
    commentsStarted = true;
    return new Promise((r) => { resolveComments = r; });
  };
  rv.client.mrFileReview = () => {
    reviewStarted = true;
    if (commentsStarted) overlapped = true;
    return new Promise((r) => { resolveReview = r; });
  };
  const loading = rv.loadMR(false);
  await new Promise((r) => setImmediate(r));
  assert.equal(commentsStarted && reviewStarted && overlapped, true, 'mrComments and mrFileReview run concurrently');
  resolveComments({ identity: 'acct-1', data: { threads: [], review_notes: [] } });
  resolveReview({ identity: 'acct-2', files: [{ path: 'a.go', viewed: true }] });
  await loading;
  assert.equal(rv.mrScopeLost, true, 'mismatched identities trigger clearMRLive');
  assert.equal(rv.mrIdentity, '');
  assert.deepEqual([...rv.groups[0].viewed], []);
});

test('WPBV-08: renderDocumentComments exits before docNotes() on non-repo documents and setFilter debounces tree rebuilds', async () => {
  const { vscode, rv } = view();
  let docNotesCalls = 0;
  const origDocNotes = rv.docNotes.bind(rv);
  rv.docNotes = () => { docNotesCalls++; return origDocNotes(); };
  rv.controller = { createCommentThread: () => ({ dispose() {} }) };
  rv.notes = [{ id: 'n1', repo: '/w/r', path: 'a.go', ref: '', startLine: 1, endLine: 1, status: 'pending', messages: [] }];
  rv.groups = [{ repo: '/w/r', compare: { kind: 'worktree', repo: '/w/r', base: 'b'.repeat(40), head: '' }, files: [], unchanged: [], viewed: new Set() }];
  rv.renderDocumentComments({ uri: { scheme: 'output', fsPath: '', toString: () => 'output:log' } });
  assert.equal(docNotesCalls, 0, 'non-repo/output document skips docNotes() completely');

  // setFilter updates filter synchronously while coalescing changed.fire() across keystrokes.
  let fires = 0;
  rv.changed.fire = () => { fires++; };
  const handlers = {};
  vscode.window.createInputBox = () => ({
    show() {}, hide() { handlers.hide(); }, dispose() {},
    onDidChangeValue: (fn) => { handlers.change = fn; },
    onDidAccept: (fn) => { handlers.accept = fn; },
    onDidHide: (fn) => { handlers.hide = fn; },
  });
  rv.setFilter();
  handlers.change('a');
  handlers.change('ab');
  handlers.change('abc');
  assert.equal(rv.filter, 'abc', 'filter text updates synchronously on every keystroke');
  assert.equal(fires, 0, 'rapid keystrokes coalesce changed.fire()');
  handlers.accept();
  assert.equal(fires, 1, 'accept flushes pending filter rebuild once');
});

test('setViewed fires changed immediately on checkbox toggle, rolls back on error, and markViewedAndNext avoids duplicate fire', async () => {
  const { vscode, rv } = navView();
  let fires = 0;
  rv.changed.fire = () => { fires++; };
  const marks = [];
  rv.client.setViewed = async (repo, head, p, on) => { marks.push([repo, p, on]); };

  const el = { group: rv.groups[0], file: rv.groups[0].files[0] };
  assert.equal(rv.groups[0].viewed.has(el.file.path), false);
  await rv.setViewed(el, true);
  assert.equal(rv.groups[0].viewed.has(el.file.path), true);
  assert.equal(fires, 1, 'checkbox toggle fires changed once');
  assert.deepEqual(marks, [['/w/a', 'src/a.go', true]]);

  // Error rolls back viewed state and fires changed again so the UI reverts.
  rv.client.setViewed = async () => { throw new Error('保存失败'); };
  await rv.setViewed(el, false);
  assert.equal(rv.groups[0].viewed.has(el.file.path), true, 'rolled back to viewed');
  assert.equal(fires, 3, 'optimistic update + rollback fire');
  assert.match(String(vscode.window.errors.at(-1)[0]), /标记已看/);

  // markViewedAndNext delegates changed.fire() to setViewed without double-firing.
  fires = 0;
  rv.client.setViewed = async () => {};
  rv.current = { repo: '/w/a', path: 'z.go' };
  await rv.markViewedAndNext();
  assert.equal(rv.groups[0].viewed.has('z.go'), true);
  assert.equal(fires, 1, 'markViewedAndNext fires changed once');
});

test('VSC-01: canonicalizes symlinked workspaces across ReviewView, deleted git: URIs, file symlinks, gitRepoFor, and openChanges/diffFile', async (t) => {
  const dir = await fsp.realpath(await fsp.mkdtemp(path.join(os.tmpdir(), 'loom-vsc01-')));
  t.after(() => fsp.rm(dir, { recursive: true, force: true }));

  const realRepo = path.join(dir, 'real', 'repo');
  const linkRepo = path.join(dir, 'link', 'repo');
  await fsp.mkdir(path.join(realRepo, 'src'), { recursive: true });
  await fsp.mkdir(path.dirname(linkRepo), { recursive: true });
  await fsp.symlink(realRepo, linkRepo);
  await fsp.writeFile(path.join(realRepo, 'src', 'a.go'), 'package src\nfunc A() {}\n');
  await fsp.writeFile(path.join(realRepo, 'src', 'target.go'), 'package src\n');
  // Tracked intra-repo file symlink: must keep its repo-relative path 'src/alias.go'.
  await fsp.symlink('target.go', path.join(realRepo, 'src', 'alias.go'));

  const vscode = fakeVscode();
  let wsFoldersChanged;
  vscode.workspace.onDidChangeWorkspaceFolders = (fn) => { wsFoldersChanged = fn; return { dispose() {} }; };
  vscode.TabInputText = class { constructor(uri) { this.uri = uri; } };
  vscode.TabInputTextDiff = class { constructor(original, modified) { this.original = original; this.modified = modified; } };
  const reviewMod = loadReview(vscode);
  const { resolveCanonicalDir, canonicalFile } = reviewMod;

  // 1) resolveCanonicalDir bounded cache (512 cap), ENOENT/ENOTDIR walk-up without negative-caching, synthetic fallback.
  const cache = new Map();
  assert.equal(resolveCanonicalDir(linkRepo, cache), realRepo);
  assert.equal(resolveCanonicalDir(path.join(linkRepo, 'deleted', 'nested'), cache), path.join(realRepo, 'deleted', 'nested'));
  assert.equal(cache.has(path.join(linkRepo, 'deleted')), false, 'missing ENOENT segments are never negative-cached');
  // ENOTDIR: path through an existing regular file walks up cleanly.
  assert.equal(resolveCanonicalDir(path.join(linkRepo, 'src', 'a.go', 'child'), cache), path.join(realRepo, 'src', 'a.go', 'child'));
  assert.equal(resolveCanonicalDir('relative/path', cache), 'relative/path');
  assert.equal(resolveCanonicalDir('/synthetic/does/not/exist', cache), '/synthetic/does/not/exist');
  assert.equal(resolveCanonicalDir('///', cache), '/', 'multi-slash root normalizes to / instead of cwd');
  assert.equal(canonicalFile('///', cache), '/', 'canonicalFile multi-slash root normalizes to /');
  // Cap at 512 entries.
  const bigCache = new Map();
  for (let i = 0; i < 600; i++) bigCache.set(`/k/${i}`, `/v/${i}`);
  resolveCanonicalDir(linkRepo, bigCache);
  assert.equal(bigCache.size, 512, 'canon cache is capped at 512 entries');

  // 2) knownRepos collapsing + loadNotes single fetch + dedup by n.id.
  const d = deps();
  const openedRepos = [];
  const toGitCalls = [];
  const gitMock = {
    repositories: [{
      rootUri: { fsPath: linkRepo },
      getRefs: async () => [{ name: 'main', type: 0 }],
    }],
    openRepository: async (u) => { openedRepos.push(u.fsPath); return null; },
    toGitUri: (u, ref) => {
      toGitCalls.push({ fsPath: u.fsPath, ref });
      return { scheme: 'git', fsPath: u.fsPath, query: JSON.stringify({ path: u.fsPath, ref }), toString: () => `git:${u.fsPath}?${ref}` };
    },
    onDidOpenRepository: () => ({ dispose() {} }),
  };
  d.gitAPI = async () => gitMock;
  const rvSubs = [];
  const rv = reviewMod.activate({ subscriptions: rvSubs }, d);
  t.after(() => { for (const s of rvSubs) s?.dispose?.(); rv.dispose(); });
  rv.git = gitMock;
  const BASE = 'b'.repeat(40), HEAD = 'h'.repeat(40);
  rv.groups = [{
    repo: realRepo,
    name: 'repo',
    compare: { kind: 'branch', repo: realRepo, base: BASE, head: HEAD },
    files: [{ path: 'src/a.go', status: 'M' }, { path: 'src/alias.go', status: 'M' }, { path: 'deleted/old.go', status: 'D' }],
    unchanged: [],
    viewed: new Set(),
  }];
  assert.deepEqual(rv.knownRepos(), [realRepo], 'symlinked git repo and canonical group repo collapse into one');

  const noteCalls = [];
  const n1 = { id: 'n1', repo: realRepo, path: 'src/a.go', ref: '', side: 'new', startLine: 2, endLine: 2, status: 'pending', messages: [{ author: 'user', body: 'hi' }] };
  const nAlias = { id: 'n-alias', repo: realRepo, path: 'src/alias.go', ref: '', side: 'new', startLine: 1, endLine: 1, status: 'pending', messages: [{ author: 'user', body: 'symlink file' }] };
  const nDel = { id: 'n-del', repo: realRepo, path: 'deleted/old.go', ref: BASE, side: 'old', startLine: 1, endLine: 1, status: 'pending', messages: [{ author: 'user', body: 'deleted' }] };
  rv.client.notes = async (repo) => {
    noteCalls.push(repo);
    // Intentionally return a duplicate id to verify dedup.
    return [n1, { ...n1 }, nAlias, nDel];
  };
  await rv.loadNotes();
  assert.deepEqual(noteCalls, [realRepo], 'loadNotes fetches once for collapsed repo');
  assert.deepEqual(rv.notes.map((n) => n.id), ['n1', 'n-alias', 'n-del'], 'loadNotes deduplicates by n.id');

  // 3) docInfo, provideCommentingRanges, renderComments (anchored to original doc.uri), createFrom (MR draft!), reanchor, currentFile, onNotesChanged.
  const linkDoc = { uri: { scheme: 'file', fsPath: path.join(linkRepo, 'src', 'a.go'), toString: () => 'file://' + path.join(linkRepo, 'src', 'a.go') }, lineCount: 10, lineAt: () => ({ text: 'line' }) };
  const aliasDoc = { uri: { scheme: 'file', fsPath: path.join(linkRepo, 'src', 'alias.go'), toString: () => 'file://' + path.join(linkRepo, 'src', 'alias.go') }, lineCount: 10, lineAt: () => ({ text: 'line' }) };
  const deletedGitDoc = {
    uri: {
      scheme: 'git',
      fsPath: path.join(linkRepo, 'deleted', 'old.go'),
      query: JSON.stringify({ path: path.join(linkRepo, 'deleted', 'old.go'), ref: BASE }),
      toString: () => `git:${path.join(linkRepo, 'deleted', 'old.go')}?${BASE}`,
    },
    lineCount: 10,
    lineAt: () => ({ text: 'line' }),
  };

  assert.deepEqual(rv.docInfo(linkDoc), { abs: path.join(realRepo, 'src', 'a.go'), repo: realRepo, rel: 'src/a.go', ref: '', side: 'new' });
  assert.deepEqual(rv.docInfo(aliasDoc), { abs: path.join(realRepo, 'src', 'alias.go'), repo: realRepo, rel: 'src/alias.go', ref: '', side: 'new' }, 'intra-repo tracked file symlink preserved');
  assert.deepEqual(rv.docInfo(deletedGitDoc), { abs: path.join(realRepo, 'deleted', 'old.go'), repo: realRepo, rel: 'deleted/old.go', ref: BASE, side: 'old' }, 'deleted git: path resolves symlinked workspace root');
  assert.equal(rv.provideCommentingRanges(linkDoc).length, 1);
  assert.equal(rv.provideCommentingRanges(deletedGitDoc).length, 1);

  const createdThreads = [];
  rv.controller = { createCommentThread: (uri, range, comments) => { const th = { uri, range, comments, dispose() {} }; createdThreads.push(th); return th; } };
  vscode.workspace.textDocuments = [linkDoc, aliasDoc, deletedGitDoc];
  rv.renderComments();
  assert.equal(createdThreads.length, 3);
  assert.equal(createdThreads[0].uri, linkDoc.uri, 'CommentThread stays anchored to original symlinked doc.uri');
  assert.equal(createdThreads[1].uri, aliasDoc.uri, 'file symlink CommentThread anchored to original doc.uri');
  assert.equal(createdThreads[2].uri, deletedGitDoc.uri, 'deleted git: CommentThread anchored to original doc.uri');

  // createFrom on symlinked doc matches canonical MR repo.
  rv.mr = { url: 'https://code.example.com/g/r/merge_requests/9', repo: realRepo, head: HEAD };
  let createdBody = null;
  rv.client.createNote = async (body) => { createdBody = body; return { id: 'created-1' }; };
  await rv.createFrom({ uri: linkDoc.uri, range: new vscode.Range(1, 0, 1, 0), dispose() {} }, 'draft');
  assert.equal(createdBody.repo, realRepo);
  assert.equal(createdBody.path, 'src/a.go');
  assert.equal(createdBody.mr, rv.mr.url, 'MR draft recognized across symlinked workspace');

  // reanchor works when active editor is opened through symlinked workspace.
  vscode.window.activeTextEditor = { document: linkDoc, selection: new vscode.Range(4, 0, 5, 3) };
  let reanchored = null;
  rv.client.updateNote = async (id, patch) => { reanchored = { id, patch }; };
  await rv.reanchor('n1');
  assert.deepEqual(reanchored, { id: 'n1', patch: { reanchor: { startLine: 5, endLine: 6 } } });

  // currentFile matches symlinked active tab back to canonical group.
  vscode.window.tabGroups = { activeTabGroup: { activeTab: { input: new vscode.TabInputText(linkDoc.uri) } } };
  assert.deepEqual(rv.currentFile(), { repo: realRepo, path: 'src/a.go' });

  // onNotesChanged matches symlinked repo push against canonical knownRepos.
  let reloadCalls = 0;
  rv.reloadNotesSoon = () => { reloadCalls++; };
  rv.onNotesChanged(linkRepo, 'updated');
  assert.equal(reloadCalls, 1);

  // refNames matches symlinked git repo when given canonical repo path.
  assert.deepEqual(await rv.refNames(realRepo), [{ label: 'main', description: '分支' }]);

  // 4) resources() / revealNote() / search() match symlinked git.repositories without re-calling openRepository
  // and root git.toGitUri under matched r.rootUri.fsPath.
  const [, left, right] = await rv.resources(rv.groups[0], { path: 'src/a.go', status: 'M' });
  assert.equal(openedRepos.length, 0, 'resources() must not re-call openRepository for symlink-matched repo');
  assert.equal(left.fsPath, path.join(linkRepo, 'src', 'a.go'), 'left git: URI rooted under matched symlink r.rootUri.fsPath');
  assert.equal(right.fsPath, path.join(linkRepo, 'src', 'a.go'), 'right git: URI rooted under matched symlink r.rootUri.fsPath');

  let openedNoteUri = null;
  vscode.workspace.openTextDocument = async (u) => { openedNoteUri = u; return { uri: u, lineCount: 10, lineAt: () => ({ text: 'x' }) }; };
  let shownSearchUri = null;
  vscode.window.showTextDocument = async (u) => { shownSearchUri = u; };
  await rv.revealNote('n-del');
  assert.equal(openedRepos.length, 0, 'revealNote() must not re-call openRepository');
  assert.equal(openedNoteUri.fsPath, path.join(linkRepo, 'deleted', 'old.go'), 'revealNote() roots git: URI under matched symlink root');

  // search() matches symlinked git.repositories without re-calling openRepository and roots git: URI under linkRepo.
  vscode.window.inputResult = 'func A';
  rv.client.grep = async () => ({ matches: [{ path: 'src/a.go', line: 2, text: 'func A() {}' }] });
  vscode.window.showQuickPick = async (items) => items[0];
  await rv.search();
  assert.equal(openedRepos.length, 0, 'search() must not re-call openRepository');
  assert.equal(shownSearchUri.fsPath, path.join(linkRepo, 'src', 'a.go'), 'search() roots git: URI under matched symlink root');

  // Cache clears on onDidChangeWorkspaceFolders and refresh(true).
  assert.ok(rv.canonCache.size > 0);
  wsFoldersChanged();
  assert.equal(rv.canonCache.size, 0, 'onDidChangeWorkspaceFolders clears canonCache');
  rv.canonicalDir(linkRepo);
  assert.ok(rv.canonCache.size > 0);
  rv.client.files = async () => ({ compare: rv.groups[0].compare, files: [], totals: { files: 0, added: 0, removed: 0, prod: {}, test: {} } });
  rv.client.viewed = async () => ({ paths: [] });
  await rv.refresh(true);
  // refresh(true) cleared cache before running (may repopulate during loadNotes); explicitly check cache clear on dispose.
  rv.dispose();
  assert.equal(rv.canonCache.size, 0, 'dispose() clears canonCache');

  // 5) extension.js openChanges & diffFile with symlinked git.repositories + canonical loomd paths.
  const extVscode = fakeVscode();
  const extExecuted = [];
  const extOpenedRepos = [];
  const extGitUris = [];
  const changeUri = { scheme: 'file', fsPath: path.join(linkRepo, 'src', 'a.go'), toString: () => 'file://' + path.join(linkRepo, 'src', 'a.go') };
  const extGit = {
    repositories: [{
      rootUri: { fsPath: linkRepo },
      state: { indexChanges: [], workingTreeChanges: [{ uri: changeUri, status: 5 }], untrackedChanges: [] },
    }],
    openRepository: async (u) => { extOpenedRepos.push(u.fsPath); return null; },
    toGitUri: (u, ref) => { extGitUris.push({ fsPath: u.fsPath, ref }); return { scheme: 'git', fsPath: u.fsPath, toString: () => `git:${u.fsPath}?${ref}` }; },
    onDidOpenRepository: () => ({ dispose() {} }),
  };
  extVscode.extensions = { getExtension: () => ({ isActive: true, exports: { enabled: true, getAPI: () => extGit } }) };
  extVscode.commands.executeCommand = async (...args) => { extExecuted.push(args); };
  extVscode.window.createOutputChannel = () => ({ appendLine() {}, dispose() {} });
  extVscode.window.onDidChangeTextEditorSelection = () => ({ dispose() {} });
  extVscode.window.onDidChangeActiveTextEditor = () => ({ dispose() {} });
  extVscode.workspace.workspaceFolders = [{ uri: { scheme: 'file', fsPath: linkRepo } }];
  extVscode.workspace.onDidChangeWorkspaceFolders = () => ({ dispose() {} });
  extVscode.workspace.registerTextDocumentContentProvider = () => ({ dispose() {} });
  extVscode.workspace.registerFileSystemProvider = () => ({ dispose() {} });
  extVscode.TextEditorSelectionChangeKind = { Keyboard: 1, Mouse: 2 };
  extVscode.CodeActionKind = { QuickFix: 'quickfix' };
  extVscode.languages = {
    registerWorkspaceSymbolProvider: () => ({ dispose() {} }),
    registerDefinitionProvider: () => ({ dispose() {} }),
    registerDocumentSymbolProvider: () => ({ dispose() {} }),
    registerCodeActionsProvider: () => ({ dispose() {} }),
    createDiagnosticCollection: () => ({ clear() {}, set() {}, dispose() {} }),
  };
  extVscode.Uri = class Uri { static file(p) { return Object.assign(new Uri(), { scheme: 'file', fsPath: p, toString: () => 'file://' + p }); } };

  const sock = new NodeEventEmitter();
  sock.setEncoding = () => {};
  const extSent = [];
  sock.write = (line) => extSent.push(JSON.parse(line));
  sock.destroy = () => {};
  const origLoad = Module._load;
  const origSocketEnv = process.env.LOOM_BRIDGE_SOCKET;
  process.env.LOOM_BRIDGE_SOCKET = '/fake-vsc01.sock';
  Module._load = function (req, parent, isMain) {
    if (req === 'vscode') return extVscode;
    if (req === 'net') return { createConnection: () => sock };
    return origLoad.call(this, req, parent, isMain);
  };
  let extMod;
  const extSubs = [];
  try {
    for (const k of Object.keys(require.cache)) {
      if (k.includes(`${path.sep}loom-bridge${path.sep}`)) delete require.cache[k];
    }
    extMod = require('../extension');
    await extMod.activate({ subscriptions: extSubs, extensionUri: {} });
  } finally {
    Module._load = origLoad;
    if (origSocketEnv === undefined) delete process.env.LOOM_BRIDGE_SOCKET;
    else process.env.LOOM_BRIDGE_SOCKET = origSocketEnv;
  }
  t.after(() => { for (const s of extSubs) s?.dispose?.(); extMod.deactivate(); });
  sock.emit('connect');
  sock.emit('data', JSON.stringify({ id: 1, type: 'changed', path: realRepo }) + '\n');
  sock.emit('data', JSON.stringify({ id: 2, type: 'diff', path: path.join(realRepo, 'src', 'a.go') }) + '\n');
  await sleep(20);
  assert.equal(extOpenedRepos.length, 0, 'openChanges matches symlinked git repo without openRepository');
  assert.equal(extExecuted.some((c) => c[0] === 'vscode.changes'), true, 'openChanges opened vscode.changes');
  const diffCall = extExecuted.find((c) => c[0] === 'vscode.diff');
  assert.ok(diffCall, 'diffFile executed vscode.diff');
  assert.equal(diffCall[1].fsPath, path.join(linkRepo, 'src', 'a.go'), 'diffFile rebased git.toGitUri onto matched symlink root');
  assert.equal(extGitUris.at(-1).fsPath, path.join(linkRepo, 'src', 'a.go'));
});

test('VSC-06: onDidSaveDocument scopes refreshes to visible live-compared repos and note-bearing files, and hiding cancels pending refresh', async (t) => {
  const dir = await fsp.realpath(await fsp.mkdtemp(path.join(os.tmpdir(), 'loom-vsc06-')));
  t.after(() => fsp.rm(dir, { recursive: true, force: true }));
  const realRepo = path.join(dir, 'real', 'repo');
  const linkRepo = path.join(dir, 'link', 'repo');
  const siblingRepo = path.join(dir, 'real', 'repo-other');
  await fsp.mkdir(path.join(realRepo, 'src'), { recursive: true });
  await fsp.mkdir(path.dirname(linkRepo), { recursive: true });
  await fsp.mkdir(siblingRepo, { recursive: true });
  await fsp.symlink(realRepo, linkRepo);

  const { rv } = view();
  t.after(() => rv.dispose());
  rv.view = { visible: false };
  rv.groups = [{
    repo: realRepo,
    name: 'repo',
    compare: { kind: 'worktree', repo: realRepo, base: 'b'.repeat(40), head: '' },
    files: [{ path: 'src/a.go', status: 'M' }],
    unchanged: [],
    viewed: new Set(),
  }];
  rv.notes = [{ id: 'n1', repo: realRepo, path: 'src/noted.go', startLine: 1, endLine: 1, status: 'pending', messages: [] }];

  let scheduled = 0, noteReloads = 0;
  rv.scheduleRefresh = () => { scheduled++; };
  rv.reloadNotesSoon = () => { noteReloads++; };

  const doc = (fsPath, scheme = 'file') => ({ uri: { scheme, fsPath } });

  // 1) Hidden view: save inside live repo without notes -> 0 refresh, 0 note reloads.
  rv.onDidSaveDocument(doc(path.join(realRepo, 'src', 'a.go')));
  assert.deepEqual([scheduled, noteReloads], [0, 0]);

  // Hidden view: save on a file carrying a note (via canonical OR symlinked path) -> reloadNotesSoon only.
  rv.onDidSaveDocument(doc(path.join(linkRepo, 'src', 'noted.go')));
  assert.deepEqual([scheduled, noteReloads], [0, 1]);

  // 2) Visible view: non-file URIs are ignored completely.
  rv.view.visible = true;
  rv.onDidSaveDocument(doc(path.join(realRepo, 'src', 'a.go'), 'untitled'));
  rv.onDidSaveDocument(doc(path.join(realRepo, 'src', 'a.go'), 'git'));
  assert.deepEqual([scheduled, noteReloads], [0, 1]);

  // Visible view: save inside live-compared repo (canonical AND symlinked) triggers scheduleRefresh.
  rv.onDidSaveDocument(doc(path.join(realRepo, 'src', 'a.go')));
  assert.deepEqual([scheduled, noteReloads], [1, 1]);
  rv.onDidSaveDocument(doc(path.join(linkRepo, 'src', 'a.go'), 'vscode-remote'));
  assert.deepEqual([scheduled, noteReloads], [2, 1]);

  // Visible view: sibling prefix (/real/repo-other/x.go) does NOT match /real/repo!
  rv.onDidSaveDocument(doc(path.join(siblingRepo, 'x.go')));
  assert.deepEqual([scheduled, noteReloads], [2, 1], 'sibling prefix must not match live repo');

  // Visible view with fixed (non-live) comparison: no scheduleRefresh, only reloadNotesSoon for note-bearing file.
  rv.groups[0].compare = { kind: 'refs', repo: realRepo, base: 'a'.repeat(40), head: 'c'.repeat(40), headRef: 'feat' };
  rv.onDidSaveDocument(doc(path.join(realRepo, 'src', 'a.go')));
  assert.deepEqual([scheduled, noteReloads], [2, 1]);
  rv.onDidSaveDocument(doc(path.join(linkRepo, 'src', 'noted.go')));
  assert.deepEqual([scheduled, noteReloads], [2, 2]);

  // 3) Real scheduleRefresh + hiding cancels pending refreshTimer and clears refreshAgain.
  const { rv: rv2 } = view();
  t.after(() => rv2.dispose());
  rv2.view = { visible: true };
  rv2.groups = [{
    repo: realRepo,
    name: 'repo',
    compare: { kind: 'worktree', repo: realRepo, base: 'b'.repeat(40), head: '' },
    files: [],
    unchanged: [],
    viewed: new Set(),
  }];
  let autoCalls = 0;
  rv2.autoRefresh = () => { autoCalls++; };
  rv2.scheduleRefresh();
  assert.ok(rv2.refreshTimer, 'visible view schedules refreshTimer');
  rv2.refreshAgain = true;
  rv2.view.visible = false;
  rv2.onVisible();
  assert.equal(rv2.refreshTimer, null, 'hiding cancels pending refreshTimer');
  assert.equal(rv2.refreshAgain, false, 'hiding clears refreshAgain');
  // Hidden view refuses to schedule new refreshes.
  rv2.scheduleRefresh();
  assert.equal(rv2.refreshTimer, null);
  assert.equal(autoCalls, 0);
});

test('VSC-08: activate() + openFromPage avoids visibility refresh race, reveals pendingNote across preemption, and reveals outdated notes at line 1', async (t) => {
  // 1) openFromPage(agent + note) when sidebar starts hidden: focus triggers onDidChangeVisibility,
  // but must NOT launch a competing refresh() or drop revealNote().
  const vscode = fakeVscode();
  let visListener;
  const fakeView = {
    visible: false,
    dispose() {},
    onDidChangeVisibility: (fn) => { visListener = fn; return { dispose() {} }; },
    onDidChangeCheckboxState: () => ({ dispose() {} }),
  };
  vscode.window.createTreeView = () => fakeView;
  vscode.commands.executeCommand = async (cmd) => {
    if (cmd === 'loom.review.focus') {
      fakeView.visible = true;
      visListener?.({ visible: true });
    }
  };
  const reviewMod = loadReview(vscode);
  const d = deps();
  d.gitAPI = async () => ({ repositories: [], onDidOpenRepository: () => ({ dispose() {} }), toGitUri: (u, r) => ({ ...u, ref: r }) });
  const rvSubs = [];
  const rv = reviewMod.activate({ subscriptions: rvSubs }, d);
  t.after(() => { for (const s of rvSubs) s?.dispose?.(); rv.dispose(); });

  let fileCalls = 0;
  let releaseFiles;
  rv.client.files = async (repo, spec) => {
    fileCalls++;
    assert.equal(spec.kind, 'agent', 'no competing worktree diff launched by visibility');
    await new Promise((r) => { releaseFiles = r; });
    return { compare: { kind: 'agent', repo, base: 'b'.repeat(40), head: '' }, files: [{ path: 'a.go', status: 'M' }], totals: { files: 1, added: 1, removed: 0, prod: {}, test: {} } };
  };
  rv.client.viewed = async () => ({ paths: [] });
  rv.client.notes = async () => [{ id: 'target-note', repo: '/w/r', path: 'a.go', ref: '', startLine: 20, endLine: 20, outdated: true, status: 'pending', messages: [{ body: 'old' }] }];

  const revealed = [];
  const shownSelections = [];
  vscode.workspace.openTextDocument = async (uri) => ({ uri, lineCount: 40, lineAt: (i) => ({ text: `line ${i}` }) });
  vscode.window.showTextDocument = async (doc, opts) => { shownSelections.push({ path: doc.uri.fsPath, line: opts.selection.start.line + 1 }); };
  const origReveal = rv.revealNote.bind(rv);
  rv.revealNote = async (id) => { revealed.push(id); return origReveal(id); };

  await rv.openFromPage({ type: 'review', mode: 'agent', run: 'r1', repo: '/w/r', note: 'target-note' });
  assert.equal(fileCalls, 1, 'visibility change did not trigger a competing refresh');
  releaseFiles();
  await sleep(20);
  assert.deepEqual(revealed, ['target-note'], 'pending note revealed once');
  assert.deepEqual(shownSelections, [{ path: '/w/r/a.go', line: 1 }], 'outdated note reveals at line 1 instead of stale startLine 20');

  // 2) openFromPage(mr) when sidebar starts hidden: launches ZERO worktree diffs during openMR.
  const vscode2 = fakeVscode();
  let visListener2;
  const fakeView2 = { visible: false, dispose() {}, onDidChangeVisibility: (fn) => { visListener2 = fn; return { dispose() {} }; }, onDidChangeCheckboxState: () => ({ dispose() {} }) };
  vscode2.window.createTreeView = () => fakeView2;
  vscode2.commands.executeCommand = async (cmd) => {
    if (cmd === 'loom.review.focus') { fakeView2.visible = true; visListener2?.({ visible: true }); }
  };
  const reviewMod2 = loadReview(vscode2);
  const rv2Subs = [];
  const rv2 = reviewMod2.activate({ subscriptions: rv2Subs }, {
    ...deps(),
    gitAPI: async () => ({ repositories: [], onDidOpenRepository: () => ({ dispose() {} }), toGitUri: (u) => u }),
  });
  t.after(() => { for (const s of rv2Subs) s?.dispose?.(); rv2.dispose(); });

  const diffKinds = [];
  let releaseOpenMR;
  rv2.client.openMR = () => new Promise((r) => { releaseOpenMR = r; });
  rv2.client.files = async (repo, spec) => {
    diffKinds.push(spec.kind);
    return { compare: { kind: spec.kind, repo, base: 'b'.repeat(40), head: 'h'.repeat(40) }, files: [], totals: { files: 0, added: 0, removed: 0, prod: {}, test: {} } };
  };
  rv2.client.mrComments = async () => ({ identity: 'u', data: { threads: [], review_notes: [] } });
  rv2.client.mrFileReview = async () => ({ identity: 'u', files: [] });
  rv2.client.notes = async () => [];

  await rv2.openFromPage({ type: 'review', kind: 'mr', mr: 'https://code.example.com/a/b/merge_requests/7' });
  assert.deepEqual(diffKinds, [], 'openMR + focus launches zero wasted worktree diffs while MR metadata loads');
  releaseOpenMR({
    ref: { url: 'https://code.example.com/a/b/merge_requests/7' },
    info: { title: 'T', headCommit: 'h'.repeat(40), sourceBranch: 's', targetBranch: 't' },
    raw: {}, repo: '/w/r', spec: { kind: 'mr', base: 'b'.repeat(40), head: 'h'.repeat(40) }, identity: 'u',
  });
  await sleep(20);
  assert.deepEqual(diffKinds, ['mr'], 'only the MR comparison ran');

  // 3) Preempting same-openSeq refresh() still reveals pendingNote at the end of the winning refresh.
  const { rv: rv3 } = view();
  t.after(() => rv3.dispose());
  let round = 0;
  let releaseFirst, releaseSecond;
  rv3.client.files = (repo) => new Promise((r) => {
    const res = { compare: { kind: 'agent', repo, base: 'b'.repeat(40), head: '' }, files: [], totals: { files: 0, added: 0, removed: 0, prod: {}, test: {} } };
    if (++round === 1) releaseFirst = () => r(res);
    else releaseSecond = () => r(res);
  });
  rv3.client.viewed = async () => ({ paths: [] });
  rv3.client.notes = async () => [{ id: 'p-note', repo: '/w/r', path: 'a.go', startLine: 3, endLine: 3, status: 'pending', messages: [] }];
  const revealed3 = [];
  rv3.revealNote = async (id) => { revealed3.push(id); };

  await rv3.openFromPage({ type: 'review', mode: 'agent', run: 'r2', repo: '/w/r', note: 'p-note' });
  const preempting = rv3.refresh(); // same openSeq, increments seq
  releaseFirst();
  await sleep(10);
  assert.deepEqual(revealed3, [], 'preempted refresh does not reveal before winning refresh finishes');
  releaseSecond();
  await preempting;
  await sleep(10);
  assert.deepEqual(revealed3, ['p-note'], 'preempting same-openSeq refresh reveals pendingNote once');

  // 4) Cancelled openMR input box does not prematurely set started = true.
  const { vscode: v4, rv: rv4 } = view();
  t.after(() => rv4.dispose());
  v4.window.inputResult = undefined;
  await rv4.openMR();
  assert.equal(rv4.started, false, 'empty/cancelled openMR leaves started false');

  // 5) openFromPage(mr) when sidebar was previously hidden with an existing live worktree comparison
  // must NOT schedule a wasted worktree refresh on visibility change while client.openMR is in flight.
  const vscode5 = fakeVscode();
  let visListener5;
  const fakeView5 = { visible: false, dispose() {}, onDidChangeVisibility: (fn) => { visListener5 = fn; return { dispose() {} }; }, onDidChangeCheckboxState: () => ({ dispose() {} }) };
  vscode5.window.createTreeView = () => fakeView5;
  vscode5.commands.executeCommand = async (cmd) => {
    if (cmd === 'loom.review.focus') { fakeView5.visible = true; visListener5?.({ visible: true }); }
  };
  const reviewMod5 = loadReview(vscode5);
  const rv5Subs = [];
  const rv5 = reviewMod5.activate({ subscriptions: rv5Subs }, {
    ...deps(),
    gitAPI: async () => ({ repositories: [], onDidOpenRepository: () => ({ dispose() {} }), toGitUri: (u) => u }),
  });
  t.after(() => { for (const s of rv5Subs) s?.dispose?.(); rv5.dispose(); });
  rv5.started = true;
  rv5.groups = [{
    repo: '/w/r',
    name: 'r',
    compare: { kind: 'worktree', repo: '/w/r', base: 'b'.repeat(40), head: '' },
    files: [],
    unchanged: [],
    viewed: new Set(),
  }];
  let releaseOpenMR5;
  rv5.client.openMR = () => new Promise((r) => { releaseOpenMR5 = r; });
  rv5.client.files = async (repo, spec) => ({ compare: { kind: spec.kind, repo, base: 'b'.repeat(40), head: 'h'.repeat(40) }, files: [], totals: { files: 0, added: 0, removed: 0, prod: {}, test: {} } });
  rv5.client.mrComments = async () => ({ identity: 'u', data: { threads: [], review_notes: [] } });
  rv5.client.mrFileReview = async () => ({ identity: 'u', files: [] });
  rv5.client.notes = async () => [];
  await rv5.openFromPage({ type: 'review', kind: 'mr', mr: 'https://code.example.com/a/b/merge_requests/8' });
  assert.equal(rv5.refreshTimer, null, 'onVisible does not schedule stale worktree refresh while openMR is in flight');
  releaseOpenMR5({
    ref: { url: 'https://code.example.com/a/b/merge_requests/8' },
    info: { title: 'T2', headCommit: 'h'.repeat(40), sourceBranch: 's', targetBranch: 't' },
    raw: {}, repo: '/w/r', spec: { kind: 'mr', base: 'b'.repeat(40), head: 'h'.repeat(40) }, identity: 'u',
  });
  await sleep(20);
  assert.equal(rv5.mrOpening, 0);
});
