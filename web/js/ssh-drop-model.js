// FT66-02: when an ssh session dropped (lid closed, network changed: ssh
// exits 255) the pane offers 「重新连接」. Pure so node --test covers it.
//
// Evidence: loomd's terminal.remoteEnded is the last session process it saw,
// read from the process table (argv, never command-block text); the command
// block that ran it says how it ended. The block is untrusted output, so it
// only decides whether to *offer* the button; what the button types is
// remoteEnded.line, rebuilt from argv. Nothing is typed without a click.

const SLACK_MS = 1000; // ptyd's started/durationMs are rounded to the ms; allow clock jitter

const at = (iso) => { const t = Date.parse(iso || ''); return Number.isNaN(t) ? null : t; };

// The newest command of the pane (prompt records are not commands).
export function latestCommand(blocks) {
  let best = null;
  for (const b of blocks || []) if (b && b.state !== 'prompt' && (!best || b.seq > best.seq)) best = b;
  return best;
}

// null, or the drop to offer: {host, target, line, key}. retriedAfter is the
// newest command's seq when the user pressed 「重新连接」 here: a retry that
// fails at once (still offline) is never seen alive by loomd, so the very
// next command counts by order (seq, no clock: the page may run on another
// machine); anything after it is the user's own.
// dismissed is the key the user closed (or already reconnected from).
export function sshDrop(info, blocks, { retriedAfter = 0, dismissed = '' } = {}) {
  const e = info?.remoteEnded;
  if (!info?.alive || info.remote || !e || e.via !== 'ssh' || !e.line) return null;
  const b = latestCommand(blocks);
  if (!b || b.state !== 'done' || b.exit !== 255) return null;
  const started = at(b.started), seen = at(e.seenAt);
  if (started === null || seen === null) return null;
  const end = started + (b.durationMs || 0);
  const covers = started <= seen + SLACK_MS && seen <= end + SLACK_MS;
  const retried = retriedAfter > 0 && b.seq === retriedAfter + 1;
  if (!covers && !retried) return null;
  const key = `${e.seenAt}|${b.seq}`;
  if (key === dismissed) return null;
  return { host: e.host, target: e.target || e.host, line: e.line, key };
}

// What the button types: go to the end of the line and erase it first (a
// half-typed command must not be glued to the ssh line), then the line, then
// Enter. ^E ^U does that in bash, zsh and fish (emacs keys).
export const reconnectInput = (line) => `\x05\x15${line}\r`;

// The click re-reads the terminal first. Typing only when the fresh state is
// still the drop that was shown: a reconnect from elsewhere, another command
// or a live session since then means the button is stale.
export function stillDropped(shownKey, info, blocks, opts) {
  const d = sshDrop(info, blocks, opts);
  return !!d && d.key === shownKey;
}

export function dropText(d) {
  return {
    text: `到 ${d.host} 的 ssh 已断开`,
    title: `${d.target}\n点「重新连接」在本地 shell 里重新执行：${d.line}`,
  };
}
