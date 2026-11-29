// node --test web/dev/test/ — file-preview Markdown rules: relative links,
// images, frontmatter and heading anchors. Transcript mode must stay safe.
import test from 'node:test';
import assert from 'node:assert/strict';
import { parseMarkdown, parseInline, extractFrontmatter, frontmatterRows, headingSlug } from '../../js/markdown-model.js';

test('transcripts keep the safe subset: no images, no relative links', () => {
  const blocks = parseMarkdown('![图](img/a.png) 和 [文档](docs/b.md) 与 [网页](https://example.com/x)\n');
  const inline = blocks[0].inline;
  assert.equal(inline.some((n) => n.type === 'image'), false);
  assert.equal(inline.some((n) => n.type === 'link' && n.relative), false);
  assert.equal(inline.filter((n) => n.type === 'link').length, 1);
  assert.equal(inline.find((n) => n.type === 'link').href, 'https://example.com/x');
  assert.equal(parseInline('[bad](javascript:alert(1))')[0].type, 'text');
});

test('file previews resolve relative links and images; unsafe destinations stay text', () => {
  const [para] = parseMarkdown('![图](img/a.png) [文档](docs/b.md) [锚](#安装) [坏](javascript:alert(1))', { images: true, relativeLinks: true });
  const image = para.inline.find((n) => n.type === 'image');
  assert.deepEqual({ alt: image.alt, src: image.src }, { alt: '图', src: 'img/a.png' });
  const links = para.inline.filter((n) => n.type === 'link');
  assert.deepEqual(links.map((l) => [l.href, l.relative]), [['docs/b.md', true], ['#安装', true]]);
  assert.equal(para.inline.some((n) => n.type === 'link' && /javascript:/.test(n.href)), false);
  assert.ok(para.inline.some((n) => n.type === 'text' && n.text.includes('坏')));
});

test('an image is never also parsed as a link', () => {
  const [para] = parseMarkdown('![a](x.png)', { images: true, relativeLinks: true });
  assert.equal(para.inline.filter((n) => n.type === 'link').length, 0);
  assert.equal(para.inline.filter((n) => n.type === 'image').length, 1);
});

test('frontmatter is split from the body; TOML fences work too', () => {
  const yaml = '---\ntitle: 文档\ntags:\n  - a\n  - b\n---\n# 标题\n正文\n';
  const fm = extractFrontmatter(yaml);
  assert.equal(fm.body, '# 标题\n正文\n');
  assert.deepEqual(frontmatterRows(fm.data), [{ key: 'title', value: '文档' }, { key: 'tags', value: 'a、b' }]);
  const toml = extractFrontmatter('+++\ntitle = "x"\n+++\nbody');
  assert.equal(toml.body, 'body');
  assert.equal(extractFrontmatter('# no frontmatter').data, null);
  // A horizontal rule at the top is not frontmatter.
  assert.equal(extractFrontmatter('---\n\n# h\n').data, null);
});

test('heading slugs keep Unicode letters and are unique per render', () => {
  assert.equal(headingSlug('Workspace And Runtime'), 'workspace-and-runtime');
  assert.equal(headingSlug('AGENTS.md - WorkspaceKit Guide'), 'agentsmd-workspacekit-guide');
  assert.equal(headingSlug('安装与使用'), '安装与使用');
  assert.equal(headingSlug('`code` **bold**'), 'code-bold');
});
