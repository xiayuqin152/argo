// FT64-04: the session info's environment lines, from GET /api/agents/{run}
// `env` (how this launch's environment differs from a fresh login shell;
// values are already redacted server-side and only PATH/proxies have any).
export function envDiffLines(env) {
  if (!env) return [];
  const lines = [];
  for (const k of env.missing || []) lines.push(`少了 ${k}（登录 shell 里有，这个 Agent 没有）`);
  for (const c of env.changed || []) lines.push(`不同 ${c.key}${c.detail ? '：' + c.detail : ''}`);
  for (const k of env.inherited || []) lines.push(`继承自启动它的终端或会话 ${k}`);
  return lines;
}
