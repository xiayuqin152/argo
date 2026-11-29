// 主 Agent 提示词 text rules (FT77-02).
import test from 'node:test';
import assert from 'node:assert/strict';
import { leadStatus, kitLeadText } from '../../js/lead-prompt-model.js';

test('settings status and the Leader session line, for each source', () => {
  assert.deepEqual(['builtin', 'custom', 'off'].map((source) => leadStatus({ source, chars: 5545 })),
    ['内置 · 5545 字', '已用 lead.md 替换 · 5545 字', '已关闭（lead.md 为空）']);
  assert.deepEqual(['builtin', 'custom', 'off'].map((source) => kitLeadText({ source, chars: 12 })),
    ['带了 Argo 主 Agent 提示词（内置，12 字）', '带了 Argo 主 Agent 提示词（自定义，12 字）', '没带 Argo 主 Agent 提示词（lead.md 为空，已关闭）']);
  assert.equal(kitLeadText(undefined), '');
});
