// Phone/browser control facts used by keep-awake. Browser commands have no done
// event on the page feed, so the last command keeps the session recent for five
// minutes. The native shell independently tracks the actual command lifetime.
export const BROWSER_CONTROL_LINGER_MS = 5 * 60 * 1000;

export class ControlActivity {
  constructor() {
    this.phoneOpen = new Set(); // macActivity id for an Agent phone command
    this.phoneTakeover = false; // internal/phone's user takeover/control session
    this.browserUntil = 0;      // last Agent browser command + five minutes
    this.browserTakeover = false;
  }

  noteMac(m) {
    if (m?.type === 'phoneControl') return this.setPhoneTakeover(m.active);
    if (m?.type !== 'macActivity' || !Number.isSafeInteger(m.id) || m.id <= 0 ||
        typeof m.op !== 'string' || !m.op.startsWith('phone.')) return false;
    if (m.done === true) return this.phoneOpen.delete(m.id);
    if (typeof m.run !== 'string' || !m.run || this.phoneOpen.has(m.id)) return false;
    this.phoneOpen.add(m.id);
    return true;
  }

  noteBrowser(m, now = Date.now()) {
    if (m?.type !== 'browserActivity' || m.op === 'ask-user' || !(m.run || m.terminal || m.session)) return false;
    this.browserUntil = now + BROWSER_CONTROL_LINGER_MS;
    return true; // also moves the expiry when the visible boolean stays true
  }

  setPhoneTakeover(active) {
    if (typeof active !== 'boolean' || this.phoneTakeover === active) return false;
    this.phoneTakeover = active;
    return true;
  }

  setBrowserTakeover(active) {
    if (this.browserTakeover === active) return false;
    this.browserTakeover = active;
    return true;
  }

  resetPhone() {
    const changed = this.phoneOpen.size > 0 || this.phoneTakeover;
    this.phoneOpen.clear();
    this.phoneTakeover = false;
    return changed;
  }

  resetBrowser() {
    const changed = this.browserUntil !== 0 || this.browserTakeover;
    this.browserUntil = 0;
    this.browserTakeover = false;
    return changed;
  }

  expire(now = Date.now()) {
    if (this.browserTakeover || !this.browserUntil || this.browserUntil > now) return false;
    this.browserUntil = 0;
    return true;
  }

  state(now = Date.now()) {
    return { phone: this.phoneOpen.size > 0 || this.phoneTakeover,
      browser: this.browserTakeover || this.browserUntil > now };
  }

  nextExpiry(now = Date.now()) {
    return !this.browserTakeover && this.browserUntil > now ? this.browserUntil : 0;
  }
}
