// FT128-03: the setup hint after a worktree is created, and what it pre-fills.
import test from 'node:test';
import assert from 'node:assert/strict';
import { setupHintText, setupPrefill, copyModesFor, sharedCopyPaths, samePathSet } from '../../js/worktreesetup-model.js';

const dep = (dir, init) => (init ? { dir, init } : { dir });

test('hint text names the missing files and dependency commands', () => {
  for (const [hint, want] of [
    [{ show: true, files: ['.env', '.env.docker'] }, 'api：主检出里有 .env、.env.docker 没进 git，要在新工作树里自动复制吗？'],
    [{ show: true, files: ['.env', 'a.local.yaml', 'config/local.json', '.env.本地'] }, 'api：主检出里有 .env、a.local.yaml、config/local.json 等 4 个文件没进 git，要在新工作树里自动复制吗？'],
    [{ show: true, deps: [dep('node_modules', 'npm ci')] }, 'api：node_modules 不会复制，可以设初始化命令 npm ci。'],
    [{ show: true, files: ['.env'], deps: [dep('.venv'), dep('node_modules', 'pnpm install')] }, 'api：主检出里有 .env 没进 git，要在新工作树里自动复制吗？.venv、node_modules 不会复制，可以设初始化命令 pnpm install。'],
    [{ show: true, deps: [dep('.venv')] }, 'api：.venv 不会复制，可以在初始化命令里安装依赖。'],
    [{ show: false, reason: 'configured', files: ['.env'] }, ''],
    [null, ''],
  ]) assert.equal(setupHintText(hint, 'api'), want);
});

test('prefill only an empty configuration', () => {
  const hint = { show: true, copy: ['.env', '.env\\[1]'], deps: [dep('.venv', 'uv sync'), dep('node_modules', 'npm ci'), dep('vendor')] };
  assert.deepEqual(setupPrefill({}, hint), { copy: ['.env', '.env\\[1]'], init: 'uv sync && npm ci' });
  assert.deepEqual(setupPrefill(undefined, { show: true, deps: [dep('node_modules', 'npm ci')] }), { copy: [], init: 'npm ci' });
  for (const cfg of [{ copy: ['x'] }, { init: 'make' }, { archive: 'a' }, { check: 'c' }]) assert.equal(setupPrefill(cfg, hint), null, JSON.stringify(cfg));
  assert.equal(setupPrefill({}, null), null);
});

test('copy modes default every path, including node_modules, to ordinary copy', () => {
  assert.deepEqual(copyModesFor(['.env', 'node_modules'], {}), {});
  assert.deepEqual(sharedCopyPaths(['node_modules'], {}), []);
  assert.deepEqual(copyModesFor(['.env', 'deps', 'node_modules', 'deps'], {
    '.env': 'copy', deps: 'clone', node_modules: 'shared', stale: 'shared',
  }), { deps: 'clone', node_modules: 'shared' });
  assert.deepEqual(sharedCopyPaths(['deps', 'node_modules', 'node_modules'], {
    deps: 'clone', node_modules: 'shared',
  }), ['node_modules']);
});

test('shared confirmation binds the exact current path set', () => {
  assert.equal(samePathSet(['node_modules'], ['node_modules']), true);
  assert.equal(samePathSet(['node_modules', 'node_modules'], ['node_modules']), true);
  assert.equal(samePathSet(['node_modules', '.venv'], ['node_modules']), false);
  assert.equal(samePathSet([], []), true);
  assert.equal(samePathSet(['node_modules'], []), false);
});
