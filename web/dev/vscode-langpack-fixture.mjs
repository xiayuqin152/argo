// A minimal private copy of the pinned Simplified Chinese language pack
// (internal/vscode/locale.go: MS-CEINTL.vscode-language-pack-zh-hans
// 1.108.2026021109) for editor e2e runs without marketplace access or a
// cached VSIX: the manifest loomd validates and an empty core translation
// table, so the workbench starts (in its English defaults) without loomd
// trying to download the pack. Written only under the given directory.
import fs from 'node:fs';
import path from 'node:path';

export const LANGPACK_DIR = 'ms-ceintl.vscode-language-pack-zh-hans-1.108.2026021109';

export function writeLangpackFixture(extensionsDir) {
  const dir = path.join(extensionsDir, LANGPACK_DIR);
  fs.mkdirSync(path.join(dir, 'translations'), { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(dir, 'package.json'), JSON.stringify({
    name: 'vscode-language-pack-zh-hans', publisher: 'MS-CEINTL', version: '1.108.2026021109',
    engines: { vscode: '^1.108.0' },
    contributes: { localizations: [{ languageId: 'zh-cn', translations: [{ id: 'vscode', path: './translations/main.i18n.json' }] }] },
  }, null, 2));
  fs.writeFileSync(path.join(dir, 'translations', 'main.i18n.json'), JSON.stringify({ contents: {} }));
  return dir;
}
