import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..', 'js');

function files(dir) {
  return fs.readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
    const full = path.join(dir, entry.name);
    return entry.isDirectory() ? files(full) : entry.name.endsWith('.js') ? [full] : [];
  });
}


test('no page module listens for window messages or posts to the editor', () => {
  for (const file of files(ROOT)) {
    const rel = path.relative(ROOT, file).split(path.sep).join('/');
    const text = fs.readFileSync(file, 'utf8');
    assert.doesNotMatch(text, /addEventListener\s*\(\s*['"`]message['"`]/, `${rel} must not listen for window messages`);
    assert.doesNotMatch(text, /\bwindow\s*\.\s*onmessage\b/, `${rel} must not install window.onmessage`);
    assert.doesNotMatch(text, /\b(?:window|parent|top)\s*\.\s*postMessage\s*\(/, `${rel} must not post window messages`);
    assert.doesNotMatch(text, /\bpostToEditor\b|\bacceptEditorMessage\b|\bregisterEditorFrame\b/, `${rel} must not carry the removed editor message channel`);
  }
});
