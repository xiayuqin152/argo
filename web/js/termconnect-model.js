// When the page opens the io stream of a terminal it is not showing (docs/api.md
// v1.10 「终端」, W1). Pure and node-testable: terminals.js passes in what it
// sees and gets back one decision.
//
// A workspace switch connects what the user sees first. Once those streams are
// live, the hidden terminals of the workspace connect one by one in the
// background, so that switching to one of them later is instant (its output
// is already on screen) and its title and exit keep following the stream.
// (terminals.js starts one hidden terminal, the next tab's, together with the
// visible ones, so that its handshake is not queued behind the sockets the
// switch opens meanwhile; it counts as one of the connections below.) The
// background work must never make the visible terminal feel slower:
//   - at most BG_MAX_INFLIGHT background connections at a time;
//   - none while a visible terminal is still connecting or replaying;
//   - none within BG_INPUT_QUIET_MS of the user's last keystroke;
//   - none within BG_OUTPUT_QUIET_MS of the last byte a visible terminal got,
//     except that a visible terminal which never goes quiet (a working agent
//     redraws its spinner all the time) shares the output hold across the
//     queued terminals. Replaying one hidden screen costs a few 12 ms
//     parser slices, far less than the eight simultaneous replays this
//     replaces, while an unbounded hold would leave every hidden tab to
//     connect only when the user opens it;
//   - a run that fires more than BG_LATE_MS after its time does not judge the
//     quiet: the page was busy, so the input and output that arrived meanwhile
//     may still be queued behind this timer. It looks again one task later
//     (within the same 2 s cap), after they have been handled.
export const BG_MAX_INFLIGHT = 2;
export const BG_INPUT_QUIET_MS = 500;
export const BG_OUTPUT_QUIET_MS = 150;
export const BG_MAX_DEFER_MS = 2000;
export const BG_RECHECK_MS = 300;
export const BG_LATE_MS = 20;

// → {start, wait, deferFrom}: start the next queued connection now, or look
// again in `wait` ms (0 with nothing to wait for: the queue is empty, or an
// event such as a stream going live will ask again). `deferFrom` is the origin
// of the output hold for the next call: it only runs while output is the one
// thing in the way, so time spent behind a connecting visible terminal or a
// full set of slots does not count against the 2 s. `late`: how long after its
// scheduled time this run fired.
export function nextBackground({ now, queued, inflight, visiblePending, lastInputAt, lastOutputAt, deferFrom, late = 0 }) {
  if (queued <= 0) return { start: false, wait: 0, deferFrom };
  if (visiblePending || inflight >= BG_MAX_INFLIGHT) return { start: false, wait: BG_RECHECK_MS, deferFrom: now };
  const held = now - deferFrom;
  if (late > BG_LATE_MS && held < BG_MAX_DEFER_MS) return { start: false, wait: 1, deferFrom };
  const sinceInput = now - lastInputAt;
  if (sinceInput < BG_INPUT_QUIET_MS) return { start: false, wait: BG_INPUT_QUIET_MS - sinceInput, deferFrom: now };
  const sinceOutput = now - lastOutputAt;
  // A busy stream used to impose the entire two seconds on every tab.
  // Space replays by at least a quiet window, even for a very long queue.
  const outputHold = Math.max(BG_OUTPUT_QUIET_MS, Math.ceil(BG_MAX_DEFER_MS / queued));
  if (sinceOutput < BG_OUTPUT_QUIET_MS && held < outputHold) {
    return { start: false, wait: Math.min(BG_OUTPUT_QUIET_MS - sinceOutput, outputHold - held), deferFrom };
  }
  return { start: true, wait: 0, deferFrom: now };
}
