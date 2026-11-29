// Coalesces bursts of terminal input into one frame per animation frame
// (docs/api.md v1.10 「滚轮」, v1.15 OR-8). In an alternate-screen program
// every wheel notch becomes an arrow key or a mouse report; sent one by one,
// each costs a round trip to the dev machine (herdr's remote scroll lag).
// Pure: the scheduler is injectable so it can be tested without a browser.
// Parts are strings by default; `join` combines them (joinBytes for bytes).
export function frameBatcher(send, schedule = (fn) => requestAnimationFrame(fn), join = (parts) => parts.join('')) {
  let parts = [];
  let pending = false;
  const flush = () => {
    pending = false;
    const out = parts;
    parts = [];
    if (!out.some((x) => x.length)) return;
    send(join(out));
  };
  return {
    push(s) {
      parts.push(s);
      if (!pending) { pending = true; schedule(flush); }
    },
    // sends what is queued now (before other input, to keep the order)
    flush,
    // a frame is open: input pushed now goes out with it
    get pending() { return pending; },
    get queued() { return parts.reduce((n, x) => n + x.length, 0); },
  };
}

export function joinBytes(parts) {
  const all = new Uint8Array(parts.reduce((n, x) => n + x.length, 0));
  let o = 0;
  for (const x of parts) { all.set(x, o); o += x.length; }
  return all;
}

// loomd reads at most 1 MiB per WebSocket message and closes the connection
// when one is larger, losing the whole paste. A message carries at most
// INPUT_CHUNK bytes; a paste above INPUT_MAX is refused (never half-sent).
export const INPUT_CHUNK = 64 << 10;
export const INPUT_MAX = 8 << 20;

// orderedInput keeps a terminal's input in typing order across its two
// transports (PS-1). While the WebSocket is not open, input goes out over the
// HTTP fallback, one request at a time; what is typed while a request is in
// flight waits and leaves with the next one (joined, at most `size` bytes per
// request, never mixing user and terminal-generated input). Once the socket
// is open the queue keeps draining in order, now over the socket, and only an
// empty queue lets input go straight to it: a key typed after the socket
// opened can never overtake one still waiting for its HTTP turn. The first
// key leaves at once either way. A request without an answer after
// `timeoutMs` is given up (BG1-09): it counts as refused (the input may not
// have arrived), and what follows goes on, over the socket once it is open.
//   ws(bytes, user)           sends on the open socket and returns true, else false
//   http(bytes, user, signal) settles to false when loomd refused the bytes or
//                             the signal aborted the request
//   onLost({aborted})         a refused request of ordinary input (one key is
//                             lost, not the terminal: the next input still goes)
//   onCut({sent, total, aborted})  a refused piece of a split paste (pushAll,
//                             FT59-06): the rest of that paste is dropped
//                             instead of leaving a hole in the middle, and a
//                             cut bracketed paste whose opening piece went
//                             out is closed with ESC[201~
// push() and pushAll() resolve to whether their bytes were handed to the
// socket or written. run(fn, ms) runs a write only HTTP can carry (a quick
// command, a page write) in queue order: fn(signal) starts after everything
// pushed before it has left, aborted after `ms` (default the same timeout),
// and what is pushed after it waits for it; fn reports its own failure.
export const INPUT_HTTP_TIMEOUT_MS = 3000;
const PASTE_END = new TextEncoder().encode('\x1b[201~');
const opens = (b) => b.length >= 6 && b[0] === 0x1b && b[1] === 0x5b && b[2] === 0x32 && b[3] === 0x30 && b[4] === 0x30 && b[5] === 0x7e;
const closes = (b) => { for (let i = b.length - 6; i >= 0; i--) if (b[i] === 0x1b && b[i + 1] === 0x5b && b[i + 2] === 0x32 && b[i + 3] === 0x30 && b[i + 4] === 0x31 && b[i + 5] === 0x7e) return true; return false; };
export function orderedInput(ws, http, size = INPUT_CHUNK, timeoutMs = INPUT_HTTP_TIMEOUT_MS, { onLost = () => {}, onCut = () => {} } = {}) {
  const queue = []; // {bytes, user, group?, done: [resolve]} or {fn, ms, done} not sent yet
  let busy = false;
  const sent = (item) => {
    const g = item.group;
    if (!g) return;
    if (!g.sent && opens(item.bytes)) g.open = true;
    if (closes(item.bytes)) g.open = false;
    g.sent += item.bytes.length;
  };
  const refused = (item, aborted) => {
    const g = item.group;
    if (!g) { onLost({ aborted }); return; }
    g.cut = true;
    // The end marker leaves first, before any input typed after the paste.
    if (g.open) queue.unshift({ bytes: PASTE_END, user: item.user, done: [] });
    onCut({ sent: g.sent, total: g.total, aborted });
  };
  const pump = async () => {
    busy = true;
    try {
      while (queue.length) {
        const item = queue.shift();
        const { bytes, user, fn, ms, done } = item;
        if (item.group?.cut) { for (const d of done) d(false); continue; }
        let ok = !fn && ws(bytes, user), aborted = false;
        if (!ok) {
          const ctl = new AbortController();
          const timer = setTimeout(() => ctl.abort(), ms ?? timeoutMs);
          try { ok = (await (fn ? fn(ctl.signal) : http(bytes, user, ctl.signal))) !== false; } finally { clearTimeout(timer); }
          aborted = ctl.signal.aborted;
        }
        if (!fn) { if (ok) sent(item); else refused(item, aborted); }
        for (const d of done) d(ok);
      }
    } finally {
      busy = false;
    }
  };
  const add = (bytes, user, group) => {
    if (!busy && !queue.length && ws(bytes, user)) { if (group) sent({ bytes, group }); return Promise.resolve(true); }
    return new Promise((resolve) => {
      const last = queue[queue.length - 1];
      if (last && !last.fn && last.user === user && last.group === group && last.bytes.length + bytes.length <= size) { last.bytes = joinBytes([last.bytes, bytes]); last.done.push(resolve); }
      else queue.push({ bytes, user, group, done: [resolve] });
      if (!busy) pump();
    });
  };
  return {
    push(bytes, user = true) { return add(bytes, user, null); },
    // the pieces of one paste (splitInput): one group
    pushAll(pieces, user = true) {
      const group = { total: pieces.reduce((n, p) => n + p.length, 0), sent: 0, open: false, cut: false };
      return Promise.all(pieces.map((p) => add(p, user, group))).then((r) => r.every(Boolean));
    },
    run(fn, ms = timeoutMs) {
      return new Promise((resolve) => {
        queue.push({ fn, ms, done: [resolve] });
        if (!busy) pump();
      });
    },
    // input is waiting for (or riding on) an HTTP request
    get pending() { return busy; },
  };
}

// splitInput cuts bytes into consecutive pieces of at most `size`, each ending
// on a UTF-8 character boundary (a continuation byte never starts a piece).
export function splitInput(bytes, size = INPUT_CHUNK) {
  if (bytes.length <= size) return [bytes];
  const out = [];
  for (let at = 0; at < bytes.length;) {
    let end = Math.min(at + size, bytes.length);
    if (end < bytes.length) while (end > at + 1 && (bytes[end] & 0xc0) === 0x80) end--;
    out.push(bytes.subarray(at, end));
    at = end;
  }
  return out;
}
