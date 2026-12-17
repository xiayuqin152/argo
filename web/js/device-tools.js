import { h } from './util.js';
import { post, inNativeShell, shellHas, SHELL_CAP } from './bridge.js';
import { toast, toastError } from './ui.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';

let nextID = 0;
const pending = new Map();
if (typeof window !== 'undefined') window.addEventListener('loom:native', ({ detail: m }) => {
  if (m?.type !== 'deviceTools') return;
  const p = pending.get(m.id);
  if (!p) return;
  pending.delete(m.id); clearTimeout(p.timer);
  if (m.error) p.reject(new Error(m.error)); else p.resolve(m.result);
});

export function deviceToolsRequest(op, config) {
  if (!inNativeShell() || !shellHas(SHELL_CAP.deviceTools)) return Promise.reject(new Error('请在最新版 Argo Mac 客户端中管理本地设备工具'));
  return new Promise((resolve, reject) => {
    const id = ++nextID;
    const timer = setTimeout(() => { pending.delete(id); reject(new Error('设备工具操作超时')); }, op === 'update' ? 610000 : 45000);
    pending.set(id, { resolve, reject, timer });
    if (!post({ type: 'deviceTools', id, op, ...(config ? { config } : {}) })) {
      pending.delete(id); clearTimeout(timer); reject(new Error('Mac 客户端未连接'));
    }
  });
}

export function deviceToolsSettings(hostName = '当前主机') {
  const list = h('div.device-tools-list');
  const note = h('small', { role: 'status' });
  const check = h('button.btn.sm', { type: 'button', onclick: () => refresh(true) }, '检查更新');
  const root = h('div.device-tools', h('h3', 'Mac 设备工具'),
    h('p.settings-desc', 'ADB 随 Argo 内置，可独立更新；iOS 使用内置协议。更改配置会重连手机通道，更改 ADB 配置或更新会重启其服务。'), list, note, check);
  const sections = h('div', root, screenshotExecutorSettings(hostName));
  if (!inNativeShell() || !shellHas(SHELL_CAP.deviceTools)) {
    check.disabled = true;
    note.textContent = '请在最新版 Argo Mac 客户端中管理本地设备工具。';
    return sections;
  }
  async function configure(tool, enabled, path) {
    try { await deviceToolsRequest('configure', { id: tool.id, enabled, path }); await refresh(); }
    catch (e) { toastError('保存设备工具配置失败：', e); }
  }
  async function refresh(doCheck = false) {
    check.disabled = true; note.textContent = doCheck ? '正在检查官方稳定版本…' : '正在读取 Mac 设备工具…';
    try {
      const result = await deviceToolsRequest(doCheck ? 'check' : 'status');
      list.replaceChildren(...(result.tools || []).filter((tool) => tool.id !== 'ios-screenshot').map((tool) => {
        const source = { managed: 'Argo 托管', bundled: '随 App 内置', configured: '自定义路径', path: '系统工具', missing: '未安装', builtin: '内置协议' }[tool.source] || tool.source;
        const name = { adb: 'Android · ADB', usbmux: 'iOS · USB' }[tool.id] || tool.id;
        const path = tool.id === 'usbmux' ? null : h('input.input', { type: 'text', value: tool.configuredPath || '', placeholder: '自动选择工具，可填 Mac 可执行文件绝对路径', 'aria-label': `${name} 路径` });
        const actions = h('div.row', h('button.btn.sm', { type: 'button', 'aria-pressed': String(tool.enabled), onclick: () => configure(tool, !tool.enabled, tool.configuredPath || '') }, tool.enabled ? '已启用 · 点此禁用' : '启用'));
        if (tool.id === 'adb' && (tool.updateAvailable || tool.source === 'missing')) actions.append(h('button.btn.sm', { type: 'button', onclick: async (event) => {
          const button = event.currentTarget;
          button.disabled = true; note.textContent = '正在安装并切换 ADB…';
          try { await deviceToolsRequest('update'); toast('ADB 已更新，手机通道将按需恢复'); await refresh(); }
          catch (e) { toastError('更新 ADB 失败：', e); button.disabled = false; note.textContent = e.message; }
        } }, tool.updateAvailable ? '更新并重启 ADB' : '安装 ADB'));
        return h('div.set-row', { dataset: { tool: tool.id } }, h('div.lbl', name,
          h('small', `${source} · ${tool.version}${tool.latestVersion ? ` · 最新稳定版 ${tool.latestVersion}` : ''}${tool.path ? ` · ${tool.path}` : ''}`),
          path ? h('div.row', path, h('button.btn.sm', { type: 'button', onclick: () => configure(tool, tool.enabled, path.value.trim()) }, '保存路径')) : null), actions);
      }));
      note.textContent = result.checkError ? `检查更新失败：${result.checkError}` : doCheck ? (result.tools?.some((t) => t.updateAvailable) ? '发现可用更新' : '检查完成，已是最新稳定版本') : '';
    } catch (e) { note.textContent = `读取 Mac 设备工具失败：${e.message}`; }
    finally { check.disabled = false; }
  }
  refresh();
  return sections;
}

// Capture runs on the selected service host. This row uses its bound HTTP
// client; local ADB/USB operations above remain on the native Mac bridge.
function screenshotExecutorSettings(hostName) {
  const hostApi = apiFor(activeHostID());
  const list = h('div');
  const note = h('small', { role: 'status' });
  const root = h('div.ios-screenshot-tools', h('h3', `截图执行主机 · ${hostName}`),
    h('p.settings-desc', `在「${hostName}」安装 iOS 17.4 及以上的截图工具。Mac 转发手机连接，截图由此主机的独立托管环境处理。`), list, note);
  async function configure(tool, enabled, path) {
    try { await hostApi.configureDeviceTool({ id: tool.id, enabled, path }); await refresh(); }
    catch (e) { note.textContent = e.message; toastError('保存截图工具配置失败：', e); }
  }
  async function refresh() {
    try {
      const result = await hostApi.deviceTools();
      const tool = result.tools?.find((item) => item.id === 'ios-screenshot');
      if (!tool) { note.textContent = '此主机的 Argo 尚未提供现代 iOS 截图工具，请更新服务端。'; return; }
      const path = h('input.input', { type: 'text', value: tool.configuredPath || '', placeholder: '自动使用托管环境，可选填此主机的 Python 绝对路径', 'aria-label': '截图执行主机 Python 路径' });
      const install = h('button.btn.sm', { type: 'button', onclick: async () => {
        install.disabled = true; note.textContent = '正在安装独立 Python 和截图依赖…';
        try { await hostApi.updateDeviceTools('ios-screenshot'); await refresh(); toast('截图工具已安装到执行主机'); }
        catch (e) { note.textContent = e.message; toastError('安装截图工具失败：', e); install.disabled = false; }
      } }, tool.source === 'missing' ? '安装截图工具' : '重新安装截图工具');
      const source = { managed: 'Argo 托管', configured: '自定义环境', missing: '未安装' }[tool.source] || tool.source;
      list.replaceChildren(h('div.set-row', { dataset: { tool: 'ios-screenshot' } },
        h('div.lbl', 'iOS · 现代截图', h('small', `${source} · ${tool.version}${tool.path ? ` · ${tool.path}` : ''}`),
          h('div.row', path, h('button.btn.sm', { type: 'button', onclick: () => configure(tool, tool.enabled, path.value.trim()) }, '保存路径'))),
        h('div.row', install, h('button.btn.sm', { type: 'button', 'aria-pressed': String(tool.enabled), onclick: () => configure(tool, !tool.enabled, tool.configuredPath || '') }, tool.enabled ? '已启用 · 点此禁用' : '启用'))));
      note.textContent = tool.detail || '';
    } catch (e) { note.textContent = `读取截图执行主机失败：${e.message}`; }
  }
  refresh();
  return root;
}
