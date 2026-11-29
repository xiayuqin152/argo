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
  for (const src of ['"abc', '/* never closed', '`x', "'''open", '<!-- open', '<div attr="x']) {
    for (const lang of ['js', 'go', 'py', 'html', 'css']) {
      assert.equal(text(highlight(src, lang)), src, lang + ' ' + src);
    }
  }
});
