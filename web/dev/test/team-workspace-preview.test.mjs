import test, { after } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdtemp, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

const out = await mkdtemp(join(tmpdir(), 'argo-team-preview-'));
after(() => rm(out, { recursive: true, force: true }));

for (const name of ['preview.html', 'preview-running.html']) test(`${name}: inline, scriptless production preview is readable in an empty sandbox`, async () => {
  const target = join(out, name);
  const started = performance.now();
  try {
    execFileSync(process.execPath, ['--experimental-vm-modules', fileURLToPath(new URL('../team-workspace-preview.mjs', import.meta.url)), target,
      ...(name === 'preview-running.html' ? ['--running'] : [])], { stdio: 'pipe' });
  } catch (error) {
    error.message += '\npreview child: ' + JSON.stringify({
      status: error.status ?? null, signal: error.signal ?? null, code: error.code ?? null,
      elapsedMs: Math.round(performance.now() - started),
    });
    throw error;
  }
  const html = await readFile(target, 'utf8');
  assert.ok(Buffer.byteLength(html) < 1024 * 1024, 'fits FilePane text-preview limit');
  assert.match(html, /方案预览/); assert.match(html, /非实时团队/);
  assert.match(html, /12 运行中/); assert.match(html, /0 启动中/); assert.match(html, /1 待回复/);
  assert.match(html, /展开已完成历史 · 140/);
  assert.match(html, /class="team-workspace"/); assert.match(html, /class="team-columns"/);
  assert.match(html, /data-key="team-selection"/); assert.match(html, /data-key="team-lead"/);
  assert.match(html, /argo/); assert.match(html, /目标/); assert.match(html, /最近动作/);
  assert.match(html, /过程/); assert.match(html, /改动与结果/);
  assert.doesNotMatch(html, /<script\b|<link\b|<iframe\b|\son[a-z]+\s*=/i);
  assert.doesNotMatch(html, /(?:src|href)="(?!data:|#)/);
  for (const match of html.matchAll(/url\(['"]?([^)'"\s]+)/g)) assert.ok(match[1].startsWith('data:'), match[1]);
  assert.match(html, /data:font\/woff2;base64,/);
  assert.equal((html.match(/role="treeitem"/g) || []).length, 14, 'Lead and current tasks only; history is folded');
});
