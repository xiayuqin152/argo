#!/usr/bin/env node
// A scriptable stand-in for Claude Code / Codex, used by the e2e scripts that
// need an agent with a believable life cycle but no model and no network
// (web/dev/e2e-user-day.mjs). It speaks the same interfaces loomd observes:
//
//   headless task   `--print --output-format stream-json …` (Claude) or
//                   `exec … --json … -o FILE -` (Codex): prompt on stdin,
//                   one argo-task result frame on stdout, optional file edit
//                   + git commit in the cwd (the task's worktree).
//   interactive     no `--print`: a raw-mode TUI that shows `❯ ` when idle and
//                   `esc to interrupt` while working, writes a native
//                   transcript under $HOME/.claude/projects, reports hooks
//                   through `$FAKE_LOOMD hook` (the loomd under test, an
//                   absolute path; never a `loomd` on PATH), and the
//                   statusLine through the session's `--settings` command.
//
// What it does is chosen by a marker in the prompt text, `[fake {JSON}]`:
//   sleep   seconds of work (interactive: a tool call per second)
//   hold    gate name: keep working until $FAKE_CTL/<gate> exists
//   write   [relpath, content]: write the file and git-commit it (headless);
//           `$NAME` in either is the CLI's command name
//   edit    [relpath, content] (interactive): a Write tool call the way Claude
//           records it (tool_use input {file_path, content}, then a
//           tool_result), and the file written; anything else is refused
//   todo    [[step, status], …] TodoWrite plan, one update per second
//   ask     {text, options[]}: AskUserQuestion; like the real dialog a number
//           key picks that option and Enter submits the highlighted first one
//           (typed text does not choose); without options the next line answers
//   run     [exe, args…] (interactive): a command the Agent runs in its own terminal
//           (a Bash tool call); it is a child of this process, so serve sees the
//           Agent as its caller (control gate), and its exit status is shown
//   quota   resets-at epoch seconds: the turn ends on a usage-limit error
//   tokens  [input, output] reported for the turn (default [1000, 200])
//   summary the report summary of a headless task
// Control files in $FAKE_CTL: `<sid>.stop` ends the current turn now,
// `<sid>.exit` quits the CLI, `_die` ends every fake. Every assistant record
// it writes is also appended to $FAKE_LEDGER, the test's own accounting.
import { spawnSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';

const NAME = process.env.FAKE_NAME || 'fakecc';
const CTL = process.env.FAKE_CTL || '';
const LEDGER = process.env.FAKE_LEDGER || '';
const MODEL = process.env.FAKE_MODEL || 'claude-sonnet-4-5-20250929';
const CWD = process.cwd();
const args = process.argv.slice(2);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const argValue = (flag) => { const i = args.indexOf(flag); return i >= 0 ? args[i + 1] : ''; };
const flavor = args[0] === 'exec' ? 'codex' : 'claude';
const headless = flavor === 'codex' || args.includes('--print');
const slug = (p) => p.replace(/[^\p{L}\p{N}]/gu, '-');

if (args.includes('--version')) { console.log('2.1.289 (Claude Code)'); process.exit(0); }
// No shared default: a fixed directory outlives a run, and a stale `_die` or
// gate file there would end or release the next run's fakes.
if (!CTL) { console.error('FAKE_CTL is required (a directory private to the test run)'); process.exit(2); }
fs.mkdirSync(CTL, { recursive: true });
const gone = () => fs.existsSync(path.join(CTL, '_die'));

function marker(text) {
  const all = [...String(text).matchAll(/\[fake (\{.*?\})\]/g)];
  if (!all.length) return {};
  try { return JSON.parse(all[all.length - 1][1]); } catch { return {}; }
}

function git(...a) { return spawnSync('git', ['-c', 'user.name=fake', '-c', 'user.email=fake@invalid', ...a], { cwd: CWD, encoding: 'utf8' }); }

function ledger(sid, tokens, model = MODEL) {
  if (!LEDGER) return;
  const [input, output] = tokens;
  fs.appendFileSync(LEDGER, JSON.stringify({ name: NAME, sid, model, cwd: CWD, input, output, cacheRead: 0, cacheWrite: 0, at: new Date().toISOString() }) + '\n');
}

// ---------------------------------------------------------------- transcript
const home = process.env.HOME;
const sid = argValue('--session-id') || argValue('--resume') || randomUUID();
const transcriptDir = path.join(home, '.claude', 'projects', slug(CWD));
const transcript = path.join(transcriptDir, sid + '.jsonl');
const stamp = () => new Date().toISOString();
const rec = (type, message, extra = {}) => JSON.stringify({ type, timestamp: stamp(), uuid: randomUUID(), sessionId: sid, cwd: CWD, ...(message ? { message } : {}), ...extra });
const append = (...lines) => { fs.mkdirSync(transcriptDir, { recursive: true }); fs.appendFileSync(transcript, lines.join('\n') + '\n'); };
const userRec = (text) => rec('user', { role: 'user', content: text });
const assistantRec = (content, tokens, stop = 'end_turn') => {
  ledger(sid, tokens);
  return rec('assistant', { role: 'assistant', id: 'msg_' + randomUUID(), model: MODEL, stop_reason: stop, content, usage: { input_tokens: tokens[0], output_tokens: tokens[1], cache_read_input_tokens: 0, cache_creation_input_tokens: 0 } });
};
const toolUse = (name, input) => ({ type: 'tool_use', id: 'toolu_' + randomUUID().slice(0, 12), name, input });
const toolResult = (id, content) => rec('user', { role: 'user', content: [{ type: 'tool_result', tool_use_id: id, content }] });

// ------------------------------------------------------------------ headless
const frame = (report) => '```argo-task\n' + JSON.stringify({ v: 1, kind: 'result', report }) + '\n```';

async function waitGate(m, budgetSec = 300) {
  const t0 = Date.now();
  while (Date.now() - t0 < budgetSec * 1000) {
    if (gone()) process.exit(0);
    if (!m.hold || fs.existsSync(path.join(CTL, m.hold)) || fs.existsSync(path.join(CTL, sid + '.stop'))) return;
    await sleep(200);
  }
}

async function headlessTask() {
  const chunks = [];
  for await (const c of process.stdin) chunks.push(c);
  const prompt = Buffer.concat(chunks).toString('utf8');
  const m = marker(prompt);
  const tokens = m.tokens || [1000, 200];
  const output = flavor === 'codex' ? argValue('-o') : '';
  if (flavor === 'claude') append(userRec(prompt.slice(0, 2000)));
  const started = JSON.stringify({ type: 'system', subtype: 'init', session_id: sid });
  if (flavor === 'claude') console.log(started); else console.log(JSON.stringify({ type: 'thread.started', thread_id: sid }));
  if (m.sleep) await sleep(m.sleep * 1000);
  if (m.hold) await waitGate(m);
  if (m.write) {
    m.write = m.write.map((x) => x.replaceAll('$NAME', NAME)); // race members share one prompt
    fs.mkdirSync(path.dirname(path.join(CWD, m.write[0])), { recursive: true });
    fs.writeFileSync(path.join(CWD, m.write[0]), m.write[1]);
    git('add', '-A');
    git('commit', '-qm', `${NAME}: ${m.write[0]}`);
  }
  if (m.quota) {
    const resets = Number(m.quota) || Math.floor(Date.now() / 1000) + 3600;
    const text = `5-hour usage limit reached · resets_at ${resets}`;
    if (flavor === 'claude') {
      append(rec('assistant', { role: 'assistant', content: [{ type: 'text', text }] }, { isApiErrorMessage: true }));
      console.log(JSON.stringify({ type: 'rate_limit_event', rate_limit_info: { status: 'rejected', resetsAt: resets, rateLimitType: 'five_hour' } }));
      console.log(JSON.stringify({ type: 'result', subtype: 'success', is_error: true, result: text, session_id: sid }));
    } else {
      console.log(JSON.stringify({ type: 'turn.failed', error: { message: text } }));
    }
    process.exit(1);
  }
  const report = { status: 'done', summary: m.summary || '已实现导出', changed: m.write ? [m.write[0]] : [], commits: [], verified: [{ cmd: 'fake', ok: true }], assumptions: [], blockers: [] };
  const text = frame(report);
  if (flavor === 'claude') {
    append(assistantRec([{ type: 'text', text }], tokens));
    console.log(JSON.stringify({ type: 'assistant', message: { role: 'assistant', content: [{ type: 'text', text }] } }));
    console.log(JSON.stringify({ type: 'result', subtype: 'success', is_error: false, result: text, session_id: sid }));
  } else {
    ledger(sid, tokens, 'gpt-5-codex');
    if (output) fs.writeFileSync(output, text);
    console.log(JSON.stringify({ type: 'item.completed', item: { type: 'agent_message', id: 'answer', text } }));
    console.log(JSON.stringify({ type: 'turn.completed' }));
  }
  process.exit(0);
}

if (headless) { await headlessTask(); }

// --------------------------------------------------------------- interactive
const settingsFile = argValue('--settings');
const hookEnabled = !!process.env.LOOM_RUN_ID;
const LOOMD = process.env.FAKE_LOOMD || '';
if (hookEnabled && !(path.isAbsolute(LOOMD) && fs.existsSync(LOOMD))) {
  console.error(`${NAME}: FAKE_LOOMD 需要指向被测 Argo 的绝对路径（收到：${LOOMD || '未设置'}）`);
  process.exit(97);
}
function hook(event, extra = {}) {
  if (!hookEnabled) return;
  const payload = { hook_event_name: event, session_id: sid, transcript_path: transcript, cwd: CWD, ...extra };
  spawnSync(LOOMD, ['hook'], { input: JSON.stringify(payload), encoding: 'utf8', timeout: 10000 });
}
function statusline(limits) {
  if (!settingsFile || !hookEnabled) return;
  let command = '';
  try { command = JSON.parse(fs.readFileSync(settingsFile, 'utf8')).statusLine?.command || ''; } catch { /* no settings */ }
  if (!command) return;
  const input = { session_id: sid, model: { id: MODEL }, context_window: { context_window_size: 200000, current_usage: { input_tokens: 1000, output_tokens: 200, cache_read_input_tokens: 0, cache_creation_input_tokens: 0 } }, ...(limits ? { rate_limits: limits } : {}) };
  spawnSync('/bin/sh', ['-c', command], { input: JSON.stringify(input), encoding: 'utf8', timeout: 10000 });
}

const out = (s) => process.stdout.write(s);
let draft = '';
let busy = false;
let answerResolve = null; // set while an AskUserQuestion waits
let askOptions = []; // its options; [] for a free-form question
const pending = []; // lines typed while a turn runs
const PROMPT = () => `\r\x1b[2K❯ ${process.env.FAKE_COLLAPSE_PASTE && draft.includes('\n') ? `[Pasted text #1 +${draft.split('\n').length - 1} lines]` : draft}`;
const status = (s) => out(`\r\x1b[2K✻ ${s} (esc to interrupt)`);
const line = (s) => out(`\r\x1b[2K${s}\r\n`);
const idle = () => out(PROMPT());

if (process.stdin.isTTY) process.stdin.setRawMode(true);
process.stdin.setEncoding('utf8');
out('\x1b[?2004h');
line(`${NAME} (fake Claude Code) session ${sid}`);
fs.mkdirSync(transcriptDir, { recursive: true });
if (!fs.existsSync(transcript)) fs.writeFileSync(transcript, '');
hook('SessionStart', { source: argValue('--resume') ? 'resume' : 'startup' });
statusline();
line('FAKE-SESSION-READY');
idle();

const stopRequested = () => { const f = path.join(CTL, sid + '.stop'); if (fs.existsSync(f)) { fs.rmSync(f, { force: true }); return true; } return false; };
const exitRequested = () => fs.existsSync(path.join(CTL, sid + '.exit'));

async function work(m) {
  const t0 = Date.now();
  let tick = 0;
  const todos = Array.isArray(m.todo) ? m.todo : [];
  const total = Math.max(m.sleep || 0, 1) * 1000;
  while (true) {
    if (gone()) process.exit(0);
    if (stopRequested()) return;
    const elapsed = Date.now() - t0;
    if (!m.hold && elapsed >= total) return;
    if (m.hold && fs.existsSync(path.join(CTL, m.hold)) && elapsed >= total) return;
    if (m.hold && elapsed > 300000) return;
    tick++;
    if (todos.length) {
      // One step flips to completed per tick, the next one is in progress.
      const done = Math.min(tick - 1, todos.length);
      append(assistantRec([toolUse('TodoWrite', { todos: todos.map(([content], i) => ({ content, status: i < done ? 'completed' : i === done ? 'in_progress' : 'pending', activeForm: `正在${content}` })) })], [100, 20], 'tool_use'));
    }
    const call = toolUse('Bash', { command: `echo step-${tick}`, description: `step ${tick}` });
    append(assistantRec([call], [100, 20], 'tool_use'));
    hook('PreToolUse', { tool_name: 'Bash', tool_input: call.input, tool_use_id: call.id });
    line(`● Bash(echo step-${tick})`);
    status('工作中…');
    await sleep(1000);
    hook('PostToolUse', { tool_name: 'Bash', tool_input: call.input, tool_use_id: call.id, tool_response: { stdout: `step-${tick}` } });
    append(toolResult(call.id, `step-${tick}`));
  }
}

async function ask(m) {
  const questions = [{ question: m.ask.text, header: '确认', multiSelect: false, options: (m.ask.options || []).map((label) => ({ label, description: label })) }];
  const call = toolUse('AskUserQuestion', { questions });
  append(assistantRec([call], [200, 50], 'tool_use'));
  hook('PreToolUse', { tool_name: 'AskUserQuestion', tool_input: call.input, tool_use_id: call.id });
  line(`● ${m.ask.text}`);
  (m.ask.options || []).forEach((o, i) => line(`  ${i + 1}. ${o}`));
  out('  Enter to confirm · Esc to cancel');
  const answer = await new Promise((resolve) => {
    const poll = setInterval(() => { if (gone() || stopRequested()) { clearInterval(poll); resolve('(cancelled)'); } }, 300);
    answerResolve = (v) => { clearInterval(poll); resolve(v); };
    askOptions = m.ask.options || [];
  });
  answerResolve = null; askOptions = [];
  hook('PostToolUse', { tool_name: 'AskUserQuestion', tool_input: call.input, tool_use_id: call.id, tool_response: { answers: answer } });
  append(toolResult(call.id, `User has answered: ${answer}`));
  line('');
  return answer;
}

async function turn(text) {
  busy = true;
  // Optional private scenario: exact prompt fragments select deterministic
  // replies. This still records real native turns and receives real PTY input.
  const scenario = process.env.FAKE_SCENARIO ? JSON.parse(fs.readFileSync(process.env.FAKE_SCENARIO, 'utf8')) : [];
  const m = { ...marker(text), ...scenario.find((row) => text.includes(row.when)) };
  const tokens = m.tokens || [1000, 200];
  append(userRec(text));
  hook('UserPromptSubmit', { prompt: text });
  if (m.limits) statusline(m.limits);
  line(`❯ ${text}`);
  status('工作中…');
  if (m.sleep || m.hold || m.todo) await work(m);
  if (m.edit !== undefined) {
    if (!Array.isArray(m.edit) || m.edit.length !== 2 || !m.edit.every((x) => typeof x === 'string') || !m.edit[0] || path.isAbsolute(m.edit[0])) {
      line(`FAKE-ERROR: edit wants [relpath, content], got ${JSON.stringify(m.edit)}`);
      process.exit(2);
    }
    const file = path.join(CWD, m.edit[0]);
    const call = toolUse('Write', { file_path: file, content: m.edit[1] });
    append(assistantRec([call], [100, 20], 'tool_use'));
    hook('PreToolUse', { tool_name: 'Write', tool_input: call.input, tool_use_id: call.id });
    fs.mkdirSync(path.dirname(file), { recursive: true });
    fs.writeFileSync(file, m.edit[1]);
    line(`● Write(${m.edit[0]})`);
    hook('PostToolUse', { tool_name: 'Write', tool_input: call.input, tool_use_id: call.id, tool_response: { type: 'create', filePath: file } });
    append(toolResult(call.id, `File created successfully at: ${file}`));
  }
  if (m.run !== undefined) {
    if (!Array.isArray(m.run) || !m.run.length || !m.run.every((x) => typeof x === 'string')) {
      line(`FAKE-ERROR: run wants [exe, args…], got ${JSON.stringify(m.run)}`);
      process.exit(2);
    }
    const r = spawnSync(m.run[0], m.run.slice(1), { cwd: CWD, encoding: 'utf8', timeout: 30000 });
    line(`● Bash(${m.run.join(' ')}) → exit ${r.status}`);
    if (r.status !== 0) line(`FAKE-ERROR: ${r.stdout}${r.stderr}`);
  }
  let answer = '';
  if (m.ask) answer = await ask(m);
  if (m.quota) {
    const resets = Number(m.quota) || Math.floor(Date.now() / 1000) + 3600;
    const message = `5-hour usage limit reached · resets_at ${resets}`;
    statusline({ five_hour: { used_percentage: 100, resets_at: resets } });
    append(rec('assistant', { role: 'assistant', content: [{ type: 'text', text: message }] }, { isApiErrorMessage: true }));
    hook('StopFailure', { error: 'rate_limit', error_details: message, last_assistant_message: message });
    line(`⎿ ${message}`);
  } else {
    const reply = m.reply ?? (answer ? `收到：${answer}` : `完成：${text.replace(/\[fake .*?\]/g, '').trim().slice(0, 60)}`);
    append(assistantRec([{ type: 'text', text: reply }], tokens), rec('system', undefined, { subtype: 'turn_duration', durationMs: 1000 }));
    hook('Stop');
    line(`● ${reply}`);
  }
  busy = false;
  if (pending.length) return turn(pending.shift());
  idle();
}

function submit() {
  const text = draft.trim();
  draft = '';
  if (answerResolve) { const v = askOptions.length ? askOptions[0] : text; line(`❯ ${v}`); answerResolve(v); return; }
  if (!text) { idle(); return; }
  if (busy) { pending.push(text); line(`⏳ 已排队：${text}`); status('工作中…'); return; }
  turn(text).catch((e) => { line('fake agent error: ' + e.stack); busy = false; idle(); });
}

let inPaste = false;
process.stdin.on('data', (data) => {
  let i = 0;
  while (i < data.length) {
    if (data.startsWith('\x1b[200~', i)) { inPaste = true; i += 6; continue; }
    if (data.startsWith('\x1b[201~', i)) { inPaste = false; i += 6; continue; }
    const ch = data[i++];
    if (inPaste) { draft += ch; continue; }
    if (answerResolve && askOptions.length && ch >= '1' && ch <= String(Math.min(9, askOptions.length))) { draft = ''; line(`❯ ${askOptions[ch - 1]}`); answerResolve(askOptions[ch - 1]); continue; }
    if (ch === '\r' || ch === '\n') submit();
    else if (ch === '\x7f') draft = draft.slice(0, -1);
    else if (ch === '\x03' || ch === '\x15') { draft = ''; }
    else if (ch === '\x1b') { if (busy) fs.writeFileSync(path.join(CTL, sid + '.stop'), ''); }
    else if (ch >= ' ') draft += ch;
  }
  if (!busy && !answerResolve) idle();
});
process.stdin.on('end', () => process.exit(0));

const poll = setInterval(() => {
  if (gone() || exitRequested()) {
    clearInterval(poll);
    fs.rmSync(path.join(CTL, sid + '.exit'), { force: true });
    hook('SessionEnd', { reason: 'other' });
    process.exit(0);
  }
}, 300);
