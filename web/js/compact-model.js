// FT7-02 「现在压缩」: which command an Agent's usage popover offers. Pure, so
// it runs under `node --test`. Managed Agents go through compactCommand;
// a CLI started by hand in a terminal through unmanagedCompactCommand.
import { usageMetrics } from './usage.js';
import { uiStatus } from './agentstate.js';

// Claude 系 wrappers run as engine "claude". Codex runs a
// pasted /compact in its TUI; loomd keeps slash commands off `codex queue`,
// which would hand them to the model as text (FT118-02, BG282-01). Other
// CLIs get no button.
const COMPACT = { claude: '/compact', codex: '/compact' };

// compactCommand → the command to send, or '' when the button is not shown:
// the context is in its warn zone and the Agent is idle (done or idle; not
// working, waiting, error or interrupted). The click asks again with the
// card as it is then, so a turn that started meanwhile sends nothing.
export function compactCommand(card) {
  if (!card || !Object.hasOwn(COMPACT, card.engine)) return '';
  const st = uiStatus(card);
  if (st !== 'done' && st !== 'idle') return '';
  return usageMetrics(card.usage).contextWarn ? COMPACT[card.engine] : '';
}

// unmanagedCompactCommand is compactCommand for a hand-started CLI's
// `terminal.unmanaged`: it finished its turn (state done; it has no idle),
// asks nothing, has a native session whose accounting says the context is in
// its warn zone (the same Argo line as above; the CLI's own threshold is not
// in its transcript). loomd re-reads all of it, the input box and any dialog
// before writing, so a click on a stale popover sends nothing.
export function unmanagedCompactCommand(u) {
  if (!u || !Object.hasOwn(COMPACT, u.engine) || !u.session) return '';
  if (u.state !== 'done' || u.ask) return '';
  return usageMetrics(u.usage).contextWarn ? COMPACT[u.engine] : '';
}
