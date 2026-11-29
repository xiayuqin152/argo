// Event marks, not a sampler: idle pages schedule nothing. Keep only the latest
// switch for each of at most 64 host/workspace/terminal identities. No text,
// pool traversal, layout reads or persistence belongs in this collector.
export const SWITCH_TIMING_SOURCE = 'page-terminal-switch';
const phases = ['revealMs', 'outputFlushMs', 'outputParsedMs', 'gridMs', 'nextFrameMs'];
const keyOf = ({ hostID, ws, id }) => JSON.stringify([hostID, ws, id]);

export class TerminalSwitchTimings {
  constructor({ now = () => performance.now(), frame = fn => requestAnimationFrame(fn),
    cancel = id => cancelAnimationFrame(id), limit = 64 } = {}) {
    this.now = now; this.frame = frame; this.cancel = cancel; this.limit = limit;
    this.records = new Map(); this.sequence = 0;
  }
  begin(scope) {
    this.forget(scope);
    if (this.records.size === this.limit) this.forget(this.records.values().next().value);
    const r = { source: SWITCH_TIMING_SOURCE, hostID: scope.hostID, ws: scope.ws, id: scope.id,
      sequence: ++this.sequence, requestedAt: this.now(), status: 'pending', reason: '',
      ...Object.fromEntries(phases.map(p => [p, null])), frame: null };
    this.records.set(keyOf(scope), r);
    return r;
  }
  current(r) { return !!r && this.records.get(keyOf(r)) === r && r.status === 'pending'; }
  pending(scope) {
    const r = this.records.get(keyOf(scope));
    return r?.status === 'pending' ? r : null;
  }
  mark(r, phase) {
    if (!this.current(r) || r[phase] !== null) return false;
    const index = phases.indexOf(phase);
    // Missing boundaries stay unknown; never invent an earlier zero timestamp.
    if (index < 0 || index > 0 && r[phases[index - 1]] === null) return false;
    r[phase] = this.now() - r.requestedAt;
    return true;
  }
  afterGrid(r, visible) {
    if (!this.mark(r, 'gridMs')) return;
    r.frame = this.frame(() => {
      r.frame = null;
      if (!this.current(r)) return;
      if (!visible()) { this.stop(r, 'not-visible'); return; }
      this.mark(r, 'nextFrameMs');
      r.status = 'complete';
    });
  }
  stop(r, reason) {
    if (!this.current(r)) return;
    if (r.frame !== null) this.cancel(r.frame);
    r.frame = null; r.status = 'partial'; r.reason = reason;
  }
  hidden() { for (const r of this.records.values()) this.stop(r, 'not-visible'); }
  read(scope) {
    const r = this.records.get(keyOf(scope));
    if (!r) return null;
    const { frame, ...out } = r;
    return out;
  }
  forget(scope) {
    const key = keyOf(scope), r = this.records.get(key);
    if (r?.frame !== null && r?.frame !== undefined) this.cancel(r.frame);
    this.records.delete(key);
  }
}

export const switchTimings = new TerminalSwitchTimings();
