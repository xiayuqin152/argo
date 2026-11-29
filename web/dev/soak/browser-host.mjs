// Minimal Mac-host stand-in for the real browser broker (`GET
// /api/browser/host`). It owns no pixels: it answers the page's native
// `browser` messages by driving the server's catalog — adopt on open, state on
// navigate, closed on close, ui on activate/reorder — so the Web UI's browser
// pane runs its real code path instead of a mock server's shortcut.
//
// It is deliberately small: the soak exercises the page and the broker's
// catalog/lease machinery, not WKWebView.

import { RawWebSocket } from '../raw-ws.mjs';

let seq = 0;
const nextId = (p) => `${p}${++seq}`;

export class BrowserHost {
  constructor({ url, token, origin, log = () => {} }) {
    this.url = url;
    this.token = token;
    this.origin = origin;
    this.log = log;
    this.ws = null;
    this.epoch = '';
    this.revision = 0;
    this.tabs = new Map();
    this.pendingAdopt = new Map();
    this.pendingUi = new Map();
    this.ready = false;
    this.closed = false;
    this.failures = [];
  }

  connect(timeoutMs = 15000) {
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error('浏览器宿主连接超时')), timeoutMs);
      const ws = new RawWebSocket(this.url, {
        headers: { Authorization: `Bearer ${this.token}`, Origin: this.origin },
      });
      this.ws = ws;
      ws.onopen = () => this.log('browser-host: 已连接');
      ws.onmessage = (e) => {
        let msg;
        try { msg = JSON.parse(String(e.data)); } catch { return; }
        this.onMessage(msg, () => { clearTimeout(timer); resolve(this); }, reject);
      };
      ws.onclose = () => {
        const wasReady = this.ready;
        this.closed = true;
        for (const p of [...this.pendingAdopt.values()]) p.reject(new Error('浏览器宿主连接已关闭'));
        for (const p of [...this.pendingUi.values()]) p.reject(new Error('浏览器宿主连接已关闭'));
        this.pendingAdopt.clear();
        this.pendingUi.clear();
        if (!wasReady) { clearTimeout(timer); reject(new Error('浏览器宿主在 hello 前关闭')); }
      };
      setTimeout(() => { if (!this.ready) { clearTimeout(timer); reject(new Error('浏览器宿主 10 秒内没有 ready')); } }, 10000);
    });
  }

  onMessage(msg, resolveReady, reject) {
    switch (msg.type) {
      case 'hello': {
        this.epoch = msg.epoch;
        this.revision = msg.catalog?.revision ?? msg.revision ?? 0;
        for (const t of msg.catalog?.tabs || []) this.tabs.set(t.id, t);
        this.send({ type: 'ready', protocol: 1, epoch: this.epoch, revision: this.revision });
        this.ready = true;
        resolveReady?.();
        break;
      }
      case 'catalog': {
        this.revision = msg.catalog?.revision ?? msg.revision ?? this.revision;
        this.tabs.clear();
        for (const t of msg.catalog?.tabs || []) this.tabs.set(t.id, t);
        break;
      }
      case 'adopted': {
        const p = this.pendingAdopt.get(msg.requestId);
        if (!p) break;
        this.pendingAdopt.delete(msg.requestId);
        this.tabs.set(msg.tab.id, msg.tab);
        p.resolve(msg.tab);
        break;
      }
      case 'adoptError': {
        const p = this.pendingAdopt.get(msg.requestId);
        if (!p) break;
        this.pendingAdopt.delete(msg.requestId);
        p.reject(new Error(`浏览器新建标签失败：${msg.error || msg.code}`));
        break;
      }
      case 'uiResult': {
        const p = this.pendingUi.get(msg.requestId);
        if (!p) break;
        this.pendingUi.delete(msg.requestId);
        msg.ok ? p.resolve(msg) : p.reject(new Error(`浏览器界面操作失败：${msg.error || msg.code}`));
        break;
      }
      case 'replaced':
        this.closed = true;
        this.failures.push('浏览器宿主被替换');
        break;
      case 'grantState':
      case 'heartbeatAck':
      case 'cancel':
      case 'reply':
      case 'closedAck':
        break;
      default:
        break;
    }
  }

  send(msg) {
    if (!this.ws || this.ws.readyState !== 1) return false;
    this.ws.send(JSON.stringify(msg));
    return true;
  }

  async adopt(ws, url) {
    if (!this.ready) throw new Error('浏览器宿主未就绪');
    const requestId = nextId('a');
    const provisional = nextId('p');
    const done = new Promise((resolve, reject) => this.pendingAdopt.set(requestId, { resolve, reject }));
    this.send({ type: 'adopt', requestId, epoch: this.epoch, provisional, opener: null, ws, url, user: true });
    const tab = await withTimeout(done, 8000, '浏览器新建标签超时');
    this.state(tab, { url, title: hostOf(url), loading: false, canGoBack: false, canGoForward: false, takeover: false });
    return tab;
  }

  state(tab, fields) {
    const t = this.tabs.get(tab.id) || tab;
    t.seq = (t.seq || 0) + 1;
    Object.assign(t, fields);
    this.send({ type: 'state', epoch: this.epoch, tab: t.id, seq: t.seq, fields });
  }

  closed(tab) {
    this.tabs.delete(tab.id);
    this.send({ type: 'closed', epoch: this.epoch, tab: tab.id, reason: 'user_close' });
  }

  async ui(action, fields) {
    if (!this.ready) throw new Error('浏览器宿主未就绪');
    const requestId = nextId('u');
    const done = new Promise((resolve, reject) => this.pendingUi.set(requestId, { resolve, reject }));
    this.send({ type: 'ui', requestId, epoch: this.epoch, action, ...fields });
    return withTimeout(done, 8000, `浏览器界面操作 ${action} 超时`);
  }

  close() {
    this.closed = true;
    try { this.ws?.close(); } catch { /* gone */ }
  }
}

function hostOf(url) {
  try { return new URL(url).host; } catch { return url; }
}

function withTimeout(promise, ms, what) {
  let timer;
  return Promise.race([
    promise,
    new Promise((_, reject) => { timer = setTimeout(() => reject(new Error(what)), ms); }),
  ]).finally(() => clearTimeout(timer));
}
