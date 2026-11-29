// 导出诊断包… (command palette, FT27-01). In the Mac shell the 体检 window
// builds the bundle for every host plus the shell's own logs; in a plain
// browser this host's GET /api/diag/bundle is downloaded as is. Nothing is
// uploaded anywhere.
import { activeClient } from './host-client.js';
import { h } from './util.js';
import { register } from './commands.js';
import { modal, toast, toastUpdate } from './ui.js';
import { inNativeShell, shellHas, post, shellUpgradeToast, SHELL_CAP } from './bridge.js';
import { RANGES, DEFAULT_RANGE, route, bundlePath, fileName } from './diagbundle-model.js';

function pickRange() {
  const select = h('select.text', { 'aria-label': '时间范围' },
    RANGES.map(([v, label]) => h('option', { value: v, selected: v === DEFAULT_RANGE }, label)));
  return modal({
    title: '导出诊断包', center: true,
    body: h('div',
      h('div.form-row', h('label', '时间范围'), select),
      h('p.hint', '打包体检、Argo / ptyd / 看护日志在这段时间里的内容和最近的性能诊断，打包前去掉 token、cookie、密钥和 home 路径。只保存到本地，不会上传。')),
    buttons: [{ label: '取消', value: null }, { label: '导出', primary: true, onClick: () => select.value }],
  });
}

async function download(since) {
  const client = activeClient();
  const t = toast('正在打包诊断包…', '', 60000);
  try {
    const res = await client.fetch(bundlePath(since), { credentials: 'same-origin', cache: 'no-store' });
    if (!res.ok) {
      const body = await res.json().catch(() => null);
      throw new Error(body?.error || `HTTP ${res.status}`);
    }
    const name = fileName(res.headers.get('Content-Disposition'));
    const url = URL.createObjectURL(await res.blob());
    const a = h('a', { href: url, download: name });
    // native-overlay-exempt: empty download link, clicked and removed synchronously.
    document.body.append(a);
    a.click();
    a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
    if (!toastUpdate(t, '已下载 ' + name)) toast('已下载 ' + name);
  } catch (e) {
    t?.remove();
    toast('导出诊断包失败：' + (e?.message || e), 'err');
  }
}

export async function exportDiagBundle() {
  switch (route({ inShell: inNativeShell(), shellHas: shellHas(SHELL_CAP.diagBundle) })) {
    case 'shell': post({ type: 'diagBundle' }); return;
    case 'upgrade': toast(shellUpgradeToast('「导出诊断包」'), 'warn'); return;
  }
  const since = await pickRange();
  if (since) await download(since);
}

register('diagBundle', {
  title: '导出诊断包…', icon: 'chart', category: '诊断',
  run: () => { void exportDiagBundle(); return true; },
});
