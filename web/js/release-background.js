// FT65-05: what 「释放后台的」 in the monitor's 「资源」 tab runs. Each part of
// Argo that can free its own hidden, unused instances registers its release
// here (FT65-01 editors in vscode.js, FT65-02 web tabs in the Mac shell); each
// keeps its own rule of what is clean and unused, this module only runs them
// one after another and words the result. No part registered: no button.
const parts = new Map(); // kind -> {label, release: async () => ({released, kept})}

export function registerRelease(kind, { label, release }) { parts.set(kind, { label, release }); }
export const releaseKinds = () => [...parts.keys()];
export const _resetRelease = () => parts.clear(); // tests

export async function releaseBackground() {
  const out = [];
  for (const [kind, p] of parts) {
    try {
      const r = await p.release();
      out.push({ kind, label: p.label, released: r?.released || 0, kept: r?.kept || 0 });
    } catch (e) {
      out.push({ kind, label: p.label, released: 0, kept: 0, error: e?.message || String(e) });
    }
  }
  return out;
}

// releaseText is the toast: what was freed, what was kept and why, what failed.
export function releaseText(results) {
  const bits = [];
  const freed = results.filter((r) => r.released).map((r) => `${r.released} 个${r.label}`);
  if (freed.length) bits.push(`已释放 ${freed.join('、')}`);
  for (const r of results) if (r.kept) bits.push(`${r.kept} 个${r.label}有未保存的改动或在使用中，保留`);
  for (const r of results) if (r.error) bits.push(`${r.label}释放失败：${r.error}`);
  return bits.length ? bits.join('；') : '后台没有可释放的';
}
