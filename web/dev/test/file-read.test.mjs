// Bounded range reads for data previews and code peeks (FT3-04, FT31-02).
import test from 'node:test';
import assert from 'node:assert/strict';
import { rangeText, lines } from '../../js/file-read.js';

const enc = (s) => new TextEncoder().encode(s);

test('a head keeps whole lines; a cut inside a multi-byte character stays in the dropped line', () => {
  const full = enc('一\r\n二\n三三');
  const head = full.slice(0, full.length - 2); // ends inside 三
  const cut = rangeText(head, 0, full.length);
  assert.equal(cut.text, '一\r\n二\n三', 'the range boundary adds no replacement character');
  assert.deepEqual(lines(cut), ['一', '二']);
  assert.deepEqual(lines(rangeText(full, 0, full.length)), ['一', '二', '三三'], 'the whole file keeps its last line');
  assert.deepEqual(lines(rangeText(enc('a\nb\n'), 0, 4)), ['a', 'b'], 'a final line break adds no empty line');
  assert.deepEqual(lines(rangeText(enc('unfinished'), 0, 11)), [], 'record readers still drop an unfinished only line');
});

test('a cut head omits only the incomplete UTF-8 character', () => {
  const full = enc('前缀�界'), boundary = enc('前缀�').length;
  assert.equal(rangeText(full.slice(0, boundary), 0, full.length).text, '前缀�', 'a complete replacement character is file content');
  assert.equal(rangeText(full.slice(0, boundary + 2), 0, full.length).text, '前缀�', 'the partial final character is omitted');
});

test('a tail drops the line it starts inside', () => {
  const full = enc('第一行\n第二行\n第三行\n');
  const tail = full.slice(4); // inside 第一行
  assert.deepEqual(lines(rangeText(tail, 4, full.length)), ['第二行', '第三行']);
});

test('a NUL byte marks a binary file', () => {
  const r = rangeText(new Uint8Array([0x50, 0x4b, 0, 3]), 0, 4);
  assert.equal(r.binary, true);
  assert.equal(r.text, '');
});
