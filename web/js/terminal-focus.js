// Only windows sharing storage and Web Locks can order their focus changes.
// Reserve a number once per visible connection and foreground transition,
// never on each key or resize. Device clocks don't participate.
const key = 'argo-terminal-focus';

export async function sharedFocus(browser) {
  try {
    const locks = browser?.navigator?.locks;
    if (!locks) return null;
    const store = browser.localStorage;
    const group = await locks.request(key, () => {
      const prev = JSON.parse(store.getItem(key));
      if (prev?.group && Number.isSafeInteger(prev.seq)) return prev.group;
      const group = browser.crypto.randomUUID();
      store.setItem(key, JSON.stringify({ group, seq: 0 }));
      return group;
    });
    return {
      group,
      next(current) {
        return locks.request(key, () => {
          if (!current()) return;
          const state = JSON.parse(store.getItem(key));
          if (state?.group !== group) throw new Error('终端窗口组已重置');
          store.setItem(key, JSON.stringify({ group, seq: ++state.seq }));
          return state.seq;
        });
      },
    };
  } catch {
    // Private storage and insecure origins can lack cross-window coordination.
    return null;
  }
}

export const terminalFocus = await sharedFocus(globalThis.window);
