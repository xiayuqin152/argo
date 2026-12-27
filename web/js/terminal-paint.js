// Let a visible terminal paint before starting nonessential background work.
export const TERMINAL_PAINT_CAP_MS = 1500;

export function createPaintGate({ capMs = TERMINAL_PAINT_CAP_MS, timers = globalThis } = {}) {
  let opened = false;
  let release = null;
  let waiting = null;
  const open = () => {
    if (opened) return;
    opened = true;
    release?.();
  };
  return {
    open,
    get opened() { return opened; },
    // Resolves when the gate opens, at most capMs after the first wait.
    wait() {
      if (opened) return Promise.resolve();
      if (!waiting) {
        waiting = new Promise((resolve) => { release = resolve; });
        timers.setTimeout(open, capMs);
      }
      return waiting;
    },
  };
}

export const firstTerminalPaint = createPaintGate();
