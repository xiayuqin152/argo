// Run after copying this directory's build inputs to /tmp and npm ci there.
import { build } from 'esbuild';
import fs from 'node:fs';
import { fileURLToPath } from 'node:url';
const local = (name) => fileURLToPath(new URL(name, import.meta.url));
// The shared edit model and math renderer must not load ProseMirror unless editing Markdown.
for (const [sourceName, outputName] of [['entry.js', 'rich-markdown.mjs'], ['diff3.js', 'diff3.mjs'], ['katex.js', 'katex.mjs']]) {
  await build({ entryPoints: [local(sourceName)], outfile: local(outputName), bundle: true, format: 'esm', platform: 'neutral', mainFields: ['module', 'main'], target: ['safari16', 'chrome110'], minify: true, legalComments: 'eof' });
  // Keep the public export statement on its own line for the repository's
  // native-ESM import checker. This only changes whitespace in the bundle.
  const file = local(outputName), source = fs.readFileSync(file, 'utf8');
  const at = source.lastIndexOf('export{');
  if (at < 0) throw new Error('Missing public ESM exports');
  fs.writeFileSync(file, source.slice(0, at) + '\nexport {' + source.slice(at + 'export{'.length));
}
