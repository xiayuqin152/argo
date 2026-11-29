// Requirements for scenarios that use native instrumentation. These limits
// apply to the Linux headless WPE port, not macOS WKWebView. The native probe
// e2e-engine-capabilities.mjs checks them when the pinned engine is upgraded.
import path from 'node:path';
import { fileURLToPath } from 'node:url';

export const WPE_UNSUPPORTED = Object.freeze({
  'clipboard-read': 'WPE 在原生 clipboard-read 授权和可信点击后仍返回 NotAllowedError',
  'scoped-binding': 'WPE 仅提供全局 Runtime.addBinding；没有 executionContextName 过滤及按 world 的文档起始脚本/重载生命周期',
  'query-objects': 'WPE Runtime 没有 queryObjects，无法枚举原型的存活实例',
  'native-ime': 'WPE Input 没有 imeSetComposition，不能注入原生 IME 组合事件',
  'native-drag': 'WPE Input 没有 setInterceptDrags/dispatchDragEvent，不能拦截并重放原生拖放',
  'ax-description': 'WPE 原生 accessibilitySnapshot 不返回 aria-describedby 的 description',
  'performance-metrics': 'WPE 没有 Performance 域及原生 DOM/监听器/TaskDuration 计数接口',
  'webgl2': '当前 WPE 软件渲染环境只能创建 WebGL1，不能创建 xterm 所需的 WebGL2 上下文',
});

const requirements = {
  'e2e-agent-insight.mjs': ['clipboard-read'],
  'e2e-agent-rail.mjs': ['clipboard-read'],
  'e2e-toasts.mjs': ['clipboard-read'],
  'e2e-browser-agent.mjs': ['scoped-binding', 'native-drag'],
  'e2e-browser-agent-efficiency.mjs': ['scoped-binding'],
  'e2e-bughunt-web.mjs': ['native-ime'],
  'e2e-fork.mjs': ['native-ime'],
  'e2e-input.mjs': ['native-ime'],
  'e2e-project-workspaces.mjs': ['native-ime'],
  'e2e-drop.mjs': ['native-drag'],
  'e2e-orca-sidebar.mjs': ['query-objects'],
  'e2e-scheduled-tasks.mjs': ['ax-description'],
  'e2e-soak.mjs': ['performance-metrics'],
  'e2e.mjs': ['performance-metrics'],
  'soak-web.mjs': ['performance-metrics', 'query-objects'],
  'e2e-term-more.mjs': ['webgl2'],
};

// page-engine's WebKit adapter has a smaller protocol surface on every platform.
// Keep adapter limits separate from the WPE native capability audit above.
const webkitAdapterRequirements = {
  'e2e-review-open.mjs': [
    { capability: 'cdp-fetch', reason: 'page-engine WebKit 适配层未实现 Fetch 请求暂停、继续和响应注入' },
    { capability: 'outgoing-websocket', reason: 'page-engine WebKit 适配层未提供 Network.webSocketFrameSent 事件' },
  ],
};

export function unsupportedCapabilities(engine, script, platform = process.platform) {
  if (engine !== 'webkit') return [];
  const name = path.basename(script);
  return [
    ...(webkitAdapterRequirements[name] || []),
    ...(platform === 'linux' ? requirements[name] || [] : []).map(capability => ({ capability, reason: WPE_UNSUPPORTED[capability] })),
  ];
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const [engine, script] = process.argv.slice(2);
  if (!['chromium', 'webkit'].includes(engine) || !script) throw Error('需要 engine 和 script');
  const missing = unsupportedCapabilities(engine, script);
  if (missing.length) console.log('该引擎不支持：' + missing.map(x => `${x.capability} — ${x.reason}`).join('；'));
}
