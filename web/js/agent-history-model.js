// The right-sidebar 「智能体会话历史」 panel's pure core: scope, the one
// server query (the Vault's, reused unchanged), bounded paging, sorting and
// project grouping, host choices and the three lines a row shows. No DOM and
// no network, so node --test drives every rule here.
import { VAULT_PAGE, vaultKey, vaultQuery } from './session-vault-model.js';
import { engineLabel, shortCwd } from './sessions-model.js';
import { endReason } from './end-reason-model.js';

export const HISTORY_PAGE = VAULT_PAGE;

// 工作区/项目 need the page's own workspace; on another host there is no
// current workspace/project to scope by, so the panel falls back to 全部 and
// says so instead of filtering by an id that host does not have.
export function historyScopeAvailability({ hostMatches, wsId, projectId }) {
  return { workspace: !!hostMatches && !!wsId, project: !!hostMatches && !!wsId && !!projectId };
}

export function historyScope(scope, availability) {
  return availability?.[scope] ? scope : 'all';
}

// The two scopes map onto filters the Vault already accepts; 全部 keeps both
// empty. Nothing else is added on the client.
export function historyScopeFilters(scope, { wsId = '', projectId = '' } = {}) {
  if (scope === 'workspace') return { ws: wsId || '', project: '' };
  if (scope === 'project') return { project: projectId || '', ws: '' };
  return { ws: '', project: '' };
}

export function historyQuery(filters, offset = 0) {
  return vaultQuery(filters, offset);
}

// 「显示更多会话」 appends; a session whose updated time moved between two
// reads keeps its first position instead of appearing twice.
export function mergeHistoryRows(rows, incoming) {
  const out = [...(rows || [])];
  const seen = new Set(out.map(vaultKey));
  for (const row of incoming || []) {
    const key = vaultKey(row);
    if (seen.has(key)) continue;
    seen.add(key);
    out.push(row);
  }
  return out;
}

const time = (at) => {
  const v = Date.parse(at);
  return Number.isFinite(v) ? v : 0;
};

// The Vault returns newest-updated first. 创建时间 is the other order Orca
// offers; both run over the rows loaded so far, as Orca's bounded list does.
export function sortHistoryRows(rows, sort = 'updated') {
  // End-filtered pages are ordered before pagination on the server, including
  // nanoseconds and engine/id ties. Date.parse loses the sub-millisecond part.
  if (sort === 'ended') return [...(rows || [])];
  const at = (s) => (sort === 'created' ? time(s.created) || time(s.updated) : time(s.updated));
  return [...(rows || [])].sort((a, b) => at(b) - at(a)
    || time(b.updated) - time(a.updated)
    || String(a.title || '').localeCompare(String(b.title || ''))
    || vaultKey(a).localeCompare(vaultKey(b)));
}

// Grouped by project as the server attributed it; the first appearance picks
// the group's position, so the newest project stays on top.
export function groupHistoryRows(rows) {
  const groups = new Map();
  for (const s of rows || []) {
    const key = s.project || 'other';
    let group = groups.get(key);
    if (!group) {
      group = { key, label: s.projectName || '其他', rows: [] };
      groups.set(key, group);
    }
    if (s.projectName) group.label = s.projectName;
    group.rows.push(s);
  }
  return [...groups.values()];
}

export function historyCountText({ shown = 0, total = 0, scanning = false, scanned = 0, scanTotal = 0, loading = false, end = '' } = {}) {
  if (loading && !shown) return '读取会话…';
  const head = `${end ? '有结束记录 · ' : ''}已显示 ${shown} 条（共 ${total} 条）`;
  return scanning ? `${head} · 扫描中 ${scanned}/${scanTotal}` : head;
}

// The server resolves Argo's manual override, native name and prompt fallback
// for every surface. Keep that same title in the history row too.
export function historyTitle(s) {
  return String(s?.title || s?.firstPrompt || '').trim() || '空会话';
}

// The row's second line is the Agent's first visible reply, as Orca's row
// preview does. Older records without one keep the previous useful fallback:
// the latest follow-up, else where the session ran.
export function historyPreview(s) {
  const reply = String(s?.firstReply || '').trim();
  if (reply) return `智能体：${reply}`;
  const recent = String(s?.recentPrompt || '').trim();
  const first = String(s?.firstPrompt || '').trim();
  if (recent && recent !== first) return `最近：${recent}`;
  return s?.cwd ? `目录：${shortCwd(s.cwd)}` : '';
}

export function historyRowMeta(s) {
  const cli = s?.profile || '';
  // Unknown exit codes are not exit 0. Other reasons reuse the shared labels.
  const ended = s?.ended ? (s.endReason === 'exit' && !Number.isInteger(s.exitCode)
    ? { short: '退出码未知', long: 'Agent 已退出，未记录退出码' }
    : endReason(s) || { short: '结束原因未知', long: '已记录结束时间，未记录结束原因' }) : null;
  return {
    cli,
    name: cli || engineLabel(s?.engine),
    messages: Number.isFinite(s?.messages) ? s.messages : 0,
    workspace: s?.wsName || '其他',
    ...(ended ? { ended } : {}),
  };
}

// Hosts the panel can read. The page's own host stays first even while it is
// offline (the panel then shows the read error); other hosts appear only when
// the directory says they are online.
export function historyHosts(directory, activeHost) {
  const list = Array.isArray(directory) ? directory : [];
  const label = (h) => h?.kind === 'remote' ? `远程 · ${h.name || h.id}` : (h?.name || h?.id || '');
  const own = list.find((h) => h?.id === activeHost);
  const out = [{ id: activeHost, label: own ? label(own) : activeHost }];
  const seen = new Set([activeHost]);
  for (const h of list) {
    if (!h?.id || seen.has(h.id) || h.state === 'offline') continue;
    seen.add(h.id);
    out.push({ id: h.id, label: label(h) });
  }
  return out;
}

// What the body shows when there are no rows. `q` is the text the user typed;
// body says whether the search was over transcripts, which changes the hint.
export function historyEmpty({ loading = false, error = '', q = '', body = false, hiddenEmpty = true, end = '' } = {}) {
  if (loading) return { kind: 'loading', title: '读取会话…', hint: '' };
  if (error) return { kind: 'error', title: '读取失败', hint: error };
  if (q) {
    const label = [...String(q)].slice(0, 60).join('') + (String(q).length > 60 ? '…' : '');
    return {
      kind: 'empty', title: `没有找到「${label}」`,
      hint: body ? '试试更短的关键词，或换回「标题与提示」搜索。' : '可以搜索标题、提示、工作目录或 Session ID，也可以搜对话正文。',
    };
  }
  if (end) return {
    kind: 'empty', title: end === 'exit' ? '没有正常退出（exit 0）的记录' : '没有符合条件的结束记录',
    hint: '仅显示有结束记录的会话。',
  };
  return {
    kind: 'empty', title: '还没有历史会话',
    hint: hiddenEmpty ? '在终端里运行 Agent 后，对话会出现在这里。空会话默认隐藏。' : '在终端里运行 Agent 后，对话会出现在这里。',
  };
}
