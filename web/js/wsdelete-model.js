// 删除工作区 (FT15-01): the confirmation says what deleting really does,
// from GET /api/workspaces/{id}/delete-plan. Running terminals end (only
// after the user picks 「结束 N 个终端并删除」); checkpoints, Agent
// downloads and browser demos move to a backup that 「恢复已删除的工作区」
// brings back.
import { sizeText } from './checkpoints-model.js';

const MAX_NAMES = 5;
// The plan's data kinds (wsdata owners), in the dialog's order.
const DATA = [['checkpoints', '检查点'], ['downloads', 'Agent 下载'], ['demos', '浏览器演示']];

const isAgent = (v) => !!(v?.agent || v?.unmanaged);
const termName = (v) => v?.title || (v?.cwd || '').replace(/\/+$/, '').split('/').pop() || '终端';

export function deleteText(name, plan) {
  const terms = [...(plan?.terminals || [])].sort((a, b) => isAgent(b) - isAgent(a));
  const agents = plan?.agents || 0;
  const parts = [];
  if (terms.length) {
    const names = terms.slice(0, MAX_NAMES).map((v) => `「${termName(v)}」`).join('、') + (terms.length > MAX_NAMES ? ` 等 ${terms.length} 个` : '');
    const plain = terms.length - agents;
    let ends = '删除会结束它们';
    if (agents) ends += '；Agent 的对话保存在会话库，可随时续接';
    if (plain) ends += agents ? '，普通终端无法恢复' : '，无法恢复';
    parts.push(`还有 ${terms.length} 个终端在运行${agents ? `（其中 Agent ${agents} 个）` : ''}：${names}。${ends}。`);
  }
  // BG28-01: exited terminals keep their output with the backup.
  if (plan?.ended) parts.push(`已退出的终端 ${plan.ended} 个连同输出一起保留，恢复工作区后还能看到。`);
  const kinds = DATA.map(([key, label]) => [label, plan?.data?.[key] || { count: 0, bytes: 0 }]).filter(([, d]) => d.count);
  const items = kinds.map(([label, d]) => `${label} ${d.count} 个`);
  if (items.length) {
    const sized = kinds.every(([, d]) => d.bytes >= 0);
    const size = sized ? `共 ${sizeText(kinds.reduce((n, [, d]) => n + d.bytes, 0))}` : '占用空间没来得及统计';
    parts.push(`${items.join('、')}（${size}）会移到备份，可在命令面板「恢复已删除的工作区」找回；只保留最近 ${plan?.keep || 5} 个删除的工作区。`);
  }
  // Lineage is metadata, not an ownership boundary: only direct children are
  // detached, and every child keeps its own sessions, data and descendants.
  const children = plan?.children || [];
  if (children.length) {
    const names = children.map((child) => `「${child.name || child.id}」`).join('、');
    parts.push(`有 ${children.length} 个直接子工作区：${names}。删除后它们的父工作区会置空；子工作区及各自的数据、终端和后代都会保留，不会级联删除。`);
  }
  parts.push('不会删除任何文件夹、文件或 worktree，项目会保留。');
  return {
    title: `删除工作区「${name}」？`,
    body: parts.join(''),
    ok: terms.length ? `结束 ${terms.length} 个终端并删除` : '删除',
  };
}

// The 最近关闭 records of the terminals a deletion ended (termclosed-model
// fields), so a restored workspace can reopen them like closed tabs.
export function closedRecords(plan, at = new Date().toISOString()) {
  return (plan?.terminals || []).map((v) => {
    const a = v.agent, u = v.unmanaged;
    const source = a ? a.source : u?.session?.source;
    return {
      kind: a ? 'agent' : u?.engine ? 'unmanaged' : 'shell',
      context: v.context || '', cwd: v.cwdNow || v.cwd || '', title: termName(v),
      engine: a?.engine || u?.engine || '', profile: a?.profile || u?.name || '',
      session: a?.session || u?.session?.id || '', run: a?.run || '',
      ...(source ? { source } : {}),
      leader: a?.leader === true, closedAt: at,
    };
  });
}

// What the page says after DELETE succeeded (BG104-02): the deletion, then
// every cleanup the server could not finish, as errors naming what stayed.
export function deleteNotices(name, res) {
  return [{ text: `已删除「${name}」`, kind: '' }, ...(res?.warnings || []).map((w) => ({ text: `删除「${name}」时${w}`, kind: 'err' }))];
}

// One row of 恢复已删除的工作区. A backup the server cannot read (broken, or
// from a newer loomd) is listed but not restorable: it says why and where.
export function deletedRow(b) {
  if (b?.error) return { title: `无法读取的备份 ${b.name || ''}`.trim(), detail: `${b.error} · ${b.path || ''} · 不会被自动清理`, restorable: false };
  const what = [['checkpoints', '检查点'], ['downloads', '下载'], ['demos', '演示']]
    .map(([key, label]) => b?.data?.[key]?.count && `${label} ${b.data[key].count} 个`).filter(Boolean).join('、');
  return { title: b?.workspace || b?.name || '', detail: [b?.project, what].filter(Boolean).join(' · '), restorable: true };
}
