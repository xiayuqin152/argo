import test from 'node:test';
import assert from 'node:assert/strict';
import { EditorState } from '../../vendor/code-editor/dist/editor.mjs';
import {
  applySourceChanges, sourceFormat, sourceBody, positionAt, offsetAt, sourceLanguage, indentation, identifierAt,
} from '../../js/code-source-model.js';

function edited(original, changes) {
  const state = EditorState.create({ doc: sourceBody(original) });
  const tr = state.update({ changes });
  const result = applySourceChanges(original, tr.changes, sourceFormat(original));
  assert.equal(EditorState.create({ doc: sourceBody(result) }).doc.toString(), tr.newDoc.toString());
  return result;
}
test('a source edit keeps the BOM and untouched newline bytes, even in a mixed file', () => {
  const file = '\uFEFFa\r\nb\nc\rd\r\ne';
  assert.equal(edited(file, [{ from: 0, insert: '首行\n' }, { from: 4, to: 5, insert: '中文' }, { from: 8, to: 9 }]),
    '\uFEFF首行\r\na\r\nb\n中文\rd\r\n');
  assert.equal(edited(file, { from: 1, to: 2 }), '\uFEFFab\nc\rd\r\ne');
  assert.equal(edited('a\rb', { from: 0, to: 3, insert: 'x\ny' }), 'x\ry');
  assert.equal(edited('\uFEFF', { from: 0, insert: 'α' }), '\uFEFFα');
});

test('all source ranges of a mixed CRLF document round-trip through CodeMirror', () => {
  const text = '\uFEFFa\r\n\r\nbcd\ne\rf\r\n';
  const doc = EditorState.create({ doc: sourceBody(text) }).doc;
  for (let start = 0; start <= doc.length; start++) {
    for (let end = start; end <= doc.length; end++) {
      edited(text, { from: start, to: end, insert: '一\n二' });
    }
  }
});

test('UTF-16 locations agree with the navigation API and clamp to the loaded text', () => {
  const doc = EditorState.create({ doc: '🎏 prefix\r\n  $变量中_1()' }).doc;
  for (let at = 0; at <= doc.length; at++) {
    const { line, column } = positionAt(doc, at);
    assert.equal(offsetAt(doc, line, column), at);
  }
  assert.equal(identifierAt(doc, offsetAt(doc, 2, 4)), '$变量中_1');
  assert.equal(identifierAt(doc, offsetAt(doc, 1, 3)), '');
  assert.equal(offsetAt(doc, -1, -2), 0);
  assert.equal(offsetAt(doc, 8, 100), doc.length);
  assert.equal(offsetAt(doc, 1, 100), 9);
});

test('file names select a language and existing indentation wins', () => {
  for (const [name, language] of Object.entries({
    'src/view.TSX': 'TSX', 'a.h': 'C', 'App.swift': 'Swift', 'lib.rs': 'Rust',
    'config/.bashrc': 'Shell', Dockerfile: 'Dockerfile', 'unused/one.zzz': '纯文本',
  })) assert.equal(sourceLanguage(name), language);
  assert.equal(indentation('def f():\n  pass', 'Python'), '  ');
  assert.equal(indentation('fn main() {}', 'Rust'), '    ');
  assert.equal(indentation('func main() {}', 'Go'), '\t');
});
