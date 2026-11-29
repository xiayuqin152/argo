// v1.25 upstream-error self-heal rules, pure (node-testable).
// The server stores rules in ~/.config/loom/config.json under "heal"; each
// rule's match is a regular expression over the Agent's error text and its
// command is an argument array (never a shell line).

// compile a rule's match; JS has no inline (?i), so accept the Go-style
// prefix users may copy from examples and use the i flag.
export function matchOf(rule) {
  let src = typeof rule?.match === 'string' ? rule.match.trim() : '';
  if (!src) return null;
  if (src.startsWith('(?i)')) src = src.slice(4);
  try { return new RegExp(src, 'i'); } catch { return null; }
}

// errorHead is the part of an error a rule is matched against (FT100-01):
// its first paragraph, without Request ID / Message ID lines and URLs. A
// relay named in a message id (msg_gateway_…) or a gateway address in
// boilerplate advice is not what went wrong.
export function errorHead(text) {
  const lines = String(text || '').split('\n').filter((l) => !/^\s*(?:request|message) id:/i.test(l));
  const head = lines.join('\n').trim().split(/\n\s*\n/)[0] || '';
  return head.replace(/https?:\/\/[^\s)]+/g, '').trim();
}

// Rules that match this error's head, in config order. Bad rules never throw.
export function matchingHealRules(text, rules) {
  const body = errorHead(typeof text === 'string' ? text : '');
  if (!body) return [];
  return (rules || []).filter((rule) => {
    const re = matchOf(rule);
    if (!re) return false;
    re.lastIndex = 0;
    return re.test(body);
  });
}

// cardRules is what the error card offers for text, from GET
// /api/heal/rules: each matching rule with whether its command exists here.
// A built-in example whose command this machine lacks is left out (its
// disabled button only misled, FT100-01); a rule the user saved stays,
// marked unavailable, since they asked for it.
export function cardRules(text, data) {
  const views = new Map((data?.views || []).map((v) => [v.id, v]));
  return matchingHealRules(text, data?.rules)
    .map((rule) => ({ rule, view: views.get(rule.id), available: views.get(rule.id)?.available ?? true }))
    .filter((c) => c.available || !data?.builtin);
}

// sameErrorAgents are the other Agents a heal command that just worked may
// have fixed too (FT163-01): stopped in error on this host, their error
// matched by the same rule, and failed before the command started (one that
// failed after it is a new error the command did not see).
export function sameErrorAgents(agents, self, rule, startedAt) {
  const ran = Date.parse(startedAt || '');
  if (!rule || !Number.isFinite(ran)) return [];
  return (agents || []).filter((a) => a && a.run !== self && a.state === 'error' && a.resumeText
    && Date.parse(a.errorAt || a.stateStartedAt || '') < ran && matchingHealRules(a.error || '', [rule]).length > 0);
}

// One argument per line in the editor, the first being the executable.
export function commandsToText(command) {
  return (Array.isArray(command) ? command : []).join('\n');
}
export function textToCommands(text) {
  return String(text || '').split('\n').map((s) => s.trim()).filter(Boolean);
}

// Validation shared with the editor; the server checks the same rules again.
export function ruleError(rule) {
  if (!rule || typeof rule !== 'object') return '规则格式不对';
  if (typeof rule.id !== 'string' || !/^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/.test(rule.id)) return '规则 id 不合法';
  if (typeof rule.match !== 'string' || !rule.match.trim()) return '请填写错误匹配表达式';
  if (rule.match.length > 500) return '匹配表达式太长';
  if (!matchOf(rule)) return '匹配表达式不是合法的正则';
  const command = Array.isArray(rule.command) ? rule.command : [];
  if (!command.length) return '请填写命令（第一行是可执行文件）';
  if (command.length > 32) return '参数太多（最多 32 个）';
  if (command.some((arg) => typeof arg !== 'string' || !arg || /[\x00\n\r]/.test(arg))) return '命令参数不能为空或含换行';
  if (rule.description !== undefined && typeof rule.description !== 'string') return '说明必须是文字';
  if (typeof rule.description === 'string' && rule.description.length > 200) return '说明太长';
  if (rule.timeoutSeconds !== undefined && rule.timeoutSeconds !== 0 && (rule.timeoutSeconds < 1 || rule.timeoutSeconds > 600)) return '超时要在 1~600 秒之间';
  return '';
}
