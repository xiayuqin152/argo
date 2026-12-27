// Settings › 数据与隐私 (FT14-02): what the page says about each item of
// GET /api/storage and about what leaves this machine. Pure: no DOM, no
// fetch. The server owns paths, sizes and retention numbers (from each
// module's own constants); this file only words them.
import { EVENTS } from './notifyout-model.js';
import { sizeText } from './checkpoints-model.js';

// Display order and grouping; an id the server adds later goes to the end of
// the last group under its own id, never dropped.
export const GROUPS = [
  { title: '你产生的内容', ids: ['uploads', 'downloads', 'notes', 'checkpoints', 'sessions', 'tasks', 'ledger', 'worktrees'] },
  { title: '缓存与日志', ids: ['usage', 'layouts', 'logs', 'diag', 'purge'] },
  { title: '程序与设置', ids: ['programs', 'backups', 'editor', 'editorData', 'legacyBrowser', 'other', 'otherData'] },
];

const ITEMS = {
  uploads: ['上传的文件', '拖到终端或粘贴的截图和文件'],
  downloads: ['Agent 浏览器下载', 'Agent 在浏览器里下载的文件'],
  notes: ['审阅笔记', '审阅里写的评论和回复；在审阅里逐条删除'],
  checkpoints: ['检查点记录', '检查点的清单和备注；快照本身在各仓库的 refs/argo/checkpoints/ 下，在「检查点」里统计和清理'],
  sessions: ['Agent 运行记录', '每个 Agent 的启动参数、状态和排队消息'],
  tasks: ['后台任务记录', '每次后台任务的执行元数据、事件流与报告（可用 argo task du 查看明细）'],
  ledger: ['需求记录', 'Leader Agent 记下的需求条目'],
  worktrees: ['任务工作树', '这是你的代码，不在这里统计；在「工作树管理」里查看和删除'],
  usage: ['用量缓存', '从 Claude/Codex 原生 transcript 汇总的 Token 用量'],
  layouts: ['各台 Mac 的布局快照', '每台 Mac 同步的工作区标签与分屏（不含内容），用于「沿用另一台 Mac 的布局」；删除工作区时一并删除'],
  logs: ['日志', 'Argo、ptyd 等的运行日志'],
  diag: ['性能诊断报告', '「发送性能诊断」保存的报告'],
  purge: ['内部数据清理记录', '内部域名数据清理每次的结果'],
  programs: ['Argo 程序', '已安装的 Argo 版本'],
  backups: ['状态滚动备份', '配置与用户状态的自动滚动快照（用于异常恢复与版本回退）'],
  editor: ['旧版编辑器', '旧版 Argo 下载的编辑器程序'],
  editorData: ['旧版编辑器扩展与用户数据', '扩展、编辑器设置和窗口状态'],
  legacyBrowser: ['旧版浏览器数据', '旧版本在这台远程上运行 Chromium 时留下的程序和配置（含 Cookie）；当前版本不再读写，可手动删除'],
  other: ['设置与其他状态', '工作区、布局、常用命令、通知目标等设置'],
  otherData: ['其他程序数据', ''],
};

const PER = { workspace: '每个工作区', repo: '每个仓库', log: '每个日志', reason: '每类触发原因' };

// keepText words a retention rule ({days, newest, limit, maxBytes, files, per}).
export function keepText(id, keep = {}) {
  const per = PER[keep.per] || '';
  if (id === 'programs' && keep.newest) return '升级时只保留当前和上一个版本（还在运行的版本也保留）';
  if (id === 'checkpoints') return keep.newest ? `手动、自动检查点各保留最近 ${keep.newest} 个` : '按检查点设置保留';
  if (keep.files && keep.maxBytes) return `${per}最多 ${keep.files} 个文件 × ${sizeText(keep.maxBytes)}，写满后轮换`;
  const bits = [];
  if (keep.days) bits.push(`${keep.days} 天后自动删除`);
  if (keep.newest) bits.push(`${per}只保留最近 ${keep.newest} 个`);
  if (keep.limit) bits.push(`${per}最多 ${keep.limit} 条，满了不再写入`);
  if (keep.maxBytes) bits.push(`${per}总共最多 ${sizeText(keep.maxBytes)}`);
  return bits.length ? bits.join('；') : '一直保留，直到你删除';
}

// rows groups the summary's items for display. An empty legacy item (a host
// that never ran the old browser) is left out.
export function rows(view) {
  const byId = new Map((view?.items || []).map((it) => [it.id, it]));
  const placed = new Set();
  const out = GROUPS.map((g) => ({ title: g.title, items: [] }));
  const push = (gi, it) => {
    placed.add(it.id);
    if (it.id === 'legacyBrowser' && !it.files) return;
    const [label, what] = ITEMS[it.id] || [it.id, ''];
    out[gi].items.push({
      // logs is the *.log files directly in the state root, not the root itself
      id: it.id, label, what, path: it.id === 'logs' && it.path ? it.path + '/*.log*' : it.path || '',
      also: (it.also || []).map((p) => p + '（旧版本的位置）'),
      size: it.unmeasured ? '' : sizeText(it.bytes),
      files: it.unmeasured ? '' : `${it.files} 个文件`,
      keep: it.unmeasured ? '' : keepText(it.id, it.keep),
      clean: it.clean || '', error: it.error || '',
    });
  };
  GROUPS.forEach((g, gi) => { for (const id of g.ids) if (byId.has(id)) push(gi, byId.get(id)); });
  for (const it of view?.items || []) if (!placed.has(it.id)) push(out.length - 1, it);
  return out.filter((g) => g.items.length);
}

// cleanedText is the toast after an expiry sweep.
export function cleanedText(before, after, keep = {}) {
  const freed = Math.max(0, (before?.bytes || 0) - (after?.bytes || 0));
  const files = Math.max(0, (before?.files || 0) - (after?.files || 0));
  if (!files) return keep.days ? `没有超过 ${keep.days} 天的文件` : '没有可清理的文件';
  return `已清理 ${files} 个文件，释放 ${sizeText(freed)}`;
}

const EVENT_TEXT = Object.fromEntries(EVENTS);

// Only the host of a webhook is shown: bot and webhook URLs carry
// their token in the path.
export function urlHost(url) {
  try { return new URL(url).host; } catch { return ''; }
}

// outbound lists what leaves this machine: each notification target, the
// daily digest, and the two features not live yet. targets is
// GET /api/notify/targets; digest is the Promise.allSettled result of
// GET /api/digest/settings, so a failed read is listed, not dropped (BG260-01).
export function outbound(targets, digest) {
  const list = targets?.targets || [];
  const names = new Map(list.map((t) => [t.id, t.name || t.id]));
  const out = list.map((t) => ({
    id: 'target:' + t.id,
    label: `${t.name || t.id}（${t.kind === 'lark' ? '飞书机器人' : '通用 Webhook'}${urlHost(t.url) ? ' · ' + urlHost(t.url) : ''}）`,
    state: t.enabled ? '已开启' : '已关闭',
    detail: [
      (t.events || []).map((e) => EVENT_TEXT[e] || e).join('、') || '不发送任何事件',
      t.includeBody ? '标题（工作区名、Agent 名和状态）、链接，并附带摘要（问题、错误或结果，最多 300 字）' : '只发标题（工作区名、Agent 名和状态）和链接',
      t.onlyWhenAway ? '仅在你离开时' : '',
    ].filter(Boolean).join('；'),
  }));
  if (!list.length) out.push({ id: 'targets', label: '通知外发', state: '未配置', detail: '没有配置任何飞书机器人或 Webhook' });
  if (digest.status === 'rejected') {
    out.push({ id: 'digest', label: '每日回顾', state: '未能读取', detail: '读取每日回顾设置失败：' + (digest.reason?.message || digest.reason) });
  } else {
    const d = digest.value;
    const to = (d.targets || []).map((id) => names.get(id) || id);
    out.push({
      id: 'digest', label: '每日回顾',
      state: d.enabled && to.length ? '已开启' : '未开启',
      detail: d.enabled && to.length
        ? `每天 ${d.time || '19:00'} 把当天的完整回顾（按工作区列出每个 Agent 的标题、CLI、状态、用时、改动文件和提交数、对外操作次数（不含命令原文），以及用量和明天待办）发到 ${to.join('、')}${d.onlyWhenContent !== false ? '；没有内容时不发' : ''}`
        : '不会发送',
    });
  }
  out.push({ id: 'preview', label: '发送前预览内容', state: '未启用', detail: '上线后可在通知目标里预览每类事件实际发出的内容' });
  out.push({ id: 'chatBot', label: '飞书私聊机器人', state: '未启用', detail: '上线后会在这里列出它发给你的内容' });
  return out;
}
