// One output batch for every terminal pane on the page (perf_storm).
//
// TermFlow hands over the bytes of one WebSocket message at a time; until now
// each message was written into xterm immediately, from its own task. Under an
// output storm (hundreds of messages a second across the six or eight panes of
// a workspace) that is hundreds of parse tasks and hundreds of viewport syncs
// per second, and every pane that is not on screen pays for them even though
// xterm pauses its renderer. This module serialises the writes of all panes
// through one queue:
//
//   - bytes keep their order inside a pane; order between panes never matters
//     (each terminal has its own stream);
//   - off-screen panes share a frame and then wait out their parse cadence,
//     so parsing and viewport bookkeeping coalesce instead of following
//     every message;
//   - a pane that is on screen is written in the same task the bytes arrived
//     in, exactly as before this module. Deferring it by even one microtask
//     moved the parse past an animation-frame boundary now and then and cost
//     that write a frame of paint latency; the echo is what the user sees;
//   - a frame flush writes at most `frameBytes` and each pane at most its fair
//     share; the rest waits for the next flush, so one flooding pane cannot
//     make every other pane wait a full round;
//   - when the queue passes `forceBytes` (a tab that is not painting, rAF
//     throttled) the queue is handed to xterm at once, so acknowledgements
//     stay well inside ptyd's 480 KiB flow window and the dev machine is
//     never held back by an unacknowledged client.
//
// Pure and scheduler-injectable: node tests drive it without a browser.
import { joinBytes } from './inputbatch.js';

export const FRAME_BYTES = 512 << 10; // bytes handed to xterm per frame
export const CHUNK = 64 << 10;        // largest piece (matches ptyd's frame)
export const FORCE_BYTES = 256 << 10; // queued bytes that force an immediate flush
export const HIDDEN_GAP_MS = 100;     // off-screen panes are parsed at most this often
const enc = new TextEncoder();

export class TermBatch {
  // owner: { writeStream(bytes, cb), writeOp(fn, cb), isOnScreen() }
  constructor({
    schedule = (fn) => requestAnimationFrame(fn),
    cancel = (id) => cancelAnimationFrame(id),
    scheduleHidden = (fn, ms = 0) => setTimeout(fn, ms),
    cancelHidden = (id) => clearTimeout(id),
    now = () => performance.now(),
    isHidden = () => typeof document !== 'undefined' && document.hidden,
    frameBytes = FRAME_BYTES,
    chunk = CHUNK,
    forceBytes = FORCE_BYTES,
    hiddenGapMs = HIDDEN_GAP_MS,
  } = {}) {
    this._schedule = schedule;
    this._cancel = cancel;
    this._scheduleHidden = scheduleHidden;
    this._cancelHidden = cancelHidden;
    this._now = now;
    this._isHidden = isHidden;
    this._frameBytes = frameBytes;
    this._chunk = chunk;
    this._forceBytes = forceBytes;
    this._hiddenGap = hiddenGapMs;
    this._queues = new Map(); // owner -> { items, bytes, at }
    this._bytes = 0;
    this._frame = null;
    this.stats = { flushes: 0, frameFlushes: 0, forced: 0, bytes: 0, dropped: 0 };
  }
  get queued() { return this._bytes; }
  get size() { return this._queues.size; } // panes with cadence state
  get pending() { let n = 0; for (const q of this._queues.values()) n += q.items.length - q.at; return n; }
  // Stream bytes (or a command-block/resize operation) for one pane.
  push(owner, x, cb) {
    const q = this._queue(owner);
    let vis;
    if (typeof x === 'function') {
      q.items.push({ fn: x, cb });
    } else {
      if (typeof x === 'string') x = enc.encode(x);
      if (q.items.length === 0 && x instanceof Uint8Array && x.length <= this._chunk && this._bytes + x.length < this._forceBytes) {
        vis = this._visible(owner);
        if (vis) {
          this.stats.bytes += x.length;
          owner.writeStream(x, cb);
          q.last = this._now();
          return;
        }
      }
      // xterm yields every 12 ms anyway; the cap bounds one pane's share of a
      // flush and gives the flow-control callback a single place to land.
      let at = 0;
      do {
        const end = Math.min(x.length, at + this._chunk);
        q.items.push({ b: x.subarray(at, end), cb: end >= x.length ? cb : null });
        const n = end - at;
        q.bytes += n;
        this._bytes += n;
        at = end;
      } while (at < x.length);
    }
    if (this._bytes >= this._forceBytes) {
      this.stats.forced++;
      this._flush(true);
      return;
    }
    // The pane the user is looking at must not wait for a frame: write it
    // where the bytes arrived, exactly like A2. Off-screen panes go to the
    // shared frame below.
    if (vis ?? this._visible(owner)) this.flushOwner(owner);
    else this._kickFrame(q.last + this._hiddenGap);
  }
  // Hand everything this pane has queued to xterm now (a pane was revealed: a
  // switch back must show the latest screen, not the screen of the last frame).
  flushOwner(owner) {
    const q = this._queues.get(owner);
    if (!q) return;
    this._drain(owner, q, Infinity);
    q.last = this._now(); // a reveal is also the last parse for the cadence
    if (this._frame) this._schedulePending();
  }
  // A view is being reset or released: its queued bytes belong to the old
  // screen and must not land after the reset (the replay that follows covers
  // the screen; the connection's ack window is new).
  drop(owner) {
    const q = this._queues.get(owner);
    if (!q) return;
    this._bytes -= q.bytes;
    this.stats.dropped += q.bytes;
    this._queues.delete(owner);
    this._schedulePending();
  }
  // A visibility transition hands off any suspended frame/timer before the
  // next output chooses the page's current scheduler.
  flushAll() { this._flush(true); }

  _queue(owner) {
    let q = this._queues.get(owner);
    if (!q) this._queues.set(owner, q = { items: [], bytes: 0, at: 0, last: -Infinity });
    return q;
  }
  _visible(owner) {
    try { return !!owner.isOnScreen?.(); } catch { return false; }
  }
  _schedulePending() {
    let next = Infinity;
    for (const q of this._queues.values()) if (q.items.length) next = Math.min(next, q.last + this._hiddenGap);
    if (next === Infinity) { this._cancelFrame(); return; }
    // Revealing or dropping the earliest owner can move the deadline later.
    if (this._frame && this._frame.deadline < next) this._cancelFrame();
    this._kickFrame(next);
  }
  _kickFrame(deadline) {
    const now = this._now();
    deadline = Math.max(now, deadline);
    if (this._frame) {
      if (this._frame.deadline <= deadline) return;
      this._cancelFrame();
    }
    const run = () => { this._frame = null; this._flush(); };
    // A visible page can contain only cooling off-screen panes. Wait for
    // their earliest deadline instead of scanning them on every paint.
    // A hidden tab does not get animation frames. Timers still run (throttled
    // to about one a second in the background), which is enough to keep a
    // 36-60 KB/s stream far below ptyd's 480 KiB pause point.
    const ms = deadline - now;
    const timer = ms > 0 || this._isHidden();
    this._frame = { timer, deadline, id: timer ? this._scheduleHidden(run, ms) : this._schedule(run) };
  }
  _cancelFrame() {
    if (!this._frame) return;
    const { timer, id } = this._frame;
    this._frame = null;
    if (timer) this._cancelHidden(id);
    else this._cancel(id);
  }
  // Off-screen panes are parsed at most every `hiddenGap` ms. Parsing them on
  // every frame put a burst of other panes' parse tasks into the same frames
  // as the one the user is looking at, and its paint waited for them
  // (measured +3-5 ms). All bytes are still parsed, in order; a pane that is
  // revealed flushes at once (flushOwner). force skips the cadence.
  _flush(force = false) {
    if (force) this._cancelFrame();
    const now = this._now();
    const owners = [];
    let wake = Infinity;
    for (const [owner, q] of this._queues) {
      if (!q.items.length) continue;
      const due = force || this._visible(owner) || now - q.last >= this._hiddenGap;
      if (due) owners.push(owner);
      else wake = Math.min(wake, q.last + this._hiddenGap);
    }
    if (!owners.length) {
      if (this.pending) this._kickFrame(wake === Infinity ? now : wake);
      return;
    }
    // One visibility check per owner per flush; isOnScreen walks the tab tree.
    const vis = new Map(owners.map((owner) => [owner, this._visible(owner)]));
    owners.sort((a, b) => Number(vis.get(b)) - Number(vis.get(a)));
    const share = Math.max(this._chunk, Math.floor(this._frameBytes / owners.length));
    let budget = this._frameBytes;
    for (const owner of owners) {
      const q = this._queues.get(owner);
      if (!q) continue;
      budget -= this._drain(owner, q, Math.min(share, budget));
      q.last = now;
    }
    // What the fair share left over goes to the panes that still have data,
    // visible first (same order), until the frame budget is spent.
    if (budget > 0) {
      for (const owner of owners) {
        const q = this._queues.get(owner);
        if (!q) continue;
        budget -= this._drain(owner, q, budget);
        if (budget <= 0) break;
      }
    }
    this.stats.flushes++;
    this.stats.frameFlushes++;
    // A pane that became visible while its bytes waited must not sit out the
    // off-screen cadence.
    for (const [owner, q] of this._queues) {
      if (!q.items.length || !this._visible(owner)) continue;
      this._drain(owner, q, Infinity);
    }
    // Bytes left stay queued. Nothing is ever dropped.
    this._schedulePending();
  }
  // Hands items to the owner while their bytes fit the budget. Consecutive
  // byte items are joined into one write: that is what makes a storm one
  // xterm write per pane per flush instead of one per WebSocket message, and
  // xterm then parses them in one pass. A zero-byte operation (a block mark, a
  // resize, an empty replay write) stays in order and is never counted
  // against the byte budget.
  _drain(owner, q, cap) {
    let used = 0;
    while (q.at < q.items.length) {
      const it = q.items[q.at];
      const n = it.b ? it.b.length : 0;
      if (n && used + n > cap) break;
      q.at++;
      q.bytes -= n; this._bytes -= n;
      if (it.fn) {
        owner.writeOp(it.fn, it.cb);
        continue;
      }
      // Join the run of byte items that follows, up to the budget.
      let parts = [it.b], cbs = it.cb ? [it.cb] : [], total = n;
      let buf = n ? it.b.buffer : null, start = n ? it.b.byteOffset : 0, end = start + n, contig = true;
      while (q.at < q.items.length) {
        const nx = q.items[q.at];
        if (nx.fn) break;
        const m = nx.b.length;
        if (m && used + total + m > cap) break;
        q.at++;
        q.bytes -= m; this._bytes -= m;
        if (contig && m) {
          if (!buf) { buf = nx.b.buffer; start = nx.b.byteOffset; end = start + m; }
          else if (nx.b.buffer === buf && nx.b.byteOffset === end) end += m;
          else contig = false;
        }
        parts.push(nx.b);
        if (nx.cb) cbs.push(nx.cb);
        total += m;
      }
      this.stats.bytes += total;
      used += total;
      if (parts.length === 1) owner.writeStream(parts[0], it.cb);
      else {
        const merged = total === 0 ? parts[0] : (contig && buf ? new Uint8Array(buf, start, total) : joinBytes(parts));
        owner.writeStream(merged, cbs.length === 1 ? cbs[0] : () => { for (const cb of cbs) cb(); });
      }
    }
    if (q.at >= q.items.length) { q.items.length = 0; q.at = 0; }
    else if (q.at > 64 && q.at * 2 > q.items.length) { q.items = q.items.slice(q.at); q.at = 0; }
    return used;
  }
}
