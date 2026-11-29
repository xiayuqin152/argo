// An Agent's commands with an outside or irreversible effect (FT4-02/03):
// pushes, MRs, online config changes, force pushes, hard resets, recursive
// deletes. Pure module (node-testable); the server classifies, the page only
// words and lists them.

import { whenText } from './time-text.js';

const KIND = { destructive: '不可逆', external: '对外' };

export function effectKind(kind) { return KIND[kind] || ''; }

// One row of the drawer's 「对外操作」 list.
export function effectRow(e, now = new Date()) {
  return {
    kind: e.kind === 'destructive' ? 'destructive' : 'external',
    time: whenText(e.at, now),
    what: e.what || effectKind(e.kind),
    text: e.text || '',
    who: e.name || '',
    failed: !!e.failed,
  };
}

// The sidebar mark's tooltip: the latest destructive commands, newest first.
export function riskyTip(risky) {
  const list = Array.isArray(risky) ? risky.slice(0, 3) : [];
  if (!list.length) return '';
  return ['不可逆操作（最近 ' + list.length + ' 条）', ...list.map((e) => {
    const r = effectRow(e);
    return [r.time, r.who, r.what + (r.failed ? '（失败）' : ''), r.text].filter(Boolean).join(' · ');
  })].join('\n');
}

// The class a waiting permission request gets for its risk.
export function askRiskClass(ask) {
  return ask?.kind === 'permission' && KIND[ask.risk] ? 'risk-' + ask.risk : '';
}
