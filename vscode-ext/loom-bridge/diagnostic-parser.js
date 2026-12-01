'use strict';

// Terminal output is evidence, never a command. All returned coordinates are
// 1-based; the collection resolves paths against the command block's cwd.
const path = require('path');

const OSC_RE = /\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)/g;
const CSI_RE = /\x1b\[[0-?]*[ -/]*[@-~]/g;
const CTRL_RE = /[\x00-\x08\x0b-\x1f\x7f]/g;
const CTRL_NON_CR_TEST_RE = /[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]/;
const CHECK_COMMAND_RE = /(?:^|[\s/;&|])(go\s+(?:build|test|vet|run)|g(?:cc|\+\+)|clang(?:\+\+)?|cc|c\+\+|golangci-lint|pytest|python[\d.]*\s+-m\s+pytest|eslint|make|ninja|cmake\s+--build|ctest|(?:npm|pnpm|yarn|bun)\s+(?:run\s+)?(?:build|test|lint|check))\b/;
const FILE_PREFIX_RE = /^(?:\s*E\s+|\s+)/;
const VET_PREFIX_RE = /^vet: /;
const FILE_QUOTES_RE = /^['"]|['"]$/g;
const INVALID_FILE_RE = /^[<\[]|^[a-z]+:\/\//i;
const MAKE_DIR_RE = /^\s*(?:g?make)(?:\[\d+\])?: (Entering|Leaving) directory ['`](.+)['`]$/;
const ESLINT_FILE_RE = /^\S.*\.[cm]?[jt]sx?$/;
const ESLINT_ROW_RE = /^\s*(\d+):(\d+)\s+(error|warning)\s+(.+?)(?:\s{2,}(\S+))?\s*$/;
const ESLINT_COMPACT_RE = /^\s*(.+?): line (\d+), col (\d+), (Error|Warning) - (.+)$/i;
const GENERIC_DIAG_RE = /^\s*(.+?):(\d+)(?::(\d+))?:\s*(.+)$/;
const PY_EXT_RE = /\.py$/;
const PY_IN_RE = /^in\s+/;
const LEVEL_RE = /^(fatal error|error|warning|note):\s*(.*)$/i;
const UNIX_ESLINT_RE = /^(.*?)\s+\[(Error|Warning)(?:\/([^\]]+))?\]$/i;
const GO_PY_EXT_RE = /\.(?:go|py)$/;
const LEADING_WS_RE = /^\s/;
const PYTEST_ERR_RE = /^E\s+(.+)$/;

function collapseCR(line) {
  let end = line.length;
  while (end > 0 && line.charCodeAt(end - 1) === 13) end--;
  if (end === 0) return '';
  const start = line.lastIndexOf('\r', end - 1);
  return start === -1 ? line.slice(0, end) : line.slice(start + 1, end);
}

function plainLines(text) {
  let s = text;
  if (s.indexOf('\x1b') !== -1) {
    s = s.replace(OSC_RE, '').replace(CSI_RE, '');
  }
  const hasCR = s.indexOf('\r') !== -1;
  const hasCtrl = CTRL_NON_CR_TEST_RE.test(s);
  const lines = s.split('\n');
  if (!hasCR && !hasCtrl) return lines;
  for (let i = 0; i < lines.length; i++) {
    let line = lines[i];
    if (hasCR && line.indexOf('\r') !== -1) line = collapseCR(line);
    if (hasCtrl) line = line.replace(CTRL_RE, '');
    lines[i] = line;
  }
  return lines;
}

function plainOutput(text) {
  return plainLines(text).join('\n');
}

function checkCommand(command) {
  return CHECK_COMMAND_RE.test(command || '');
}

function parseOutput(text, cwd, { exit } = {}) {
  const result = [], seen = new Set();
  let eslintFile = '', pytestFrame = null, directory = cwd;
  const directories = [];
  function add(file, line, column, severity, message, code) {
    line = Number(line); column = Number(column || 1);
    if (!file || !Number.isSafeInteger(line) || !Number.isSafeInteger(column) || line < 1 || column < 1) return;
    const trimmedMessage = message.trim();
    if (!trimmedMessage) return;
    // `go vet` prefixes type-check errors with "vet: ".
    file = file.replace(FILE_PREFIX_RE, '').replace(VET_PREFIX_RE, '').replace(FILE_QUOTES_RE, '');
    if (INVALID_FILE_RE.test(file) || file.includes('\0')) return;
    const resolved = path.resolve(directory, file);
    const key = `${resolved}\0${line}\0${column}\0${severity}\0${code || ''}\0${trimmedMessage}`;
    if (seen.has(key)) return;
    const item = { path: resolved, line, column, severity, message: trimmedMessage };
    if (code) item.code = code;
    seen.add(key); result.push(item);
  }
  const lines = plainLines(String(text));
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    if (!line) continue;
    const colon = line.indexOf(':');
    if (colon !== -1 && line.includes('directory ')) {
      const makeDirectory = MAKE_DIR_RE.exec(line);
      if (makeDirectory) {
        if (makeDirectory[1] === 'Entering') { directories.push(directory); directory = path.resolve(directory, makeDirectory[2]); }
        else directory = directories.pop() || cwd;
        continue;
      }
    }
    // ESLint's default stylish formatter: an absolute filename, then rows.
    const last = line.charCodeAt(line.length - 1);
    if ((last === 115 || last === 120 || last <= 32 || last >= 127) && (colon === -1 || !line.includes(': '))) {
      const trimmed = line.trim();
      if (ESLINT_FILE_RE.test(trimmed)) {
        eslintFile = trimmed; continue;
      }
    }
    if (colon !== -1) {
      if (eslintFile) {
        const m = ESLINT_ROW_RE.exec(line);
        if (m) { add(eslintFile, m[1], m[2], m[3], m[4], m[5]); continue; }
      }
      let m = ESLINT_COMPACT_RE.exec(line);
      if (m) { add(m[1], m[2], m[3], m[4].toLowerCase(), m[5]); continue; }
      // GCC/Clang, Go compiler/vet, golangci-lint, pytest short tracebacks,
      // ESLint unix and other tools using the same file:line[:column] format.
      if (line.indexOf(':', colon + 1) !== -1) {
        m = GENERIC_DIAG_RE.exec(line);
        if (m) {
          const [, file, row, col, body] = m;
          if (PY_EXT_RE.test(file) && PY_IN_RE.test(body)) {
            pytestFrame = { file, row }; continue;
          }
          const level = LEVEL_RE.exec(body);
          if (level?.[1].toLowerCase() === 'note') continue;
          const unixESLint = UNIX_ESLINT_RE.exec(body);
          if (unixESLint) { add(file, row, col, unixESLint[2].toLowerCase(), unixESLint[1], unixESLint[3]); continue; }
          // Avoid treating test progress, source excerpts or arbitrary colon
          // lines as diagnostics. Unlabelled messages are Go/Python formats.
          if (!level && !GO_PY_EXT_RE.test(file)) continue;
          // A zero exit can still hide compiler errors (`go build | tee log`,
          // `go vet; echo`). Go compiler/vet errors are flush left with a
          // column; passing `go test -v` logs are indented and have none.
          if (!level && exit === 0 && (!col || LEADING_WS_RE.test(line))) continue;
          add(file, row, col, level?.[1].toLowerCase() === 'warning' ? 'warning' : 'error', level ? level[2] : body);
          pytestFrame = null; continue;
        }
      }
    }
    if (pytestFrame && exit !== 0 && line.charCodeAt(0) === 69) {
      const m = PYTEST_ERR_RE.exec(line);
      if (m) add(pytestFrame.file, pytestFrame.row, 1, 'error', m[1]);
    }
  }
  return result;
}

module.exports = { plainOutput, checkCommand, parseOutput };
