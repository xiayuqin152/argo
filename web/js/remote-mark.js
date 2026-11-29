// FT66-01: the mark a terminal tab / pane head carries while the terminal's
// foreground job is a session on another machine (loomd terminal.remote:
// {via, host, target, jump}, read from the process argv). Display only.

const VIA = { ssh: 'ssh', mosh: 'mosh', kubectl: 'kubectl exec', docker: 'docker exec' };

// null when the terminal is local; otherwise the short tag, the hover with the
// full target, and the phrase screen readers append to the tab name.
export function remoteMark(r) {
  if (!r?.host) return null;
  const via = VIA[r.via] || r.via || '';
  return {
    short: `→ ${r.host}`,
    title: `此刻在别的机器上：${r.target || r.host}\n${via}${r.jump ? ` · 跳板 ${r.jump}` : ''}\n这里输入的命令在那台机器上执行`,
    aria: `在 ${r.host} 上`,
  };
}

// Identity for change detection: a new target re-renders the tab strip.
export const remoteSignature = (r) => (r?.host ? [r.via, r.host, r.target || '', r.jump || ''].join('|') : '');
