// FT63-05: on the page's first start the editor waits for the terminal.
// Opening VS Code is dozens of requests and a socket over the same tunnel the
// visible terminal's list read and io handshake use; measured in WebKit
// (warm start, 85/250 ms) the terminal became usable 0.4–0.8 s later with the
// editor column open. The editor's frame therefore starts once a visible
// terminal has its first screen, or after CAP_MS, whichever comes first. The
// gate opens once per page; later frames never wait.
export const EDITOR_BOOT_CAP_MS = 1500;

export function createEditorBootGate({ capMs = EDITOR_BOOT_CAP_MS, timers = globalThis } = {}) {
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

export const editorBootGate = createEditorBootGate();
