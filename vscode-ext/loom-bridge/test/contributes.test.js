const test = require('node:test');
const assert = require('node:assert/strict');
const pkg = require('../package.json');

// A menu entry naming a command that package.json does not declare shows
// nothing in VS Code. Merges of this file tend to drop command lines while
// keeping their menu entries (FT12-03 loom.terminalHere/agentHere).
test('every menu entry names a declared command', () => {
  const declared = new Set(pkg.contributes.commands.map((c) => c.command));
  const missing = Object.entries(pkg.contributes.menus).flatMap(([where, items]) =>
    items.filter((m) => m.command && !declared.has(m.command)).map((m) => `${where}: ${m.command}`));
  assert.deepEqual(missing, []);
});
