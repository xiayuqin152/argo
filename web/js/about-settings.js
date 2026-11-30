// 设置 › 关于 (UD-03): the build of every running loomd component, and
// 「空闲时重启」 for the ones that can restart without loss.
import { h } from './util.js';
import { api } from './api.js';
import { aboutRows, aboutSummary } from './about-model.js';
import { errorView } from './error-detail.js';
import { inNativeShell, post, shellHas, shellInfo, SHELL_CAP } from './bridge.js';
import { pageIdentity } from './page-identity.js';

const POLL_MS = 5000;

export function aboutSettings(box) {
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
      h('button.btn', { type: 'button', disabled: !available,
        title: available ? '检查适合此 Mac 芯片的新版本' : '请先从 Mac 菜单栏检查更新以升级客户端',
        onclick: () => post({ type: 'checkAppUpdate' }),
      }, '检查更新'))));
  }
  const body = h('div.about-body', { role: 'status', 'aria-live': 'polite' }, h('p.hint', '正在读取组件版本…'));
  box.append(body);
  let timer = 0;
  const load = () => {
    clearTimeout(timer);
    api.components().then((v) => render(v?.components)).catch((e) => {
      body.replaceChildren(
        h('p.error-text', { role: 'alert' }, errorView(e, '读取组件版本失败：')),
        h('button.btn.sm.about-retry', { type: 'button', onclick: () => {
          body.replaceChildren(h('p.hint', '正在读取组件版本…'));
          load();
        } }, '重试'),
      );
    });
  };
  const act = async (row) => {
    try {
      if (row.action === 'restart') await api.restartComponent(row.name);
      else await api.cancelComponentRestart(row.name);
    } catch (e) {
      body.append(h('p.error-text', { role: 'alert' }, errorView(e)));
      return;
    }
    load();
  };
  const render = (list) => {
    const rows = aboutRows(list);
    body.replaceChildren(
      h('p.settings-desc', aboutSummary(rows)),
      h('ul.about-list', rows.map((r) => h('li.about-row', { dataset: { component: r.name, stale: r.stale ? '1' : '0' } },
        h('div.about-main', h('b', r.title), h('code.about-build', r.build), h('span.about-state', r.state)),
        r.why ? h('small.about-why', r.why) : null,
        r.action ? h('button.btn.about-action', { type: 'button', onclick: () => act(r) },
          r.action === 'restart' ? '空闲时重启' : '取消') : null))),
    );
    // Follow a waiting restart while the page shows it.
    if (rows.some((r) => r.action === 'cancel') && box.isConnected) timer = setTimeout(load, POLL_MS);
  };
  load();
}
