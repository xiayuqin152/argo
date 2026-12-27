// Page side of the ptyd stream protocol (docs/api.md v1.10 「终端」, ptyd
// protocol.go): one TermFlow per terminal view, pure (node-testable).
//
//   attach   /api/terminals/{id}/io?flow=1[&since=N]
//   ← {type:"snapshot", modes, cols, rows, offset, end, prefix, resume, outputEndSupported}
//   ← binary: when prefix > 0 first one frame of exactly `prefix` bytes that
//     restores the modes (not part of the stream offsets), then output from
//     stream offset `offset`: the replay (≤ 1 MiB) followed by live output
//   ← {type:"gap", dropped} then a fresh snapshot (+ prefix) and the replay
//     from the oldest safe boundary still buffered; the ack window restarts
//   ← {type:"exit", code} reports process state; bytes can still follow it
//   ← {type:"output-end", end} only with advertised support, after the reader
//     also finishes: parser completion at this offset permits local reflow
//   ← {type:"output-error", reason} fails this delivery even without a snapshot
//   → {type:"ack", n} for every ~32 KiB processed bytes (prefix included)
//
// Rules: a reattach passes since=<offset of the next byte> so a resumed view
// (resume:true) is neither reset nor replayed; the screen is reset only when
// the server cannot resume (or after a gap) and then the replay goes into the
// terminal in one write per geometry segment. Live output is acknowledged after xterm processed it,
// which is the back-pressure; replay bytes are acknowledged on receipt (the
// server would otherwise stop at 480 KiB before the replay is complete).
//
// `end` is captured with the snapshot under the PTY lock. Frame sizes and
// idle timers cannot identify this boundary: title/block events split frames.
// Final F and parsed completion belong to the retained screen. An empty,
// supported resume confirms that fact; fresh replay rebuilds it. Conflicting
// final markers or post-final bytes latch failure until a fresh snapshot.
export const ACK_EVERY = 32 << 10;
export const FRAME_MAX = 64 << 10;

export class TermFlow {
  // io: {write(bytes, cb), reset(), ack(n), resize(cols, rows), ready(), ended(), failed(reason)}
  constructor(io) {
    this.io = io;
    this.offset = -1;      // stream offset of the next byte; -1 unknown
    this.screen = false;   // the terminal shows something from this stream
    this.replay = null;    // [Uint8Array] while collecting a replay
    this.prefixLeft = 0;   // mode-restore bytes still expected
    this.unacked = 0;      // processed bytes not acknowledged yet
    this.epoch = 0;        // bumps on every snapshot: callbacks of older writes do not ack
    this.screenEpoch = 0;  // only a fresh screen invalidates queued geometry; resume retains its bytes
    this.streamEpoch = ''; // ptyd terminal stream incarnation ('legacy' when omitted by older ptyd)
    this.replayEnd = 0;
    this.sizes = [];
    this.outputEndSupported = false;
    this.finalOffset = null; // accepted final F belongs to the retained screen
    this.outputFailure = null; // latched until a fresh snapshot rebuilds that screen
    this.ending = false;
    this.ended = false;    // the explicit final output marker has passed the parser
    this.stats = { snapshots: 0, resumes: 0, resets: 0, replays: 0, replayBytes: 0, writes: 0, acks: 0, ackedBytes: 0, gaps: 0 };
  }
  // since=… for the next attach, or null
  since() { return this.screen && !this.outputFailure && this.offset >= 0 ? this.offset : null; }
  sinceEpoch() { return this.since() !== null ? (this.streamEpoch || 'legacy') : null; }
  // A connection opened; its snapshot decides between resume and reset.
  open() {
    this.replay = null; this.prefixLeft = 0; this.unacked = 0; this.epoch++;
    this.outputEndSupported = false; // the new attachment must advertise its own capability
    this.ending = false; // revoke a pending callback, not an already parsed screen fact
    if (this.outputFailure) this.io.failed?.(this.outputFailure);
  }
  snapshot(m) {
    // Older daemons have no exact replay boundary or geometry history. Do
    // not interpret that stream at guessed dimensions or enter a NaN loop.
    if (!Number.isSafeInteger(m?.end) || m.end < (m.offset || 0)) return false;
    this.stats.snapshots++;
    this.epoch++;
    this.outputEndSupported = m.outputEndSupported === true;
    this.ending = false;
    this.unacked = 0;
    const offset = Number.isFinite(m?.offset) ? m.offset : 0;
    this.prefixLeft = Math.max(0, m?.prefix | 0);
    if (m?.resume && (this.outputFailure || (this.outputEndSupported && this.finalOffset !== null &&
        (offset !== this.offset || offset !== this.finalOffset || m.end !== this.finalOffset || this.prefixLeft || m.sizes?.length)))) {
      // A contradictory resume is not permission to discard the retained
      // failure/final F and pretend that a fresh authoritative replay arrived.
      this.fail('invalid-boundary');
      return true;
    }
    const nextStreamEpoch = typeof m?.streamEpoch === 'string' && m.streamEpoch ? m.streamEpoch : 'legacy';
    const sameStreamEpoch = !this.streamEpoch || nextStreamEpoch === this.streamEpoch;
    if (m?.resume && sameStreamEpoch && this.screen && offset === this.offset) {
      this.stats.resumes++;
    } else {
      this.screenEpoch++;
      this.finalOffset = null;
      this.ended = false;
      if (this.outputFailure) { this.outputFailure = null; this.io.failed?.(null); }
      if (this.screen) {
        this.io.reset(); this.stats.resets++; this.screen = false;
      }
    }
    this.streamEpoch = nextStreamEpoch;
    // A legacy attachment cannot confirm the retained completion contract.
    // It keeps its published sizing path; a failed screen still needs fresh replay.
    if (!this.outputEndSupported) { this.finalOffset = null; this.ended = false; }
    // Empty resume of a completed screen must never round-trip through the
    // recorded server grid. Fresh replay above discarded that completion.
    if (!this.outputFailure && !this.ended) this.io.resize?.(m.cols, m.rows);
    this.offset = offset;
    this.sizes = [...(m.sizes || [])];
    this.replay = [];
    this.replayEnd = m.end;
    if (!this.prefixLeft && this.offset === this.replayEnd) this.flushReplay();
    return true;
  }
  gap() {
    this.stats.gaps++;
    this.offset = -1; // the snapshot that follows cannot resume
    this.epoch++; this.ending = this.ended = false; this.finalOffset = null;
  }
  data(b) {
    if (this.outputFailure) return;
    if (b.length && this.finalOffset !== null) { this.fail('invalid-boundary'); return; }
    const prefix = this.prefixLeft > 0;
    if (prefix) this.prefixLeft = Math.max(0, this.prefixLeft - b.length);
    if (prefix) {
      this.replay.push(b);
      this.ackNow(b.length);
      if (!this.prefixLeft && this.offset === this.replayEnd) this.flushReplay();
      return;
    }
    while (this.replay) {
      const boundary = this.sizes[0]?.offset ?? this.replayEnd;
      const n = Math.min(b.length, boundary - this.offset);
      if (n) {
        this.replay.push(b.subarray(0, n));
        this.ackNow(n);
        this.offset += n;
        b = b.subarray(n);
      }
      if (this.offset === boundary && this.sizes.length) {
        this.writeReplay();
        const g = this.sizes.shift();
        this.io.resize?.(g.cols, g.rows);
      }
      if (this.offset === this.replayEnd && !this.sizes.length) this.flushReplay();
      if (!b.length && this.sizes[0]?.offset !== this.offset) return;
    }
    if (this.offset >= 0) this.offset += b.length;
    this.write(b, true);
  }
  writeReplay(done) {
    const parts = this.replay;
    const n = parts.reduce((s, x) => s + x.length, 0);
    let all;
    if (parts.length === 1) {
      all = parts[0];
    } else {
      all = new Uint8Array(n);
      let o = 0;
      for (const x of parts) { all.set(x, o); o += x.length; }
    }
    this.replay = [];
    this.stats.replayBytes += n;
    this.write(all, false, done);
  }
  flushReplay() {
    if (!this.replay) return;
    const parts = this.replay;
    this.replay = null;
    const n = parts.reduce((s, x) => s + x.length, 0);
    // A resume at the current offset has no replay at all. It is not a replay
    // (and is not counted as one); the empty write only keeps the ready
    // callback ordered behind anything already queued for the parser.
    if (!n) { this.write(new Uint8Array(0), false, () => this.io.ready?.()); return; }
    this.stats.replays++;
    this.stats.replayBytes += n;
    let all;
    if (parts.length === 1) {
      all = parts[0];
    } else {
      all = new Uint8Array(n);
      let o = 0;
      for (const x of parts) { all.set(x, o); o += x.length; }
    }
    this.write(all, false, () => this.io.ready?.());
  }
  write(b, ack, done) {
    this.screen = true;
    this.stats.writes++;
    const epoch = this.epoch;
    const len = b.length;
    this.io.write(b, () => {
      if (epoch !== this.epoch) return;
      if (ack) this.ackNow(len);
      done?.();
    });
  }
  ackNow(n) {
    this.unacked += n;
    if (this.unacked >= ACK_EVERY) { const k = this.unacked; this.unacked = 0; this.stats.acks++; this.stats.ackedBytes += k; this.io.ack(k); }
  }
  // exit only describes the process. The advertised output-end marker
  // follows its final bytes, including any tail read after process exit.
  end(offset) {
    if (this.outputFailure) return false;
    if (!this.outputEndSupported || !Number.isSafeInteger(offset) || offset < 0 || offset !== this.offset || this.replay !== null || this.prefixLeft ||
        (this.finalOffset !== null && offset !== this.finalOffset)) return this.fail('invalid-boundary');
    if (this.ending || this.ended) return true;
    this.finalOffset = offset;
    this.ending = true;
    this.write(new Uint8Array(0), false, () => {
      if (this.outputFailure || !this.ending || this.finalOffset !== offset) return;
      this.ending = false;
      this.ended = true;
      this.io.ended?.();
    });
    return true;
  }
  fail(reason) {
    if (!this.outputFailure) {
      this.outputFailure = reason;
      this.ending = this.ended = false;
      this.io.failed?.(reason);
    }
    return false;
  }
  // the connection went away: a pending replay still belongs on screen
  closed() {
    // Mode-restore bytes are outside the stream offsets. If they never
    // arrived, resuming at offset would skip them; require a fresh snapshot.
    // Invalidate the offset so another open/close without a snapshot cannot
    // make this screen resumable again when open() clears prefixLeft.
    if (this.prefixLeft) this.offset = -1;
    if (this.replay) this.flushReplay();
    this.epoch++;
    this.ending = false;
  }
}
