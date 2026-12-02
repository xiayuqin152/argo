// node --test web/dev/test/ — syntax highlighting for fenced code. The
// concatenation invariant matters most: the preview must never lose or
// duplicate a character while colouring tokens.
import test from 'node:test';
import assert from 'node:assert/strict';
import { highlight } from '../../js/highlight-model.js';

const text = (tokens) => tokens.map((t) => t.t).join('');

const samples = {
  js: '// note\nconst x = "a\\"b";\nfunction f(n) { return n + 0x1f; }\n`tpl ${x}`\n',
  ts: 'export interface A { b?: string }\nconst v: number = 1;\n',
  json: '{"a": [1, 2.5, true, null], "b": "x\\ny"}\n',
  go: 'package demo\n\nfunc main() { s := `raw`; // c\n\tfmt.Println("hi", 42)\n}\n',
  py: '# c\ndef f(x):\n    s = """doc\n    string"""\n    return f"v={x}"\n',
  sh: '#!/bin/sh\n# c\nexport A="x y"\nif [ -f "$A" ]; then echo ok; fi\n',
  html: '<!doctype html>\n<!-- c -->\n<div class="a" data-x=\'y\'>文本 <b>hi</b></div>\n',
  css: '/* c */\n:root { --x: #fff; }\n.a:hover { color: rgb(1, 2, 3); width: 10px; }\n',
  md: '# not highlighted\n',
};

test('token text always reconstructs the source exactly', () => {
  for (const [lang, src] of Object.entries(samples)) {
    assert.equal(text(highlight(src, lang)), src, lang);
  }
  assert.equal(text(highlight('', 'js')), '');
  assert.deepEqual(highlight('x', 'unknown-language'), [{ t: 'x', c: '' }]);
});

test('comments, strings, numbers and keywords get their classes', () => {
  const js = highlight(samples.js, 'javascript');
  assert.ok(js.some((t) => t.c === 'com' && t.t === '// note'));
  assert.ok(js.some((t) => t.c === 'str' && t.t.includes('a\\"b')));
  assert.ok(js.some((t) => t.c === 'kw' && t.t === 'const'));
  assert.ok(js.some((t) => t.c === 'num' && t.t === '0x1f'));
  const go = highlight(samples.go, 'go');
  assert.ok(go.some((t) => t.c === 'kw' && t.t === 'func'));
  assert.ok(go.some((t) => t.c === 'str' && t.t === '`raw`'));
  const py = highlight(samples.py, 'python');
  assert.ok(py.some((t) => t.c === 'com' && t.t === '# c'));
  assert.ok(py.some((t) => t.c === 'str' && t.t.startsWith('"""doc')));
  const sh = highlight(samples.sh, 'bash');
  assert.ok(sh.some((t) => t.c === 'com' && t.t === '# c'));
  const json = highlight(samples.json, 'json');
  assert.ok(json.some((t) => t.c === 'kw' && t.t === 'true'));
});

test('HTML tags and attributes are separate tokens; text stays plain', () => {
  const html = highlight(samples.html, 'html');
  assert.ok(html.some((t) => t.c === 'com' && t.t === '<!-- c -->'));
  assert.ok(html.some((t) => t.c === 'tag' && t.t === '<div'));
  assert.ok(html.some((t) => t.c === 'attr' && t.t === 'class'));
  assert.ok(html.some((t) => t.c === 'str' && t.t === '"a"'));
  assert.ok(html.some((t) => t.t.includes('文本')));
});

test('CSS properties, at-rules and hex colours are coloured', () => {
  const css = highlight(samples.css, 'css');
  assert.ok(css.some((t) => t.c === 'attr' && t.t === 'color'));
  assert.ok(css.some((t) => t.c === 'kw' && t.t === ':root') === false);
  assert.ok(css.some((t) => t.c === 'num' && t.t === '#fff'));
  assert.ok(css.some((t) => t.c === 'num' && t.t === '10px'));
});

test('an unterminated string or comment still round-trips and does not hang', () => {
  for (const src of ['"abc', '"abc\\', '/* never closed', '`x', "'''open", '<!-- open', '<div attr="x']) {
    for (const lang of ['js', 'go', 'py', 'html', 'css']) {
      assert.equal(text(highlight(src, lang)), src, lang + ' ' + src);
    }
  }
});

test('plain runs are coalesced with no adjacent plain tokens across all sample languages', () => {
  for (const [lang, src] of Object.entries(samples)) {
    const tokens = highlight(src, lang);
    for (let i = 1; i < tokens.length; i++) {
      assert.ok(!(tokens[i - 1].c === '' && tokens[i].c === ''), `${lang}: adjacent plain tokens at ${i - 1}..${i}`);
    }
  }
});

test('Unicode whitespace before # starts comments in Python and Shell while mid-word # stays plain', () => {
  for (const lang of ['py', 'sh']) {
    for (const sp of ['　', ' ']) {
      const src = `x${sp}# note\nfoo#bar\n`;
      const tokens = highlight(src, lang);
      assert.equal(text(tokens), src, lang);
      assert.ok(tokens.some((t) => t.c === 'com' && t.t === '# note'), `${lang} U+${sp.charCodeAt(0).toString(16)}`);
      assert.ok(!tokens.some((t) => t.c === 'com' && t.t.includes('#bar')), `${lang} mid-word #`);
    }
  }
});

test('CSS pseudo-elements and negative lengths stay plain while properties and custom properties become attr', () => {
  const src = '.a::before { color: red; --x: -10px; }';
  const css = highlight(src, 'css');
  assert.equal(text(css), src);
  assert.ok(css.some((t) => t.c === 'attr' && t.t === 'color'));
  assert.ok(css.some((t) => t.c === 'attr' && t.t === '--x'));
  assert.ok(!css.some((t) => t.c === 'attr' && t.t === 'a'));
  assert.ok(!css.some((t) => t.c === 'attr' && t.t === 'before'));
  assert.ok(!css.some((t) => t.c === 'num' && t.t.includes('10px')));
  assert.ok(css.some((t) => t.c === '' && t.t.includes('::before')));
  assert.ok(css.some((t) => t.c === '' && t.t.includes('-10px')));
});
