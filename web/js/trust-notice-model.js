// FT50-03: the words of the one-time 「Argo 已代你信任这个目录」 notice. loomd
// sends the card's trustNotice counts {hooks, mcp, plugins, commands, env,
// permissions, unread} while the notice is unseen, {broken: true} while its
// record cannot be read, and GET /api/agents/{run}/trust-notice the full list.
// Pure, so node --test covers it.

const KINDS = [
  ['hooks', 'hooks', 'hooks'],
  ['mcp', 'MCP 服务', 'MCP'],
  ['plugins', '插件', '插件'],
  ['commands', '命令设置', '命令'],
  ['env', '环境变量', '环境变量'],
  ['permissions', '权限设置', '权限'],
  ['unread', '未读取的配置文件', '未读取'],
];

// trustNoticeText(counts) → {chip, full} or null when there is no notice.
// full is the sentence for the tooltip and the accessible name; chip is the
// short pane-head text.
export function trustNoticeText(counts) {
  if (!counts || typeof counts !== 'object') return null;
  if (counts.broken === true) {
    return { chip: '目录信任记录读取失败 · 查看', full: 'Argo 代你信任目录的记录读取失败 · 查看原因' };
  }
  const present = KINDS.filter(([k]) => Number.isInteger(counts[k]) && counts[k] > 0);
  if (!present.length) return null;
  const long = present.map(([k, label]) => `${label}（${counts[k]}）`);
  // A Latin word keeps a space from the Chinese next to it (spec copy:
  // 「项目级 hooks（1）和 MCP 服务（2）」).
  const sp = (x) => (/^[A-Za-z]/.test(x) ? ' ' : '');
  const last = long[long.length - 1];
  const list = long.length > 1 ? `${long.slice(0, -1).join('、')}和${sp(last)}${last}` : last;
  return {
    chip: `已代你信任 · ${present.map(([k, , short]) => `${short} ${counts[k]}`).join(' · ')} · 查看`,
    full: `Argo 已代你信任这个目录 · 它带有项目级${sp(list)}${list}· 查看`,
  };
}

export const ITEM_KIND = { hook: 'Hook', mcp: 'MCP', plugin: '插件', command: '命令', env: '环境变量', permission: '权限', unread: '未读取' };

// effectText(items) → what the listed kinds do once trusted, for the dialog.
export function effectText(items) {
  const has = (k) => (Array.isArray(items) ? items : []).some((it) => it?.kind === k);
  const parts = [];
  if (has('hook') || has('command')) parts.push('Hook 和命令设置会执行其中的命令');
  if (has('env')) parts.push('环境变量会改变 Claude 连接的服务和它运行的命令');
  if (has('permission')) parts.push('权限设置不再询问就放行');
  return parts.length ? '：' + parts.join('，') : '';
}

// groupByFile(items) → [{file, items}] in first-seen order.
export function groupByFile(items) {
  const out = [];
  const at = new Map();
  for (const it of Array.isArray(items) ? items : []) {
    if (!it || typeof it.file !== 'string') continue;
    if (!at.has(it.file)) { at.set(it.file, out.length); out.push({ file: it.file, items: [] }); }
    out[at.get(it.file)].items.push(it);
  }
  return out;
}
