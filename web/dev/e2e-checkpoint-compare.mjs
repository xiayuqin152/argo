#!/usr/bin/env node
// Real private loomd/ptyd + Chromium/WebKit. Native transcript fixtures create
// genuine automatic checkpoints with turns 2 and 7; no real CLI/model runs.
// Exercises arbitrary non-adjacent snapshots, every repo and staging area,
// refs review, bounded patches, cleanup errors and unsent composer handoff.
import fs from 'node:fs';
import path from 'node:path';
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { createRequire } from 'node:module';
import { startExtRuntime } from './ext-runtime.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { launchEngine } from './page-engine.mjs';
import { opt } from './e2e-args.mjs';

const require = createRequire(import.meta.url);
const { normalizeTarget, specParams } = require('../../vscode-ext/loom-bridge/review-model.js');
const argv = process.argv.slice(2), engineArg = opt(argv, '--engine', 'both');
const engines = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!engines.every((e) => ['chromium', 'webkit'].includes(e))) throw new Error('--engine 需要 chromium|webkit|both');
const shots = path.resolve(opt(argv, '--shots', '/tmp/argo-verify-1110/feat-checkpoint-compare'));
fs.mkdirSync(shots, { recursive: true });
const runtime = await startExtRuntime(argv);
const { api, home, env, base: BASE, info } = runtime;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function wait(fn, what, timeout = 30000) {
  let last;
  for (const started = Date.now(); Date.now() - started < timeout; await sleep(100)) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
  }
  throw new Error(`等待超时：${what}（${JSON.stringify(last)}）`);
}
const ok = (value, what) => { if (!value) throw new Error('断言失败：' + what); console.log('  ✓', what); };
const write = (file, text) => { fs.mkdirSync(path.dirname(file), { recursive: true }); fs.writeFileSync(file, text); };
const git = (repo, ...args) => execFileSync('git', args, { cwd: repo, env, encoding: 'utf8' }).trim();
const inputSize = (agent) => {
  const file = path.join(home, 'agent-input-' + agent.agent.run);
  return fs.existsSync(file) ? fs.statSync(file).size : 0;
};
async function startAgent(ws, repo, turn) {
  const agent = await api('POST', '/api/agents', { ws, cwd: repo, context: 'root:' + repo, profile: 'FakeAgent' });
  const manifest = JSON.parse(fs.readFileSync(path.join(env.XDG_STATE_HOME, 'loom/sessions', agent.agent.run, 'manifest.json'), 'utf8'));
  const sid = manifest.root_session_id;
  const transcript = path.join(home, '.claude/projects', repo.replace(/[^\p{L}\p{N}]/gu, '-'), sid + '.jsonl');
  const rows = [];
  for (let i = 1; i <= turn; i++) {
    const extra = { sessionId: sid, cwd: repo, timestamp: new Date().toISOString() };
    rows.push({ ...extra, uuid: `${sid}-u${i}`, type: 'user', message: { role: 'user', content: `第 ${i} 轮检查点任务` } });
    rows.push({ ...extra, uuid: `${sid}-a${i}`, type: 'assistant', message: { role: 'assistant', content: [{ type: 'text', text: `第 ${i} 轮完成` }], stop_reason: 'end_turn' } });
  }
  write(transcript, rows.map((r) => JSON.stringify(r)).join('\n') + '\n');
  runtime.agentHook(agent, 'SessionStart', { source: 'startup', transcript_path: transcript });
  runtime.agentHook(agent, 'Stop', { transcript_path: transcript });
  await wait(async () => (await api('GET', `/api/agents?ws=${ws}`)).find((a) => a.run === agent.agent.run)?.state === 'done', 'Agent 空闲');
  return { agent, transcript };
}
async function snapshot(ws, repo, turn, note) {
  const { agent, transcript } = await startAgent(ws, repo, turn);
  await api('PUT', '/api/checkpoints/settings', { auto: true });
  runtime.agentHook(agent, 'UserPromptSubmit', { prompt: `第 ${turn} 轮检查点任务`, transcript_path: transcript });
  const cp = await wait(async () => (await api('GET', `/api/checkpoints?ws=${ws}`)).find((c) => c.run === agent.agent.run), '自动检查点');
  await api('PUT', '/api/checkpoints/settings', { auto: false });
  runtime.agentHook(agent, 'Stop', { transcript_path: transcript });
  await api('PUT', `/api/checkpoints/${cp.id}/note?ws=${ws}`, { note });
  ok(cp.turn === turn, `真实自动检查点记录第 ${turn} 轮（实际 ${cp.turn}）`);
  return { cp: { ...cp, note }, agent };
}

try {
  for (const engine of engines) {
    console.log(`\n${engine}: 检查点时间旅行`);
    const root = path.join(home, 'compare-' + engine), repos = ['api', 'web'].map((n) => path.join(root, n));
    for (const repo of repos) {
      write(path.join(repo, 'a [1]*.txt'), 'base\n');
      write(path.join(repo, 'delete.txt'), 'delete in B\n');
      write(path.join(repo, 'stage-only.txt'), 'base staged\n');
      git(repo, 'init', '-q', '-b', 'main');
      git(repo, 'config', 'user.name', 'E2E'); git(repo, 'config', 'user.email', 'e2e@example.com');
      git(repo, 'add', '-A'); git(repo, 'commit', '-qm', 'initial');
    }
    const ws = await createProjectFixture((p, b, m) => api(m || 'POST', p, b), '快照回归 · ' + engine, repos, { focus: repos });
    for (const repo of repos) {
      write(path.join(repo, 'a [1]*.txt'), 'stage-A\n');
      write(path.join(repo, 'stage-only.txt'), 'stage-only-A\n');
      git(repo, 'add', '-A');
      write(path.join(repo, 'a [1]*.txt'), 'work-A\n');
      write(path.join(repo, 'stage-only.txt'), 'same working content\n');
    }
    const A = await snapshot(ws.id, repos[0], 2, '还能保存');
    write(path.join(repos[0], 'a [1]*.txt'), 'intermediate\n');
    await api('POST', `/api/checkpoints?ws=${ws.id}`, { note: '中间快照（不选）' });
    for (const repo of repos) {
      write(path.join(repo, 'a [1]*.txt'), 'stage-B\n');
      write(path.join(repo, 'stage-only.txt'), 'stage-only-B\n');
      write(path.join(repo, 'new.txt'), 'new in B\n'); fs.unlinkSync(path.join(repo, 'delete.txt'));
      git(repo, 'add', '-A');
      write(path.join(repo, 'a [1]*.txt'), 'work-B\n');
      write(path.join(repo, 'stage-only.txt'), 'same working content\n');
    }
    const B = await snapshot(ws.id, repos[0], 7, '保存报错');
    write(path.join(repos[0], 'a [1]*.txt'), 'LIVE AFTER B\n');
    const state = () => repos.map((repo) => ({
      head: git(repo, 'rev-parse', 'HEAD'), status: git(repo, 'status', '--porcelain=v1'), refs: git(repo, 'show-ref'),
      index: createHash('sha256').update(fs.readFileSync(path.join(repo, '.git/index'))).digest('hex'),
      live: fs.readFileSync(path.join(repo, 'a [1]*.txt'), 'utf8'),
    }));
    const before = JSON.stringify(state());
    let browser, page;
    const errors = [];
    try {
      browser = await launchEngine(engine); page = await browser.connect();
      page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
      await page.send('Runtime.enable'); await page.send('Page.enable');
      await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });
      await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(ws.id))});` });
      const ev = (js) => page.evaluate(js);
      const until = (js, what) => wait(() => ev(js), what);
      const q = (sel) => `document.querySelector(${JSON.stringify(sel)})`;
      const pane = q('.ck-compare-pane');
      const click = async (expr) => {
        ok(await ev(`(() => { const e = ${expr}; if (!e) return false; e.click(); return true; })()`), '点击 ' + expr);
      };
      const fill = async (sel, value) => {
        ok(await ev(`(() => { const e = ${q(sel)}; if (!e) return false; e.value = ${JSON.stringify(value)}; e.dispatchEvent(new Event('input', {bubbles:true})); e.dispatchEvent(new Event('change', {bubbles:true})); return true; })()`), '填写 ' + sel);
      };
      const shot = async (name) => {
        const r = await page.send('Page.captureScreenshot', { format: 'png' });
        fs.writeFileSync(path.join(shots, `${engine}-${name}.png`), Buffer.from(r.data, 'base64'));
      };
      await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
      await until(`document.documentElement.dataset.ready === '1' && __loom.app.wsId === ${JSON.stringify(ws.id)}`, '工作区就绪');
      await click(q(`.t-row[data-id="ws:${ws.id}"] .row-more`));
      await until(`!!${q('.menu')}`, '工作区菜单');
      await click(`[...document.querySelectorAll('.menu [role=menuitem]')].find(e => e.textContent.trim() === '检查点…')`);
      await until(`!!${q('.ck-dialog .ck-snapshot-picker')}`, '原检查点列表包含 A/B 选择');
      await fill('.ck-dialog [aria-label="快照 A"]', A.cp.id);
      await fill('.ck-dialog [aria-label="快照 B"]', B.cp.id);
      await shot('list-pair');
      await click(q('.ck-dialog .ck-snapshot-picker .primary'));
      await until(`${pane}?.querySelectorAll('.ck-compare-repo').length === 2`, '两个仓库的对比标签');
      ok(await ev(`!document.querySelector('.dialog') && [...document.querySelectorAll('.tab .label')].some(e => e.textContent.includes('检查点对比'))`), '对比结果在普通标签，没有新模态框');
      const text = await ev(`${pane}.textContent`);
      for (const expected of ['第 2 轮', '第 7 轮', A.agent.agent.run, B.agent.agent.run, '-work-A', '+work-B', 'stage-only-A', 'stage-only-B', 'new file mode', 'deleted file mode']) ok(text.includes(expected), '界面包含 ' + expected);
      ok(!text.includes('LIVE AFTER B'), '结果采用 B 快照，未混入当前工作区');
      ok(await ev(`${pane}.querySelector('.ck-compare-handoff .primary').disabled`), '填写现象和选择 Agent 前不能投递');
      await shot('compare-dark');
      await ev(`${pane}.querySelector('.ck-compare-scroll').scrollTop = 500`);
      await shot('staged-and-web');
      await ev(`${pane}.querySelector('.ck-compare-scroll').scrollTop = 0`);
      // Argo currently ships dark tokens only. Override the same semantic
      // tokens in this fixture to inspect the new UI under a light palette.
      await ev(`(() => { const s = document.createElement('style'); s.id='e2e-light-palette'; s.textContent=':root { color-scheme:light; --background:#ffffff; --foreground:#171717; --card:#fafafa; --popover:#ffffff; --secondary:#f5f5f5; --muted-foreground:#525252; --border:#d4d4d4; --accent-half:#eeeeee; --status-warn:#9a5a00; --worktree-sidebar:#f0f0f0; --worktree-sidebar-accent:#e4e4e4; }'; document.head.append(s); })()`);
      await shot('compare-light-palette');
      await ev(`document.getElementById('e2e-light-palette').remove()`);
      await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 1000, deviceScaleFactor: 1, mobile: false });
      try { await until(`(() => { const e=${pane}; return e.scrollWidth <= e.clientWidth + 1; })()`, '900px 布局收敛'); }
      catch (e) {
        const sizes = await ev(`(() => { const p=${pane}; return [...p.querySelectorAll('*'), p].filter(e=>e.scrollWidth>e.clientWidth+1).map(e=>({tag:e.tagName,cls:e.className,width:e.clientWidth,scroll:e.scrollWidth,rect:e.getBoundingClientRect().toJSON()})); })()`);
        throw new Error(e.message + ': ' + JSON.stringify(sizes));
      }
      ok(true, '900px 窗口没有横向撑开对比标签');
      await shot('compare-900');
      await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });

      // Exercise the real page→daemon bridge, then the extension's actual
      // normalizer and the real review API. Snapshot siblings must use direct.
      const ctx = 'root:' + repos[0];
      await ev(`__loom.bus.emit('open-path', {ctx:${JSON.stringify(ctx)}, path:${JSON.stringify(path.join(repos[0], 'new.txt'))}})`);
      const src = await until(`(() => { const f = ${q(`.code-frame[data-ctx="${ctx}"]:not([hidden]) iframe`)}; return f?.src.includes('workspace=') ? f.src : ''; })()`, '实际编辑器 scope');
      await runtime.connectBridge(ws.id, repos[0], new URL(src).searchParams.get('workspace'));
      await until(`(async () => (await import('/js/vsbridge.js')).expectedWindowID(${JSON.stringify(ctx)}))()`, 'bridge 已连接');
      const bridgeBefore = runtime.bridgeLog.length;
      await click(`${pane}.querySelector('.ck-compare-diff .btn')`);
      const message = await wait(() => runtime.bridgeLog.slice(bridgeBefore).find((m) => m.type === 'review'), 'refs 审阅 bridge');
      const spec = specParams(normalizeTarget(message));
      const reviewed = await api('GET', '/api/review/files?' + new URLSearchParams({ ws: ws.id, repo: repos[0], ...spec }));
      const aRepo = A.cp.repos.find((r) => r.path === repos[0]), bRepo = B.cp.repos.find((r) => r.path === repos[0]);
      ok(reviewed.compare.base === aRepo.commit && reviewed.compare.head === bRepo.commit && reviewed.compare.mode === 'direct', 'refs 审阅保留 A/B，未改为共同祖先');
      await click(`${pane}.querySelectorAll('.ck-compare-diff .btn')[1]`);
      const stagedMessage = await wait(() => runtime.bridgeLog.slice(bridgeBefore).find((m) => m.type === 'review' && m.base.includes('^')), '暂存区 refs 审阅');
      const stagedReview = await api('GET', '/api/review/files?' + new URLSearchParams({ ws: ws.id, repo: repos[0], ...specParams(normalizeTarget(stagedMessage)) }));
      ok(stagedReview.files.some((f) => f.path === 'stage-only.txt'), '暂存区独有差异进入原审阅 API');

      // Seed a prior draft through the existing delivery path, then return
      // to the comparison and prepare the investigation without any PTY write.
      const inputBefore = inputSize(B.agent);
      await ev(`import('/js/review.js').then(m => m.draftTextToAgent({run:${JSON.stringify(B.agent.agent.run)}}, '已有草稿\\n'))`);
      await ev(`import('/js/terminals.js').then(m => m.revealPane(${JSON.stringify('checkpoint-compare:' + ws.id)}, {focus:true}))`);
      await fill('.ck-compare-pane [aria-label="回归现象"]', 'A 可以保存；B 保存失败：HTTP 500。');
      await fill('.ck-compare-pane [aria-label="定位回归的 Agent"]', B.agent.agent.run);
      await click(`${pane}.querySelector('.ck-compare-handoff .primary')`);
      const draft = await until(`${q(`.pane[data-pane="terminal:${B.agent.id}"] .dq-composer textarea`)}?.value.includes('HTTP 500') ? ${q(`.pane[data-pane="terminal:${B.agent.id}"] .dq-composer textarea`)}.value : ''`, '消息进入选定 Agent 输入框');
      for (const s of ['已有草稿', '第 2 轮', '第 7 轮', A.agent.agent.run, B.agent.agent.run, 'stage-only-B', 'HTTP 500']) ok(draft.includes(s), '草稿保留 ' + s);
      await sleep(300);
      ok(await ev(`document.activeElement === ${q(`.pane[data-pane="terminal:${B.agent.id}"] .dq-composer textarea`)}`), '键盘焦点停在可编辑草稿输入框');
      ok(inputSize(B.agent) === inputBefore, '填写草稿没有写入 PTY，也没有自动发送');
      const queue = await api('GET', `/api/agents/${B.agent.agent.run}/queue`);
      ok((queue.items || []).length === 0, '填写草稿没有排队消息');
      await shot('agent-draft');
      ok(JSON.stringify(state()) === before, '对比、审阅和草稿投递保持 HEAD、refs、暂存区和工作树不变');

      await ev(`import('/js/terminals.js').then(m => m.revealPane(${JSON.stringify('checkpoint-compare:' + ws.id)}, {focus:true}))`);
      // A very large diff is bounded and its warning follows the draft.
      write(path.join(repos[0], 'huge.txt'), 'huge line\n'.repeat(2000));
      const huge = (await api('POST', `/api/checkpoints?ws=${ws.id}`, { note: '大差异' })).checkpoint;
      await click(`${pane}.querySelector('.ck-compare-toolbar > .btn')`);
      await until(`${pane}.querySelector('[aria-label="快照 B"] option[value="${huge.id}"]')`, '刷新包含大快照');
      await fill('.ck-compare-pane [aria-label="快照 A"]', A.cp.id);
      await fill('.ck-compare-pane [aria-label="快照 B"]', huge.id);
      await click(`${pane}.querySelector('.ck-snapshot-picker .primary')`);
      await until(`${pane}.querySelector('.ck-compare-status').textContent.includes('已截断')`, '大 diff 显示截断');
      ok(await ev(`${pane}.textContent.includes('400 行') && ${pane}.textContent.includes('512 KB')`), '明确显示审阅上限');
      await shot('truncated');
      await fill('.ck-compare-pane [aria-label="定位回归的 Agent"]', B.agent.agent.run);
      await click(`${pane}.querySelector('.ck-compare-handoff .primary')`);
      await until(`${q(`.pane[data-pane="terminal:${B.agent.id}"] .dq-composer textarea`)}?.value.includes('差异摘要已截断')`, '截断提示进入草稿');
      ok(inputSize(B.agent) === inputBefore, '大 diff 草稿也没有自动发送');
      await ev(`import('/js/terminals.js').then(m => m.revealPane(${JSON.stringify('checkpoint-compare:' + ws.id)}, {focus:true}))`);

      // Same endpoints can disappear while their tab remains open.
      const all = await api('GET', `/api/checkpoints?ws=${ws.id}`);
      await api('POST', `/api/checkpoints/prune?ws=${ws.id}`, { keep: 0, all: true, ids: all.map((c) => c.id) });
      await click(`${pane}.querySelector('.ck-snapshot-picker .primary')`);
      await until(`${pane}.querySelector('.error-text').textContent.includes('清理')`, '已清理快照明确报错');
      ok(await ev(`!${pane}.querySelector('.ck-compare-repo') && ${pane}.querySelector('.ck-compare-handoff .primary').disabled`), '清理后移除旧结果并禁止继续投递');
      await shot('cleaned-error');
      ok(errors.length === 0, '浏览器运行无异常：' + errors.join('\n'));
    } catch (e) {
      if (page) { const r = await page.send('Page.captureScreenshot', { format: 'png' }).catch(() => null); if (r) fs.writeFileSync(path.join(shots, `${engine}-failure.png`), Buffer.from(r.data, 'base64')); }
      throw e;
    } finally { await browser?.close(); }
  }
  console.log('\nPASS checkpoint compare: ' + engines.join(' + '));
} finally { await runtime.close(); }
