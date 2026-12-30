#!/usr/bin/env node
// Real loomd/ptyd + browser E2E for Claude's terminal Yes/No menu in ChatUI.
import fs from 'node:fs';
import path from 'node:path';
import { execFileSync } from 'node:child_process';
import { createFixture } from './multihost-fixture.mjs';
import { loomdBinary, shotsDir } from './e2e-args.mjs';

const argv = process.argv.slice(2);
const out = shotsDir(argv, '/tmp/argo-claude-dialog');
fs.mkdirSync(out, { recursive: true });
const bin = loomdBinary(argv);
const fixture = createFixture({ binary: bin, out, prefix: 'argo-claude-dialog-' });
const { ok, wait, envFor, startHost, project, launchBrowser, openPage, cleanup, token } = fixture;
const host = envFor('local');
const cwd = path.join(host.work, 'sample');
let page;
const errors = [];

try {
  fs.mkdirSync(cwd, { recursive: true });
  execFileSync('git', ['init', '-q'], { cwd, env: host.env, stdio: 'pipe' });
  fs.writeFileSync(path.join(cwd, 'README.md'), '# Sample\n');
  execFileSync('git', ['add', '.'], { cwd, env: host.env, stdio: 'pipe' });
  execFileSync('git', ['-c', 'user.name=Fixture', '-c', 'user.email=test@example.org', 'commit', '-qm', 'init'], { cwd, env: host.env, stdio: 'pipe' });

  const sid = '82111111-2222-4333-8444-777777777777';
  const encodedCwd = cwd.replace(/[^\p{L}\p{N}]/gu, '-');
  const projDir = path.join(host.env.HOME, '.claude', 'projects', encodedCwd);
  fs.mkdirSync(projDir, { recursive: true });
  const now = new Date().toISOString();
  fs.writeFileSync(path.join(projDir, `${sid}.jsonl`), [
    JSON.stringify({ type: 'user', uuid: 'u1', sessionId: sid, cwd, timestamp: now, message: { role: 'user', content: '验证通过后帮我把当前分支推上去。' } }),
    JSON.stringify({ type: 'assistant', uuid: 'a1', parentUuid: 'u1', sessionId: sid, cwd, timestamp: now, message: { role: 'assistant', content: [{ type: 'text', text: '本地单测与隐私检查均已通过，准备推送当前分支 `feat/ui-polish` 到远端仓库。' }] } }),
  ].join('\n') + '\n');

  const binDir = path.join(host.env.HOME, '.local', 'bin');
  fs.mkdirSync(binDir, { recursive: true });
  host.env.PATH = `${binDir}:${host.env.PATH}`;
  const cliPath = path.join(binDir, 'claude');
  const multiCliPath = path.join(binDir, 'fake-claude-multi');
  fs.writeFileSync(multiCliPath, `#!/usr/bin/env python3\nLOOMD = ${JSON.stringify(bin)}\n` + String.raw`import json, os, pathlib, subprocess, sys, time, tty

args = sys.argv[1:]
if '--version' in args or '--help' in args or not os.isatty(0):
    print('2.1.332 (Claude Code)')
    sys.exit(0)
sid = '92111111-2222-4333-8444-888888888888'
for i, a in enumerate(args):
    if a == '--session-id' and i + 1 < len(args):
        sid = args[i + 1]

home = pathlib.Path(os.environ['HOME'])
cwd = os.getcwd()

def hook(payload):
    subprocess.run([LOOMD, 'hook'], input=json.dumps(payload).encode(), check=True)

tty.setraw(0)
hook({'hook_event_name': 'SessionStart', 'source': 'startup', 'session_id': sid, 'cwd': cwd})
hook({
    'hook_event_name': 'PreToolUse',
    'session_id': sid,
    'cwd': cwd,
    'tool_use_id': 'toolu_multi_ask',
    'tool_name': 'AskUserQuestion',
    'tool_input': {
        'questions': [
            {
                'header': '升级免密',
                'question': '采用哪种本地凭据方案？',
                'multiSelect': False,
                'options': [
                    {'label': '本地 0600 存储', 'description': '升级零弹窗'},
                    {'label': '保留旧钥匙串', 'description': '每次升级输密码'},
                ],
            },
            {
                'header': '版本收口',
                'question': '是否一并合入剩余切片？',
                'multiSelect': False,
                'options': [
                    {'label': '仅发当前项', 'description': '分批处理'},
                    {'label': '一并收口发布', 'description': '完整收敛'},
                ],
            },
        ],
    },
})

q1 = (
    '\x1b[2J\x1b[H'
    '❯ 请确认方案\r\n'
    '────────────────────────────────────────────────────ultracode─\r\n'
    '←  ☐ 升级免密  ☐ 版本收口  ✔ Submit  →\r\n\r\n'
    '采用哪种本地凭据方案？\r\n\r\n'
    '❯ 1. 本地 0600 存储\r\n'
    '     升级零弹窗\r\n'
    '  2. 保留旧钥匙串\r\n'
    '     每次升级输密码\r\n'
    '  3. Type something.\r\n'
    'Enter to select · Tab/Arrow keys to navigate · Esc to cancel'
)
sys.stdout.write(q1)
sys.stdout.flush()
(home / 'multi-q1-ready').write_text('1')

c1 = os.read(0, 16).decode('utf-8', 'replace')
# Real Ink drops multi-character chunks like "11"; require exact 1-char key.
if len(c1) != 1:
    (home / 'multi-error').write_text(f'q1 expected 1 char, got {c1!r}')
    time.sleep(30)
    sys.exit(1)

q2 = (
    '\x1b[2J\x1b[H'
    '❯ 请确认方案\r\n'
    '────────────────────────────────────────────────────ultracode─\r\n'
    '←  ☒ 升级免密  ☐ 版本收口  ✔ Submit  →\r\n\r\n'
    '是否一并合入剩余切片？\r\n\r\n'
    '❯ 1. 仅发当前项\r\n'
    '     分批处理\r\n'
    '  2. 一并收口发布\r\n'
    '     完整收敛\r\n'
    '  3. Type something.\r\n'
    'Enter to select · Tab/Arrow keys to navigate · Esc to cancel'
)
sys.stdout.write(q2)
sys.stdout.flush()
(home / 'multi-q2-ready').write_text(c1)

c2 = os.read(0, 16).decode('utf-8', 'replace')
if len(c2) != 1:
    (home / 'multi-error').write_text(f'q2 expected 1 char (never "21"), got {c2!r}')
    time.sleep(30)
    sys.exit(1)

review = (
    '\x1b[2J\x1b[H'
    '❯ 请确认方案\r\n'
    '────────────────────────────────────────────────────ultracode─\r\n'
    '←  ☒ 升级免密  ☒ 版本收口  ✔ Submit  →\r\n\r\n'
    'Review your answers\r\n\r\n'
    ' ● 采用哪种本地凭据方案？\r\n'
    '   → 本地 0600 存储\r\n'
    ' ● 是否一并合入剩余切片？\r\n'
    '   → 一并收口发布\r\n\r\n'
    'Ready to submit your answers?\r\n\r\n'
    '❯ 1. Submit answers\r\n'
    '  2. Cancel\r\n'
)
sys.stdout.write(review)
sys.stdout.flush()

c3 = os.read(0, 16).decode('utf-8', 'replace')
(home / 'multi-steps').write_text(f'{c1},{c2},{c3}')
sys.stdout.write('\x1b[2J\x1b[H● 已收到两项确认。\r\n')
sys.stdout.flush()
hook({'hook_event_name': 'PostToolUse', 'session_id': sid, 'cwd': cwd, 'tool_use_id': 'toolu_multi_ask', 'tool_name': 'AskUserQuestion'})

# Claude Code 2.1.358: distinct permission hooks can show identical visible
# command tails, warnings and choices. The first frame can precede the menu.
for n in (1, 2):
    tool = {'session_id': sid, 'cwd': cwd, 'tool_name': 'Bash', 'tool_input': {'command': f'echo script-{n}\necho finished'}}
    hook(dict(tool, hook_event_name='PreToolUse', tool_use_id=f'toolu_long_{n}'))
    hook(dict(tool, hook_event_name='PermissionRequest'))
    sys.stdout.write(
        '\x1b[2J\x1b[H'
        ' │ echo finished\r\n'
        '╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\r\n\r\n'
        ' │ Dangerous rm operation on possibly-empty variable path\r\n'
        ' ⚠ Claude Code will automatically block this request in 1:57\r\n\r\n'
        ' Do you want to proceed?\r\n'
        ' ❯ 1. Yes\r\n'
        '   2. No\r\n'
        ' ↑ 121 more lines\r\n'
        ' tab to amend · esc to cancel'
    )
    sys.stdout.flush()
    (home / f'permission-{n}').write_bytes(os.read(0, 16))
    sys.stdout.write('\x1b[2J\x1b[H● Rejected\r\n')
    sys.stdout.flush()
    hook(dict(tool, hook_event_name='PostToolUseFailure', tool_use_id=f'toolu_long_{n}', error='Rejected'))

hook({'hook_event_name': 'Stop', 'session_id': sid, 'cwd': cwd})
sys.stdout.write(
    '\x1b[2J\x1b[H'
    '● 已收到两项确认。\r\n'
    '────────────────────────────────────────────────────ultracode─\r\n'
    '❯ \r\n'
    '──────────────────────────────────────────────────────────────\x1b[1A\x1b[3G'
)
sys.stdout.flush()
time.sleep(30)
`, { mode: 0o755 });
  const cfgDir = path.join(host.env.XDG_CONFIG_HOME, 'loom');
  fs.mkdirSync(cfgDir, { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(cfgDir, 'config.json'), JSON.stringify({
    gateway: { listen: '127.0.0.1:0' },
    profiles: [{ name: 'MultiAskClaude', engine: 'claude', command: multiCliPath }],
  }), { mode: 0o600 });
  fs.writeFileSync(cliPath, String.raw`#!/usr/bin/env python3
import os, sys, tty, time, pathlib
if '--version' in sys.argv or '--help' in sys.argv:
    print('2.1.289 (Claude Code)')
    sys.exit(0)
home = pathlib.Path(os.environ['HOME'])
tty.setraw(0)
dialog = (
    '\x1b[2J\x1b[H'
    ' Bash(git push -u origin feat/ui-polish)\r\n'
    '╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\r\n'
    ' Do you want to proceed?\r\n'
    ' ❯ 1. Yes\r\n'
    '   2. Yes, and don\'t ask again for git push commands in this repo\r\n'
    '   3. No\r\n'
    '\r\n'
    ' Esc to cancel · Tab to amend'
)
sys.stdout.write(dialog)
sys.stdout.flush()
(home / 'claude-ready').write_text('1')
ch = os.read(0, 16)
(home / 'claude-choice').write_bytes(ch)
idle = (
    '\x1b[2J\x1b[H'
    '● 已完成分支推送。\r\n'
    '────────────────────────────────────────────────────────\r\n'
    '❯ \r\n'
    '────────────────────────────────────────────────────────\x1b[1A\x1b[3G'
)
sys.stdout.write(idle)
sys.stdout.flush()
time.sleep(30)
`, { mode: 0o755 });

  host.token = token('d');
  await startHost(host, { local: true });
  const { workspace, terminal } = await project(host, 'Atlas', cwd, { terminal: true });

  await fetch(`${host.base}/api/terminals/${terminal.id}/input`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${host.token}`, 'Content-Type': 'application/json' },
    body: JSON.stringify({ data: `${cliPath} --session-id ${sid}\n` }),
  });
  await wait(() => fs.existsSync(path.join(host.env.HOME, 'claude-ready')), 'claude dialog rendered on PTY');

  page = await openPage(await launchBrowser());
  page.on('Runtime.exceptionThrown', ({ exceptionDetails: d }) => errors.push(d.exception?.description || d.text));
  for (const domain of ['Runtime', 'Page']) await page.send(`${domain}.enable`);
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1360, height: 860, deviceScaleFactor: 2, mobile: false });
  await page.send('Page.navigate', { url: `${host.base}/?t=${host.token}` });
  const ev = (s) => page.evaluate(s);
  const until = (s, label) => wait(() => ev(s), label);

  await until(`document.documentElement?.dataset?.ready === '1'`, 'page ready');
  await ev(`__loom.switchWorkspace(${JSON.stringify(workspace.id)})`);
  await ev(`(() => { if (__loom.app.settings.workspaceMode !== 'session') __loom.bus.emit('run', 'toggleWorkspaceMode'); })()`);
  await until(`!!document.querySelector('.chat-question[data-kind="screen-dialog"]')`, 'ChatUI shows Claude Yes/No screen dialog card');

  const cardState = await ev(`(() => {
    const card = document.querySelector('.chat-question[data-kind="screen-dialog"]');
    const opts = [...card.querySelectorAll('[data-ask-role="opt"]')].map(b => b.textContent.trim());
    return {
      prompt: card.querySelector('[data-ask-role="prompt"]')?.textContent?.trim(),
      detail: card.querySelector('.chat-ask-detail')?.textContent?.trim(),
      opts,
      hasEsc: !!card.querySelector('[data-ask-role="esc"]'),
    };
  })()`);
  ok(cardState.prompt === 'Do you want to proceed?', `prompt rendered: ${cardState.prompt}`);
  ok(cardState.detail?.includes('git push -u origin feat/ui-polish'), `command detail rendered: ${cardState.detail}`);
  ok(cardState.opts.length === 3 && cardState.opts[0] === 'Yes' && cardState.opts[2] === 'No' && cardState.hasEsc, `options rendered: ${JSON.stringify(cardState.opts)}`);

  const shot = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(out, '01-claude-yes-no-chatui.png'), Buffer.from(shot.data, 'base64'));

  await ev(`document.querySelector('.chat-question [data-ask-role="opt"]').click()`);
  await wait(() => fs.existsSync(path.join(host.env.HOME, 'claude-choice')), 'PTY received choice');
  const received = fs.readFileSync(path.join(host.env.HOME, 'claude-choice'), 'utf8');
  ok(received === '1', `clicking Yes sent exact digit '1', got ${JSON.stringify(received)}`);

  await until(`!document.querySelector('.chat-question')`, 'dialog card dismissed after terminal returned to idle prompt');

  // Part 2: Managed Claude 2-question AskUserQuestion (verifies Q1 -> Q2 tab
  // transition without hooks and 2-step separate PTY writes on final Review submit).
  const launched = await ev(`__loom.term.newAgent('MultiAskClaude', ${JSON.stringify(cwd)})`);
  ok(!!launched?.id, `managed MultiAskClaude launched (${launched?.id})`);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(launched.id)})`);
  await wait(() => fs.existsSync(path.join(host.env.HOME, 'multi-q1-ready')), 'managed Q1 rendered on PTY');

  await until(`document.querySelector('.chat-question .chat-ask-step')?.textContent?.trim() === '第 1/2 题'`, 'ChatUI renders Q1 step badge');
  const q1Opts = await ev(`[...document.querySelectorAll('.chat-question [data-ask-role="opt"]')].map(b => b.textContent.trim())`);
  ok(q1Opts.length === 2 && q1Opts[0] === '本地 0600 存储', `Q1 options rendered: ${JSON.stringify(q1Opts)}`);

  await ev(`document.querySelectorAll('.chat-question [data-ask-role="opt"]')[0].click()`);
  await wait(() => fs.existsSync(path.join(host.env.HOME, 'multi-q2-ready')), 'PTY received Q1 answer and rendered Q2');
  await until(`document.querySelector('.chat-question .chat-ask-step')?.textContent?.trim() === '第 2/2 题'`, 'ChatUI advances to Q2 without stalling');

  const q2Opts = await ev(`[...document.querySelectorAll('.chat-question [data-ask-role="opt"]')].map(b => b.textContent.trim())`);
  ok(q2Opts.length === 2 && q2Opts[1] === '一并收口发布', `Q2 options rendered: ${JSON.stringify(q2Opts)}`);
  await ev(`document.querySelectorAll('.chat-question [data-ask-role="opt"]')[1].click()`);

  await wait(() => fs.existsSync(path.join(host.env.HOME, 'multi-steps')) || fs.existsSync(path.join(host.env.HOME, 'multi-error')), 'PTY completed final answer + Review submit');
  ok(!fs.existsSync(path.join(host.env.HOME, 'multi-error')), `no multi-byte Ink chunk error (${fs.existsSync(path.join(host.env.HOME, 'multi-error')) ? fs.readFileSync(path.join(host.env.HOME, 'multi-error'), 'utf8') : 'clean'})`);
  const steps = fs.readFileSync(path.join(host.env.HOME, 'multi-steps'), 'utf8');
  ok(steps === '1,2,1', `separate PTY writes for Q1 ('1'), Q2 ('2'), and Review submit ('1'): got ${JSON.stringify(steps)}`);

  // Part 3: Back-to-back managed Bash permissions with the same visible menu.
  for (const n of [1, 2]) {
    const selector = '.chat-question[data-kind="permission-dialog"]';
    await until(`document.querySelector('${selector}')?.textContent.includes('script-${n}')`, `ChatUI shows permission ${n}`);
    const state = await ev(`(() => {
      const card = document.querySelector('${selector}');
      const buttons = [...card.querySelectorAll('[data-ask-role="opt"]')];
      return { text: card.textContent, options: buttons.map(b => b.textContent.trim()) };
    })()`);
    ok(state.text.includes('Dangerous rm operation') && state.text.includes('121 行'), 'shows risk and hidden line count');
    ok(state.options.join('|') === 'Yes|No', `permission ${n} options: ${JSON.stringify(state.options)}`);
    await ev(`document.querySelectorAll('${selector} [data-ask-role="opt"]')[1].click()`);
    const receipt = path.join(host.env.HOME, `permission-${n}`);
    await wait(() => fs.existsSync(receipt), `PTY received permission ${n}`);
    ok(fs.readFileSync(receipt, 'utf8') === '2', `permission ${n} sent just the No key`);
  }
  await until(`!document.querySelector('.chat-question')`, 'managed permission card dismissed after Stop');
  ok(errors.length === 0, `zero runtime exceptions (${errors.join('; ')})`);
  console.log('PASS e2e-chat-claude-dialog');
} finally {
  await cleanup();
}
