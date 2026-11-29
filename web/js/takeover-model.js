// FT81-01: an agent CLI typed by hand into a plain terminal (loomd:
// terminal.unmanaged) whose native session is bound can be handed to Argo.
// loomd types the CLI's own exit command at its empty prompt, waits for it to
// exit and resumes the same session as a managed Agent in that pane
// (POST /api/terminals/{id}/adopt). These are the page's rules for offering
// it; pure so node --test covers them without a DOM.

// The engines whose exit command loomd knows (Claude Code /exit, Codex /quit).
const ENGINES = new Set(['claude', 'codex']);
const busy = (u) => u.state === 'working' || u.state === 'waiting';

// takeoverOffer is the pane-head menu entry for unmanaged u: 'ready' at rest,
// 'wait' while a turn runs or it waits on the user (no keys are sent then),
// 'none' without a bound session; null when u is no agent CLI.
export function takeoverOffer(u) {
  if (!u?.engine) return null;
  if (!u.session?.id || !ENGINES.has(u.session.engine)) return { kind: 'none', label: '没认出它的会话，无法转托管' };
  if (busy(u)) return { kind: 'wait', label: '等它停下后再转' };
  return { kind: 'ready', label: '交给 Argo 托管（在这里续接这个会话）' };
}

// takeoverHint reports whether to say, once per native session, that u can
// be handed over (setting 「在普通终端里认出手敲的 Agent CLI 时，提示一次可以
// 转托管」). seen holds the sessions already hinted this page.
export function takeoverHint(u, seen, enabled) {
  if (!enabled || takeoverOffer(u)?.kind === 'none' || !u?.session?.id) return false;
  if (seen.has(u.session.id)) return false;
  seen.add(u.session.id);
  return true;
}

// takeoverWhenIdle: the user chose 「等它停下后再转」 (armed) and u has stopped.
export function takeoverWhenIdle(armed, u) {
  return !!armed && takeoverOffer(u)?.kind === 'ready';
}

// takeoverConfirmText explains what Argo will do for CLI name.
export function takeoverConfirmText(name, engine) {
  const exit = engine === 'codex' ? '/quit' : '/exit';
  return `Argo 会在 ${name} 停在空输入框时替你输入 ${exit} 让它退出，确认进程已退出后，在这个窗格、同一目录里续接同一个会话，成为托管 Agent。它正在工作或停在对话框上时不会发送任何按键；发出 ${exit} 10 秒后它仍未退出就放弃，不会强制结束它。托管后按 Argo 启动 Agent 的权限运行（与会话库「恢复」相同），不沿用你手敲时的权限参数。`;
}
