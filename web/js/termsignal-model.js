import { basename, cliLabel } from './util.js';
import { formatDuration, statusText, isFailed } from './cmdblocks.js';

const clipText = (s, n) => (s.length > n ? s.slice(0, n - 1) + '…' : s);

// v1.21/D58: the bridge message for a hand-started CLI's waiting/done signal.
// The Mac shell owns the switch, the fixed id, visible suppression and
// withdrawal (R2-2); the page only says which terminal signalled what. The
// shape is pinned by mac/Tests/LoomKitTests/Fixtures/terminal-signal.json,
// which the shell's tests decode as well (R4-3). null: nothing to signal.
// `notify` is the terminal's workspace level (FT18-01); the shell applies it.
export function terminalSignalMessage(terminal, u, cwd = '', notify = '') {
  if (!u) return null;
  const waiting = u.state === 'waiting';
  const done = u.state === 'done' && u.stateText === '已完成';
  if (!waiting && !done) return null;
  const name = cliLabel(u.name || u.engine);
  const where = [basename(u.cwd || cwd || ''), '手动启动'].filter(Boolean).join(' · ');
  // cli_more 缺口 3: a question read from the bound transcript is the body's
  // second line, so the notification says what is asked.
  const question = waiting && u.ask?.text ? clipText(u.ask.text.replace(/\s+/g, ' ').trim(), 120) : '';
  return {
    type: 'terminalSignal', kind: waiting ? 'waiting' : 'done', terminal, manualAgent: true,
    title: waiting ? `${name} 在等你回答` : `${name} 完成了`, body: question ? `${where}\n${question}` : where,
    ...(notify ? { notify } : {}),
  };
}

// EX1-06: a plain shell's command block that ran ≥30 s ended while its pane
// was out of sight: the same D58 done signal (the shell owns the switch, the
// fixed id per terminal, visible suppression and withdrawal). The command
// text comes from terminal output: one line, no control characters, clipped.
export function commandDoneMessage(terminal, b, cwd = '') {
  const command = clipText(String(b.command || '').replace(/\s+/g, ' ').replace(/[\x00-\x1f\x7f-\x9f]/g, '').trim(), 80) || '（shell 未报告命令）';
  const took = formatDuration(b.durationMs);
  return {
    type: 'terminalSignal', kind: 'done', terminal,
    title: isFailed(b) ? `命令失败（${statusText(b)}）：${command}` : `命令完成：${command}`,
    body: [basename(b.cwd || cwd || ''), took && '用时 ' + took].filter(Boolean).join(' · '),
  };
}

// UX-C01: the Program Status Protocol. A CLI that speaks it (Claude Code ≥
// 2.1.295) asks `OSC 7501 ; ?` at startup and reports working / blocked /
// done only when the terminal answers; loomd reads those reports from the
// terminal stream (internal/server/program_status.go). The page answers live
// probes only: one in the replay belongs to a program that may be gone, and
// the answer would be typed into whatever runs now. Managed claude/codex keep
// their native hooks and are not asked to change their output.
export const PROGRAM_STATUS_REPLY = '\x1b]7501;?\x1b\\';
export function answersProgramStatus(data, { live, managed }) {
  return data === '?' && !!live && !managed;
}

// FT110-02: OSC 7 `file://<host>/<percent-encoded absolute path>`, as the
// shell reports its directory at each prompt. Returns the decoded path, or ''
// for anything that is not one (another scheme, no path, an encoding cut in
// half).
export function osc7Dir(data) {
  const m = /^file:\/\/[^/]*(\/.*)$/.exec(String(data || '').replace(/\x00+$/, ''));
  if (!m) return '';
  try { return decodeURIComponent(m[1]).replace(/\x00+$/, ''); } catch { return ''; }
}
