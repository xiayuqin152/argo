// Run after copying this directory's build inputs to /tmp and npm ci there.
import { build } from 'esbuild';
import fs from 'node:fs';
import path from 'node:path';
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

// Copy KaTeX WOFF2 Computer Modern fonts and bind katex.min.css to local WOFF2-only paths
// so internal/server/static.go hashes every font URL with zero legacy .woff/.ttf bloat.
const katexDist = local('node_modules/katex/dist');
const fontsOut = local('fonts');
fs.mkdirSync(fontsOut, { recursive: true });
for (const name of fs.readdirSync(path.join(katexDist, 'fonts')).sort()) {
  if (name.endsWith('.woff2')) {
    fs.copyFileSync(path.join(katexDist, 'fonts', name), path.join(fontsOut, name));
  }
}
const rawCss = fs.readFileSync(path.join(katexDist, 'katex.min.css'), 'utf8');
const woff2OnlyCss = rawCss.replace(
  /src:url\(fonts\/([A-Za-z0-9_-]+\.woff2)\)\s*format\("woff2"\),url\(fonts\/[A-Za-z0-9_-]+\.woff\)\s*format\("woff"\),url\(fonts\/[A-Za-z0-9_-]+\.ttf\)\s*format\("truetype"\)/g,
  'src:url(/vendor/rich-markdown/fonts/$1) format("woff2")',
);
if (/url\(\s*fonts\//.test(woff2OnlyCss)) {
  throw new Error('Unrewritten relative font URL remaining in katex.css');
}
fs.writeFileSync(local('katex.css'), woff2OnlyCss);
