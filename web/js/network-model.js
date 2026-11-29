// FT158: the network page's words that depend on loomd's answer.
// envSource: where 「跟随远程环境」 read the variables (GET /api/network/proxy).
export function effectiveSourceText(cur) {
  if (cur?.effectiveSource === 'config') return 'config.json';
  if (cur?.effectiveSource !== 'env') return '无（直连）';
  return cur.envSource === 'shell' ? '你的登录 shell 的环境变量' : 'Argo 进程的环境变量（没能读取你的登录 shell 环境）';
}

// The terminals switch applies to the custom proxy only.
export function terminalsHint(mode) {
  return mode === 'custom'
    ? '新开的终端和 Agent 设上 HTTP(S)_PROXY、ALL_PROXY 和 NO_PROXY；你的 rc 里已经设了的照旧用你的。已经打开的终端和 Agent 不变，要关掉重开。'
    : '只对「自定义代理」生效；跟随远程环境时，终端和 Agent 本来就用你 shell 里的变量。';
}

// BG236-01: what new terminals and Agents reach without the proxy (loopback,
// NO_PROXY, the Agent CLIs' model gateways), shown while the switch applies.
export function terminalDirectText(cur, mode, on) {
  if (mode !== 'custom' || !on || !cur?.terminalDirect?.length) return '';
  return '直连（不走这个代理）：' + cur.terminalDirect.join('、');
}
