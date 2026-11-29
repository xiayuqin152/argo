// Same-file hints (FT10-03), the parts without DOM: an Agent card's
// `overlaps` (files another Agent run changed after this one started, while
// this one changed them after that one started; internal/server/agent_overlap.go)
// and a team view's `conflicts` (files several members changed).
// node --test web/dev/test/overlap.test.mjs

const fileName = (o) => {
  const p = o?.rel || o?.path || '';
  return p.slice(p.lastIndexOf('/') + 1) || p;
};
const agentName = (a) => a?.title || 'Agent';

// 「也被 B、C 改过」
export const alsoText = (agents) => `也被 ${(agents || []).map(agentName).join('、')} 改过`;

// The compact chip of a row or tab, or null without overlaps.
export function overlapSummary(card) {
  const list = (card?.overlaps || []).filter((o) => o?.agents?.length);
  if (!list.length) return null;
  const lines = list.map((o) => `${o.rel || o.path} ${alsoText(o.agents)}`);
  const shown = lines.slice(0, 8);
  if (lines.length > shown.length) shown.push(`另有 ${lines.length - shown.length} 个文件`);
  const first = list[0];
  return {
    count: list.length,
    short: `同改 ${list.length}`,
    title: shown.join('\n') + '\n点击查看',
    label: list.length === 1 ? `${fileName(first)} ${alsoText(first.agents)}` : `${list.length} 个文件也被其他 Agent 改过`,
  };
}

// Rows of the session pane: team conflicts first (members of this run),
// then the other runs' overlaps; each names the file and who else changed it.
export function sameFileRows(d) {
  const rows = [];
  for (const c of d?.conflicts || []) {
    const members = (c.members?.length ? c.members : (c.owners || []).map((name) => ({ id: null, name })));
    if (members.length > 1) rows.push({ kind: 'team', path: c.path, name: fileName(c) || c.label, members });
  }
  for (const o of d?.overlaps || []) {
    if (o?.agents?.length) rows.push({ kind: 'run', path: o.path, rel: o.rel, name: fileName(o), agents: o.agents });
  }
  return rows;
}

// The other run's card, from any workspace's listing.
export function cardOf(byWs, run) {
  for (const list of byWs?.values?.() || []) {
    const a = (list || []).find((x) => x.run === run);
    if (a) return a;
  }
  return null;
}
