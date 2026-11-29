'use strict';

// Terminal output is evidence, never a command. All returned coordinates are
// 1-based; the collection resolves paths against the command block's cwd.
const path = require('path');

function plainOutput(text) {
  return text.replace(/\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)/g, '')
    .replace(/\x1b\[[0-?]*[ -/]*[@-~]/g, '')
    .replace(/\r\n/g, '\n').split('\n').map((line) => line.split('\r').filter(Boolean).at(-1) || '').join('\n')
    .replace(/[\x00-\x08\x0b-\x1f\x7f]/g, '');
}

function checkCommand(command) {
  return /(?:^|[\s/;&|])(go\s+(?:build|test|vet|run)|g(?:cc|\+\+)|clang(?:\+\+)?|cc|c\+\+|golangci-lint|pytest|python[\d.]*\s+-m\s+pytest|eslint|make|ninja|cmake\s+--build|ctest|(?:npm|pnpm|yarn|bun)\s+(?:run\s+)?(?:build|test|lint|check))\b/.test(command || '');
}

function parseOutput(text, cwd, { exit } = {}) {
  const result = [], seen = new Set();
  let eslintFile = '', pytestFrame = null, directory = cwd;
  const directories = [];
  function add(file, line, column, severity, message, code) {
    line = Number(line); column = Number(column || 1);
    if (!file || !Number.isSafeInteger(line) || !Number.isSafeInteger(column) || line < 1 || column < 1) return;
    // `go vet` prefixes type-check errors with "vet: ".
    file = file.replace(/^(?:\s*E\s+|\s+)/, '').replace(/^vet: /, '').replace(/^['"]|['"]$/g, '');
    if (/^[<\[]|^[a-z]+:\/\//i.test(file) || file.includes('\0')) return;
    const item = { path: path.resolve(directory, file), line, column, severity, message: message.trim() };
    if (code) item.code = code;
    const key = JSON.stringify(item);
    if (!item.message || seen.has(key)) return;
    seen.add(key); result.push(item);
  }
  for (const line of plainOutput(String(text)).split('\n')) {
    const makeDirectory = /^\s*(?:g?make)(?:\[\d+\])?: (Entering|Leaving) directory ['`](.+)['`]$/.exec(line);
    if (makeDirectory) {
      if (makeDirectory[1] === 'Entering') { directories.push(directory); directory = path.resolve(directory, makeDirectory[2]); }
      else directory = directories.pop() || cwd;
      continue;
    }
    // ESLint's default stylish formatter: an absolute filename, then rows.
    if (/^\S.*\.[cm]?[jt]sx?$/.test(line.trim()) && !line.includes(': ')) {
      eslintFile = line.trim(); continue;
    }
    let m = /^\s*(\d+):(\d+)\s+(error|warning)\s+(.+?)(?:\s{2,}(\S+))?\s*$/.exec(line);
    if (m && eslintFile) { add(eslintFile, m[1], m[2], m[3], m[4], m[5]); continue; }
    m = /^\s*(.+?): line (\d+), col (\d+), (Error|Warning) - (.+)$/i.exec(line);
    if (m) { add(m[1], m[2], m[3], m[4].toLowerCase(), m[5]); continue; }
    // GCC/Clang, Go compiler/vet, golangci-lint, pytest short tracebacks,
    // ESLint unix and other tools using the same file:line[:column] format.
    m = /^\s*(.+?):(\d+)(?::(\d+))?:\s*(.+)$/.exec(line);
    if (m) {
      const [, file, row, col, body] = m;
      if (/\.py$/.test(file) && /^in\s+/.test(body)) {
        pytestFrame = { file, row }; continue;
      }
      const level = /^(fatal error|error|warning|note):\s*(.*)$/i.exec(body);
      if (level?.[1].toLowerCase() === 'note') continue;
      const unixESLint = /^(.*?)\s+\[(Error|Warning)(?:\/([^\]]+))?\]$/i.exec(body);
      if (unixESLint) { add(file, row, col, unixESLint[2].toLowerCase(), unixESLint[1], unixESLint[3]); continue; }
      // Avoid treating test progress, source excerpts or arbitrary colon
      // lines as diagnostics. Unlabelled messages are Go/Python formats.
      if (!level && !/\.(?:go|py)$/.test(file)) continue;
      // A zero exit can still hide compiler errors (`go build | tee log`,
      // `go vet; echo`). Go compiler/vet errors are flush left with a
      // column; passing `go test -v` logs are indented and have none.
      if (!level && exit === 0 && (!col || /^\s/.test(line))) continue;
      add(file, row, col, level?.[1].toLowerCase() === 'warning' ? 'warning' : 'error', level ? level[2] : body);
      pytestFrame = null; continue;
    }
    m = /^E\s+(.+)$/.exec(line);
    if (m && pytestFrame && exit !== 0) add(pytestFrame.file, pytestFrame.row, 1, 'error', m[1]);
  }
  return result;
}

module.exports = { plainOutput, checkCommand, parseOutput };
