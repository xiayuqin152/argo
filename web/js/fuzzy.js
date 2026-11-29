// Fuzzy subsequence match with highlight positions (pure, node-testable).
// Prefers matches inside the last path segment, consecutive runs and word starts.
export function fuzzy(q, s) {
  q = q.replace(/\s+/g, '').toLowerCase();
  if (!q) return { score: 0, pos: [] };
  const t = s.toLowerCase();
  const base = t.lastIndexOf('/') + 1;
  const tryFrom = (start) => {
    const pos = []; let qi = 0;
    for (let i = start; i < t.length && qi < q.length; i++) if (t[i] === q[qi]) { pos.push(i); qi++; }
    return qi === q.length ? pos : null;
  };
  // a contiguous hit beats a scattered one
  const at = t.indexOf(q);
  const pos = at >= 0 ? [...q].map((_, i) => at + i) : tryFrom(base) || tryFrom(0);
  if (!pos) return null;
  let score = 0, prev = -2;
  for (const i of pos) {
    score += 1;
    if (i === prev + 1) score += 3;
    if (i === 0 || '/._- ·'.includes(t[i - 1])) score += 2;
    if (i >= base) score += 2;
    prev = i;
  }
  return { score: score - t.length * 0.01, pos };
}
