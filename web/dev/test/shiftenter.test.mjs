// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { agentNewline, agentCtrlEnter, isShiftEnter, isCtrlEnter, ESC_CR, CTRL_ENTER } from '../../js/shiftenter.js';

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

test('agentCtrlEnter returns CSI-u Ctrl+Enter for Claude and Codex and null for plain shells', () => {
  assert.equal(agentCtrlEnter({ engine: 'claude', profile: 'Claude Code' }, null), CTRL_ENTER);
  assert.equal(agentCtrlEnter({ engine: 'codex', profile: 'Codex' }, null), CTRL_ENTER);
  assert.equal(agentCtrlEnter(null, { engine: 'claude', name: 'Claude Code' }), CTRL_ENTER);
  assert.equal(agentCtrlEnter(null, { engine: 'codex' }), CTRL_ENTER);
  assert.equal(agentCtrlEnter({ engine: 'other', profile: 'OpenCode' }, null), null);
  assert.equal(agentCtrlEnter(null, null), null);
});

test('isCtrlEnter matches only bare Ctrl+Enter outside IME composition', () => {
  const k = (over = {}) => ({ type: 'keydown', key: 'Enter', ctrlKey: true, shiftKey: false, altKey: false, metaKey: false, isComposing: false, keyCode: 13, ...over });
  assert.equal(isCtrlEnter(k()), true);
  assert.equal(isCtrlEnter(k({ type: 'keypress' })), true);
  assert.equal(isCtrlEnter(k({ ctrlKey: false })), false);
  assert.equal(isCtrlEnter(k({ shiftKey: true })), false);
  assert.equal(isCtrlEnter(k({ altKey: true })), false);
  assert.equal(isCtrlEnter(k({ metaKey: true })), false);
  assert.equal(isCtrlEnter(k({ isComposing: true })), false);
  assert.equal(isCtrlEnter(k({ keyCode: 229 })), false);
  assert.equal(isCtrlEnter(k({ key: 'a' })), false);
  assert.equal(isCtrlEnter(null), false);
});
