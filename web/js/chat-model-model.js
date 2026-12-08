// Session model choices use local static discovery and this CLI's model table,
// never other accounts' observed models. Native CLI/account validation still happens on the next call.
export const chatModelNameOK = (name) => typeof name === 'string' && !!name && name.length <= 200 && !name.startsWith('-') && !/[\s\p{Cc}*?\[\]]/u.test(name);

export const MODEL_SOURCE_LABELS = {
  observed: '当前',
  launch: '启动选择',
  tier: '档位',
  profile: '配置',
  settings: '设置',
  project_settings: '项目设置',
  codex_config: '配置',
  wrapper: '脚本',
  recent_local: '本地常用',
};

export function modelSourceLabel(source) {
  return MODEL_SOURCE_LABELS[source] || '';
}

export function chatModelOptions(tiers, agent) {
  return [...new Set((tiers || []).filter(t => t.profile === agent.profile && t.engine === agent.engine && t.available && !t.problem && chatModelNameOK(t.model)).map(t => t.model))];
}

export function mergeChatModelCandidates({ catalog = null, tiers = null, agent = null, allowCatalog = true } = {}) {
  const byId = new Map();
  const add = (id, sources = [], meta = null) => {
    if (!chatModelNameOK(id)) return;
    let cur = byId.get(id);
    if (!cur) {
      cur = { id, sources: [] };
      byId.set(id, cur);
    }
    for (const s of sources || []) {
      if (typeof s === 'string' && s && !cur.sources.includes(s)) cur.sources.push(s);
    }
    if (meta && typeof meta === 'object') {
      const label = typeof meta.label === 'string' ? meta.label.trim() : '';
      if (label && label !== id && !cur.label) cur.label = label;
      if (meta.rank !== undefined && cur.rank === undefined) cur.rank = meta.rank;
      if (meta.speed && !cur.speed) cur.speed = meta.speed;
      if (meta.quota && !cur.quota) cur.quota = meta.quota;
      if (meta.strengths && !cur.strengths) cur.strengths = meta.strengths;
      if (meta.suitable && !cur.suitable) cur.suitable = meta.suitable;
    }
  };
  if (allowCatalog && Array.isArray(catalog?.candidates)) {
    for (const c of catalog.candidates) {
      if (typeof c === 'string') add(c);
      else if (c && typeof c === 'object') add(c.id, c.sources, c);
    }
  }
  if (allowCatalog && agent) {
    for (const id of chatModelOptions(tiers, agent)) add(id, ['tier']);
  }
  return [...byId.values()];
}

export function chatModelBlock(chat, card) {
  const engine = chat?.identity?.engine
    || chat?.unboundWritable?.engine
    || chat?.p?.agent?.engine
    || chat?.p?.info?.unmanaged?.engine
    || card?.engine
    || '';
  if (!engine) return '当前会话没有受支持的 Agent 绑定，请在终端中使用 CLI 自己的模型选择';
  if (!['claude', 'codex'].includes(engine)) return '这个 CLI 尚无保留会话的模型切换能力，请在终端中选择';
  if (chat?.uploading || [...(chat?.sending || [])].some(it => chat.canRetry?.(it)) || (chat?.pending || []).some(it => !it.status && !it.failed)) {
    return '附件或消息正在投递，请等投递结束后再切换模型';
  }
  return '';
}
