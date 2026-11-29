// Run the real items() pick branch with its imported names: the short status-bar
// label must not leave the CLI logos used by the menu itself undefined.
// node --test web/dev/test/profile-switch-render.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

test('the real pick menu renders both engine groups and their CLI logos', () => {
  const source = readFileSync(new URL('../../js/profile-switch.js', import.meta.url), 'utf8');
  const start = source.indexOf('function items(state) {');
  const end = source.indexOf('\n}\n', start);
  assert.ok(start >= 0 && end > start, 'profile-switch.js items() layout changed');
  const imported = new Set([...source.matchAll(/^import \{([^}]+)\} from/gm)]
    .flatMap((m) => m[1].split(',').map((s) => s.trim())));
  const logos = [];
  const sandbox = {
    runningCounts: () => new Map(), allCards: () => [], cliLabel: (name) => name, choose: () => {},
    groups: () => [{ header: 'Claude 系', engine: 'claude' }, { header: 'Codex 系', engine: 'codex' }],
    pickRows: (group) => [{
      id: `cli:${group.engine}`, name: group.engine, label: group.engine.toUpperCase(),
      checked: group.engine === 'claude', disabled: false, sub: '', title: group.header,
    }],
  };
  // Do not hide a missing source import by always supplying this binding.
  if (imported.has('cliLogo')) sandbox.cliLogo = (name, engine) => {
    logos.push([name, engine]);
    return `logo:${engine}`;
  };
  const rows = vm.runInNewContext(source.slice(start, end + 2) + '\nitems({ mode: "pick", reading: false });', sandbox);
  assert.deepEqual(Array.from(rows, (r) => r.header || r.id), [
    '新建 Agent 默认用', 'Claude 系', 'cli:claude', 'Codex 系', 'cli:codex',
  ]);
  assert.deepEqual(logos, [['claude', 'claude'], ['codex', 'codex']]);
  assert.deepEqual([...rows].filter((r) => r.id).map((r) => [r.label, r.logo, r.checked, r.keep]), [
    ['CLAUDE', 'logo:claude', true, true], ['CODEX', 'logo:codex', false, true],
  ]);
});
