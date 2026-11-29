// What an Agent carries, as the session view shows it (FT68-02, FT77-01):
// the Argo tools and permission source of its launch, and the rule files it
// read. Pure text rules; agent-kit.js renders them. Data: GET
// /api/agents/{run}?kit=1 → kit {tools, permission, error, rules}.

import { whenText } from './time-text.js';
import { levelOf } from './autonomy.js';

export const TOOL_LABELS = { argo_browser: '浏览器', argo_phone: '手机', argo_ui: '界面' };
// The settings category of each tool switch.
// Settings categories (IA-03): phone tools live in 浏览器与手机.
export const TOOL_SETTINGS = { argo_browser: 'browser', argo_phone: 'browser', argo_ui: 'agent' };

// toolState → {label, text, extra, note, off, settingOn}. An off tool whose
// switch is on now (t.settingOn) only reaches newly started Agents.
export function toolState(t) {
  const label = TOOL_LABELS[t.name] || t.name;
  switch (t.state) {
    case 'connected': return { label, text: '已连上', extra: '', note: '', off: false };
    case 'registered': return { label, text: '未连上', extra: '', note: '启动时注册了，但它的工具服务还没有连上：CLI 还在启动，或工具进程没有起来', off: false };
  }
  const on = !!t.settingOn;
  return on
    ? { label, text: '未注册', extra: '（设置已开启，新启动的 Agent 才有）', note: '这个 Agent 是开关打开之前启动的', off: true, settingOn: true }
    : { label, text: '未注册', extra: '（设置里关闭）', note: '启动时设置里的开关是关的', off: true, settingOn: false };
}

// permissionText → {text, title}.
export function permissionText(p) {
  if (!p) return null;
  switch (p.source) {
    case 'argo': return { text: 'Argo 默认（完全自主）', title: 'Argo 按默认以「完全自主」启动：不弹权限确认' };
    case 'profile_full': return { text: 'profile 自带（完全自主）', title: `启动配置自带的权限参数：${p.args || ''}` };
    case 'picked': {
      // FT8-03: a lower level picked in the ＋ menu for this launch.
      const l = levelOf(p.level);
      return { text: `启动时选的（${l.label}）`, title: `启动时在 ＋ 菜单里选的权限档：${l.hint}` };
    }
    case 'profile_low': {
      const args = p.args || '';
      const short = args.startsWith('--permission-mode ') ? args.slice('--permission-mode '.length) : args;
      return { text: `profile 自带（${short}）`, title: `启动配置自带的权限参数：${args}；Argo 保留它，不改成「完全自主」，所以会按它弹权限确认` };
    }
  }
  return { text: p.source, title: '' };
}

const RULE_KINDS = { User: '用户', Project: '项目', Local: '本地', AutoMem: '记忆', Managed: '组织' };
export const ruleKind = (k) => RULE_KINDS[k] || k || '规则';

export function sizeText(n) {
  if (!n) return '';
  if (n < 1024) return `${n} B`;
  return `${(n / 1024).toFixed(n < 10240 ? 1 : 0)} KB`;
}

// readText is whenText; Go's zero time (never read) is ''.
export function readText(at, now = new Date()) {
  return Date.parse(at) > 0 ? whenText(at, now) : '';
}

// ruleLine is one rule file row's meta text: 类型 · 大小 · 读入于 hh:mm.
export function ruleLine(r, now) {
  const read = readText(r.read, now);
  return [ruleKind(r.kind), sizeText(r.bytes), read ? `读入于 ${read}` : ''].filter(Boolean).join(' · ');
}

// ruleMark → the stale/missing mark of a row, or null.
export function ruleMark(r) {
  if (r.missing) return { text: '磁盘上已删除', title: '这个文件读入后被删除了；Agent 仍按读入时的内容工作' };
  if (r.changed) return { text: '磁盘上已更新，Agent 用的是旧版', title: '文件在 Agent 读入之后改过；Agent 不会自动重读' };
  return null;
}

// inWorkspace: the path is under one of the workspace roots, where the editor
// can open it (BG140-01). Others — the user CLAUDE.md, memory indexes, the
// Codex home, CLAUDE.md files above the project — get the read-only preview.
export function inWorkspace(roots, path) {
  return (roots || []).some((r) => r.path && (path === r.path || path.startsWith(r.path.endsWith('/') ? r.path : r.path + '/')));
}

// rereadMessage is what 「让它重读」 queues for the Agent.
export const rereadMessage = (path) => `${path} 已更新，请重新读取并按新内容继续`;

// FT77-03: the first message of a Codex started with 「附上 CLAUDE.md」 in a
// project whose rules are only in CLAUDE.md files (Codex reads AGENTS.md).
export const CODEX_RULES_NOTE = '这个仓库的规则只写在 CLAUDE.md，Codex 不会读';
export const codexRulesPrompt = (files) => `这个仓库的规则写在 ${files.join('、')}（CLAUDE.md，Codex 不会自动读）。先读这些文件，在这个会话里照着做。`;
