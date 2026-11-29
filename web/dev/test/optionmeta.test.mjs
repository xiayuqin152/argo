import test from 'node:test';
import assert from 'node:assert/strict';
import { optionIsMetaFor, optionMetaOnKey } from '../../js/optionmeta.js';

const key = (code, type = 'keydown', k = 'Alt') => ({ type, key: k, code });

test('TM-09: only 「两侧」 starts a terminal with xterm macOptionIsMeta', () => {
  assert.equal(optionIsMetaFor('off'), false);
  assert.equal(optionIsMetaFor('left'), false, 'left waits for the Option keydown');
  assert.equal(optionIsMetaFor('both'), true);
  assert.equal(optionIsMetaFor(undefined), false);
});

test('TM-09: 「左 Option」 follows the Option key that was pressed', () => {
  assert.equal(optionMetaOnKey('left', key('AltLeft')), true, 'left Option: Meta (⌥B sends ESC b)');
  assert.equal(optionMetaOnKey('left', key('AltRight')), false, 'right Option: special characters (™)');
  assert.equal(optionMetaOnKey('left', key('KeyB', 'keydown', '∫')), null, 'the modified key itself changes nothing');
  assert.equal(optionMetaOnKey('left', key('AltLeft', 'keyup')), null, 'keyup changes nothing');
  assert.equal(optionMetaOnKey('off', key('AltLeft')), null, 'off: never touched');
  assert.equal(optionMetaOnKey('both', key('AltRight')), null, 'both: xterm option stays on');
  assert.equal(optionMetaOnKey('left', null), null);
});
