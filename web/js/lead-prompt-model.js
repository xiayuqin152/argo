// 主 Agent 提示词 text rules (FT77-02). Data: GET /api/agents/lead-prompt →
// {source: builtin|custom|off, path, text, raw, chars, revision}; a Leader's
// kit.lead → {source, chars} (what that launch carried).

// leadStatus is the settings line for the current prompt.
export function leadStatus(p) {
  switch (p?.source) {
    case 'builtin': return `内置 · ${p.chars} 字`;
    case 'custom': return `已用 lead.md 替换 · ${p.chars} 字`;
    case 'off': return '已关闭（lead.md 为空）';
  }
  return '';
}

// kitLeadText is the 会话信息 line of a Leader: the prompt it started with.
export function kitLeadText(lead) {
  switch (lead?.source) {
    case 'builtin': return `带了 Argo 主 Agent 提示词（内置，${lead.chars} 字）`;
    case 'custom': return `带了 Argo 主 Agent 提示词（自定义，${lead.chars} 字）`;
    case 'off': return '没带 Argo 主 Agent 提示词（lead.md 为空，已关闭）';
  }
  return '';
}
