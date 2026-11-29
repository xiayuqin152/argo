// Commands typed into a new shell terminal for the user to edit and run
// (FT40-04 「放进新终端（不执行）」; afterPrompt also serves FT30-01
// 「在终端里继续」). Argo never presses Enter for them.
import { newTerminal, writeTo, paneOf } from './terminals.js';
import { editInput } from './delivery-model.js';
import { toast } from './ui.js';

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// Typed after the new shell's first prompt (command blocks, v1.22): typed
// earlier, the tty echoes it once before the prompt and readline again after.
// A shell without the integration gets it after PROMPT_WAIT.
const PROMPT_WAIT = 3000;
export async function afterPrompt(id) {
  for (const t0 = Date.now(); Date.now() - t0 < PROMPT_WAIT; await sleep(50)) {
    if ([...(paneOf(id)?.blocks?.recs.values() || [])].some((r) => r.b.state === 'prompt')) return;
  }
}

// The prompt mark can come before the shell turns bracketed paste on (the
// integration marks the prompt from PROMPT_COMMAND, readline then sends
// ESC[?2004h): measured in e2e-agent-answer, the page saw the mark without
// the mode in about one run in four. Wait for the mode a little longer.
const PASTE_WAIT = 2000;

// newTerminalWithInput opens a shell terminal at the current context's root
// and leaves text on its command line. The pane is read again right before
// the write: the shell may have exited meanwhile, and whether it turned
// bracketed paste on (bash and zsh do before their prompt) decides the text.
export async function newTerminalWithInput(text, { done = '已放进新终端，没有执行：改好后按回车运行' } = {}) {
  if (!editInput(text, { bracketedMode: true }).data) { toast('命令是空的', 'warn'); return false; }
  const info = await newTerminal();
  if (!info) return false;
  await afterPrompt(info.id);
  for (const t0 = Date.now(); Date.now() - t0 < PASTE_WAIT && paneOf(info.id) && !paneOf(info.id).bracketedMode;) await sleep(50);
  const pane = paneOf(info.id);
  if (!pane || pane.info?.alive === false) { toast('新终端已经关闭，命令没有写入', 'warn'); return false; }
  const out = editInput(text, { bracketedMode: pane.bracketedMode });
  if (out.error) { toast(out.error, 'warn'); return false; }
  if (!await writeTo(info.id, out.data)) return false;
  toast(done);
  return true;
}
