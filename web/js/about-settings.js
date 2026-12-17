// 设置 › 关于 (UD-03): Mac app updates, Linux Argo server self-updates,
// the build of every running component, and 「空闲时重启」.
import { h, put, bus } from './util.js';
import { apiFor } from './api.js';
import { CAP, hasCap } from './caps.js';
import { activeHostID, hostDirectory } from './host-client.js';
import { aboutRows, aboutSummary } from './about-model.js';
import { argoRuntimeCardView, createArgoUpdater, isTransientDisconnectError } from './argo-update-model.js';
import { errorView } from './error-detail.js';
import { inNativeShell, post, shellHas, shellInfo, SHELL_CAP } from './bridge.js';
import { pageIdentity } from './page-identity.js';
import { toast } from './ui.js';

const POLL_MS = 5000;
const RECONNECT_MAX_ATTEMPTS = 30;
const RECONNECT_POLL_MS = 1000;

export function activeHostSupportsArgoUpdate(hostID = activeHostID()) {
  const entry = hostDirectory().get(hostID);
  if (entry && Array.isArray(entry.capabilities) && entry.capabilities.length) {
    return entry.capabilities.includes(CAP.argoUpdate);
  }
  return hasCap(CAP.argoUpdate);
}

export function aboutSettings(box, opts = {}) {
  const targetHostID = opts.hostID || activeHostID();
  const hostApi = opts.api || apiFor(targetHostID);
  const hostEntry = hostDirectory().get(targetHostID);
  const hostLabel = hostEntry?.kind === 'remote' ? (hostEntry.name || '当前远程') : '';
  const showServerUpdate = opts.argoUpdate ?? activeHostSupportsArgoUpdate(targetHostID);

  box.append(h('h2.settings-h', '关于'));
  const identity = pageIdentity();
  box.append(h('details.about-page-identity',
    h('summary', `当前页面资源身份 · build ${identity.served.build ?? '未知'}`),
    h('p.hint', '记录页面载入时的服务版本、主模块地址和当前连接的宿主，供排查版本差异。标为“未知”的项目需要补充采集。'),
    h('pre', JSON.stringify(identity, (_key, value) => value === null ? '未知' : value, 2))));

  if (inNativeShell()) {
    const available = shellHas(SHELL_CAP.appUpdateCheck);
    box.append(h('div.set-group', h('div.set-row',
      h('div.lbl', 'Argo 应用更新', h('small', `Mac 客户端 build ${shellInfo()?.build || '未知'} · 从 GitHub Releases 下载并原地安装`)),
      h('button.btn', {
        type: 'button',
        disabled: !available,
        title: available ? '检查适合此 Mac 芯片的新版本' : '请先从 Mac 菜单栏检查更新以升级客户端',
        onclick: () => post({ type: 'checkAppUpdate' }),
      }, '检查更新'))));
  }

  let serverUpdater = null;
  let serverGroup = null;

  let timer = 0;
  let closed = false;
  let reconnectingSupervise = false;
  let supervisePending = false;
  let waitingPollNeeded = false;

  const cleanup = () => {
    if (closed) return;
    closed = true;
    clearTimeout(timer);
    timer = 0;
    offVisibility();
    globalThis.document?.removeEventListener?.('visibilitychange', onDocVisibility);
    serverUpdater?.dispose();
  };

  const offVisibility = bus.on('settings-visibility', (visible) => {
    if (!visible) cleanup();
  });

  const stillMounted = () => {
    if (closed) return false;
    // Real browser DOM sets isConnected=false once detached; lightweight test
    // harnesses construct detached mock elements whose ownerDocument has no body.
    if (box.isConnected === false && box.ownerDocument?.body) {
      cleanup();
      return false;
    }
    return true;
  };

  if (showServerUpdate) {
    serverGroup = h('div.set-group.argo-server-update', { dataset: { key: 'argoServerUpdate' } });
    box.append(serverGroup);
    const paintServerGroup = () => {
      if (!stillMounted() || !serverGroup) return;
      const rt = argoRuntimeCardView(serverUpdater.get(targetHostID));
      const badge = h('span.hc-badge', { dataset: { state: rt.badge.state } },
        h('span.hc-dot', { 'aria-hidden': 'true' }),
        h('span', rt.badge.label));
      const subText = [
        hostLabel ? `${hostLabel}` : '当前服务端',
        rt.versionDetail || '正在读取版本…',
        '从 GitHub Releases 下载并原地重启服务，终端与会话不中断',
      ].filter(Boolean).join(' · ');
      const btns = [];
      if (rt.updateButton) {
        btns.push(h('button.btn.sm' + (rt.updateButton.primary ? '.primary' : ''), {
          type: 'button',
          disabled: rt.updateButton.disabled,
          onclick: () => serverUpdater.update(targetHostID, hostLabel),
        }, rt.updateButton.label));
      }
      if (rt.checkButton) {
        btns.push(h('button.btn.sm', {
          type: 'button',
          disabled: rt.checkButton.disabled,
          onclick: () => serverUpdater.check(targetHostID),
        }, rt.checkButton.label));
      }
      put(
        serverGroup,
        h('div.set-row',
          h('div.lbl',
            h('span.hc-title-line', 'Argo 服务端更新', badge),
            h('small', subText)),
          h('div.hc-actions', ...btns)),
        rt.note
          ? h('p.hc-feedback', {
            dataset: { kind: rt.note.tone === 'bad' ? 'error' : rt.note.tone === 'ok' ? 'ok' : 'info' },
            role: rt.note.tone === 'bad' ? 'alert' : 'status',
          }, rt.note.text)
          : null,
      );
    };
    serverUpdater = createArgoUpdater({
      getApi: () => hostApi,
      onChange: () => {
        paintServerGroup();
        // Refresh component builds once an upgrade finishes so stale sub-components appear immediately.
        const entry = serverUpdater.get(targetHostID);
        if (entry?.summary && stillMounted() && !reconnectingSupervise) load();
      },
      onToast: opts.onToast || ((msg, kind) => toast(msg, kind)),
      setTimer: opts.setTimer,
      clearTimer: opts.clearTimer,
      pollMs: opts.pollMs,
      settleWaitMs: opts.settleWaitMs,
      maxAttempts: opts.maxAttempts,
    });
    paintServerGroup();
    serverUpdater.ensureLoaded(targetHostID);
  }

  const body = h('div.about-body', { role: 'status', 'aria-live': 'polite' }, h('p.hint', '正在读取组件版本…'));
  const actNotice = h('p.about-act-err', { hidden: true });
  box.append(body);

  const clearActNotice = () => {
    actNotice.hidden = true;
    actNotice.className = 'about-act-err';
    actNotice.removeAttribute('role');
    put(actNotice);
  };

  const setActHint = (msg) => {
    actNotice.hidden = false;
    actNotice.className = 'hint about-act-err';
    actNotice.setAttribute('role', 'status');
    put(actNotice, msg);
    if (!body.contains(actNotice)) body.append(actNotice);
  };

  const setActError = (e) => {
    actNotice.hidden = false;
    actNotice.className = 'error-text about-act-err';
    actNotice.setAttribute('role', 'alert');
    put(actNotice, errorView(e));
    if (!body.contains(actNotice)) body.append(actNotice);
  };

  const scheduleTimer = opts.setTimer || ((fn, ms) => setTimeout(fn, ms));

  const startSupervisorReconnect = () => {
    reconnectingSupervise = true;
    waitingPollNeeded = false;
    setActHint('看护进程与服务正在重启，重连后自动刷新…');
    clearTimeout(timer);
    timer = scheduleTimer(() => waitSupervisorReconnect(0), 800);
  };

  const waitSupervisorReconnect = (attempt = 0) => {
    if (!stillMounted()) return;
    clearTimeout(timer);
    timer = 0;
    hostApi.components().then((v) => {
      if (!stillMounted()) return;
      reconnectingSupervise = false;
      clearActNotice();
      render(v?.components);
    }).catch((e) => {
      if (!stillMounted()) return;
      if (attempt < RECONNECT_MAX_ATTEMPTS && isTransientDisconnectError(e)) {
        timer = scheduleTimer(() => waitSupervisorReconnect(attempt + 1), RECONNECT_POLL_MS);
        return;
      }
      reconnectingSupervise = false;
      setActError(e);
    });
  };

  const load = () => {
    if (!stillMounted()) return;
    clearTimeout(timer);
    timer = 0;
    hostApi.components().then((v) => {
      if (!stillMounted()) return;
      reconnectingSupervise = false;
      clearActNotice();
      render(v?.components);
    }).catch((e) => {
      if (!stillMounted()) return;
      if ((supervisePending || reconnectingSupervise) && isTransientDisconnectError(e)) {
        startSupervisorReconnect();
        return;
      }
      put(
        body,
        h('p.error-text', { role: 'alert' }, errorView(e, '读取组件版本失败：')),
        h('button.btn.sm.about-retry', {
          type: 'button',
          onclick: () => {
            put(body, h('p.hint', '正在读取组件版本…'));
            load();
          },
        }, '重试'),
      );
    });
  };

  const act = async (row, btn) => {
    if (btn) btn.disabled = true;
    clearActNotice();
    let res = null;
    try {
      if (row.action === 'restart') res = await hostApi.restartComponent(row.name);
      else res = await hostApi.cancelComponentRestart(row.name);
    } catch (e) {
      if (!stillMounted()) return;
      if (e?.status === 409) {
        load();
        return;
      }
      if (row.action === 'restart' && row.name === 'supervise' && isTransientDisconnectError(e)) {
        supervisePending = true;
        startSupervisorReconnect();
        return;
      }
      if (btn) btn.disabled = false;
      setActError(e);
      return;
    }
    if (!stillMounted()) return;
    if (row.action === 'restart' && row.name === 'supervise') {
      supervisePending = true;
      const list = Array.isArray(res?.components) ? res.components : null;
      const sup = list?.find((c) => c.name === 'supervise');
      if (list) render(list);
      if (!sup || !sup.waiting) {
        startSupervisorReconnect();
        return;
      }
      return;
    }
    if (Array.isArray(res?.components)) {
      render(res.components);
      return;
    }
    load();
  };

  const render = (list) => {
    const rows = aboutRows(list);
    supervisePending = rows.some((r) => r.name === 'supervise' && r.action === 'cancel');
    waitingPollNeeded = rows.some((r) => r.action === 'cancel');
    put(
      body,
      h('p.settings-desc', aboutSummary(rows)),
      h('ul.about-list', ...rows.map((r) => h('li.about-row', { dataset: { component: r.name, stale: r.stale ? '1' : '0' } },
        h('div.about-main', h('b', r.title), h('code.about-build', r.build), h('span.about-state', r.state)),
        r.why ? h('small.about-why', r.why) : null,
        r.action ? h('button.btn.about-action', {
          type: 'button',
          onclick: (ev) => act(r, ev.currentTarget),
        }, r.action === 'restart' ? (r.gaveUp ? '重试重启' : '空闲时重启') : '取消') : null))),
      !actNotice.hidden ? actNotice : null,
    );
    if (waitingPollNeeded && stillMounted() && !reconnectingSupervise && !globalThis.document?.hidden) {
      clearTimeout(timer);
      timer = scheduleTimer(load, POLL_MS);
    }
  };

  function onDocVisibility() {
    if (!stillMounted() || globalThis.document?.hidden) return;
    if ((waitingPollNeeded || reconnectingSupervise) && !timer) {
      if (reconnectingSupervise) waitSupervisorReconnect(0);
      else load();
    }
  }
  globalThis.document?.addEventListener?.('visibilitychange', onDocVisibility);

  load();
}
