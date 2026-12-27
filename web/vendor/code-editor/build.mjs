// Build in a temporary directory. Only dist and the reproducible inputs
// below are embedded in Argo. No package manager is used at runtime.
import { build } from 'esbuild';
import { readFile, writeFile, mkdir, rm, readdir } from 'node:fs/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

process.chdir(fileURLToPath(new URL('.', import.meta.url)));
const outputs = {
  go: 'goLanguage', cpp: 'cppLanguage', java: 'javaLanguage', python: 'pythonLanguage',
  rust: 'rustLanguage', html: 'htmlLanguage', css: 'cssLanguage', json: 'jsonLanguage',
  javascript: 'javascriptLanguage, jsxLanguage, typescriptLanguage, tsxLanguage',
  markdown: 'markdownLanguage', sql: 'StandardSQL', yaml: 'yamlLanguage',
};
await rm('dist', { recursive: true, force: true });
await mkdir('dist');
const generated = Object.fromEntries(Object.keys(outputs).map(name => [name, 'parser:' + name]));
const { metafile } = await build({
  absWorkingDir: process.cwd(), entryPoints: { editor: 'entry.js', extra: 'extra.js', patch: 'patch.js', ...generated },
  format: 'esm', target: 'es2022', platform: 'browser', bundle: true, splitting: true,
  outdir: 'dist', outExtension: { '.js': '.mjs' }, chunkNames: 'shared-[hash]',
  minify: true, legalComments: 'none', metafile: true,
  plugins: [{
    name: 'parser-entries',
    setup(ctx) {
      ctx.onResolve({ filter: /^parser:/ }, args => ({ path: args.path.slice(7), namespace: 'parser' }));
      ctx.onLoad({ filter: /.*/, namespace: 'parser' }, ({ path: name }) => ({
        contents: `export { ${outputs[name]} } from '@codemirror/lang-${name}';`,
        resolveDir: process.cwd(),
      }));
    },
  }],
});
for (const file of await readdir('dist')) {
  const p = path.join('dist', file);
  const src = await readFile(p, 'utf8');
  const at = src.lastIndexOf('export{');
  if (at >= 0) await writeFile(p, src.slice(0, at) + '\nexport {' + src.slice(at + 7));
}
// Include the license for each shipped package, excluding build-only tools.
const packages = new Set();
for (const out of Object.values(metafile.outputs)) {
  for (const [input, usage] of Object.entries(out.inputs)) {
    if (!usage.bytesInOutput || !input.includes('node_modules/')) continue;
    const name = input.slice(input.lastIndexOf('node_modules/') + 13);
    packages.add(name.split('/').slice(0, name.startsWith('@') ? 2 : 1).join('/'));
  }
}
const licenses = [];
for (const name of [...packages].sort()) {
  const dir = path.join('node_modules', name);
  const { version } = JSON.parse(await readFile(path.join(dir, 'package.json'), 'utf8'));
  const file = (await readdir(dir)).find(f => /^licen[sc]e(\.(md|txt))?$/i.test(f));
  if (!file) throw new Error('Missing license for ' + name);
  licenses.push(name + ' ' + version + '\n\n' + (await readFile(path.join(dir, file), 'utf8')).trim());
}
await writeFile('LICENSES.txt', licenses.join('\n\n-----------------------------------\n\n') + '\n');
