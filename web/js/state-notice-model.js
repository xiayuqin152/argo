// Wording for stored page state this page cannot read (D68): the stored text
// is kept read-only, the page runs with defaults until the user backs it up.
const LABELS = [
  ['loom.settings', '设置'],
  ['loom.ws.', '工作区布局'],
  ['loom.sidebar.', '侧栏折叠'],
  ['loom.closed.', '最近关闭的终端'],
  ['loom.restore.', '终端恢复提示'],
  ['loom.agent.recent', '＋ 菜单排序'],
  ['loom.autonomy.last', '权限级别上次选择'],
  ['loom.review.', '审阅上次选择'],
];

export function stateLabel(key) {
  for (const [prefix, label] of LABELS) if (key === prefix || key.startsWith(prefix)) return label;
  return key;
}

// entries: [{key, why}] with why 'read' | 'parse' | 'shape' | 'newer'.
export function unreadableNotice(entries) {
  const labels = [...new Set(entries.map((e) => stateLabel(e.key)))];
  const newer = entries.length > 0 && entries.every((e) => e.why === 'newer');
  const what = labels.join('、');
  return {
    title: newer ? '有保存的状态来自更新版本' : '有保存的状态无法读取',
    text: newer
      ? `${what}由更新版本的 Argo 保存，这个版本读不懂。原记录保持不变，本页先按默认值运行，改动不会保存；升级后会照原样读回。`
      : `${what}无法读取（记录已损坏或浏览器存储不可用）。原记录保持不变，本页先按默认值运行，改动不会保存。`,
    hint: '「备份后重置」把原记录另存一份（loom.unreadable.<键名>），之后这里的改动照常保存。',
  };
}
