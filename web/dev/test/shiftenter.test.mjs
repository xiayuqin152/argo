// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { agentNewline, isShiftEnter, ESC_CR } from '../../js/shiftenter.js';

test('Agent panes get the CLI newline for Shift+Enter, shells keep CR (TM-02)', () => {
  assert.equal(ESC_CR, '\x1b\r');
  assert.equal(agentNewline({ engine: 'claude', profile: 'Claude Code' }, null), ESC_CR);
  assert.equal(agentNewline({ engine: 'codex', profile: 'Codex' }, null), ESC_CR);
  assert.equal(agentNewline(null, { engine: 'claude', name: 'Claude Code' }), ESC_CR);
  assert.equal(agentNewline(null, { engine: 'codex' }), ESC_CR);
  assert.equal(agentNewline({ engine: 'other', profile: 'Gemini CLI' }, null), ESC_CR);
  assert.equal(agentNewline({ engine: 'other', profile: 'gemini' }, null), ESC_CR);
  assert.equal(agentNewline(null, { engine: 'other', name: 'Gemini CLI' }), ESC_CR);
  // no evidence for these: unchanged
  assert.equal(agentNewline({ engine: 'other', profile: 'OpenCode' }, null), null);
  assert.equal(agentNewline(null, { engine: 'other', name: 'Aider' }), null);
  assert.equal(agentNewline(null, null), null);
  assert.equal(agentNewline(undefined, {}), null);
});

test('only a bare Shift+Enter is taken, IME events never', () => {
  const k = (o) => ({ type: 'keydown', key: 'Enter', keyCode: 13, shiftKey: true, altKey: false, ctrlKey: false, metaKey: false, isComposing: false, ...o });
  assert.equal(isShiftEnter(k()), true);
  assert.equal(isShiftEnter(k({ type: 'keypress' })), true);
  assert.equal(isShiftEnter(k({ shiftKey: false })), false);
  assert.equal(isShiftEnter(k({ altKey: true })), false);
  assert.equal(isShiftEnter(k({ ctrlKey: true })), false);
  assert.equal(isShiftEnter(k({ metaKey: true })), false);
  assert.equal(isShiftEnter(k({ isComposing: true })), false);
  assert.equal(isShiftEnter(k({ keyCode: 229 })), false);
  assert.equal(isShiftEnter(k({ key: 'a' })), false);
  assert.equal(isShiftEnter(null), false);
});
