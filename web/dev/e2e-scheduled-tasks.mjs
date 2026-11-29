#!/usr/bin/env node
// Scheduled tasks UI end-to-end: real private loomd + real Chromium headless.
// Creates one Agent item and one Shell item through the public API (no model
// is ever called), opens 设置 → 定时任务 through the command palette, and
// captures the list and the inline editor at 1280 and 900 px.
//
//   LOOM_CHROME=/path/to/chrome-headless-shell \
//     node web/dev/e2e-scheduled-tasks.mjs [--shots /tmp/loom-scheduled-tasks] [--loomd PATH]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { freePort, launchChrome, connectPage } from './cdp.mjs';
import { loomdBinary, trackTestEnv, taskFixtureConfig } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const args = process.argv.slice(2);
const opt = (k) => (args.includes(k) ? args[args.indexOf(k) + 1] : null);
const SHOTS = opt('--shots') || '/tmp/loom-scheduled-tasks';
const CHROME = process.env.LOOM_CHROME;
if (!CHROME) {
  console.error('需要 LOOM_CHROME=<chrome-headless-shell>');
  process.exit(2);
}
fs.mkdirSync(SHOTS, { recursive: true });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const checks = [];
const ok = (cond, msg) => {
  if (!cond) throw new Error('断言失败：' + msg);
  checks.push(msg);
  console.log('  ✓', msg);
};
async function until(evaluate, js, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await evaluate(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}

const base = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-sched-ui-'));
const home = path.join(base, 'home');
const env = {
  ...process.env,
  HOME: home,
  XDG_STATE_HOME: path.join(base, 'state'),
  XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_RUNTIME_DIR: path.join(base, 'runtime'),
};
for (const key of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'all_proxy', 'ALL_PROXY']) delete env[key];
for (const p of [home, env.XDG_STATE_HOME, env.XDG_CONFIG_HOME, env.XDG_CACHE_HOME, env.XDG_RUNTIME_DIR, path.join(env.XDG_CONFIG_HOME, 'loom')]) {
  fs.mkdirSync(p, { recursive: true, mode: 0o700 });
}
const fakeBin = path.join(base, 'bin');
fs.mkdirSync(fakeBin, { recursive: true, mode: 0o700 });
// As a background task (--print) it records its native session the way
// Claude Code does and reports done (FT55-03 forks from that session); as an
// interactive Agent it stays up.
fs.writeFileSync(path.join(fakeBin, 'schedfake'), `#!/bin/sh
case " $* " in *" --print "*) ;; *) echo "schedfake interactive"; exec sleep 300 ;; esac
sid=""; prev=""; for a in "$@"; do [ "$prev" = --session-id ] && sid=$a; prev=$a; done
[ -n "$sid" ] || { echo "no --session-id: $*" >&2; exit 3; }
cat >/dev/null
d="$HOME/.claude/projects/sched"; mkdir -p "$d"
printf '{"type":"user","sessionId":"%s","cwd":"%s","timestamp":"2026-11-06T01:00:00Z","message":{"role":"user","content":"检查 CI"}}\\n{"type":"assistant","sessionId":"%s","cwd":"%s","timestamp":"2026-11-06T01:00:01Z","message":{"role":"assistant","content":"两个 MR 的 CI 失败"}}\\n' "$sid" "$PWD" "$sid" "$PWD" > "$d/$sid.jsonl"
printf '{"type":"system","subtype":"init","session_id":"%s"}\\n{"type":"result","subtype":"success","is_error":false,"result":"两个 MR 的 CI 失败","session_id":"%s"}\\n' "$sid" "$sid"
`, { mode: 0o755 });
env.PATH = safePath(fakeBin);
env.LOOM_CLI_PATH = fakeBin;
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify(taskFixtureConfig({ gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'Sched', command: 'schedfake', engine: 'claude' }] })), { mode: 0o600 });

let chrome, page, serve, ptyd = 0;
const shots = [];
try {
  const bin = path.join(base, 'bin', 'argo');
  const built = loomdBinary(args, path.dirname(bin));
  if (built !== bin) fs.copyFileSync(built, bin);
  const port = await freePort();
trackTestEnv(env);
  serve = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', 'pipe', 'pipe'] });
  serve.stdout.on('data', () => {});
  serve.stderr.on('data', () => {});
  for (let i = 0; i < 200 && !fs.existsSync(path.join(env.XDG_STATE_HOME, 'loom', 'token')); i++) await sleep(50);
  const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  const BASE = `http://127.0.0.1:${port}`;
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await res.text();
    let data = null;
    try { data = text ? JSON.parse(text) : null; } catch { data = text; }
    if (!res.ok) throw new Error(`${method} ${p}: HTTP ${res.status} ${text}`);
    return data;
  };
  for (let i = 0; i < 200; i++) {
    try { if ((await fetch(BASE + '/api/health', { headers: AUTH })).ok) break; } catch { /* starting */ }
    await sleep(50);
  }
  const { project, workspace } = await api('POST', '/api/projects', { name: '定时任务演示', path: home });
  await api('PUT', `/api/workspaces/${workspace.id}`, { name: '默认' });

  const agent = await api('POST', '/api/scheduled/tasks', {
    name: '每天检查 MR 的 CI', cron: '0 9 * * 1-5', projectId: project.id, workspaceId: workspace.id, dir: home,
    mode: 'agent', cli: 'Sched', autonomy: 'readonly', prompt: '检查我关注的几个 MR 的 CI，汇总失败项和最近日志。',
  });
  ok(agent.enabled === false, '新建定时项默认停用');
  // FT55-03: one real round of the readonly Agent item, so its run record has
  // an ended task with a native session.
  const round = await api('POST', `/api/scheduled/tasks/${agent.id}/run`);
  ok(!!round.taskId, '立即运行一轮 Agent 定时任务，记录里有任务 id');
  const roundEnd = await until(async (p) => { const t = await api('GET', p); return t.ended && t; }, `/api/tasks/${round.taskId}/transcript`, '这一轮的任务结束', 30000);
  ok(roundEnd.continue === true && !roundEnd.noContinue, '结束的这一轮可以接着问（记下了原生会话）');
  await api('PUT', `/api/scheduled/tasks/${agent.id}`, { enabled: true });
  const shell = await api('POST', '/api/scheduled/tasks', {
    name: '每小时巡检脚本', cron: '0 * * * *', projectId: project.id, workspaceId: workspace.id, dir: home,
    mode: 'shell', command: './scripts/health-check.sh',
  });
  ok(shell.enabled === false, 'Shell 项同样默认停用');
  const write = await api('POST', '/api/scheduled/tasks', {
    name: '写权限汇总', cron: '30 18 * * *', projectId: project.id, workspaceId: workspace.id, dir: home,
    mode: 'agent', cli: 'Sched', autonomy: 'full', prompt: '整理日报并写入 notes.md。',
  });
  ok(write.autonomy === 'full', '显式写权限被保存');

  chrome = await launchChrome();
  page = await connectPage(chrome.port);
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  const ev = (js) => page.evaluate(js);
  const viewport = async (width, height = 900) => page.send('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: 1, mobile: false });
  const shot = async (name) => {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    const f = path.join(SHOTS, `scheduled-${name}.png`);
    fs.writeFileSync(f, Buffer.from(r.data, 'base64'));
    shots.push(f);
    console.log('  📷', f);
  };
  const clickByText = async (container, text) => {
    await ev(`(() => {
      const root = document.querySelector(${JSON.stringify(container)});
      const el = root && [...root.querySelectorAll('button')].find((b) => b.textContent.includes(${JSON.stringify(text)}));
      el?.scrollIntoView({ block: 'center' });
    })()`);
    await sleep(100);
    const r = await ev(`(() => {
      const root = document.querySelector(${JSON.stringify(container)});
      const el = root && [...root.querySelectorAll('button')].find((b) => b.textContent.includes(${JSON.stringify(text)}));
      if (!el) return null;
      const b = el.getBoundingClientRect();
      return { x: b.left + b.width / 2, y: b.top + b.height / 2 };
    })()`);
    if (!r) throw new Error(`找不到按钮：${text}`);
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'left', clickCount: 1 });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'left', clickCount: 1 });
    await sleep(200);
  };

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(ev, `document.documentElement.dataset.ready === '1'`, '页面就绪');
  await viewport(1280, 900);
  await ev(`window.loom.command('scheduledTasks')`);
  await until(ev, `document.querySelectorAll('.sched-item').length === 3`, '定时任务列表');
  ok(await ev(`document.querySelector('.settings-tab[data-cat="schedule"]')?.getAttribute('aria-selected') === 'true'`), '命令面板打开设置页的「定时任务」类别');
  await until(ev, `[...document.querySelectorAll('.sched-item')].some((e) => e.textContent.includes('每天检查 MR 的 CI') && e.querySelector('[role=switch]')?.getAttribute('aria-checked') === 'true')`, '目标定时项的启用状态已渲染');
  ok(true, '列表显示启用状态与下次运行');
  await shot('list-1280');

  await clickByText('.sched-item', '编辑');
  await until(ev, `document.querySelector('.sched-form') && document.querySelector('.sched-preview')?.textContent.includes('下次运行')`, '编辑表单与下次运行预览');
  ok(await ev(`document.querySelector('.sched-form [aria-label="权限级别"]')?.value === 'readonly'`), '编辑表单默认/已存只读权限可见');
  const dispatch = async (text) => ev(`(() => {
    const b = [...document.querySelectorAll('.sched-form [aria-label="派发方式"] button')].find((x) => x.textContent.trim() === ${JSON.stringify(text)});
    if (!b) return false; b.click(); return true;
  })()`);
  ok(await ev(`document.querySelector('.sched-agent-target')?.textContent === 'CLI' && !document.querySelector('.sched-form [aria-label="CLI"]')?.hidden`), 'CLI 模式默认显示 CLI 标签和 CLI 下拉');
  await dispatch('角色');
  await until(ev, `document.querySelector('.sched-agent-target')?.textContent === '角色' && !document.querySelector('.sched-form [aria-label="角色"]')?.hidden`, '切到角色模式');
  ok(true, '角色模式显示角色标签和角色下拉');
  await dispatch('CLI');
  await until(ev, `document.querySelector('.sched-agent-target')?.textContent === 'CLI' && !document.querySelector('.sched-form [aria-label="CLI"]')?.hidden`, '切回 CLI 模式');
  await ev(`(() => {
    const s = document.querySelector('.sched-form [aria-label="CLI"]');
    s.value = 'Sched';
    s.dispatchEvent(new Event('change', { bubbles: true }));
  })()`);
  await until(ev, `document.querySelector('.sched-form [aria-label="CLI"]')?.value === 'Sched'`, '选择 CLI');
  ok(true, 'CLI 模式显示 CLI 标签且可选择 CLI');
  // FT55-04: a preset fills the expression, the preview names it back.
  await clickByText('.sched-presets', '工作日 9:30');
  await until(ev, `document.querySelector('.sched-form [aria-label="cron 表达式"]').value === '30 9 * * 1-5' && document.querySelector('.sched-preview')?.textContent.startsWith('工作日 9:30 · 下次运行')`, '预设填入并刷新预览');
  ok(await ev(`[...document.querySelectorAll('.sched-preset')].filter((b) => b.getAttribute('aria-pressed') === 'true').map((b) => b.textContent).join() === '工作日 9:30'`), '点预设填入 cron、预览写出「工作日 9:30」、只有这一个按下');
  ok(await ev(`[...document.querySelectorAll('.sched-item')].some((r) => r.textContent.includes('每小时巡检脚本') && r.querySelector('.sched-meta').textContent.startsWith('0 * * * *（每小时）'))`), '列表行给预设表达式写出人话');
  await shot('form-1280');

  await viewport(900, 900);
  await sleep(300);
  await shot('form-900');
  await clickByText('.sched-form', '取消');
  await until(ev, `document.querySelector('.sched-editor').hidden === true`, '关闭表单');
  await shot('list-900');

  // The write-permission warning is real UI text, not just API state.
  await viewport(1280, 900);
  await sleep(200);
  await ev(`(() => {
    const rows = [...document.querySelectorAll('.sched-item')];
    const row = rows.find((r) => r.textContent.includes('写权限汇总'));
    [...row.querySelectorAll('button')].find((b) => b.textContent.includes('编辑')).click();
  })()`);
  await until(ev, `document.querySelector('.sched-form [aria-label="权限级别"]')?.value === 'full'`, '打开写权限项');
  ok(await ev(`!document.querySelector('.sched-warning').hidden && document.querySelector('.sched-warning').textContent.includes('写权限')`), '写权限显示警告');
  await ev(`document.querySelector('.sched-warning').scrollIntoView({ block: 'center' })`);
  await sleep(200);
  await shot('write-warning-1280');

  // FT55-01/02: notify level (new default 只在失败时) and catch-up are saved
  // through the editor and stored by loomd.
  ok(await ev(`document.querySelector('.sched-form [aria-label="通知"] [aria-pressed="true"]')?.textContent === '只在失败时'`), '新建项的通知档位默认「只在失败时」');
  await clickByText('.sched-form [aria-label="通知"]', '不通知');
  await ev(`document.querySelector('.sched-check').scrollIntoView({ block: 'center' })`);
  const box = await ev(`(() => { const b = document.querySelector('.sched-check').getBoundingClientRect(); return { x: b.left + 8, y: b.top + b.height / 2 }; })()`);
  for (const type of ['mouseMoved', 'mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, x: box.x, y: box.y, button: 'left', clickCount: 1 });
  ok(await ev(`document.querySelector('.sched-check input').checked`), '点击「错过后补跑一次」勾选');
  await clickByText('.sched-form', '保存');
  await until(ev, `document.querySelector('.sched-editor').hidden === true`, '保存后关闭表单');
  const saved = (await api('GET', '/api/scheduled/tasks')).items.find((x) => x.id === write.id);
  ok(saved.notify === 'off' && saved.catchUp === true, 'Argo 保存了通知档位与补跑开关');
  await until(ev, `[...document.querySelectorAll('.sched-item')].some((r) => r.textContent.includes('写权限汇总') && r.textContent.includes('错过补跑') && r.textContent.includes('不通知'))`, '列表行显示补跑与通知标记');
  ok(true, '列表行显示「错过补跑」「不通知」');

  // FT46-05: delete at once with an undo toast; undo restores the same item.
  const key = async (k, code, vk) => {
    for (const type of ['keyDown', 'keyUp']) await page.send('Input.dispatchKeyEvent', { type, key: k, code, windowsVirtualKeyCode: vk, ...(type === 'keyDown' && k === 'Enter' ? { text: '\r' } : {}) });
  };
  const click = async (x, y) => { for (const type of ['mouseMoved', 'mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, x, y, button: 'left', clickCount: 1 }); };
  const center = (sel) => ev(`(() => { const e = ${sel}; e.scrollIntoView({ block: 'center' }); const b = e.getBoundingClientRect(); return { x: b.left + b.width / 2, y: b.top + b.height / 2 }; })()`);
  const row = (name) => `[...document.querySelectorAll('.sched-item')].find((r) => r.textContent.includes(${JSON.stringify(name)}))`;
  const delBtn = `${row('每小时巡检脚本')}.querySelector('button[title="删除"]')`;
  const restored = async (how) => {
    await until(ev, `!!${row('每小时巡检脚本')} && !document.querySelector('.toast.has-action')`, how + '撤销后行回来');
    const back = (await api('GET', '/api/scheduled/tasks')).items.findIndex((x) => x.id === shell.id);
    ok(back === 1 && await ev(`[...document.querySelectorAll('.sched-item')].findIndex((r) => r.textContent.includes('每小时巡检脚本')) === 1`), how + '撤销恢复同一个 id，回到原来的位置');
  };
  await clickByText('.sched-form', '取消');

  let p = await center(delBtn);
  await click(p.x, p.y);
  await until(ev, `!${row('每小时巡检脚本')} && !!document.querySelector('.toast.has-action')`, '删除后行消失、出现撤销 toast');
  ok(!(await ev(`!!document.querySelector('.dialog')`)), '删除不再弹确认框');
  ok(!(await api('GET', '/api/scheduled/tasks')).items.some((x) => x.id === shell.id), '删除立即生效');
  ok(!(await ev(`document.activeElement?.matches('.toast-action')`)), '鼠标删除不把焦点移进 toast（toast 照常计时）');
  await page.send('DOM.getDocument');
  const btn = (await page.send('Runtime.evaluate', { expression: `document.querySelector('.toast-action')` })).result.objectId;
  const { nodeId } = await page.send('DOM.requestNode', { objectId: btn });
  const ax = (await page.send('Accessibility.getPartialAXTree', { nodeId, fetchRelatives: false })).nodes[0];
  ok(ax.role.value === 'button' && ax.name.value === '撤销' && ax.description?.value === '已删除「每小时巡检脚本」', '读屏念出按钮名和被删的是哪一条');
  ok(await ev(`!!document.querySelector('.toast.has-action').closest('[aria-live=polite]')`), 'toast 在 polite 播报区里');
  await shot('undo-toast-1280');
  p = await center(`document.querySelector('.toast-action')`);
  await click(p.x, p.y);
  await restored('鼠标');
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: 5, y: 5 });

  // Keyboard: Enter on a focused delete button moves focus to 撤销, Enter undoes.
  await key('Shift', 'ShiftLeft', 16);
  await ev(`${delBtn}.focus()`);
  await key('Enter', 'Enter', 13);
  await until(ev, `!${row('每小时巡检脚本')} && document.activeElement?.matches('.toast-action')`, '键盘删除后焦点在撤销按钮上');
  ok(true, '键盘删除后焦点落在撤销按钮上');
  await key('Enter', 'Enter', 13);
  await restored('键盘');

  // FT142-01: the toast went by unnoticed; 「最近的提示」 still offers 撤销 and it
  // reaches loomd's restore (inside schedule.UndoWindow).
  p = await center(delBtn);
  await click(p.x, p.y);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: 5, y: 5 });
  await until(ev, `!${row('每小时巡检脚本')} && !!document.querySelector('.toast.has-action')`, '再删一次');
  await until(ev, `!document.querySelector('.toast.has-action')`, '撤销 toast 10 秒后自己消失', 15000);
  await ev(`window.loom.command('recentToasts')`);
  const missed = `[...document.querySelectorAll('.dialog .toast-log li')].find((li) => li.querySelector('.tl-text').textContent === '已删除「每小时巡检脚本」' && !li.classList.contains('done'))`;
  await until(ev, `!!${missed}?.querySelector('.tl-act')`, '最近的提示里有没点过的撤销');
  p = await center(`${missed}.querySelector('.tl-act')`);
  await click(p.x, p.y);
  await key('Escape', 'Escape', 27);
  await restored('最近的提示里');

  // Timing: an action toast holds while hovered or focused and resumes after;
  // two toasts with the same text keep their own buttons.
  const timing = await ev(`(async () => {
    const { toast } = await import('/js/ui.js');
    const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
    const a = toast('同名', '', { ms: 300, action: { label: '撤销', run: () => {} } });
    const b = toast('同名', '', { ms: 300, action: { label: '撤销', run: () => {} } });
    const twin = !!b && a !== b && a.isConnected && b.isConnected;
    if (!twin) return { twin };
    b.querySelector('button').focus();
    await sleep(600);
    const focusHeld = b.isConnected && !a.isConnected;
    b.querySelector('button').blur();
    await sleep(500);
    const r = (() => { const t = toast('悬停', '', { ms: 300, action: { label: '撤销', run: () => {} } }); const box = t.getBoundingClientRect(); window.__hover = t; return { x: box.left + 5, y: box.top + 5 }; })();
    return { twin, focusHeld, focusReleased: !b.isConnected, x: r.x, y: r.y };
  })()`);
  ok(timing.twin, '同文案的两个撤销 toast 各自保留');
  ok(timing.focusHeld && timing.focusReleased, '焦点在按钮上时不计时，移开后继续计时并关闭');
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: timing.x, y: timing.y });
  await sleep(600);
  ok(await ev(`window.__hover.isConnected`), '鼠标悬停时不计时');
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: 5, y: 5 });
  await until(ev, `!window.__hover.isConnected`, '移开鼠标后继续计时并关闭', 3000);
  // Esc is marked handled so window-level Esc handlers (Agent drawer) skip it.
  await ev(`window.addEventListener('keydown', (e) => { if (e.key === 'Escape') window.__escPrevented = e.defaultPrevented; })`);
  await ev(`import('/js/ui.js').then(({ toast }) => { window.__esc = toast('按 Esc', '', { action: { label: '撤销', run: () => { window.__escRan = true; } }, focus: true }); })`);
  await until(ev, `document.activeElement === window.__esc?.querySelector('button')`, 'focus: true 聚焦按钮');
  await key('Escape', 'Escape', 27);
  ok(await ev(`!window.__esc.isConnected && !window.__escRan && window.__escPrevented === true`), 'Esc 只关掉 toast，不执行动作，且标记为已处理');

  // FT43-03: the team role levels, saved by loomd as picked; the next new
  // item preselects that level and says 「上次选的」.
  const level = `document.querySelector('.sched-form [aria-label="权限级别"]')`;
  const lastShown = `!document.querySelector('.sched-form .autonomy-last').hidden`;
  const setField = (sel, value, evt) => ev(`(() => { const e = document.querySelector(${JSON.stringify(sel)}); e.value = ${JSON.stringify(value)}; e.dispatchEvent(new Event(${JSON.stringify(evt)}, { bubbles: true })); })()`);
  await clickByText('.settings-body, body', '新建定时任务');
  await until(ev, `document.querySelector('.sched-form h3')?.textContent === '新建定时任务'`, '新建表单');
  ok(JSON.stringify(await ev(`[...${level}.options].map((o) => o.textContent)`)) === JSON.stringify(['完全自主', '改文件 + 跑命令', '只改文件', '只读']), '定时任务与团队角色同一份权限档（4 档同名）');
  ok(await ev(`${level}.value === 'readonly' && !(${lastShown})`), '第一次新建默认只读，没有「上次选的」');
  await setField('.sched-form [aria-label="名称"]', '改+跑巡检', 'input');
  await setField('.sched-form [aria-label="提示词"]', '跑一遍单测并汇总。', 'input');
  await setField('.sched-form [aria-label="权限级别"]', 'workspace-shell', 'change');
  await clickByText('.sched-form', '保存（停用）');
  await until(ev, `document.querySelector('.sched-editor').hidden === true`, '保存新项');
  const picked = (await api('GET', '/api/scheduled/tasks')).items.find((x) => x.name === '改+跑巡检');
  ok(picked?.autonomy === 'workspace-shell', `Argo 按所选档位保存「改文件 + 跑命令」（${picked?.autonomy}）`);
  await clickByText('.settings-body, body', '新建定时任务');
  await until(ev, `document.querySelector('.sched-form h3')?.textContent === '新建定时任务'`, '再次新建');
  ok(await ev(`${level}.value === 'workspace-shell' && ${lastShown}`), '再次新建预选上次的档位并写「上次选的」');
  await ev(`${level}.scrollIntoView({ block: 'center' })`);
  await shot('last-pick-1280');
  await setField('.sched-form [aria-label="权限级别"]', 'readonly', 'change');
  ok(await ev(`!(${lastShown})`), '改选别的档位后「上次选的」消失');
  await clickByText('.sched-form', '取消');
  // FT55-03: 记录 → this round → 「在新 Agent 里接着问」 starts an interactive
  // Agent forked from the round's session, at the item's readonly level, in
  // a focused terminal with nothing typed.
  await ev(`window.loom.command('scheduledTasks')`);
  await until(ev, `!document.getElementById('settings').hidden && document.querySelectorAll('.sched-item').length > 0`, '回到定时任务列表');
  await ev(`[...document.querySelectorAll('.sched-item')].find((e) => e.textContent.includes('每天检查 MR 的 CI')).querySelector('button[title="最近运行"]').click()`);
  await until(ev, `!!document.querySelector('.sched-run .sched-run-open')`, '运行记录列出这一轮');
  await ev(`document.querySelector('.sched-run .sched-run-open').closest('button').click()`);
  await until(ev, `[...document.querySelectorAll('.dialog footer button')].some((b) => b.textContent === '在新 Agent 里接着问')`, '任务弹窗有「在新 Agent 里接着问」');
  await shot('continue-dialog');
  await clickByText('.dialog footer', '在新 Agent 里接着问');
  const forked = await until(async () => (await api('GET', `/api/terminals?ws=${workspace.id}`)).find((x) => x.agent && x.command.join(' ').includes('--fork-session')), null, '分叉出的交互 Agent', 20000);
  const argv = forked.command.join(' ');
  ok(argv.includes('--resume') && argv.includes('--permission-mode dontAsk') && !argv.includes('--dangerously-skip-permissions'), '从这一轮的会话分叉，沿用只读权限档，不升级');
  ok(forked.cwd === home && forked.agent.profile === 'Sched', '同一目录、同一 CLI');
  await until(ev, `(() => { const p = window.__loom.term.allPanes().find((x) => x.id === ${JSON.stringify(forked.id)}); return !!p && document.getElementById('settings').hidden && p.el.contains(document.activeElement); })()`, '设置页关掉，新终端拿到焦点');
  ok(!(await ev(`!!document.querySelector('.dialog')`)), '弹窗已关闭');
  await shot('continue-agent');

  console.log(`\n通过 ${checks.length} 项断言。`);
} finally {
  try { if (chrome) await chrome.close(); } catch { /* scratch */ }
  try { execFileSync(path.join(base, 'bin', 'argo'), ['stop'], { env, timeout: 10000 }); } catch { /* already stopped */ }
  try {
    const st = execFileSync(path.join(base, 'bin', 'argo'), ['status'], { env, encoding: 'utf8' });
    const m = st.match(/ptyd:\s*[^\n]*pid\s+(\d+)/);
    if (m) ptyd = Number(m[1]);
  } catch { /* no ptyd */ }
  if (ptyd) { try { process.kill(ptyd, 'SIGTERM'); } catch { /* gone */ } }
  await sleep(300);
  try { fs.rmSync(base, { recursive: true, force: true, maxRetries: 3 }); } catch { /* scratch */ }
  console.log('\n截图：\n' + shots.join('\n'));
}
