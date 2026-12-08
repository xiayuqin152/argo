import { isHttpUrl } from './link-routing.js';
import { count } from './perf.js';
import { activeHostID } from './host-client.js';

// Native bridge to the Mac shell (WKScriptMessageHandler `loom`).
// Messages: {type:'notify',title,body} {type:'openExternal',url|path} {type:'setTitle',title} {type:'badge',count}
// {type:'visibleAgents',runs,terminals} {type:'notifySettings',needsYou,done,asking,reply,needsYouSound,needsYouVolume,doneSound,doneVolume}
// {type:'notifySettingsQuery',needsYou,done,asking,reply,needsYouSound,needsYouVolume,doneSound,doneVolume} {type:'agentNotice',kind,run,at[,ok,title,body]}
// {type:'notifySoundPreview',kind} {type:'notifyTest',kind}:试听只发声，测试走 Mac 系统通知与权限门。
// {type:'terminalSignal',kind,terminal,title,body,notify?} {type:'pageError',error} (pageerrors.js) {type:'clipboardWrite',text}
// {type:'clipboardImage',id} (answered by loom:native {type:'clipboardImage',id,png|tooLarge|none|failed|denied})
// {type:'screenCapture',id} (answered by loom:native {type:'screenCapture',id,png|cancelled|tooLarge|failed|denied|busy}).
// One window shows every host, so every message names the host it is about
// (`hostID`, the focused host unless the message says another): the shell routes
// by it and never by "the window's host".
// D39 local Mac: openExternal also accepts an absolute/~ file path and uses NSWorkspace.
// Outside WKWebView the remaining messages fall back to their browser equivalent;
// `notify` has none (D57/N-10: no system notification without the Mac shell).
const native = () => (typeof window !== 'undefined' ? window.webkit?.messageHandlers?.loom : undefined);
export const inNativeShell = () => !!native();

// Native capabilities the Mac shell announces before page scripts run, as
// `window.loom.shell = {build, caps}` (contract D49 item 3). A shell built
// before that object existed has no `shell`: inside it every capability is
// missing, so the page disables the entry instead of posting an operation the
// shell silently ignores. Outside the shell nothing is disabled.
export const SHELL_CAP = Object.freeze({
  browserFind: 'browser.find',       // in-page find bar: ⌘F ⌘G ⇧⌘G
  browserZoom: 'browser.zoom',       // ⌘= ⌘- ⌘0 and the toolbar pill
  browserHistory: 'browser.history', // address completion and 「清除浏览历史」
  appUpdate: 'app.update',           // the shell can install a published package
  appUpdateCheck: 'app.update.check', // settings can invoke the native update check
  deviceTools: 'device.tools',        // Mac-owned tool installation/configuration
  localPorts: 'local.ports',          // listeners owned by the current Mac connection
  hostMetricsRequest: 'host.metrics.request-id', // resource replies identify their individual request
  layoutPatch: 'layout.patch',       // layoutSave may carry one workspace's record and merge: true
  agentNotify: 'agent.notify',       // the shell posts Agent notifications itself (D57/N-7)
  agentNotifySound: 'agent.notify.sound', // per-kind sounds, volume, preview and real test notifications
  clipboardWrite: 'clipboard.write', // OSC 52 text goes on the Mac clipboard (MAC-01)
  clipboardImage: 'clipboard.image', // ⌃V asks whether the Mac clipboard holds an image (MAC-02)
  screenCapture: 'screen.capture',   // the shell takes a screenshot the user frames (FT22-03)
  browserDownloads: 'browser.downloads', // download row actions and 「发给 Agent」 (B-07/B-08)
  browserReopen: 'browser.reopen',   // ⌘⇧T and 最近关闭 for closed web tabs (FT46-02)
  fileDownload: 'file.download',     // fileDownload: a dev-machine file into 下载, selected in Finder (FT3-02)
  browserProblems: 'browser.problems', // the toolbar's page-error count, list and 「记录报错」 (FT119-01)
  away: 'away',                      // 「我先走了」: the shell keeps local Agents awake and tells the other windows (FT23-01)
  presentation: 'presentation',      // 「演示中」: post {type:'presentation', on}; state in loomNative.presentation (FT124-02)
  fileDownloadDir: 'file.download.dir', // fileDownload with dir: a directory as one zip (FT131-03)
  configTransfer: 'config.transfer', // 导出配置: host list + other hosts' exports; 导入配置: file chooser
  diagBundle: 'diag.bundle',         // 「导出诊断包…」 opens the shell's export (FT27-01)
  browserQuote: 'browser.quote',     // browser op quote: the tab's selection, or the page, as one quote event (FT42-02)
  attentionNext: 'attention.next',   // ⌃⌘J asks the shell's cross-host queue; it answers with loom.jump (D81)
  pastedPath: 'paste.path',          // pastedPath(Upload): a pasted Mac path uploaded after a Mac-side confirm (FT59-07)
  hostsManage: 'hosts.manage',       // showConnections opens the shell's 添加/管理远程 window (WOW-04)
  // feat/custom-shortcuts: the native menu rebuilds from the page's shortcut map.
  shortcutOverrides: 'shortcut.overrides',
  openInApps: 'open.in.apps',        // 「在 Mac 上打开」: installed-app catalog and open requests
  browserDarkAppearance: 'browser.dark.appearance', // Dark Reader in an isolated world + per-site exceptions; browserDark carries Argo's appearance and the modes app/dark/site
  appearance: 'appearance',          // post {type:'appearance', mode}: the window's NSAppearance follows 界面外观
  keepAwake: 'agent.keepawake',      // 防止 Mac 休眠：壳保存 auto/on/off，页面上报 online/working/phone/browser
  performanceMode: 'performance.mode', // 性能模式：壳保存 high/eco，页面同步与启动回填
});

export function shellInfo() {
  const shell = typeof window !== 'undefined' ? window.loom?.shell : null;
  if (!shell || typeof shell !== 'object') return null;
  const caps = Array.isArray(shell.caps) ? shell.caps.filter((c) => typeof c === 'string') : [];
  return { build: Number.isInteger(shell.build) ? shell.build : 0, caps };
}

// True outside the Mac shell (nothing to check), false inside a shell whose
// `shell` object is missing or does not list `cap`.
export const shellHas = (cap) => {
  if (!inNativeShell()) return true;
  const shell = shellInfo();
  return !!shell && shell.caps.includes(cap);
};

// The contract's upgrade wording for an entry this shell cannot serve.
export const shellUpgradeToast = (feature) => `需要把 Mac 上的 Argo 升级到新版本才能使用${feature}`;

// Messages about a resource owned by one host. The shell routes exactly these
// by `hostID` (HostRoute.target); a message that does not name its host would
// be dropped or, worse, attributed to the page's active host by accident. The
// caller must write the field: `post` no longer fills it in for this set.
export const HOST_BOUND = Object.freeze(new Set([
  'artifact', 'fileDrag', 'fileTransfer', 'fileTransferCancel', 'fileDownload', 'openPort',
  'browserFrame', 'browserOverlay', 'browserControl', 'browserInspect', 'browser', 'browserCookies', 'browserDark',
]));

let baseTitle = 'Argo';
let badgeCount = 0;
const applyTitle = () => { document.title = (badgeCount ? `(${badgeCount}) ` : '') + baseTitle; };

export function post(msg) {
  if (HOST_BOUND.has(msg.type) && typeof msg.hostID !== 'string') {
    throw new Error(`bridge: ${msg.type} 消息必须显式带 hostID`);
  }
  const n = native();
  if (n) { try { n.postMessage(msg.hostID === undefined ? { hostID: activeHostID(), ...msg } : msg); count(`bridge.${msg.type}`); return true; } catch { /* fall through */ } }
  switch (msg.type) {
    // D57/N-10: outside the Mac shell there is no system notification at all,
    // including generic terminal signals; the page never calls the browser
    // Notification API.
    case 'openExternal':
      // Same validation as terminal links: URL.protocol is lowercased, so
      // HTTP:// and HTTPS:// work; the original string is passed unchanged.
      if (isHttpUrl(msg.url)) window.open(msg.url, '_blank', 'noopener,noreferrer');
      break;
    case 'setTitle': baseTitle = msg.title; applyTitle(); break;
    case 'badge': badgeCount = msg.count; applyTitle(); break;
  }
  return false;
}
// `hostID`: the host the notification is about. Without it the shell labels it
// with the focused host, which is right only for an immediate notification.
export const notify = (title, body, tag, hostID) => post({ type: 'notify', title, body, tag, ...(hostID ? { hostID } : {}) });
// D54: the shell produces Agent notifications from its own per-host
// snapshots. The page only reports which runs are on screen in a focused
// window (of the host on screen) and the two switches.
export const publishVisibleAgents = (runs, terminals = []) => post({ type: 'visibleAgents', runs, terminals });
export const publishNotifySettings = (needsYou, done, asking, reply, needsYouSound, needsYouVolume, doneSound, doneVolume) => post({ type: 'notifySettings', needsYou, done, asking, reply, needsYouSound, needsYouVolume, doneSound, doneVolume });
// R2-4: ask the shell for its persisted switches; the page's values only seed
// a host the shell has never stored.
export const queryNotifySettings = (needsYou, done, asking, reply, needsYouSound, needsYouVolume, doneSound, doneVolume) => post({ type: 'notifySettingsQuery', needsYou, done, asking, reply, needsYouSound, needsYouVolume, doneSound, doneVolume });
// An explicit preview needs no notification permission and produces no banner.
// The test button instead uses the real UNUserNotificationCenter permission gate.
export const previewNotificationSound = (kind) => post({ type: 'notifySoundPreview', kind });
export const sendTestNotification = (kind) => post({ type: 'notifyTest', kind });
// N-6/R2-3: a page event the shell must post under its own fixed id and rules.
// SCM details and originating host both travel with the notice.
export const agentNotice = (kind, run, at, extra = {}) => post({ ...(typeof extra === 'string' ? { hostID: extra } : extra), type: 'agentNotice', kind, run, at });
// D58/R2-2: a plain terminal signal is posted by the shell, not the page.
// The message comes from termsignal-model.js.
export const terminalSignal = (message) => post(message);
export const setTitle = (title) => { baseTitle = title; if (native()) post({ type: 'setTitle', title }); else applyTitle(); };
// Mac shell (v1.22 #14): count waiting and error separately over all hosts.
export const setBadge = (waiting, error = 0) => {
  badgeCount = waiting + error;
  if (native()) post({ type: 'badge', count: badgeCount, waiting, error });
  else applyTitle();
};
export const openExternal = (url) => post({ type: 'openExternal', url });

// MAC-01: text a dev-machine program put on the clipboard with OSC 52. In the
// Mac shell it goes through the bridge (terminal output is not a user gesture,
// so WKWebView would refuse navigator.clipboard); the shell writes it only
// while its window is key. A shell without the capability drops it. A plain
// browser writes only during a user activation and otherwise drops it.
export function writeClipboardText(text) {
  if (inNativeShell()) {
    if (shellHas(SHELL_CAP.clipboardWrite)) post({ type: 'clipboardWrite', text });
    return;
  }
  if (!navigator.userActivation?.isActive || !navigator.clipboard?.writeText) return;
  navigator.clipboard.writeText(text).catch(() => { /* refused: nothing changed */ });
}

// MAC-02: ask the shell for the image on the Mac clipboard after a ⌃V. The
// shell answers once per request with {png} (base64), {tooLarge}, {none},
// {failed} or {denied}; it only reads after a real ⌃V in its window. null
// means no supported shell can be asked. A lost/refused request is a failure,
// distinct from a normal clipboard without an image. The pane releases its
// held input after CLIP_ANSWER_MS even if the shell never answers.
export const CLIP_ANSWER_MS = 2000;
let clipSeq = 0;
const clipWaits = new Map();
let clipListening = false;
const listenClipAnswers = () => {
  if (!clipListening) { clipListening = true; window.addEventListener('loom:native', onClipAnswer); }
};
function onClipAnswer(e) {
  const m = e.detail;
  if (m?.type !== 'clipboardImage' && m?.type !== 'screenCapture') return;
  const done = clipWaits.get(m.id);
  if (!done) return;
  clipWaits.delete(m.id);
  done(m);
}
export const canAskClipboardImage = () => inNativeShell() && shellHas(SHELL_CAP.clipboardImage);
export function clipboardImage() {
  if (!canAskClipboardImage()) return Promise.resolve(null);
  listenClipAnswers();
  const id = ++clipSeq;
  return new Promise((resolve) => {
    const timer = setTimeout(() => { clipWaits.delete(id); resolve({ failed: true, reason: 'timeout' }); }, CLIP_ANSWER_MS);
    clipWaits.set(id, (m) => { clearTimeout(timer); resolve(m); });
    if (!post({ type: 'clipboardImage', id })) { clearTimeout(timer); clipWaits.delete(id); resolve({ failed: true, reason: 'unavailable' }); }
  });
}

// FT22-03: ask the shell for a screenshot the user frames with
// `screencapture -i`. The answer is {png} (base64), {cancelled}, {tooLarge},
// {failed}, {denied} or {busy}, and comes when the user is done: no time bound
// (no input waits on it). null without a shell that has `screen.capture`.
export const canCaptureScreen = () => inNativeShell() && shellHas(SHELL_CAP.screenCapture);
export function screenCapture() {
  if (!canCaptureScreen()) return Promise.resolve(null);
  listenClipAnswers();
  const id = ++clipSeq;
  return new Promise((resolve) => {
    clipWaits.set(id, resolve);
    if (!post({ type: 'screenCapture', id })) { clipWaits.delete(id); resolve(null); }
  });
}

// 「在 Mac 上打开」: the page asks which apps this Mac has (and asks again after
// a settings save); the answer arrives as a `loom:native` "openInApps" event
// with the same id. `openInApp` names the host whose workspace/file the path
// belongs to; the shell matches a remote host to the user's ssh config alias.
export const canOpenInApp = () => inNativeShell() && shellHas(SHELL_CAP.openInApps);
export const queryOpenInApps = (id) => post({ type: 'openInAppsQuery', id });
export const saveOpenInApps = (id, apps) => post({ type: 'openInAppsSave', id, apps });
export const openInApp = (msg) => post(msg);

// 「性能模式」 (high | eco): notify the Mac shell so native eviction/cache
// policies switch live and persist in UserDefaults.
export function publishPerformanceMode(mode, persist = true) {
  if (!inNativeShell() || !shellHas(SHELL_CAP.performanceMode)) return false;
  return post({ type: 'performanceMode', mode, persist: !!persist });
}
