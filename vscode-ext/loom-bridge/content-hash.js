'use strict';
const fs = require('fs');
const path = require('path');
const crypto = require('crypto');

// Capture at module load, before loomd can replace the files of this host.
// Keep in sync with internal/vscode/extension_upgrade.go.
// The published payload is package.json and runtime JS modules; tests,
// hidden entries, node_modules and other development files are not shipped.
const files = [];
function walk(dir = '') {
  for (const entry of fs.readdirSync(path.join(__dirname, dir), { withFileTypes: true })) {
    const name = entry.name;
    if (name.startsWith('.')) continue;
    const rel = dir ? `${dir}/${name}` : name;
    if (entry.isDirectory()) {
      if (!['test', 'tests', '__tests__', 'node_modules'].includes(name)) walk(rel);
    } else if (entry.isFile() && (rel === 'package.json' || !dir && (name.endsWith('.css') || name.endsWith('.txt') || name === 'MERMAID_VERSION') || name.endsWith('.js') && !name.endsWith('.test.js') && !name.endsWith('.spec.js'))) {
      files.push(rel);
    }
  }
}
walk();
// Go sorts UTF-8 paths by bytes; JS's default UTF-16 sort differs for some
// Unicode names. Sort the complete relative paths in both implementations.
files.sort((a, b) => Buffer.compare(Buffer.from(a), Buffer.from(b)));
const hash = crypto.createHash('sha256');
for (const name of files) {
  hash.update(name + '\0');
  hash.update(fs.readFileSync(path.join(__dirname, name)));
  hash.update('\0');
}
module.exports = hash.digest('hex');
