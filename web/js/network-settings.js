// Settings › 连接与网络: who may connect to this dev machine (the gateway's
// refused sources, UD-11) first, since that is where 「连不上」 is looked
// for; then the dev-machine proxy (U132/D40): one setting for dependency
// downloads and browser egress through the gateway.
import { h, put } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { toast } from './ui.js';
import { inNativeShell } from './bridge.js';
import { showError, errorView } from './error-detail.js';
import { GATEWAY_NOTE, gatewaySummary, refusalRows } from './gateway-refusals.js';
import { effectiveSourceText, terminalsHint, terminalDirectText } from './network-model.js';
import { disconnectNotes, disconnectRows, disconnectSummary } from './gateway-disconnects.js';

const splitEntries = (text) => String(text || '').split(/[\n,]+/).map((s) => s.trim()).filter(Boolean);
const joinEntries = (list) => (list || []).join('\n');

export function networkSettings(box) {
  // The proxy and the gateway records are the host's on screen when the page
  // opened; a save or an unban goes there, never to a host focused later (S9).
  const hostId = activeHostID();
  const hostApi = apiFor(hostId);
  let everConnected = !!box.isConnected;
  queueMicrotask(() => { if (box.isConnected) everConnected = true; });
  const alive = () => {
    if (box.isConnected) everConnected = true;
    return !everConnected || !!box.isConnected;
  };
  let loadSeq = 0, testSeq = 0, saveSeq = 0;

  box.append(
    h('h2.settings-h', '连接与网络'),
    h('p.settings-desc', '管理当前主机的网关连接与出网代理。'));
  if (inNativeShell()) box.append(h('p.hint', '在 Mac 菜单 Argo › 管理远程 中配对或移除设备。'));
  const gateway = h('div.set-group.gw-group', { hidden: true });
  const body = h('div');
  box.append(gateway,
    h('h3.net-h', '出网代理'),
    h('p.settings-desc', '用于下载搜索工具 rg。终端和 Agent 默认沿用 shell 的网络设置。' +
      (inNativeShell() ? '启用「浏览器经远程出网」后，浏览器也会使用此代理。' : '')),
    body);
  gatewaySection(gateway, hostApi, alive);
  const load = () => {
    const seq = ++loadSeq;
    body.replaceChildren(h('p.hint', '正在读取网络设置…'));
    hostApi.networkProxy().then((v) => {
      if (!alive() || seq !== loadSeq) return;
      render(v);
    }).catch((e) => {
      if (!alive() || seq !== loadSeq) return;
      body.replaceChildren(
        h('p.error-text', { role: 'alert' }, errorView(e, '读取网络设置失败：')),
        h('div.net-actions', h('button.btn.sm', { type: 'button', onclick: load }, '重试')),
      );
    });
  };
  const render = (cur) => {
    testSeq++;
    let mode = cur.mode || 'env';
    let noProxyMode = cur.noProxyMode || 'append';
    let proxy = cur.proxy || '';
    let terminals = !!cur.terminals;
    const terminalsBox = h('input', { type: 'checkbox', checked: terminals ? true : undefined, 'aria-label': '新开的终端和 Agent 也用这个代理', onchange: (e) => { terminals = e.target.checked; sync(); } });
    const terminalsNote = h('small');
    const terminalsDirect = h('small.net-direct');
    const proxyInput = h('input.text', {
      type: 'text', value: proxy, spellcheck: 'false', autocomplete: 'off',
      placeholder: 'http://代理地址:端口 或 socks5h://代理地址:端口', 'aria-label': '代理地址',
    });
    const noProxyArea = h('textarea.text', { rows: '4', spellcheck: 'false', 'aria-label': '不走代理的地址' }, joinEntries(cur.noProxy));
    const target = h('input.text', { type: 'text', value: 'https://www.google.com', spellcheck: 'false', 'aria-label': '测试连接的目标地址' });
    const result = h('div.net-result', { role: 'status', 'aria-live': 'polite' });
    const err = h('div.error-text', { role: 'alert' });
    const envHint = h('small', cur.envNoProxy?.length
      ? `环境变量 NO_PROXY：${cur.envNoProxy.join('、')}`
      : '当前主机没有设置 NO_PROXY 环境变量。');
    const sync = () => {
      proxyInput.disabled = mode !== 'custom';
      terminalsBox.disabled = mode !== 'custom';
      terminalsNote.textContent = terminalsHint(mode);
      terminalsDirect.textContent = terminalDirectText(cur, mode, terminals);
      terminalsDirect.hidden = !terminalsDirect.textContent;
      noProxyArea.disabled = false;
      envHint.textContent = noProxyMode === 'replace'
        ? `改用下面的完整列表；当前环境变量 NO_PROXY：${cur.envNoProxy?.length ? cur.envNoProxy.join('、') : '无'}`
        : `在环境变量 NO_PROXY 后追加；当前：${cur.envNoProxy?.length ? cur.envNoProxy.join('、') : '无'}`;
    };
    const radio = (name, value, title, desc, checked) => h('label',
      h('input', { type: 'radio', name, value, checked: checked ? true : undefined, onchange: () => {
        if (name === 'net-mode') { mode = value; sync(); }
        if (name === 'net-noproxy') { noProxyMode = value; sync(); }
      } }),
      h('div', h('b', title), h('small', desc)));
    const draft = (withTarget) => {
      const out = { mode, proxy: mode === 'custom' ? proxyInput.value.trim() : proxy, noProxyMode, noProxy: splitEntries(noProxyArea.value), terminals };
      if (withTarget) out.target = target.value.trim();
      return out;
    };
    body.replaceChildren(
      h('div.set-group',
        h('div.form-row.mode-pick', { role: 'radiogroup', 'aria-label': '代理模式' },
          radio('net-mode', 'env', '跟随主机环境', '优先使用登录 shell 的 HTTPS_PROXY，其次使用 ALL_PROXY。都未设置时直连。', mode === 'env'),
          radio('net-mode', 'custom', '自定义代理', '支持 http://、https://、socks5://、socks5h://，可以带账号；密码不会显示。', mode === 'custom'),
          radio('net-mode', 'off', '不使用代理', '下载和浏览器出网都直连。NO_PROXY 仍用于本地和内网地址。', mode === 'off')),
        h('div.set-row', h('div.lbl', '代理地址', h('small', '只对「自定义代理」生效；保存后新的连接立即使用。')), proxyInput),
        h('div.set-row', h('label.lbl', terminalsBox, '新开的终端和 Agent 也用这个代理', terminalsNote, terminalsDirect)),
        h('p.settings-desc.net-current', `当前生效：${cur.effectiveProxy || '直连'}（来源：${effectiveSourceText(cur)}）`)),
      h('div.set-group',
        h('h3', '不走代理的地址'),
        h('div.form-row.mode-pick', { role: 'radiogroup', 'aria-label': '不走代理的地址模式' },
          radio('net-noproxy', 'append', '在环境变量后面追加', '默认；环境变量 NO_PROXY 仍然生效，下面每行再加一条。', noProxyMode === 'append'),
          radio('net-noproxy', 'replace', '改用下面的完整列表', '不再读取环境变量 NO_PROXY，只使用下面这些条目（localhost 和回环地址始终直连）。', noProxyMode === 'replace')),
        envHint,
        noProxyArea,
        h('small', '每行一条，也接受逗号分隔；支持 *、domain、.domain、*.domain、IP、CIDR 和 :port。')),
      h('div.set-group',
        h('h3', '测试连接'),
        h('div.set-row', h('div.lbl', '目标地址', h('small', '只做 TCP/TLS 连通和 HEAD 请求，不返回页面内容。')), target),
        h('div.net-actions',
          h('button.btn.sm', { type: 'button', onclick: async () => {
            const seq = ++testSeq;
            result.textContent = '正在连接…';
            result.className = 'net-result';
            try {
              const r = await hostApi.testNetworkProxy(draft(true));
              if (!alive() || seq !== testSeq || (everConnected && !result.isConnected)) return;
              if (r.ok) {
                result.textContent = `连接成功：${r.via === 'proxy' ? '经代理' : '直连'}，${r.ms} ms${r.status ? `，HTTP ${r.status}` : ''}`;
                result.className = 'net-result ok';
              } else {
                result.textContent = `连接失败（${r.via === 'proxy' ? '经代理' : '直连'}，${r.ms} ms）：${r.error || '原因未知'}`;
                result.className = 'net-result bad';
              }
            } catch (e) {
              if (!alive() || seq !== testSeq || (everConnected && !result.isConnected)) return;
              showError(result, e, '测试失败：');
              result.className = 'net-result bad';
            }
          } }, '测试连接'),
          (() => {
            const saveBtn = h('button.btn.sm.primary', { type: 'button', onclick: async () => {
              if (saveBtn.disabled) return;
              saveBtn.disabled = true;
              const seq = ++saveSeq;
              loadSeq++;
              err.textContent = '';
              try {
                const saved = await hostApi.setNetworkProxy(draft(false));
                if (!alive() || seq !== saveSeq) return;
                if (activeHostID() === hostId) toast('网络设置已保存，新连接立即生效', 'ok');
                render(saved);
              } catch (e) {
                if (!alive() || seq !== saveSeq) return;
                saveBtn.disabled = false;
                showError(err, e, '保存失败：');
              }
            } }, '保存');
            return saveBtn;
          })()),
        result,
        err,
        h('p.hint', `配置文件：${cur.configPath || '~/.config/loom/config.json'}。密码只保存在当前主机，界面和日志只显示 ***。`)));
    sync();
  };
  load();
}

// Recently refused sources, their reasons and bans, and unban; below them
// the Macs' recent drops (UD-08). Results stay inline (no toast): this list
// exists so the noise stays out of the way.
function gatewaySection(el, hostApi, alive) {
  const status = h('div.gw-status', { role: 'status', 'aria-live': 'polite' });
  let drops = [];
  let notes = disconnectNotes();
  let gwSeq = 0;
  const load = () => {
    const seq = ++gwSeq;
    return Promise.all([hostApi.gatewayRefusals(), hostApi.gatewayDisconnects()]).then(([report, d]) => {
      if (!alive() || seq !== gwSeq) return;
      drops = d.disconnects || [];
      notes = disconnectNotes(d);
      render(report);
    }).catch((e) => {
      if (!alive() || seq !== gwSeq) return;
      el.hidden = false;
      el.replaceChildren(
        h('h3', '网关：谁能连进来'),
        h('p.error-text', { role: 'alert' }, errorView(e, '读取网关记录失败：')),
        h('div.net-actions', h('button.btn.sm', { type: 'button', onclick: load }, '重试')),
      );
    });
  };
  const unban = async (address, btn) => {
    if (btn?.disabled) return;
    if (btn) btn.disabled = true;
    gwSeq++;
    status.textContent = '';
    status.className = 'gw-status';
    try {
      await hostApi.unbanGateway(address);
      if (!alive()) return;
      status.textContent = `已解除 ${address} 的封禁`;
    } catch (e) {
      if (!alive()) return;
      if (btn) btn.disabled = false;
      showError(status, e, '解除封禁失败：');
      status.className = 'gw-status bad';
    }
    load();
  };
  const row = (r) => {
    const unbanBtn = r.banned
      ? h('button.btn.sm', { type: 'button', 'aria-label': `解除 ${r.address} 的封禁`, onclick: () => unban(r.address, unbanBtn) }, '解除封禁')
      : null;
    return h('li.gw-ref', { dataset: { address: r.address } },
      h('div.gw-ref-head',
        h('code.gw-ref-addr', r.address),
        h('span.gw-ref-state' + (r.banned ? '.banned' : ''), r.status),
        unbanBtn),
      h('small.gw-ref-detail', `${r.reasons}（共 ${r.total} 次）· 最后 ${r.last}`));
  };
  const dropRow = (r) => h('li.gw-ref.gw-drop', { dataset: { key: r.key }, title: r.error || undefined },
    h('div.gw-ref-head', h('span.gw-ref-addr', r.time), h('b.gw-ref-addr', r.reason), h('span.gw-ref-state', r.duration)),
    h('small.gw-ref-detail', r.detail));
  const render = (report) => {
    // Local mode has no gateway: nothing to show.
    if (!report.enabled) { el.hidden = true; return; }
    const rows = refusalRows(report);
    const summary = disconnectSummary(drops);
    const dropRows = disconnectRows(drops);
    el.hidden = false;
    put(el,
      h('h3', '网关：谁能连进来'),
      h('p.settings-desc', `${GATEWAY_NOTE}${gatewaySummary(report)}`),
      rows.length
        ? h('ul.gw-refusals', { 'aria-label': '最近被拒绝的来源' }, rows.map(row))
        : h('p.hint', '最近 24 小时没有被拒绝的连接。'),
      h('h3', 'Mac 断线记录'),
      notes.notice ? h('p.error-text.gw-drops-unreadable', notes.notice) : null,
      summary ? put(h('div.gw-drop-summary'), ...summary.lines.map((t) => h('p.hint', t))) : null,
      dropRows.length
        ? h('ul.gw-refusals.gw-drops', { 'aria-label': '最近的 Mac 断线' }, dropRows.map(dropRow))
        : h('p.hint', notes.empty),
      h('div.net-actions', h('button.btn.sm', { type: 'button', onclick: load }, '刷新')),
      status);
  };
  load();
}
