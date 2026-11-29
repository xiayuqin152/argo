#!/usr/bin/env node
// End-to-end check of FT10-03 「同改文件」 against a real loomd + ptyd and fake
// Claude CLIs that write native transcripts (no real model):
//   - two Agents started in one checkout each edit the same file (a name with
//     glob characters): both sidebar rows show 「同改 1」 and the agent tabs'
//     status buttons a dot; tooltips say 「… 也被 <other> 改过」, no dialog opens
//   - an Agent started after both edits that edits the file again worked on
//     top of them: it shows nothing and is not added to the others
//   - the session pane lists the file with 「也被 <other> 改过」; the other
//     Agent's name opens its terminal and its pane, the file opens its diff
//   - a file two members of one team changed is listed with both members;
//     a member's name opens that member inside the pane
//   - FT33-03/04: A runs `git add -A && git commit` (the test makes the real
//     commit while A's Bash call is open): the commit takes B's file, and
//     both pane heads say so; clicking opens the commit and the note goes
//     away. A's `git switch` tells B's pane head the new branch, not A's.
// Screenshots go to --shots.
//
//   node web/dev/e2e-file-conflicts.mjs [--loomd <prebuilt>] [--shots <dir>] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { createProjectFixture } from './project-fixture.mjs';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/loom-file-conflicts');
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-file-conflicts-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run']) fs.mkdirSync(path.isAbsolute(d) ? d : path.join(base, d), { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'),
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN), SHELL: '/bin/false',
});

let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });

// The fake Claude: opens its transcript where Claude Code would (named by the
// --session-id loomd passes) and appends the files the test drops into
// $HOME/ctl/<session>, in name order: main-* to the session, sub-* to a
// subagent's transcript.
fs.writeFileSync(path.join(BIN, 'fakecc'), `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.289 (Claude Code)"; exit 0; fi
sid=""
while [ $# -gt 0 ]; do [ "$1" = "--session-id" ] && sid="$2"; shift; done
[ -n "$sid" ] || exit 0
proj=$(printf '%s' "$PWD" | sed 's/[^A-Za-z0-9]/-/g')
dir="$HOME/.claude/projects/$proj"
mkdir -p "$dir/$sid/subagents"
ctl="$HOME/ctl/$sid"
mkdir -p "$ctl"
: > "$dir/$sid.jsonl"
echo "fake claude session=$sid"
while :; do
  for f in "$ctl"/main-*.jsonl; do [ -f "$f" ] && cat "$f" >> "$dir/$sid.jsonl" && rm -f "$f"; done
  for f in "$ctl"/sub-*.jsonl; do [ -f "$f" ] && cat "$f" >> "$dir/$sid/subagents/agent-a1.jsonl" && rm -f "$f"; done
  sleep 0.2
done
`, { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'Fake', engine: 'claude', command: 'fakecc' }] }), { mode: 0o600 });

const proj = path.join(HOME, 'proj');
fs.mkdirSync(proj, { recursive: true });
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });
const SHARED = path.join(proj, 'a [1]*.go');
const TEAM = path.join(proj, 'team.go');
for (const f of [SHARED, TEAM]) fs.writeFileSync(f, 'package a\n');
spawnSync('git', ['add', '-A'], { cwd: proj, env });
spawnSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@t', 'commit', '-qm', 'init'], { cwd: proj, env });

// ---- transcript records in Claude's native format ----
let seq = 0;
const stamp = () => new Date(Date.now() + seq++ * 5).toISOString();
const rec = (type, message, extra = {}) => JSON.stringify({ type, timestamp: stamp(), uuid: `u-${seq}`, message, ...extra });
const prompt = (text) => rec('user', { role: 'user', content: text });
const edit = (file) => {
  const id = `edit-${++seq}`;
  return [rec('assistant', { role: 'assistant', stop_reason: 'tool_use', content: [{ type: 'tool_use', id, name: 'Edit', input: { file_path: file, old_string: 'package a', new_string: 'package a // edited' } }] }),
    rec('user', { role: 'user', content: [{ type: 'tool_result', tool_use_id: id, content: 'ok' }] })];
};
let drops = 0;
const drop = (session, prefix, ...lines) => {
  const ctl = path.join(HOME, 'ctl', session);
  const name = `${prefix}-${String(++drops).padStart(3, '0')}.jsonl`;
  fs.mkdirSync(ctl, { recursive: true });
  fs.writeFileSync(path.join(ctl, name + '.tmp'), lines.join('\n') + '\n');
  fs.renameSync(path.join(ctl, name + '.tmp'), path.join(ctl, name));
};

const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;
let chrome = null;
let failed = null;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
try {
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr);
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'same', [proj]);

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });
  const cards = () => api('GET', `/api/agents?ws=${ws.id}`);
  async function until(js, msg, timeout = 15000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    const server = await cards().then((l) => l.map((a) => ({ run: a.run, title: a.title, overlaps: a.overlaps }))).catch((e) => e.message);
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}；服务端卡片：${JSON.stringify(server)}）`);
  }
  let step = 0;
  const shot = async (name) => {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`);
    fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
    console.log('  📷', file);
  };
  const S = JSON.stringify;
  const rowOf = (terminal) => `.t-row.agent-row[data-id="agent:${terminal}"]`;
  const chip = (sel) => ev(`(() => { const c = document.querySelector(${S(sel + ' .overlap-chip')}); return c ? { text: c.textContent, title: c.title, label: c.getAttribute('aria-label') } : null; })()`);

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  if (await ev(`__loom.app.wsId !== ${S(ws.id)}`)) await ev(`__loom.switchWorkspace(${S(ws.id)})`);
  await until(`__loom.app.wsId === ${S(ws.id)}`, '切到测试工作区');

  const start = async (text) => {
    const term = await ev(`(async () => { const t = await __loom.term.newAgent('Fake', ${S(proj)}); return { id: t.id }; })()`);
    const runId = (await api('GET', `/api/terminals/${term.id}`)).agent.run;
    let session = '';
    for (let i = 0; i < 100 && !session; i++) { session = (await api('GET', `/api/agents/${runId}`).catch(() => ({}))).session || ''; if (!session) await sleep(100); }
    if (!session) throw new Error('拿不到 Agent 的 session');
    drop(session, 'main', prompt(text));
    await until(`!!document.querySelector(${S(rowOf(term.id))})`, `侧栏出现 Agent 行（${text}）`);
    return { terminal: term.id, run: runId, session };
  };

  console.log('1. 两个 Agent 先后启动，各自改了同一个文件');
  const a = await start('重构登录处理');
  const b = await start('修复登录超时');
  await sleep(300);
  drop(a.session, 'main', ...edit(SHARED));
  drop(b.session, 'main', ...edit(SHARED));
  await until(`document.querySelectorAll('.t-row.agent-row .overlap-chip').length === 2`, '两行都出现同改 chip', 20000);
  const list = await cards();
  const cardA = list.find((x) => x.run === a.run), cardB = list.find((x) => x.run === b.run);
  ok(cardA.overlaps?.length === 1 && cardA.overlaps[0].path === SHARED && cardA.overlaps[0].agents[0].run === b.run && cardA.overlaps[0].agents[0].ws === ws.id, `A 的卡片：${SHARED} 也被 B 改过`);
  ok(cardB.overlaps?.length === 1 && cardB.overlaps[0].agents[0].run === a.run, 'B 的卡片：也被 A 改过');
  const ca = await chip(rowOf(a.terminal));
  ok(ca.text === '同改 1' && ca.title.includes(`也被 ${cardB.title} 改过`) && ca.label.includes('a [1]*.go'), `A 行 chip：${S(ca)}`);
  ok((await chip(rowOf(b.terminal))).title.includes(`也被 ${cardA.title} 改过`), 'B 行 chip 指向 A');
  await ev(`__loom.term.focusTerminal(${S(b.terminal)})`);
  await until(`document.querySelector('.tab[aria-selected="true"] .st-btn.overlap')?.title.includes('也被 ' + ${S(cardA.title)} + ' 改过')`, '当前 Agent 标签页的状态按钮带同改标记');
  ok(await ev(`document.querySelectorAll('.dialog, [role="dialog"]').length === 0`), '没有弹窗');
  await shot('rows-and-tab');

  console.log('2. 两次改动之后才启动的 Agent 再改这个文件：不算同改');
  const c = await start('补登录日志');
  drop(c.session, 'main', ...edit(SHARED));
  for (let i = 0; i < 100 && !(await api('GET', `/api/agents/${c.run}`)).files; i++) await sleep(100);
  ok((await api('GET', `/api/agents/${c.run}`)).files === 1, 'C 的改动已被 Argo 读到');
  await sleep(2500); // a few polls after C's edit: nothing changes
  const after = await cards();
  ok(!after.find((x) => x.run === c.run).overlaps, 'C 的卡片没有 overlaps');
  ok(after.find((x) => x.run === a.run).overlaps[0].agents.length === 1, 'A 仍只列出 B，不含 C');
  ok(!(await chip(rowOf(c.terminal))), 'C 的侧栏行没有 chip');

  console.log('3. 会话页「同改文件」：点另一个 Agent 跳过去，点文件看 diff');
  await ev(`__loom.agents.openDrawer(${S(a.run)})`);
  await until(`!!document.querySelector('.agent-session-pane .same-files .same-file[data-kind="run"]')`, 'A 的会话页有同改文件');
  const rowText = await ev(`document.querySelector('.agent-session-pane .same-files .same-file[data-kind="run"]').textContent`);
  ok(rowText.includes('a [1]*.go') && rowText.includes(`也被 ${cardB.title} 改过`), `会话页行：${rowText}`);
  await shot('session-pane');
  await ev(`(() => { window.__diffs = []; __loom.bus.on('code-diff', (d) => window.__diffs.push(d.path)); })()`);
  await ev(`document.querySelector('.agent-session-pane .same-file[data-kind="run"] .same-file-name').click()`);
  ok((await ev(`window.__diffs`)).includes(SHARED), '点文件名：打开它的 diff');
  await ev(`document.querySelector('.agent-session-pane .same-file[data-kind="run"] .same-file-who .sf-link').click()`);
  await until(`[...document.querySelectorAll('.agent-session-pane')].some((p) => p.dataset.run === ${S(b.run)} && p.offsetParent !== null)`, '点 B 的名字：打开 B 的会话页');
  ok(await ev(`document.querySelectorAll('.dialog, [role="dialog"]').length === 0`), '跳转没有弹窗');

  console.log('4. 同一团队里两个成员改了同一个文件');
  drop(a.session, 'main', ...edit(TEAM));
  drop(a.session, 'sub', prompt('子任务：检查 team.go'), ...edit(TEAM));
  await ev(`__loom.agents.openDrawer(${S(a.run)})`);
  await until(`!!document.querySelector('.agent-session-pane[data-run=${S(a.run)}] .same-file[data-kind="team"]')`, 'A 的会话页列出团队内同改', 20000);
  const team = await ev(`[...document.querySelectorAll('.agent-session-pane[data-run=${S(a.run)}] .same-file[data-kind="team"] .same-file-who .sf-link')].map((x) => x.textContent)`);
  ok(team.length === 2 && team[0] === '主 Agent', `团队行列出两个成员：${team.join('、')}`);
  await shot('session-pane-team');
  await ev(`document.querySelectorAll('.agent-session-pane[data-run=${S(a.run)}] .same-file[data-kind="team"] .same-file-who .sf-link')[1].click()`);
  await until(`!!document.querySelector('.agent-session-pane[data-run=${S(a.run)}] .asp-back-row')`, '点成员名字：打开成员');

  console.log('5. A 的提交带走了 B 改过的文件（FT33-03）');
  const git = (...args) => { const r = spawnSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@t', ...args], { cwd: proj, env, encoding: 'utf8' }); if (r.status !== 0) throw new Error(`git ${args.join(' ')}: ${r.stderr}`); return r.stdout.trim(); };
  const note = (term) => ev(`(() => { const n = document.querySelector('.pane-term[data-term=${S(term)}] .pane-git-note'); return n && !n.hidden ? { text: n.textContent, title: n.title, kind: n.dataset.kind } : null; })()`);
  drop(a.session, 'main', prompt('提交一下'), rec('assistant', { role: 'assistant', stop_reason: 'tool_use', content: [{ type: 'tool_use', id: `bash-${++seq}`, name: 'Bash', input: { command: 'git add -A && git commit -m "A 的提交"' } }] }));
  await until(`(async () => (await (await fetch('/api/agents?ws=${ws.id}', { headers: ${S(AUTH)} })).json()).find((x) => x.run === ${S(a.run)})?.activity === 'git add')()`, 'A 正在执行 git 命令');
  fs.appendFileSync(SHARED, '// B，改到一半\n'); // what B's (fake) edit left in the working tree
  fs.appendFileSync(path.join(proj, 'mine.go'), '// A\n');
  git('add', '-A');
  git('commit', '-qm', 'A 的提交');
  const sha = git('rev-parse', 'HEAD');
  await until(`(async () => (await (await fetch('/api/agents/${b.run}', { headers: ${S(AUTH)} })).json()).checkout?.some((n) => n.kind === 'commit'))()`, 'B 收到提交提示', 20000);
  const da = await api('GET', `/api/agents/${a.run}`), db = await api('GET', `/api/agents/${b.run}`);
  const nb = db.checkout.find((n) => n.kind === 'commit');
  ok(nb.by.run === a.run && nb.commit === sha && nb.files.includes(path.basename(SHARED)), `B 的提示：A 的提交 ${sha.slice(0, 7)} 带走了 ${nb.files.join('、')}`);
  ok(da.checkout.some((n) => n.kind === 'commit' && n.self && n.owner.run === b.run && n.files.includes(path.basename(SHARED))), 'A 的提示：自己的提交带走了 B 的文件');
  await until(`(async () => !!(await (async () => { const n = document.querySelector('.pane-term[data-term=${S(b.terminal)}] .pane-git-note'); return n && !n.hidden; })()))()`, 'B 的窗格头出现提示');
  const hb = await note(b.terminal);
  ok(hb.kind === 'commit' && hb.title.includes(`的提交 ${sha.slice(0, 7)} 带走了你改过的`), `B 窗格头：${hb.text}｜${hb.title.split('\n')[0]}`);
  ok(!!(await note(a.terminal))?.title.startsWith('你的提交'), 'A 窗格头：你的提交带走了别人的文件');
  ok(await ev(`document.querySelectorAll('.dialog, [role="dialog"]').length === 0`), '没有弹窗');
  await ev(`__loom.term.focusTerminal(${S(b.terminal)})`);
  // The mark costs a tab no width: its name is as wide as the tab of C,
  // which has no overlap (the strip is crowded: five tabs beside the editor).
  const widths = await ev(`[...document.querySelectorAll('.tab')].filter((t) => t.querySelector('.st-btn')).map((t) => ({ mark: !!t.querySelector('.st-btn.overlap'), w: Math.round(t.querySelector('.label').getBoundingClientRect().width) }))`);
  const plain = Math.max(...widths.filter((x) => !x.mark).map((x) => x.w));
  ok(widths.filter((x) => x.mark).length >= 2 && widths.filter((x) => x.mark).every((x) => x.w >= plain - 1), `带同改标记的标签名字不比没有标记的窄（${widths.map((x) => (x.mark ? '标记 ' : '') + x.w).join(' / ')} px）`);
  await shot('pane-head-commit');
  await ev(`(() => { window.__reviews = []; __loom.bus.on('review-open', (d) => window.__reviews.push(d.label)); document.querySelector('.pane-term[data-term=${S(b.terminal)}] .pane-git-note').click(); })()`);
  const reviews = await ev(`window.__reviews`);
  ok(reviews.length === 1 && reviews[0].includes(`${sha}^ ↔ ${sha}`), `点提示：审阅视图打开这次提交（${reviews[0]}）`);
  ok((await note(b.terminal))?.kind !== 'commit', '点过之后这条提示不再显示');

  console.log('6. A 切分支，B 的窗格头写清楚（FT33-04）');
  drop(a.session, 'main', rec('assistant', { role: 'assistant', stop_reason: 'tool_use', content: [{ type: 'tool_use', id: `bash-${++seq}`, name: 'Bash', input: { command: 'git switch -c feat/y' } }] }));
  await until(`(async () => (await (await fetch('/api/agents?ws=${ws.id}', { headers: ${S(AUTH)} })).json()).find((x) => x.run === ${S(a.run)})?.activity === '切分支 feat/y')()`, 'A 正在切分支');
  git('switch', '-q', '-c', 'feat/y');
  await until(`(() => { const n = document.querySelector('.pane-term[data-term=${S(b.terminal)}] .pane-git-note'); return n && !n.hidden && n.dataset.kind === 'branch'; })()`, 'B 的窗格头出现切分支提示', 20000);
  const hb2 = await note(b.terminal);
  ok(hb2.text === '分支 → feat/y' && hb2.title.startsWith(`分支从 main 切到了 feat/y（由「${cardA.title}」执行`), `B 窗格头：${hb2.title.split('\n')[0]}`);
  ok(!(await api('GET', `/api/agents/${a.run}`)).checkout.some((n) => n.kind === 'branch'), 'A 自己切的分支不提示 A');
  await shot('pane-head-branch');

  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  if (chrome) await chrome.close?.();
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log('E2E（真实 Argo）通过');
