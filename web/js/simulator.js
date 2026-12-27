import { h, icon } from './util.js';
import { app } from './state.js';
import { activeHostID } from './host-client.js';
import { apiFor, HostError } from './api.js';
import { registerPaneType, addPane, allPanes, revealPane, closePane, notePaneFocus, refreshTabs } from './terminals.js';
import { register } from './commands.js';
import { createPaneCloseButton } from './pane-close.js';
import { createVisiblePoller, bindPageVisibility } from './polling.js';
import { simulatorPoint, simulatorTarget, deviceLabel } from './simulator-model.js';
import { toastError } from './ui.js';

export function newSimulatorPane() {
  if (!app.wsId || !app.ui.ctx) return null;
  const existing = allPanes().find(p => p.kind === 'simulator' && p.hostID === activeHostID() && p.ws === app.wsId);
  if (existing) { revealPane(existing.key, { focus: true }); return existing; }
  // A stable workspace leaf also reuses the pane after a context/tab move.
  return addPane({ k: 'simulator', id: app.wsId });
}

class SimulatorPane {
  constructor(leaf, ctx) {
    this.kind = 'simulator'; this.id = leaf.id; this.key = 'simulator:' + leaf.id;
    this.ctx = ctx; this.hostID = activeHostID(); this.ws = app.wsId; this.api = apiFor(this.hostID);
    this.disposed = false; this.session = null; this.frame = null; this.busy = false; this.loading = false;
    this.controller = new AbortController(); this.epoch = 0; this.pointer = null;
    this.connectingSession = null;
    this.device = h('select', { 'aria-label': '选择 iOS 模拟器', onchange: () => this.render() });
    this.connect = h('button.btn.sm.primary', { type: 'button', onclick: () => this.attach() }, '连接');
    this.disconnect = h('button.btn.sm', { type: 'button', disabled: true, onclick: () => this.detach() }, '断开');
    this.refresh = h('button.btn.sm', { type: 'button', onclick: () => this.load() }, icon('refresh'), '刷新设备');
    this.statusEl = h('div.simulator-status', { role: 'status', 'aria-live': 'polite' }, '正在检查 Mac 上的设备…');
    this.image = h('img.simulator-screen', { alt: 'iOS 模拟器画面', draggable: false, hidden: true });
    this.view = h('div.simulator-view', this.image);
    this.input = h('input', { type: 'text', 'aria-label': '输入到模拟器', placeholder: '英文、数字和符号；其他语言用屏幕键盘', maxlength: 4096 });
    this.textButton = h('button.btn.sm', { type: 'submit' }, '输入');
    const form = h('form.simulator-text', { onsubmit: e => { e.preventDefault(); const text = this.input.value; if (text) void this.action('input', { kind: 'text', text }).then(ok => { if (ok) this.input.value = ''; }); } }, this.input, this.textButton);
    this.actions = h('div.simulator-actions', ['home', 'lock', 'keyboard', 'enter', 'backspace'].map((button, i) => h('button.btn.sm', { type: 'button', onclick: () => this.action('input', { kind: 'button', button }) }, ['主屏幕', '锁屏', '屏幕键盘', '回车', '退格'][i])));
    this.shotButton = h('button.btn.sm', { type: 'button', onclick: () => this.screenshot() }, icon('image'), '截图');
    this.actions.append(this.shotButton);
    this.path = h('input', { type: 'text', 'aria-label': 'Mac 上的 .app 路径', placeholder: '/Users/你的目录/Build/Example.app' });
    this.bundle = h('input', { type: 'text', 'aria-label': 'App 标识', placeholder: 'com.example.MyApp' });
    this.installButton = h('button.btn.sm', { type: 'button', onclick: () => this.install() }, '安装 App');
    this.launchButton = h('button.btn.sm.primary', { type: 'button', onclick: () => this.action('launch', { bundleId: this.bundle.value.trim() }) }, '启动 App');
    const development = h('details.simulator-development', h('summary', '开发 App'),
      h('p', '填写 Mac 上已有、为模拟器编译的 .app 路径；在 Mac 能力中授权它所在的文件夹。'),
      h('div.simulator-app-row', this.path, this.installButton), h('div.simulator-app-row', this.bundle, this.launchButton));
    this.el = h('section.pane.simulator-pane', { dataset: { key: this.key }, 'aria-label': 'iOS 模拟器', tabindex: '-1', onpointerdown: () => notePaneFocus(this.key) },
      h('div.pane-head', icon('phone'), h('span.pane-name', 'iOS 模拟器'), createPaneCloseButton(() => closePane(this.key))),
      h('div.simulator-toolbar', this.device, this.connect, this.disconnect, this.refresh), this.statusEl, this.view, this.actions, form, development);
    this.image.addEventListener('pointerdown', e => this.pointerDown(e));
    this.image.addEventListener('pointerup', e => this.pointerUp(e));
    this.image.addEventListener('pointercancel', () => { this.pointer = null; });
    this.image.addEventListener('lostpointercapture', () => { this.pointer = null; });
    this.poller = createVisiblePoller({
      isVisible: () => this.visible() && !!this.session && !this.loading,
      load: () => this.readFrame(),
      onData: frame => { if (frame && this.session && frame.session === this.session.id && this.visible()) this.showFrame(frame); return this.session ? 350 : null; },
      onError: e => { this.clearFrame(); this.message('连接中断：' + e.message + '。恢复 Mac 通道后点「刷新设备」；设备已关闭时，先点「断开」再重新连接。', true); this.render(); return null; },
    });
    this.unbind = bindPageVisibility(this.poller);
    this.observer = new IntersectionObserver(() => { if (this.visible()) this.refit(); else { this.poller.stop(); this.clearFrame(); } });
    this.observer.observe(this.el);
    this.render();
    void this.load();
  }
  label() { return this.session ? `${this.session.device.name} · iOS ${this.session.device.version}` : 'iOS 模拟器'; }
  logo() { return icon('phone'); }
  status() { return null; }
  update() { this.render(); }
  focus() { this.el.focus(); notePaneFocus(this.key); }
  refit() { if (this.visible() && this.session && !this.loading) void (this.poller.live ? this.poller.resume() : this.poller.start()); }
  ensureOpen() { this.refit(); }
  visible() { return !this.disposed && !document.hidden && this.hostID === activeHostID() && this.ws === app.wsId && this.el.isConnected && this.el.getClientRects().length > 0; }
  target() { return simulatorTarget({ hostID: this.hostID, ws: this.ws, session: this.session, frame: this.frame, activeHost: activeHostID(), activeWS: app.wsId, visible: this.visible() }); }
  message(text, error = false) { this.statusEl.textContent = text; this.statusEl.classList.toggle('is-error', error); }
  call(op, args) { return this.api.simulator(this.ws, op, args, { signal: this.controller.signal }); }
  render() {
    const ready = !!this.session && !!this.frame && !this.busy;
    this.device.disabled = !!this.session || this.busy || this.loading;
    this.connect.disabled = !!this.session || this.busy || this.loading || !this.device.value || this.device.selectedOptions[0]?.disabled;
    this.connect.textContent = this.connectingSession ? '启动中…' : '连接';
    this.disconnect.disabled = !this.session || this.busy;
    this.refresh.disabled = this.busy;
    for (const button of this.actions.querySelectorAll('button')) button.disabled = !ready;
    for (const input of [this.input, this.textButton, this.path, this.bundle, this.installButton, this.launchButton]) input.disabled = !ready;
  }
  async load() {
    if (this.disposed || this.busy) return;
    let restored = false;
    const epoch = ++this.epoch; this.loading = true; this.poller.stop(); this.clearFrame(); this.message('正在检查 Mac 上的设备…');
    try {
      const data = await this.call('devices');
      if (this.disposed || epoch !== this.epoch) return;
      const selected = this.device.value;
      this.device.replaceChildren(h('option', { value: '' }, '选择 iOS 设备'), ...(data.devices || []).map(d => h('option', { value: d.udid, disabled: !d.available, title: d.reason || '' }, deviceLabel(d))));
      if ([...this.device.options].some(o => o.value === selected)) this.device.value = selected;
      if (!this.device.value) this.device.value = (data.devices || []).find(d => d.available)?.udid || '';
      this.message(data.message || '选择设备后连接。', !data.available);
      if (data.available) {
        const state = await this.call('status');
        if (this.disposed || epoch !== this.epoch) return;
        this.session = state.session || null;
        restored = true;
        if (this.session) { this.device.value = this.session.device.udid; this.message(`${this.label()} · 就绪`); }
        else if (state.available === false) this.message(state.message || 'Mac 通道已断开，请恢复连接后刷新设备。', true);
      } else if (data.code === 'mac_disconnected') { this.session = null; }
    } catch (e) { if (!this.disposed && epoch === this.epoch) this.message(e.message, true); }
    finally {
      if (!this.disposed && epoch === this.epoch) { this.loading = false; this.render(); refreshTabs(); if (restored) this.refit(); }
    }
  }
  async attach() {
    if (this.disposed || this.busy || this.loading || !this.device.value || this.session) return;
    this.busy = true; this.loading = false; const epoch = ++this.epoch; this.poller.stop(); this.clearFrame();
    const requestSession = crypto.randomUUID(); this.connectingSession = requestSession;
    this.message('启动中… 首次启动 iOS 可能需要几分钟。'); this.render();
    try {
      const data = await this.call('connect', { udid: this.device.value, session: requestSession });
      if (this.disposed || epoch !== this.epoch) return;
      this.session = data.session; this.message(`${this.label()} · 就绪`); this.refit();
    } catch (e) { if (!this.disposed) this.message('连接失败：' + e.message, true); }
    finally { this.connectingSession = null; this.busy = false; this.render(); refreshTabs(); }
  }
  async detach() {
    if (this.disposed || !this.session || this.busy) return;
    this.epoch++; this.loading = true;
    const session = this.session.id; this.busy = true; this.poller.stop(); this.clearFrame(); this.render();
    try { await this.call('disconnect', { session }); this.session = null; this.message('已断开，模拟器仍保持运行。'); }
    catch (e) { if (!this.disposed) this.message('断开失败：' + e.message, true); }
    finally { this.loading = false; this.busy = false; this.render(); refreshTabs(); }
  }
  async readFrame() { return this.session && this.visible() ? this.call('screenshot', { session: this.session.id }) : null; }
  showFrame(frame) {
    if (!this.session || frame.session !== this.session.id || frame.udid !== this.session.device.udid) return;
    // Rotation changes the input coordinate space; retire the old target before decoding.
    if (this.frame && (this.frame.width !== frame.width || this.frame.height !== frame.height)) this.clearFrame();
    const meta = { session: frame.session, udid: frame.udid, width: frame.width, height: frame.height };
    const source = 'data:image/png;base64,' + frame.png;
    if (this.image.src === source && this.image.complete && this.image.naturalWidth > 0) {
      this.frame = meta; this.image.hidden = false; this.render(); return;
    }
    this.image.onload = () => {
      if (this.disposed || !this.visible() || this.session?.id !== meta.session || this.image.src !== source) return;
      this.frame = meta; this.image.hidden = false; this.render();
    };
    this.image.onerror = () => {
      if (this.disposed || !this.visible() || this.session?.id !== meta.session || this.image.src !== source) return;
      this.clearFrame(); this.poller.stop(); this.message('模拟器画面无法解码，请刷新设备并重新连接。', true);
    };
    this.image.src = source;
  }
  clearFrame() { this.frame = null; this.pointer = null; this.image.onload = null; this.image.onerror = null; this.image.hidden = true; this.image.removeAttribute('src'); this.render(); }
  pointerDown(e) {
    if (e.button !== 0 || !this.target() || this.busy) return;
    const p = simulatorPoint(e, this.image.getBoundingClientRect()); if (!p) return;
    e.preventDefault(); this.image.setPointerCapture(e.pointerId);
    this.pointer = { ...p, time: performance.now(), id: e.pointerId, session: this.session.id };
  }
  pointerUp(e) {
    const start = this.pointer; this.pointer = null;
    if (!start || start.id !== e.pointerId || !this.target() || start.session !== this.session.id) return;
    const end = simulatorPoint(e, this.image.getBoundingClientRect()); if (!end) return;
    const distance = Math.hypot(end.x - start.x, end.y - start.y);
    void this.action('input', distance < 0.012 ? { kind: 'tap', x: start.x, y: start.y } : { kind: 'swipe', x: start.x, y: start.y, x2: end.x, y2: end.y, duration: Math.round(Math.max(50, Math.min(2000, performance.now() - start.time))) });
  }
  async operationFailed(error, session, epoch, prefix = '') {
    const current = () => !this.disposed && !this.controller.signal.aborted && this.epoch === epoch && this.session?.id === session;
    if (!current() || error.name === 'AbortError') return;
    const invalidate = () => { this.poller.stop(); this.clearFrame(); };
    if (error.status === 0 || error instanceof HostError) invalidate();
    else if (error.status !== 400) {
      // Native failures share HTTP 502. Check this lease once rather than
      // guessing from an App error's text or restarting a stopped poller.
      try {
        const state = await this.call('status');
        if (!current()) return;
        if (state.session?.id !== session) {
          invalidate(); this.session = null; refreshTabs();
        } else if (!state.available || state.session.device.udid !== this.session.device.udid) invalidate();
        else {
          const data = await this.call('devices');
          if (!current()) return;
          const device = data.devices?.find(d => d.udid === this.session.device.udid);
          if (!data.available || !device?.available || device.state !== 'Booted') invalidate();
        }
      } catch {
        if (!current()) return;
        // Keep the token for an explicit release when health is unknown.
        invalidate();
      }
    }
    if (!this.disposed && this.epoch === epoch) this.message(prefix + error.message, true);
  }
  async action(op, args) {
    if (this.busy || !this.target()) return false;
    const session = this.session.id, epoch = this.epoch; this.busy = true; this.render();
    try { await this.call(op, { session, ...args }); if (!this.disposed && this.session?.id === session) { this.message(`${this.label()} · 就绪`); void this.poller.refresh(); } return true; }
    catch (e) { await this.operationFailed(e, session, epoch); return false; }
    finally { this.busy = false; this.render(); }
  }
  async install() {
    if (this.busy || !this.target()) return;
    const session = this.session.id, epoch = this.epoch; this.busy = true; this.render(); this.message('正在安装 App…');
    try { const result = await this.call('install', { session, path: this.path.value.trim() }); if (!this.disposed && this.session?.id === session) { this.bundle.value = result.bundleId || ''; this.message('App 已安装，点「启动 App」继续。'); } }
    catch (e) { await this.operationFailed(e, session, epoch, '安装失败：'); }
    finally { this.busy = false; this.render(); }
  }
  async screenshot() {
    const session = this.session?.id, epoch = this.epoch;
    try {
      const frame = await this.readFrame(); if (this.epoch !== epoch || !frame || !this.target() || frame.session !== this.session?.id) return;
      // The shell's download policy admits same-origin blob downloads. Data
      // navigations are intentionally refused by its main-page guard.
      const bytes = Uint8Array.from(atob(frame.png), c => c.charCodeAt(0));
      const url = URL.createObjectURL(new Blob([bytes], { type: 'image/png' }));
      const a = h('a', { href: url, download: `simulator-${frame.udid}.png` });
      a.style.display = 'none'; this.el.append(a); a.click(); a.remove();
      setTimeout(() => URL.revokeObjectURL(url), 30000);
    } catch (e) {
      if (!this.disposed && !this.controller.signal.aborted && this.epoch === epoch && this.session?.id === session && e.name !== 'AbortError') toastError('截图失败：', e);
    }
  }
  dispose({ closed = false } = {}) {
    if (this.disposed) return;
    const session = this.session?.id || this.connectingSession;
    this.disposed = true; this.epoch++; this.pointer = null; this.controller.abort(); this.unbind(); this.observer.disconnect(); this.clearFrame(); this.el.remove();
    // A workspace switch only drops this view. The Agent keeps its explicit
    // workspace lease. Closing the tab releases it, without stopping iOS.
    if (closed && session) void this.api.simulator(this.ws, 'disconnect', { session }).catch(e => toastError('模拟器连接释放失败：', e));
  }
}

registerPaneType('simulator', { create: (leaf, ctx) => new SimulatorPane(leaf, ctx), addMenu: { label: 'iOS 模拟器', logo: () => icon('phone'), run: () => newSimulatorPane() } });
register('newSimulator', { title: 'iOS 模拟器', icon: 'phone', category: '新建', enabled: () => !!app.wsId, why: () => '先打开一个工作区，再连接 iOS 模拟器', run: () => newSimulatorPane() });
