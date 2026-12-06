#!/usr/bin/env node
// T17 / U150: an Agent user-message mark scrolls the original terminal to the
// prompt's rendered line. Real loomd + ptyd + fake CLIs (one Claude-style TUI,
// one Codex-style TUI), in a private HOME/XDG, on Chromium and Playwright
// WebKit (the Mac shell's engine). No model call.
//
//   node web/dev/e2e-agent-rail-real.mjs [--engine chromium|webkit|both]
//                                        [--loomd <path>] [--shots <dir>] [--keep]
//
// The fake Claude TUI prints `❯ prompt`, the fake Codex TUI prints `› prompt`;
// both write the native transcript user records the rail indexes. Coverage:
// several marks land on their own rendered lines, wrapped and mixed
// Chinese/English prompts, two identical prompts stay distinct (bottom-to-
// bottom order), an ancient prompt trimmed out of the 5,000-row scrollback
// reports "no longer in the scrollback" without scrolling, and a width change
// (reflow) still lands on the prompt's new first row. FT29-03: the Codex pane
// head shows the last check (✗ go test), a click scrolls to its
// `• Failed (exit 1) go test ./x` line, and an edit after it is counted.
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { loomdBinary, trackTestEnv, recordOwned, stopOwned } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { MATCH_PREFIX } from '../js/agentrail-model.js';
import { provideRipgrep, safePath } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const engineArg = argv.includes('--both') ? 'both' : opt('--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['webkit', 'chromium'] : [engineArg];
if (!ENGINES.every((e) => e === 'webkit' || e === 'chromium')) throw Error(`--engine 需要 webkit|chromium|both，收到 ${engineArg}`);
const SHOTS = path.resolve(opt('--shots', fs.mkdtempSync(path.join(os.tmpdir(), 'loom-agent-rail-real-shots-'))));
fs.mkdirSync(SHOTS, { recursive: true });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// One fake Claude TUI. It writes the transcript records Claude Code writes
// (so the rail has genuine native user turns) and renders each prompt with the
// real `❯ ` pointer. It waits for the page to fit the pane, then reads the
// actual PTY columns and pre-wraps the long Chinese message itself (Ink does
// not set xterm's isWrapped bit). A composer draft stays under the cursor, and
// stdin is logged so the test can prove rail clicks/Enter send no input.
const FAKE_CLAUDE = `#!/bin/sh
SID=""
while [ $# -gt 0 ]; do
  case "$1" in --session-id) SID="$2"; shift ;; esac
  shift
done
[ -n "$SID" ] || SID=$(cat /proc/sys/kernel/random/uuid)
P="$HOME/.claude/projects/$(printf %s "$PWD" | sed 's/[^A-Za-z0-9]/-/g')"
mkdir -p "$P"
T="$P/$SID.jsonl"
now() { date -u +%Y-%m-%dT%H:%M:%S.000Z; }
user() { printf '{"type":"user","sessionId":"%s","cwd":"%s","timestamp":"%s","uuid":"%s","message":{"role":"user","content":"%s"}}\\n' "$SID" "$PWD" "$(now)" "$2" "$3" >> "$T"; }
multi() { printf '{"type":"user","sessionId":"%s","cwd":"%s","timestamp":"%s","uuid":"%s","message":{"role":"user","content":"%s\\\\n%s"}}\\n' "$SID" "$PWD" "$(now)" "$2" "$3" "$4" >> "$T"; }
prompt() { user "$SID" "$2" "$3"; printf '❯ %s\\r\\n' "$3"; printf '%s\\r\\n' "$4"; }
# The test writes the pane's real columns after it has fitted the terminal;
# a fixed sleep would race the page's resize to 100 -> fitted width.
while [ ! -f "$HOME/rail-cols-target" ]; do sleep 0.1; done
COLS=$(cat "$HOME/rail-cols-target")
[ -n "$COLS" ] || COLS=80
printf 'COLS=%s\\n' "$COLS" > "$HOME/rail-cols.log"
# Any byte the rail accidentally sends becomes visible immediately.
stty -icanon -echo 2>/dev/null || true
exec 3<&0
cat <&3 > "$HOME/rail-input.log" &
# Triggered later: first fill the scrollback to its cap, then write again so
# the second batch can only be detected through writeSeq.
( while [ ! -e "$HOME/rail-more-output" ]; do sleep 0.1; done
  count=$(cat "$HOME/rail-more-output")
  i=0
  while [ "$i" -lt "$count" ]; do printf 'PRE-FULL-WRITE-%03d 填满回滚\\r\\n' "$i"; i=$((i+1)); done
  while [ ! -e "$HOME/rail-more-output-2" ]; do sleep 0.1; done
  i=0
  while [ "$i" -lt 20 ]; do printf 'POST-FULL-WRITE-%03d 后续输出\\r\\n' "$i"; i=$((i+1)); done ) &
ANCIENT='ANCIENT 会被回滚裁掉的消息'
FIRST='first 可点击的消息'
MIXED='mixed 中文 and English 混排，请确认 token 和 100% 都正确。'
LONG="LONGWRAP 这是一条很长的用户消息，包含中英文 mixed content，用来验证自动换行后的定位。"
i=0
while [ "$i" -lt 30 ]; do LONG="$LONG word$i"; i=$((i+1)); done
MULTI1='MULTI 修复这个'
MULTI2='LOGDATA 第二行日志，不属于第一行'
CONTINUE='继续'
CONTINUE_LONG='继续做下一个任务'
DUP='duplicate 重复的消息'
EXTRA1='extra one 普通消息'
EXTRA2='extra two 普通消息'
# First rendered line keeps Claude's one-column right margin and holds fewer
# than 40 code points, so locating it requires joining the indented continuations.
LIMIT=$((COLS-2))
HALF=$((LIMIT/2))
CJK=''
i=0
while [ "$i" -lt "$HALF" ]; do CJK="$CJK"中; i=$((i+1)); done
i=0
while [ "$i" -lt 30 ]; do CJK="$CJK"继续填充; i=$((i+1)); done
# A two-line prompt whose first line pre-wraps at the pane width (with the
# one-column right margin). The second hard line below must not be appended to
# the first line's match text.
WRAP1=''
i=0
while [ "$i" -lt "$HALF" ]; do WRAP1="$WRAP1"中; i=$((i+1)); done
WRAP1="$WRAP1"继续
WRAP2='消息第二行内容'
printf '\\033[2J\\033[H✻ Fake Claude Code\\r\\n\\r\\n'
prompt "$SID" u-ancient "$ANCIENT" 'ANCIENT-REPLY'
i=0
while [ "$i" -lt 5200 ]; do
  printf 'ANCIENT-FILL-%05d 历史输出 padding\\r\\n' "$i"
  i=$((i+1))
done
prompt "$SID" u-first "$FIRST" 'ASSIST-FIRST'
prompt "$SID" u-mixed "$MIXED" 'ASSIST-MIXED'
prompt "$SID" u-long "$LONG" 'ASSIST-LONG'
user "$SID" u-cjk "$CJK"
python3 "$RAIL_WRAP" "$COLS" "$CJK"; printf '\\r\\nASSIST-CJK\\r\\n'
multi "$SID" u-wrapped-multi "$WRAP1" "$WRAP2"
python3 "$RAIL_WRAP" "$COLS" "$WRAP1"
printf '\\r\\n  %s\\r\\nASSIST-WRAPPED-MULTI\\r\\n' "$WRAP2"
multi "$SID" u-multi "$MULTI1" "$MULTI2"
printf '❯ %s\\r\\n%s\\r\\nASSIST-MULTI\\r\\n' "$MULTI1" "$MULTI2"
prompt "$SID" u-continue "$CONTINUE" 'ASSIST-CONTINUE 我继续处理'
prompt "$SID" u-continue-long "$CONTINUE_LONG" 'ASSIST-CONTINUE-LONG'
prompt "$SID" u-dup1 "$DUP" 'DUP-REPLY-ONE'
prompt "$SID" u-dup2 "$DUP" 'DUP-REPLY-TWO'
prompt "$SID" u-extra1 "$EXTRA1" 'ASSIST-EXTRA1'
prompt "$SID" u-extra2 "$EXTRA2" 'ASSIST-EXTRA2'
# The composer draft, with a footer drawn below it and the cursor restored to
# the draft line (Claude/Codex both keep status/footer rows under the input).
printf '\\r\\n\\r\\n? for shortcuts\\033[1A\\r'
printf '❯ 继续做下一个任务'
while [ ! -f "$HOME/claude-bg-start" ]; do sleep 0.1; done
printf '{"type":"assistant","timestamp":"%s","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"bg-call","name":"Bash","input":{"command":"sleep 100","run_in_background":true}}]}}\\n' "$(now)" >> "$T"
printf '{"type":"user","timestamp":"%s","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"bg-call","content":"Running in background"}]},"toolUseResult":{"backgroundTaskId":"bg-test"}}\\n' "$(now)" >> "$T"
while [ ! -f "$HOME/claude-bg-done" ]; do sleep 0.1; done
printf '{"type":"assistant","timestamp":"%s","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Background task started"}]}}\\n' "$(now)" >> "$T"
exec sleep 600
`;

// One fake Codex TUI. It opens a root rollout transcript (held open so ptyd's
// process detection can bind it) and renders the Codex style `› prompt`.
const FAKE_CODEX = `#!/bin/sh
ID=$(cat /proc/sys/kernel/random/uuid)
D="$HOME/.codex/sessions/2026/11/03"
mkdir -p "$D"
T="$D/rollout-$ID.jsonl"
exec 3>>"$T"
now() { date -u +%Y-%m-%dT%H:%M:%S.%3NZ; }
user() { printf '{"timestamp":"%s","type":"response_item","payload":{"type":"message","role":"user","id":"%s","content":[{"type":"input_text","text":"%s"}]}}\\n' "$(now)" "$2" "$3" >&3; }
C1='codex first 用户消息'
C2='codex mixed 中文 and English'
C3='继续'
C4='继续做下一个任务'
printf '{"timestamp":"%s","type":"session_meta","payload":{"id":"%s","cwd":"%s"}}\\n' "$(now)" "$ID" "$PWD" >&3
printf '\\033[2J\\033[H⌨ Fake Codex\\r\\n\\r\\n'
printf '› %s\\r\\nCODEX-REPLY-ONE\\r\\n' "$C1"; user "" u-codex-1 "$C1"
printf '› %s\\r\\nCODEX-REPLY-TWO\\r\\n' "$C2"; user "" u-codex-2 "$C2"
printf '› %s\\r\\nCODEX-CONTINUE 我继续处理\\r\\n' "$C3"; user "" u-codex-3 "$C3"
printf '› %s\\r\\nCODEX-CONTINUE-LONG\\r\\n' "$C4"; user "" u-codex-4 "$C4"
# FT29-03: a failed check rendered the way Codex 0.163 renders it, its rollout
# record, then an edit after it.
while [ ! -f "$HOME/codex-check" ]; do sleep 0.1; done
printf '• Failed (exit 1) go test ./x\r\n  └ FAIL x 0.01s\r\n'
printf '{"timestamp":"%s","type":"event_msg","payload":{"type":"item_completed","thread_id":"%s","item":{"type":"CommandExecution","id":"exec-1","command":["/bin/bash","-lc","go test ./x"],"status":"failed","aggregated_output":"FAIL x","exit_code":1}}}\n' "$(now)" "$ID" >&3
i=0
while [ "$i" -lt 120 ]; do printf 'CODEX-AFTER-CHECK-%03d\r\n' "$i"; i=$((i+1)); done
while [ ! -f "$HOME/codex-edit" ]; do sleep 0.1; done
printf '{"timestamp":"%s","type":"event_msg","payload":{"type":"item_completed","thread_id":"%s","item":{"type":"FileChange","id":"fc-1","status":"completed","changes":{"%s/x.go":{"type":"update","unified_diff":"@@ -1 +1 @@ -a +b"}}}}}\n' "$(now)" "$ID" "$PWD" >&3
# OR-002: wait for the test, so the page has already observed this Agent; a
# turn that ends with task_complete{error} is a failure, not 「完成了」.
while [ ! -f "$HOME/codex-fail" ]; do sleep 0.1; done
printf '{"timestamp":"%s","type":"event_msg","payload":{"type":"task_started","turn_id":"t-fail"}}\\n' "$(now)" >&3
printf '{"timestamp":"%s","type":"event_msg","payload":{"type":"task_complete","last_agent_message":null,"error":{"message":"You have hit your usage limit. Try again later.","codex_error_info":"usage_limit_exceeded"}}}\\n' "$(now)" >&3
exec sleep 600
`;

// The private environment. Every child (loomd, ptyd, the fake CLIs, the
// browser) carries the run marker so nothing can touch live Loom state.
const base = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-agent-rail-real-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
const claudeCwd = path.join(HOME, 'claude-case');
const codexCwd = path.join(HOME, 'codex-case');
for (const d of [HOME, BIN, claudeCwd, codexCwd, path.join(base, 'state'), path.join(base, 'config', 'loom'), path.join(base, 'cache'), path.join(base, 'data'), path.join(base, 'run')]) {
  fs.mkdirSync(d, { recursive: true, mode: 0o700 });
}
const env = { ...process.env };
for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|VSCODE_|CLAUDE_CONFIG_DIR|CODEX_HOME)/.test(k) || /proxy/i.test(k)) delete env[k];
const RAIL_WRAP = `#!/usr/bin/env python3
import sys, unicodedata
cols = int(sys.argv[1])
text = sys.argv[2]
first, cont = '❯ ', '  '
def cw(ch):
    return 2 if unicodedata.east_asian_width(ch) in 'WF' else 1
def width(s):
    return sum(cw(c) for c in s)
lines, prefix, cur, used = [], first, '', 0
for ch in text:
    step = cw(ch)
    if cur and width(prefix) + used + step > cols - 1: # Claude keeps one right-margin column
        lines.append(prefix + cur)
        prefix, cur, used = cont, '', 0
    cur += ch
    used += step
if cur:
    lines.append(prefix + cur)
sys.stdout.write('\\r\\n'.join(lines))
`;
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'),
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN), SHELL: '/bin/sh',
  RAIL_WRAP: path.join(BIN, 'railwrap.py'),
});
fs.writeFileSync(path.join(BIN, 'railwrap.py'), RAIL_WRAP, { mode: 0o755 });
fs.writeFileSync(path.join(BIN, 'fakecc'), FAKE_CLAUDE, { mode: 0o755 });
fs.writeFileSync(path.join(BIN, 'fakecx'), FAKE_CODEX, { mode: 0o755 });
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [
    { name: 'FakeClaude', engine: 'claude', command: 'fakecc' },
    { name: 'FakeCodex', engine: 'codex', command: 'fakecx' },
  ],
}), { mode: 0o600 });
provideRipgrep(HOME);
// Optional editor dependencies are outside this scenario; fail downloads locally.
Object.assign(env, { HTTP_PROXY: 'http://127.0.0.1:1', HTTPS_PROXY: 'http://127.0.0.1:1', NO_PROXY: '127.0.0.1,localhost,::1' });
trackTestEnv(env);

const bin = loomdBinary(argv, BIN);
const port = await freePort();
const serverLog = fs.openSync(path.join(base, 'server.log'), 'w');
const serve = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', serverLog, serverLog] });
const owned = new Map();
let token = '', auth = null, ws = null;

async function until(fn, what, timeout = 30000) {
  const deadline = Date.now() + timeout;
  let last;
  while (Date.now() < deadline) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)}）`);
}
const api = async (method, p, body) => {
  const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
};

async function loadPlaywright() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  for (const c of candidates) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw new Error(`找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ') || '无'}）`);
}

async function launchEngine(pw, engine) {
  if (engine === 'webkit') {
    try { return await pw.webkit.launch({ headless: true, timeout: 60000 }); }
    catch (e) { throw new Error('WebKit 环境不可用：' + e.message.split('\n')[0]); }
  }
  const home = process.env.HOME || os.homedir();
  const chrome = process.env.LOOM_CHROME || [
    path.join(home, '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell'),
    path.join(home, '.cache/ms-playwright/chromium-1248/chrome-linux64/chrome'),
  ].find((c) => fs.existsSync(c));
  if (!chrome) throw new Error('LOOM_CHROME 没有指向 Chromium 可执行文件');
  return pw.chromium.launch({ executablePath: chrome, headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
}

let failed = null;
const results = [];
const engineCounts = {};
const errors = [];
let step = 0;
function ok(cond, msg) {
  if (!cond) throw new Error('断言失败：' + msg);
  results.push(msg);
  console.log('  ✓', msg);
}

// Locate state for one turn after a click: the row the rail used, the text on
// that row and on the following wrapped rows, and the pane's own viewport.
async function clickTurn(page, termId, nativeId) {
  // A viewport resize may preserve cols at the pane's minimum while rows
  // still change on the next fit. Click only after both dimensions match
  // the measured host and the PTY; otherwise that fit supersedes the jump.
  await until(async () => {
    const grid = await page.evaluate(id => {
      const p = __loom.term.paneOf(id);
      if (!p?.opened || p.syncing || !p.host.offsetWidth || !p.host.offsetHeight) return null;
      const proposed = p.fit.proposeDimensions();
      return proposed && p.term.cols === proposed.cols && p.term.rows === proposed.rows ? proposed : null;
    }, termId);
    if (!grid) return false;
    const pty = await api('GET', `/api/terminals/${termId}`);
    return grid.cols === pty.cols && grid.rows === pty.rows;
  }, '消息定位前的窗格测量、xterm 和 PTY 行列一致');
  const tick = await page.evaluate(`(() => {
    const p = __loom.term.paneOf(${JSON.stringify(termId)}), r = p?.rail;
    if (!r) return null;
    const i = r.turns.findIndex((t) => t.nativeId === ${JSON.stringify(nativeId)});
    if (i < 0) return null;
    r.windowStart = Math.max(0, Math.min(Math.max(0, r.turns.length - r.cap), i - Math.floor(r.cap / 2)));
    r.renderTicks();
    const b = r.tickEls.get(i)?.getBoundingClientRect();
    return b ? { x: b.left + b.width / 2, y: b.top + b.height / 2 } : null;
  })()`);
  if (!tick) throw new Error(`rail 里找不到 ${nativeId}`);
  await page.mouse.move(tick.x, tick.y);
  const hit = await page.evaluate(({ x, y }) => document.elementFromPoint(x, y)?.closest('.agent-rail-tick')?.dataset.nativeId || null, tick);
  if (hit !== nativeId) throw new Error(`消息刻度中心必须命中自己的原生消息：${nativeId} → ${hit}`);
  await page.mouse.click(tick.x, tick.y);
  await until(() => page.evaluate(({ termId, nativeId }) => {
    const p = __loom.term.paneOf(termId), r = p.rail, b = p.term.buffer.active;
    const row = r.locate(r.turns.findIndex(t => t.nativeId === nativeId));
    return row === null ? r.status.textContent.includes('不在终端的回滚记录中')
      : r.status.textContent.includes('已跳到') && row >= b.viewportY && row < b.viewportY + p.term.rows && !!p.el.querySelector('.agent-rail-hit');
  }, { termId, nativeId }), '原生消息点击完成：定位行可见并高亮，或明确不在回滚中');
  return page.evaluate(`(() => {
    const p = __loom.term.paneOf(${JSON.stringify(termId)}), r = p.rail, b = p.term.buffer.active;
    const i = r.turns.findIndex((t) => t.nativeId === ${JSON.stringify(nativeId)});
    const row = i < 0 ? null : r.locate(i);
    let line = '', y = row;
    if (row !== null) {
      line = b.getLine(row)?.translateToString(true) || '';
      for (y = row + 1; y < b.length && b.getLine(y)?.isWrapped; y++) line += b.getLine(y)?.translateToString(true) || '';
    }
    // The default files panel makes this pane narrow. The reply is one
    // logical line even when xterm wraps its final Chinese character.
    let nextText = row === null ? '' : (b.getLine(y)?.translateToString(true) || '');
    if (row !== null) for (let n = y + 1; n < b.length && b.getLine(n)?.isWrapped; n++) nextText += b.getLine(n)?.translateToString(true) || '';
    return { row, viewportY: b.viewportY, rows: p.term.rows, cols: p.term.cols, type: b.type, length: b.length, baseY: b.baseY,
      rowText: row === null ? '' : (b.getLine(row)?.translateToString(true) || ''),
      lineText: line,
      nextText,
      status: r.status.textContent,
      act: r.preview.querySelector('.act')?.textContent || '',
      hits: document.querySelectorAll('.xterm-decoration.agent-rail-hit').length,
      panes: document.querySelectorAll('.agent-session-pane').length,
      focus: document.activeElement === p.term.textarea };
  })()`);
}

async function runEngine(pw, engine) {
  console.log(`\n===== ${engine} =====`);
  const start = results.length;
  // Each engine launches its own fake Claude; give it fresh handshake/trigger
  // files so the previous engine's process cannot satisfy them early.
  for (const f of ['rail-cols-target', 'rail-cols.log', 'rail-input.log', 'rail-more-output', 'rail-more-output-2', 'codex-check', 'codex-edit', 'codex-fail', 'claude-bg-start', 'claude-bg-done']) {
    fs.rmSync(path.join(HOME, f), { force: true });
  }
  const browser = await launchEngine(pw, engine);
  const context = await browser.newContext({ viewport: { width: 720, height: 900 }, deviceScaleFactor: 1 });
  const page = await context.newPage();
  page.on('pageerror', (e) => errors.push(`${engine}: ${e.stack || e.message}`));
  page.on('console', (m) => {
    if (m.type() === 'error' && !/WebSocket connection .* failed: WebSocket is closed before the connection is established/.test(m.text())) {
      errors.push(`${engine} console: ${m.text()}`);
    }
  });
  const ev = (js) => page.evaluate(js);
  const shot = async (name) => {
    const file = path.join(SHOTS, `${engine}-${String(++step).padStart(2, '0')}-${name}.png`);
    await page.screenshot({ path: file });
    console.log('  📷', file);
  };
  try {
    await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`, { waitUntil: 'load' });
    await until(() => ev(`document.documentElement?.dataset.ready === '1'`), '页面就绪', 40000);
    if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, null, { focus: true })`);
    await until(() => ev(`__loom.app.wsId === ${JSON.stringify(ws.id)}`), '测试工作区');

    const claude = await ev(`(async () => { const i = await __loom.term.newAgent('FakeClaude', ${JSON.stringify(claudeCwd)}); return { id: i.id, run: i.agent?.run }; })()`);
    const codex = await ev(`(async () => { const i = await __loom.term.newAgent('FakeCodex', ${JSON.stringify(codexCwd)}); return { id: i.id, run: i.agent?.run }; })()`);
    if (!claude?.id || !codex?.id) throw new Error('newAgent 没有返回终端');
    // Codex was the last tab opened; let its rail load while it is still the
    // visible pane, then switch to Claude for the narrow-pane handshake.
    await until(() => ev(`__loom.term.paneOf(${JSON.stringify(codex.id)})?.rail?.turns.length === 4`), 'Codex rail 读到四条原生用户消息', 30000);
    await ev(`__loom.term.focusTerminal(${JSON.stringify(claude.id)})`);
    await until(() => ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(claude.id)}); return !!p?.opened && !p.syncing && p.term?.cols > 0 && p.term.cols <= 80; })()`), 'Claude 终端已按窗格 fit 到 ≤80 列');
    await sleep(300);
    const paneCols = await ev(`__loom.term.paneOf(${JSON.stringify(claude.id)}).term.cols`);
    fs.writeFileSync(path.join(HOME, 'rail-cols-target'), String(paneCols));
    await until(() => ev(`!!__loom.term.paneOf(${JSON.stringify(claude.id)})?.rail`), 'Claude rail 挂载');
    await ev(`__loom.term.focusTerminal(${JSON.stringify(claude.id)})`);
    await until(() => ev(`document.activeElement === __loom.term.paneOf(${JSON.stringify(claude.id)}).term.textarea`), 'Claude 终端获得焦点');
    // Wait for the scrollback to be complete and for the ancient prompt to be
    // trimmed out of it, not merely for the transcript to list six turns.
    await until(() => ev(`(() => {
      const p = __loom.term.paneOf(${JSON.stringify(claude.id)}), b = p.term.buffer.active;
      let ancient = false, tail = '';
      for (let y = 0; y < b.length; y++) { const s = b.getLine(y)?.translateToString(true) || ''; if (s.includes('ANCIENT 会被回滚裁掉')) ancient = true; }
      for (let y = Math.max(0, b.length - 30); y < b.length; y++) tail += b.getLine(y)?.translateToString(true) || '\\n';
      return b.length > 5000 && !ancient && tail.includes('ASSIST-EXTRA2') && p.rail.turns.length === 13 && p.rail.el.dataset.state === 'available';
    })()`), 'Claude 回滚已包含全部消息且裁掉了最早一条', 60000);
    ok(await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(claude.id)}), r = p.rail; return r.turns.map((t) => t.nativeId).join(',') === 'u-ancient,u-first,u-mixed,u-long,u-cjk,u-wrapped-multi,u-multi,u-continue,u-continue-long,u-dup1,u-dup2,u-extra1,u-extra2'; })()`), 'rail 按原生顺序列出 13 条真实用户消息');
    await shot('claude-rail');

    console.log('1. 多条消息：点击各自落到自己的渲染行');
    const first = await clickTurn(page, claude.id, 'u-first');
    ok(first.row !== null && first.rowText.includes('first 可点击的消息') && first.nextText.includes('ASSIST-FIRST'), '普通消息落到自己的 `❯ prompt` 行');
    ok(first.row >= first.viewportY && first.row < first.viewportY + first.rows, '落点就在同一个终端的可视区内：' + JSON.stringify(first));
    ok(first.hits >= 1 && first.panes === 0 && first.focus, '跳转高亮该行、不打开 history、不抢输入焦点');
    ok(first.status.includes('已跳到'), '状态播报已跳到终端位置');
    const appearance = await ev('__loom.app.settings.uiAppearance');
    for (const mode of ['light', 'dark']) {
      await page.evaluate(async (mode) => {
        __loom.app.settings.uiAppearance = mode;
        (await import('/js/appearance.js')).applyAppearance(false);
        await new Promise(done => requestAnimationFrame(done));
      }, mode);
      await shot(`rail-${mode}`);
    }
    await page.evaluate(async (mode) => {
      __loom.app.settings.uiAppearance = mode;
      (await import('/js/appearance.js')).applyAppearance(false);
    }, appearance);


    const mixed = await clickTurn(page, claude.id, 'u-mixed');
    ok(mixed.rowText.includes('mixed 中文 and English') && mixed.nextText.includes('ASSIST-MIXED'), '中英文混排消息落到自己的行');

    console.log('2. 窄窗格：TUI 自己预换行的长中文消息按续行拼接定位');
    const cjkInfo = await ev(`(async () => {
      const m = await import('/js/agentrail-model.js');
      const p = __loom.term.paneOf(${JSON.stringify(claude.id)}), r = p.rail, b = p.term.buffer.active;
      const i = r.turns.findIndex((t) => t.nativeId === 'u-cjk');
      const row = i < 0 ? null : r.locate(i);
      const key = i < 0 ? '' : m.matchKey(r.turns[i].text);
      const first = m.matchText(row === null ? '' : (b.getLine(row)?.translateToString(true) || ''));
      return { row, cols: p.term.cols, keyLen: [...key].length, firstStartsWith: first.startsWith(key) };
    })()`);
    ok(cjkInfo.cols <= 80 && cjkInfo.row !== null, `≤80 列（实际 ${cjkInfo.cols}）下长中文消息仍能定位`);
    ok(cjkInfo.keyLen === MATCH_PREFIX && !cjkInfo.firstStartsWith, '首行只写到右边缘、装不下 40 字 key：命中依赖缩进续行拼接');
    const cjk = await clickTurn(page, claude.id, 'u-cjk');
    ok(cjk.row === cjkInfo.row && cjk.rowText.trimStart().startsWith('❯ 中') && cjk.hits >= 1, '点击长中文消息滚到它预换行后的首行并高亮');

    console.log('2a. 多行消息：首行在窄窗格预换行，第二行不得拼入');
    const wrappedMulti = await clickTurn(page, claude.id, 'u-wrapped-multi');
    ok(wrappedMulti.row !== null && wrappedMulti.rowText.trimStart().startsWith('❯ 中') && wrappedMulti.hits >= 1,
      '第一行预换行的两行消息仍能命中，且没有把第二行拼进短 key 的比较');

    console.log('2d. 助手输出重复同一短词时，只认用户消息行');
    const cont = await clickTurn(page, claude.id, 'u-continue');
    ok(cont.rowText.trimStart() === '❯ 继续' && cont.nextText.includes('我继续处理'), '「继续」跳到用户消息行，不跳到回复里的“我继续处理”：' + JSON.stringify(cont));
    ok(cont.row !== null && cont.hits >= 1, '短消息命中后仍正常滚动并高亮');

    console.log('2e. 短 key / 输入框草稿：不跳别的用户消息，也不跳 composer');
    const draftState = await ev(`(() => {
      const p = __loom.term.paneOf(${JSON.stringify(claude.id)}), b = p.term.buffer.active;
      const cursorRow = b.baseY + b.cursorY;
      return { cursorRow,
        at: b.getLine(cursorRow)?.translateToString(true) || '',
        below: b.getLine(cursorRow + 1)?.translateToString(true) || '' };
    })()`);
    ok(draftState.at.trimStart().startsWith('❯ 继续做下一个任务') && draftState.below.includes('? for shortcuts'),
      '光标停在 composer 草稿行，footer 在它下面');
    const contLong = await clickTurn(page, claude.id, 'u-continue-long');
    ok(contLong.rowText.trimStart() === '❯ 继续做下一个任务' && contLong.nextText.includes('ASSIST-CONTINUE-LONG'),
      '「继续做下一个任务」落在转录里的那一行，而不是光标所在的草稿行');
    ok(cont.row !== contLong.row, '「继续」与「继续做下一个任务」没有互相串行');
    const cache = await ev(`(() => { const r = __loom.term.paneOf(${JSON.stringify(claude.id)}).rail;
      r.locate(0); const key = r.locateKey, map = r.rowByTurn; r.locate(1);
      return { same: map === r.rowByTurn, key, key2: r.locateKey, size: map.size, hasAncient: map.has('u-ancient'), keys: [...map.keys()] }; })()`);
    ok(cache.same && cache.key === cache.key2 && cache.size === 12 && !cache.hasAncient, `同一次 buffer 状态复用定位结果（不重复扫描），被裁掉的早期消息没有位置（size=${cache.size}, keys=${cache.keys?.join(',')}）`);

    console.log('2b. 软换行：长消息按 isWrapped 合并后仍从首行定位');
    // Narrow enough that the 40-character match prefix itself crosses a soft
    // wrap: without folding isWrapped rows there is no match at all.
    const wideCols = await ev(`__loom.term.paneOf(${JSON.stringify(claude.id)}).term.cols`);
    await page.setViewportSize({ width: 480, height: 760 });
    await until(() => ev(`__loom.term.paneOf(${JSON.stringify(claude.id)}).term.cols < 40`), '终端收窄到 40 列以内');
    const long = await clickTurn(page, claude.id, 'u-long');
    ok(long.cols < 40 && long.rowText.includes('LONGWRAP') && long.lineText.includes('LONGWRAP'), '匹配前缀跨越软换行后仍定位到长消息的首行');
    ok(long.nextText.includes('ASSIST-LONG'), '跨越软换行后下一非换行行是这条消息的回复');
    await page.setViewportSize({ width: 720, height: 900 });
    await until(() => ev(`__loom.term.paneOf(${JSON.stringify(claude.id)}).term.cols >= ${wideCols}`), '终端恢复到初始宽度');

    console.log('2c. 多行消息：key 只取第一非空行，仍能定位');
    const multi = await clickTurn(page, claude.id, 'u-multi');
    ok(multi.rowText.trimStart() === '❯ MULTI 修复这个' && multi.nextText.includes('LOGDATA 第二行日志'), '多行消息按第一行定位，第二行是独立逻辑行也能跳对');

    console.log('3. 同文本：k-th from bottom 绑定，native id 各自独立');
    const dup1 = await clickTurn(page, claude.id, 'u-dup1');
    const dup2 = await clickTurn(page, claude.id, 'u-dup2');
    ok(dup1.rowText.includes('duplicate 重复的消息') && dup1.nextText.includes('DUP-REPLY-ONE'), '较早的同文本消息跳到上方那一次');
    ok(dup2.rowText.includes('duplicate 重复的消息') && dup2.nextText.includes('DUP-REPLY-TWO'), '较新的同文本消息跳到下方那一次');
    ok(dup1.row !== dup2.row, '两个 native id 落在不同的终端行');

    console.log('4. 回滚被裁剪：如实说不在回滚里，不跳错行');
    await sleep(1300); // let the previous jump's flash expire, so hits=0 is meaningful
    const beforeAncient = await ev(`(() => { const b = __loom.term.paneOf(${JSON.stringify(claude.id)}).term.buffer.active; return b.viewportY; })()`);
    const ancient = await clickTurn(page, claude.id, 'u-ancient');
    const afterAncient = await ev(`(() => { const b = __loom.term.paneOf(${JSON.stringify(claude.id)}).term.buffer.active; return b.viewportY; })()`);
    ok(ancient.row === null && afterAncient === beforeAncient, '被裁掉的消息没有匹配行，终端没有滚动');
    ok(ancient.status.includes('已不在终端的回滚记录中') && ancient.act.includes('已不在终端的回滚记录中'),
      '点击明确说“这条用户消息已不在终端的回滚记录中”，并保留预览');
    ok(ancient.hits === 0 && ancient.panes === 0, '没有高亮错误行，也不打开 history');
    await shot('trimmed-not-found');

    console.log('5. reflow：宽度改变后仍落到重新换行后的首行');
    // Keep the earlier narrow wrap cases; remove the optional file panel
    // here so both viewport widths do not clamp the terminal at its minimum.
    await ev(`import('/js/file-explorer.js').then((m) => m.setRightPanel('none'))`);
    await until(() => ev(`__loom.term.paneOf(${JSON.stringify(claude.id)}).term.cols > 30`), '关闭文件面板后终端展开');
    const oldCols = await ev(`__loom.term.paneOf(${JSON.stringify(claude.id)}).term.cols`);
    await page.setViewportSize({ width: 600, height: 760 });
    await until(() => ev(`__loom.term.paneOf(${JSON.stringify(claude.id)}).term.cols < ${oldCols}`), '终端随窗口重新排版');
    await sleep(250);
    const reflowed = await clickTurn(page, claude.id, 'u-long');
    ok(reflowed.cols < oldCols && reflowed.rowText.includes('LONGWRAP') && reflowed.lineText.includes('LONGWRAP'), 'reflow 后长消息仍定位到它新的首行');
    ok(reflowed.nextText.includes('ASSIST-LONG') && reflowed.hits >= 1,
      `reflow 后回复仍在下一非换行行，并高亮原行（next=${JSON.stringify(reflowed.nextText)}, hits=${reflowed.hits}, row=${reflowed.row}, vp=${reflowed.viewportY}, rows=${reflowed.rows}, cols=${reflowed.cols}, len=${reflowed.length}, baseY=${reflowed.baseY}）`);
    await page.mouse.move(10, 10); // close the preview so the screenshot shows the highlight itself
    await sleep(80);
    await shot('reflow-jump');

    console.log('5b. 悬停 12 个刻度共用一次缓冲扫描；点击直接复用缓存');
    const scan = await ev(`(async () => {
      const m = await import('/js/perf.js');
      const r = __loom.term.paneOf(${JSON.stringify(claude.id)}).rail;
      m.reset();
      r.locateKey = '';
      for (const i of r.shown) r.hover(i);
      const hover = m.snapshot()['agentrail.scan'] || 0;
      r.close();
      r.locate(r.shown[0]); // the click path: reuses the cached map populated on hover
      const click = m.snapshot()['agentrail.scan'] || 0;
      return { shown: r.shown.length, hover, click };
    })()`);
    ok(scan.shown === 12 && scan.hover === 1, `悬停 ${scan.shown} 个刻度只触发 1 次共享缓冲扫描（${scan.hover} 次）`);
    ok(scan.click === 1, `紧接着点击直接复用缓存不再重扫（累计 ${scan.click} 次）`);

    console.log('6. Codex 风格 `› prompt` 同样能跳，两个 Agent 互不串台');
    await ev(`__loom.term.focusTerminal(${JSON.stringify(codex.id)})`);
    await until(() => ev(`document.activeElement === __loom.term.paneOf(${JSON.stringify(codex.id)}).term.textarea`), 'Codex 终端获得焦点');
    await until(() => ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(codex.id)}), b = p.term.buffer.active;
      let s = ''; for (let y = 0; y < b.length; y++) s += b.getLine(y)?.translateToString(true) || '\\n'; return s.includes('CODEX-REPLY-TWO'); })()`), 'Codex 输出完成');
    const cx = await clickTurn(page, codex.id, 'u-codex-1');
    ok(cx.rowText.includes('codex first 用户消息') && cx.nextText.includes('CODEX-REPLY-ONE'), 'Codex 自己的 `› prompt` 行被正确定位');
    ok(cx.panes === 0 && cx.focus && cx.hits >= 1, 'Codex 跳转不打开 history、不抢焦点，并高亮原行');
    const cc = await clickTurn(page, codex.id, 'u-codex-3');
    ok(cc.rowText.trimStart() === '› 继续' && cc.nextText.includes('我继续处理'), 'Codex 的「继续」也只认 `› 继续`，不认回复里的同一短词');
    const cLong = await clickTurn(page, codex.id, 'u-codex-4');
    ok(cLong.rowText.trimStart() === '› 继续做下一个任务' && cLong.nextText.includes('CODEX-CONTINUE-LONG'),
      'Codex 的「继续做下一个任务」不会被短 key 串到「继续」那一行');
    await ev(`__loom.term.focusTerminal(${JSON.stringify(claude.id)})`);
    await until(() => ev(`document.activeElement === __loom.term.paneOf(${JSON.stringify(claude.id)}).term.textarea`), '互不串台检查前 Claude 窗格可操作');
    const claudeAgain = await clickTurn(page, claude.id, 'u-first');
    ok(claudeAgain.rowText.includes('first 可点击的消息'), 'Codex 操作不改变 Claude 终端的定位');
    await shot('codex-jump');

    console.log('7. 点击和 Enter 都不向 PTY 发送输入');
    const inputLogPath = path.join(HOME, 'rail-input.log');
    await until(() => fs.existsSync(inputLogPath), 'PTY 输入日志已创建', 10000);
    await sleep(200); // let any byte written by a click reach the logger
    const inputAfterClicks = fs.readFileSync(inputLogPath, 'utf8');
    ok(inputAfterClicks === '', '点击与前面的所有跳转都没有写入 PTY 输入');
    await ev(`__loom.term.focusTerminal(${JSON.stringify(claude.id)})`);
    await until(() => ev(`document.activeElement === __loom.term.paneOf(${JSON.stringify(claude.id)}).term.textarea`), 'Claude 终端重新获得焦点');
    await ev(`(() => { const r = __loom.term.paneOf(${JSON.stringify(claude.id)}).rail;
      const i = r.turns.findIndex((t) => t.nativeId === 'u-first');
      r.tickEls.get(i)?.focus(); return true; })()`);
    await until(() => ev(`document.activeElement?.classList.contains('agent-rail-tick')`), '刻度获得键盘焦点');
    await page.keyboard.press('Enter');
    await sleep(220);
    const afterEnter = await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(claude.id)});
      return { status: p.rail.status.textContent, focus: document.activeElement === p.term.textarea }; })()`);
    ok(afterEnter.status.includes('已跳到') && afterEnter.focus, `Enter 跳到用户消息并把焦点交回终端（${JSON.stringify(afterEnter)}）`);
    await sleep(200); // let any byte written by Enter reach the logger
    ok(fs.readFileSync(inputLogPath, 'utf8') === '', 'Enter 也没有写入 PTY 输入');

    console.log('8. 回滚写满后继续写入：writeSeq 必须让定位缓存失效');
    const locateFirst = `(() => {
      const p = __loom.term.paneOf(${JSON.stringify(claude.id)}), r = p.rail, b = p.term.buffer.active;
      const i = r.turns.findIndex((t) => t.nativeId === 'u-first');
      let actual = -1;
      for (let y = 0; y < b.length; y++) if ((b.getLine(y)?.translateToString(true) || '').includes('first 可点击的消息')) actual = y;
      return { row: r.locate(i), actual, key: r.locateKey, writeSeq: r.writeSeq, length: b.length, baseY: b.baseY };
    })()`;
    // Earlier viewport changes reflow the buffer, so fill the actual remaining
    // capacity before checking that another write invalidates a full-buffer cache.
    const fillRows = await ev(`(() => { const t = __loom.term.paneOf(${JSON.stringify(claude.id)}).term; return Math.max(200, t.options.scrollback - t.buffer.active.baseY); })()`);
    const filledMarker = 'PRE-FULL-WRITE-' + String(fillRows - 1).padStart(3, '0');
    fs.writeFileSync(path.join(HOME, 'rail-more-output'), String(fillRows));
    await until(() => ev(`(() => {
      const p = __loom.term.paneOf(${JSON.stringify(claude.id)}), b = p.term.buffer.active;
      let last = '';
      for (let y = Math.max(0, b.length - 5); y < b.length; y++) last += b.getLine(y)?.translateToString(true) || '\\n';
      return b.baseY >= 5000 && last.includes(${JSON.stringify(filledMarker)});
    })()`), '回滚被追加输出填满到上限', 20000);
    const beforeWrite = await ev(locateFirst);
    fs.writeFileSync(path.join(HOME, 'rail-more-output-2'), '');
    await until(() => ev(`(() => {
      const p = __loom.term.paneOf(${JSON.stringify(claude.id)}), b = p.term.buffer.active;
      let last = '';
      for (let y = Math.max(0, b.length - 5); y < b.length; y++) last += b.getLine(y)?.translateToString(true) || '\\n';
      return p.rail.writeSeq > ${beforeWrite.writeSeq} && last.includes('POST-FULL-WRITE-019');
    })()`), '写满后再写入的 20 行已解析', 15000);
    const afterWrite = await ev(locateFirst);
    ok(afterWrite.key !== beforeWrite.key && afterWrite.row === afterWrite.actual && afterWrite.row < beforeWrite.row,
      `滚满后继续写入会让缓存失效并重新定位（${beforeWrite.row} → ${afterWrite.row}，实际 ${afterWrite.actual}；len ${beforeWrite.length}→${afterWrite.length}, baseY ${beforeWrite.baseY}→${afterWrite.baseY}）`);
    ok(afterWrite.length === beforeWrite.length && afterWrite.baseY === beforeWrite.baseY,
      '写满稳态下 length/baseY 不变，失效只能来自 writeSeq');
    await shot('write-invalidated');

    console.log('8b. FT29-03：窗格头部的最近一次测试 / 构建，点击跳到那条命令，之后改了文件变 warn');
    const chipOf = (id) => ev(`(() => { const c = __loom.term.paneOf(${JSON.stringify(id)})?.checkEl; return c && !c.hidden ? { text: c.textContent, tone: c.dataset.tone, title: c.title } : null; })()`);
    ok(await chipOf(claude.id) === null, 'Claude 还没跑过测试/构建：不显示标记，也不写「未测试」');
    await ev(`__loom.term.focusTerminal(${JSON.stringify(codex.id)})`);
    fs.writeFileSync(path.join(HOME, 'codex-check'), '');
    const failed = await until(async () => { const c = await chipOf(codex.id); return c?.text.startsWith('✗ go test') && c; }, 'Codex 窗格头部出现 ✗ go test', 20000);
    ok(failed.text === '✗ go test · 刚刚' && failed.tone === 'bad' && failed.title.includes('退出码 1') && failed.title.includes('go test ./x'), `失败的检查：${JSON.stringify(failed)}`);
    await until(() => ev(`(() => { const b = __loom.term.paneOf(${JSON.stringify(codex.id)}).term.buffer.active; return [...Array(10)].some((_, k) => b.getLine(b.length - 1 - k)?.translateToString(true).includes('CODEX-AFTER-CHECK-119')); })()`), '检查之后的 120 行已写入，命令行已滚出视口');
    const before = await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(codex.id)}); p.term.scrollToBottom(); return p.term.buffer.active.viewportY; })()`);
    await page.click(`[data-term=${JSON.stringify(codex.id)}] .pane-check`);
    await sleep(250);
    const jumped = await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(codex.id)}), b = p.term.buffer.active;
      const rows = [...Array(p.term.rows)].map((_, k) => b.getLine(b.viewportY + k)?.translateToString(true) || '');
      return { viewportY: b.viewportY, shown: rows.some((r) => r.startsWith('• Failed (exit 1) go test ./x')), hits: document.querySelectorAll('.xterm-decoration.agent-rail-hit').length }; })()`);
    ok(jumped.viewportY < before && jumped.shown && jumped.hits >= 1, `点击后滚到「• Failed (exit 1) go test ./x」并高亮（viewport ${before} → ${jumped.viewportY}）`);
    fs.writeFileSync(path.join(HOME, 'codex-edit'), '');
    const edited = await until(async () => { const c = await chipOf(codex.id); return c?.text.includes('之后又改了') && c; }, '检查之后改了文件', 20000);
    ok(edited.text === '✗ go test · 之后又改了 1 个文件' && edited.title.includes('x.go'), `之后改了文件：${JSON.stringify(edited)}`);
    await shot('check-chip');

    console.log('9. OR-002：Codex 的 task_complete{error} 进入出错状态，页面不再自己发通知');
    // Stand in for the Mac shell bridge, so page-to-shell posts are observable.
    await ev(`(() => { window.__posts = []; window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posts.push(m) } } }; return true; })()`);
    // Claude is the visible pane, so Codex is not 「正看着」.
    await ev(`__loom.term.focusTerminal(${JSON.stringify(claude.id)})`);
    // The page must have seen this Agent before the failure: a first sight of
    // an error is not notified (reload rule). The shell diffs the same state.
    await until(async () => {
      const cards = await api('GET', '/api/agents');
      const c = cards.find((x) => x.run === codex.run);
      return c && c.state !== 'error';
    }, 'Codex 已处于非出错状态（页面先看到了它）');
    fs.writeFileSync(path.join(HOME, 'codex-fail'), '');
    // The shell builds 「出错了」 from this snapshot; the page must not post an
    // Agent notification itself any more (D54: one source, the shell).
    await until(async () => {
      const snap = await api('GET', '/api/attention');
      const a = (snap.agents || []).find((x) => x.run === codex.run);
      return a && a.state === 'error';
    }, 'attention 快照带出错的 Agent 状态', 20000);
    const snap = await api('GET', '/api/attention');
    const errored = snap.agents.find((x) => x.run === codex.run);
    ok(errored.state === 'error' && errored.stateText === '额度用尽' && errored.errorAt,
      `快照里的状态、文案与错误身份：${JSON.stringify({ state: errored.state, stateText: errored.stateText, errorAt: errored.errorAt })}`);
    ok(errored.error && errored.error.includes('usage limit') && [...errored.error].length <= 300,
      `快照保留错误原文（≤300 字符）：${JSON.stringify(errored.error)}`);
    ok(errored.label && errored.backgroundCommands === 0,
      `快照带服务端显示名与预留的后台计数：${JSON.stringify({ label: errored.label, backgroundCommands: errored.backgroundCommands })}`);
    // The bridge was installed after boot, so ask for a fresh report the same
    // way a restored window does; the page must answer with the visible runs.
    await ev(`window.__loomPublishVisible && window.__loomPublishVisible()`);
    await until(() => ev(`(window.__posts || []).some((m) => m.type === 'visibleAgents')`), '页面通过 bridge 上报可见的 run 集合', 4000);
    ok(await ev(`(window.__posts || []).every((m) => m.type !== 'notify')`), '页面不再直接发 Agent 通知');
    await sleep(2200); // several polls with the same error identity
    const again = await api('GET', '/api/attention');
    ok(again.agents.find((x) => x.run === codex.run).errorAt === errored.errorAt,
      '同一个错误身份保持稳定（壳按它去重）');
    const erroredView = await api('GET', `/api/agents/${codex.run}`);
    ok(erroredView.state === 'error' && erroredView.stateText === '额度用尽', `API 状态为出错且显示额度用尽：${erroredView.state} / ${erroredView.stateText}`);
    await shot('codex-error-attention');
    console.log('10. OR-029：后台命令仍运行时的状态与通知');
    await ev(`__loom.term.focusTerminal(${JSON.stringify(claude.id)})`);
    const layout = `(() => {
      const p = __loom.term.paneOf(${JSON.stringify(claude.id)});
      const row = [...document.querySelectorAll('.agent-row')].find((el) => el.dataset.id === ${JSON.stringify('agent:' + claude.id)});
      return { head: p.head.getBoundingClientRect().height, rows: p.term.rows, row: row?.getBoundingClientRect().height || 0 };
    })()`;
    await until(() => ev(`(${layout}).head > 0 && (${layout}).row > 0`), '后台状态前的布局可见');
    const beforeLayout = await ev(layout);
    await ev(`__loom.term.focusTerminal(${JSON.stringify(codex.id)})`);
    fs.writeFileSync(path.join(HOME, 'claude-bg-start'), '');
    await until(async () => (await api('GET', `/api/agents/${claude.run}`)).state === 'working', 'Claude 开始后台命令');
    await shot('background-before');
    fs.writeFileSync(path.join(HOME, 'claude-bg-done'), '');
    await until(async () => (await api('GET', `/api/agents/${claude.run}`)).state === 'done', 'Claude 回合结束', 20000);
    await until(() => ev(`__loom.app.agents.get(${JSON.stringify(claude.run)})?.state === 'done'`), '页面收到完成状态', 20000);
    await shot('background-done');
    await until(async () => {
      const a = await api('GET', `/api/agents/${claude.run}`);
      return a.state === 'done' && a.backgroundCommands === 1;
    }, 'Claude 回合结束且后台命令仍在运行', 20000);
    await until(async () => {
      const snap = await api('GET', '/api/attention');
      return (snap.agents || []).find((a) => a.run === claude.run)?.backgroundCommands === 1;
    }, '壳侧完成通知能从 /api/attention 读到后台计数', 20000);
    ok(await ev(`document.querySelector('.agent-background-state')?.textContent === '后台 1'`), '侧栏显示后台数量');
    ok(await ev(`document.querySelector('.agent-background-state')?.closest('.agent-row')?.title.includes('回合结束 · 后台 1 个命令运行中')`), '侧栏悬停提示显示完整状态');
    await ev(`__loom.term.focusTerminal(${JSON.stringify(claude.id)})`);
    await until(() => ev(`__loom.term.paneOf(${JSON.stringify(claude.id)})?.head.querySelector('.pane-tag.background-state')?.textContent === '后台 1'`), '窗格头部显示后台数量');
    const backgroundTitle = await ev(`__loom.term.paneOf(${JSON.stringify(claude.id)})?.head.querySelector('.pane-tag.background-state')?.title`);
    ok(backgroundTitle === '回合结束 · 后台 1 个命令运行中：点开看是哪些命令、跑了多久、最近输出', '头部悬停提示显示完整状态及后台命令入口：' + backgroundTitle);
    const afterLayout = await ev(layout);
    ok(afterLayout.head === beforeLayout.head, `窗格头部高度不变：${beforeLayout.head} → ${afterLayout.head}`);
    ok(afterLayout.rows === beforeLayout.rows, `终端行数不变：${beforeLayout.rows} → ${afterLayout.rows}`);
    ok(afterLayout.row === beforeLayout.row, `侧栏行高不变：${beforeLayout.row} → ${afterLayout.row}`);
    await page.locator('.pane-tag.background-state:visible').last().hover();
    await shot('background-after');
    // The rail's stacking fix must retain the split handle's existing hit
    // extension inside the adjacent pane, away from the message ticks.
    await page.setViewportSize({ width: 1440, height: 900 });
    ok(await ev(`__loom.term.splitPane('terminal:' + ${JSON.stringify(claude.id)}, 'h')`), '私有 Agent 窗格可拆分');
    const divider = page.locator('.term-tabview:not([hidden]) .pane-divider[role="separator"]');
    await divider.waitFor({ state: 'visible' });
    const handle = await page.evaluate(() => {
      const el = document.querySelector('.term-tabview:not([hidden]) .pane-divider[role="separator"]'), r = el.getBoundingClientRect();
      const x = r.left - 3, y = r.top + r.height / 4;
      return { x, y, hit: document.elementFromPoint(x, y)?.closest('.pane-divider') === el };
    });
    ok(handle.hit, 'rail 层级保留拆分分隔条在窗格内的拖拽命中带：' + JSON.stringify(handle));
    engineCounts[engine] = results.length - start;
    console.log(`  · ${engine} 断言：${engineCounts[engine]}`);
  } finally {
    await context.close().catch(() => {});
    await browser.close().catch(() => {});
  }
}

try {
  await until(() => fs.existsSync(path.join(env.XDG_STATE_HOME, 'loom', 'token')), 'argo token', 30000);
  token = execFileSync(bin, ['token'], { env, encoding: 'utf8', timeout: 30000 }).trim();
  auth = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  await until(async () => { try { await api('GET', '/api/health'); return true; } catch { return false; } }, 'argo health', 30000);
  for (const [pid, start] of recordOwned(env)) owned.set(pid, start);
  try {
    for (const m of execFileSync(bin, ['status'], { env, encoding: 'utf8' }).matchAll(/pid\s+(\d+)/g)) if (+m[1] > 1) owned.set(+m[1], '');
  } catch { /* ptyd not listed yet */ }
  ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Agent rail real', [claudeCwd, codexCwd], { focus: [claudeCwd, codexCwd] });

  const pw = await loadPlaywright();
  for (const engine of ENGINES) await runEngine(pw, engine);
  ok(errors.length === 0, '两个引擎都没有页面异常' + (errors.length ? '：' + errors.join(' | ') : ''));
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  const leftover = await stopOwned(owned, env);
  try { execFileSync(bin, ['stop'], { env, encoding: 'utf8', timeout: 30000 }); } catch { /* already gone */ }
  fs.writeFileSync(path.join(SHOTS, 'result.json'), JSON.stringify({ engines: ENGINES, results, errors, leftover: leftover.map(String) }, null, 2));
  try { fs.closeSync(serverLog); } catch { /* ignore */ }
  console.log('Artifacts:', base);
  if (leftover.length) {
    failed = failed || new Error('残留进程：' + leftover.join(','));
    console.error('残留进程：', leftover);
  } else {
    console.log('残留进程：无');
  }
  if (!argv.includes('--keep') && !leftover.length) {
    try { fs.rmSync(base, { recursive: true, force: true }); } catch { /* artifacts only */ }
  }
  const counts = ENGINES.map((e) => `${e} ${engineCounts[e] ?? 0} 项`).join('，');
  console.log(failed || errors.length ? 'E2E（Agent rail real）失败' : `E2E（Agent rail real）通过（${counts}）`);
  process.exit(failed || errors.length ? 1 : 0);
}
