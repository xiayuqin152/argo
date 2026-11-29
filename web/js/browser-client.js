// The browser pane's directory feed. It rides on the window's event socket
// (events.js, feed "browser"): subscribing gives the workspace's current tab
// directory as the first message, then every change. Same-origin cookie auth,
// the native page engine is never exposed here.
//
// Transport failures belong to the window socket (three automatic attempts,
// then 「重试」). What this class adds is the pane's own rule: a refusal
// (unknown workspace, revoked) or an event that breaks the protocol stops the
// feed until the user retries; it is never retried blindly.
import { HostError } from './host-client.js';
import { subscribeFeed, unsubscribeFeed } from './events.js';

export class BrowserConnection {
  constructor({ ws, client, onState, onMessage }) {
    if (!client) throw new HostError('host_missing', '浏览器需要明确的宿主客户端', '', 400);
    Object.assign(this, { scope: ws, client, onState, onMessage });
    this.state = 'idle';
    this.failures = 0;
    this.feed = null;
    this.live = false; // set before subscribing: an open socket reports 'open' while subscribeFeed is still returning
    this.disposed = false;
    this.blocked = false;
  }
  notify(state, message = '', failures = 0) { this.state = state; this.failures = failures; this.onState?.({ state, message, failures }); }
  start() {
    if (this.disposed || this.blocked || this.feed) return;
    this.notify('connecting');
    this.live = true;
    this.feed = subscribeFeed('browser', this.scope, {}, { client: this.client,
      onData: (m) => this.message(m),
      onState: (state, info) => this.transport(state, info),
    });
  }
  transport(state, info = {}) {
    if (!this.live) return;
    if (state === 'open') this.notify('open');
    else if (state === 'connecting') this.notify('connecting');
    else if (state === 'retry' || state === 'waiting-host') this.notify('retry', info.message || '浏览器连接中断', info.failures || 0);
    else if (state === 'exhausted') this.notify('stopped', info.message || '自动恢复已停止（3/3）', info.failures || 0);
    else if (state === 'gone' || state === 'unavailable') {
      this.blocked = true;
      this.suspend();
      this.notify('stopped', info.message || '浏览器连接已撤销，请手动恢复');
    }
  }
  message(m) {
    if (!this.live) return;
    try {
      if (!m || typeof m.type !== 'string') throw new Error('无效的浏览器事件');
      if (m.ws !== this.scope) throw new Error('浏览器事件工作区不匹配');
      this.onMessage?.(m);
    } catch (error) { this.protocolError(error.message || '无效的浏览器协议'); }
  }
  protocolError(message) {
    this.blocked = true;
    this.suspend();
    this.notify('stopped', message);
  }
  // Leave the feed; the window socket stays.
  suspend() {
    const feed = this.feed;
    this.live = false;
    this.feed = null;
    if (feed) unsubscribeFeed('browser', feed);
  }
  // The user's 「重试」: a stopped feed subscribes again for a fresh directory.
  retry({ start = true } = {}) {
    if (this.disposed) return;
    if (this.feed && !this.blocked) return; // a running feed retries through the window socket
    this.suspend();
    this.blocked = false;
    if (start) this.start(); else this.notify('idle');
  }
  close() { this.suspend(); this.disposed = true; this.notify('closed'); }
}
