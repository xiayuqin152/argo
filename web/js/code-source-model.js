// CodeMirror positions and the index API both count UTF-16 code units. The
// view uses one separator per line. Keep disk bytes outside the changed ranges.
export function sourceFormat(text) {
  const bom = text.startsWith('\uFEFF') ? '\uFEFF' : '';
  const eol = text.match(/\r\n?|\n/)?.[0] || '\n';
  return { bom, eol };
}

export const sourceBody = text => text.startsWith('\uFEFF') ? text.slice(1) : text;

export function applySourceChanges(raw, changes, format) {
  const { bom, eol } = format;
  let diskOffset = bom.length, position = 0;
  let crlf = raw.indexOf('\r\n');
  const offset = at => {
    diskOffset += at - position;
    position = at;
    while (crlf !== -1 && crlf < diskOffset) {
      diskOffset++;
      crlf = raw.indexOf('\r\n', crlf + 2);
    }
    return diskOffset;
  };
  let out = '', previous = 0;
  changes.iterChanges((from, to, _newFrom, _newTo, inserted) => {
    out += raw.slice(previous, offset(from)) + inserted.sliceString(0, inserted.length, eol);
    previous = offset(to);
  });
  return out + raw.slice(previous);
}

export function positionAt(doc, pos) {
  const row = doc.lineAt(pos);
  return { line: row.number, column: pos - row.from + 1 };
}

export function offsetAt(doc, line, column = 1) {
  const row = doc.line(Math.max(1, Math.min(doc.lines, line)));
  return Math.min(row.to, row.from + Math.max(0, column - 1));
}

export function identifierAt(doc, position) {
  const row = doc.lineAt(position);
  const offset = position - row.from;
  for (const match of row.text.matchAll(/[$_\p{ID_Start}][$_\u200c\u200d\p{ID_Continue}]*/gu)) {
    if (match.index > offset) break;
    if (offset <= match.index + match[0].length) return match[0];
  }
  return '';
}

const languages = new Map([
  ['go', 'Go'], ['ts mts cts', 'TypeScript'], ['tsx', 'TSX'], ['js mjs cjs', 'JavaScript'], ['jsx', 'JSX'],
  ['py pyi pyw', 'Python'], ['rs', 'Rust'], ['c h', 'C'], ['cc hh cpp cxx hpp hxx inl', 'C++'],
  ['java', 'Java'], ['sql', 'SQL'], ['html htm', 'HTML'], ['css', 'CSS'],
  ['json jsonl ndjson jsonc ipynb', 'JSON'], ['yaml yml', 'YAML'], ['md markdown mdx', 'Markdown'],
  ['mmd mermaid', 'Mermaid'],
  ['kt kts', 'Kotlin'], ['swift', 'Swift'], ['m', 'Objective-C'], ['mm', 'Objective-C++'],
  ['sh bash zsh .bashrc .zshrc', 'Shell'], ['ps1', 'PowerShell'], ['toml', 'TOML'],
  ['rb', 'Ruby'], ['lua', 'Lua'], ['cs', 'C#'], ['scala', 'Scala'], ['dart', 'Dart'],
  ['proto', 'Protobuf'], ['xml plist', 'XML'], ['diff patch', 'Diff'], ['properties ini .env', 'Properties'],
  ['dockerfile', 'Dockerfile'],
].flatMap(([extensions, name]) => extensions.split(' ').map(ext => [ext, name])));

export function sourceLanguage(path) {
  const name = path.slice(path.lastIndexOf('/') + 1).toLowerCase();
  return languages.get(name) || languages.get(name.slice(name.lastIndexOf('.') + 1)) || '纯文本';
}

export function indentation(text, language) {
  if (language === 'Go') return '\t';
  const prefix = /^( +|\t+)(?=\S)/m.exec(text.slice(0, 8192))?.[1];
  if (prefix?.startsWith('\t')) return '\t';
  if (prefix && prefix.length <= 4) return prefix;
  return ['Python', 'Java', 'C#', 'Rust', 'Kotlin', 'Swift'].includes(language) ? '    ' : '  ';
}
