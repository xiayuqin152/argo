'use strict';

const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const net = require('node:net');
const { once } = require('node:events');
const { parseOutput, plainOutput, checkCommand } = require('../diagnostic-parser');
const { CommandOutput, PtydCommandSource } = require('../command-source');
const { Diagnostics } = require('../diagnostics');

test('compiler, Go, golangci, pytest and both ESLint severities', () => {
  const output = '\x1b[31msrc/app.cc:12:4: error: missing ;\x1b[0m\r\n' +
    'src/app.cc:9:2: warning: unused variable [-Wunused]\n' +
    'src/app.cc:10:2: note: declared here\n' +
    './main.go:7:9: undefined: value\n' +
    'service.go:4:2: unchecked error (errcheck)\n' +
    'tests/test_x.py:15: AssertionError: 2 != 1\n' +
    'tests/test_y.py:6: in test_y\n    assert x\nE   ValueError: bad value\n' +
    '/repo/src/view.js\n  3:8  error  unexpected name  no-undef\n  5:1  warning  unused name  no-unused-vars\n' +
    'other.ts:8:2: warning: prefer const\n' +
    'missing.h:1: fatal error: not found\n' +
    './main.go:7:9: undefined: value\n';
  const result = parseOutput(output, '/repo');
  assert.equal(result.length, 10);
  assert.deepEqual(result[0], { path: '/repo/src/app.cc', line: 12, column: 4, severity: 'error', message: 'missing ;' });
  assert.equal(result[1].severity, 'warning');
  assert.equal(result[3].message, 'unchecked error (errcheck)');
  assert.equal(result[5].path, '/repo/tests/test_y.py');
  assert.equal(result[6].code, 'no-undef');
  assert.equal(result[7].severity, 'warning');
  assert.equal(result[9].column, 1);
});

test('strip terminal controls; ignore invalid coordinates, URLs and progress', () => {
  assert.equal(plainOutput('\x1b]133;D;1\x07\x1b]7;file:///tmp\x1b\\hello\x1b[0m\r\n'), 'hello\n');
  assert.equal(plainOutput('progress\rdiagnostic\r'), 'diagnostic');
  assert.deepEqual(parseOutput('x.go:0:1: bad\nx.go:1:0: bad\nx.go:99999999999999999:1: bad\nhttp://host/x.go:1:2: error: remote\n<command-line>:1:2: error: bad\nprogress:1:2: running\n', '/repo'), []);
  for (const command of ['go test ./...', 'CC=clang make -j4', 'python3 -m pytest', 'npm run lint', '/usr/bin/golangci-lint run', 'cd src && clang++ a.cc']) assert.ok(checkCommand(command), command);
  for (const command of ['ls', 'echo hello', 'git status']) assert.equal(checkCommand(command), false);
  // The cases the server's CheckLabel (FT29-03 pane head) agrees on.
  const shared = JSON.parse(require('node:fs').readFileSync(require('node:path').join(__dirname, '../../../internal/agent/providers/testdata/check-commands.json'), 'utf8'));
  for (const command of shared.check) assert.ok(checkCommand(command), command);
  for (const command of shared.other) assert.equal(checkCommand(command), false, command);
});

test('make subdirectories, ESLint unix/compact, and successful test logs', () => {
  const result = parseOutput("make[1]: Entering directory '/repo/sub'\na.cc:2:3: error: bad\nmake[1]: Leaving directory '/repo/sub'\nfile.js:4:5: Unused [Warning/no-unused-vars]\nfile.js: line 8, col 2, Error - Bad name\n", '/repo');
  assert.equal(result[0].path, '/repo/sub/a.cc');
  assert.equal(result[1].path, '/repo/file.js'); assert.equal(result[1].code, 'no-unused-vars');
  assert.equal(result[2].line, 8);
  assert.deepEqual(parseOutput('x_test.go:9: a passing test log', '/repo', { exit: 0 }), []);
  assert.equal(parseOutput('a.cc:9:2: warning: unused', '/repo', { exit: 0 }).length, 1);
  // `go build ./... | tee log` exits 0; `go test -v` logs are indented.
  assert.deepEqual(parseOutput('pkg/a.go:4:9: undefined: missing\n    x_test.go:9:2: log line\n', '/repo', { exit: 0 }).map((d) => d.path), ['/repo/pkg/a.go']);
  // `go vet` prefixes type-check errors with "vet: ".
  assert.equal(parseOutput('vet: pkg/a.go:4:9: undefined: missing', '/repo', { exit: 1 })[0].path, '/repo/pkg/a.go');
  assert.equal(plainOutput('x'.repeat(1024 * 1024)).length, 1024 * 1024);
});

test('replay and live block slicing use byte offsets, not screen text', () => {
  const completed = [], stream = new CommandOutput('term', (item) => completed.push(item));
  const first = Buffer.from('中文.go:2:3: error: 坏了\n'), second = Buffer.from('b.go:4:5: warning: unused\n');
  const start = 100;
  const b = { seq: 1, state: 'done', start, end: start + first.length, cwd: '/repo', command: 'go test' };
  stream.event({ type: 'snapshot', offset: start, prefix: 3, blocks: [b] });
  stream.data(Buffer.from('abc')); // mode prefix does not advance offsets
  stream.data(first.subarray(0, 2)); // split in the middle of a UTF-8 codepoint
  assert.equal(completed.length, 0);
  stream.event({ type: 'block', block: { seq: 2, state: 'running', start: b.end, cwd: '/repo' } });
  stream.data(Buffer.concat([first.subarray(2), second]));
  assert.equal(completed[0].output, first.toString());
  stream.event({ type: 'block', block: { seq: 2, state: 'done', start: b.end, end: b.end + second.length, cwd: '/repo' } });
  assert.equal(completed[1].output, second.toString());
  stream.event({ type: 'block', block: b });
  assert.equal(completed.length, 2);
  stream.event({ type: 'gap' });
  stream.data(Buffer.from('never parse data after a gap without a snapshot'));
  assert.equal(completed.length, 2);
});

test('long command output is bounded and labelled as truncated', () => {
  const completed = [], stream = new CommandOutput('term', (v) => completed.push(v));
  stream.event({ type: 'snapshot', offset: 0, blocks: [] });
  stream.event({ type: 'block', block: { seq: 1, state: 'running', start: 0 } });
  stream.data(Buffer.alloc(1024 * 1024 + 4096, 120));
  stream.event({ type: 'block', block: { seq: 1, state: 'done', start: 0, end: 1024 * 1024 + 4096 } });
  assert.equal(completed[0].truncated, true);
  assert.equal(completed[0].output.length, 1024 * 1024);
  assert.equal(stream.size, 0); // idle terminals release their output buffer
});

test('idle prompts and output without command blocks retain no extra replay buffer', () => {
  const stream = new CommandOutput('term', () => assert.fail('not a completed command'));
  stream.event({ type: 'snapshot', offset: 100, blocks: [{ seq: 1, state: 'prompt', prompt: 100 }] });
  stream.data(Buffer.alloc(200000, 120));
  assert.equal(stream.offset, 200100); assert.equal(stream.size, 0); assert.equal(stream.blocks.size, 0);
});

function fakeVSCode(root) {
  const entries = new Map();
  return {
    workspace: { workspaceFolders: [{ uri: { fsPath: root } }] },
    languages: { createDiagnosticCollection: () => ({ clear: () => entries.clear(), set: (items) => { for (const [u, d] of items) entries.set(u, d); }, dispose: () => entries.clear() }) },
    Range: class { constructor(a, b, c, d) { this.start = { line: a, character: b }; this.end = { line: c, character: d }; } },
    Diagnostic: class { constructor(range, message, severity) { Object.assign(this, { range, message, severity }); } },
    DiagnosticSeverity: { Error: 0, Warning: 1 }, entries,
  };
}

test('native collection replaces a terminal run, isolates terminals and rejects symlink escapes', async (t) => {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'loom-diag-test-'));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  const root = path.join(dir, 'repo'); await fs.mkdir(root);
  await fs.symlink(dir, path.join(root, 'outside'));
  const vscode = fakeVSCode(root), logs = [];
  const diagnostics = new Diagnostics(vscode, { uriFor: (p) => p, log: (s) => logs.push(s) });
  t.after(() => diagnostics.dispose());
  const block = { cwd: root, command: 'go test ./...', seq: 1 };
  await diagnostics.accept({ terminal: 'a', block, output: 'a.go:2:4: error: first\n../private.go:2:1: error: secret\noutside/private.go:1:1: error: link escape' });
  assert.equal(vscode.entries.size, 1);
  const [first] = vscode.entries.get(path.join(root, 'a.go'));
  assert.equal(first.source, 'Argo'); assert.equal(first.range.start.line, 1); assert.equal(first.range.start.character, 3);
  await diagnostics.accept({ terminal: 'b', block, output: 'b.go:3:5: warning: second' });
  await diagnostics.accept({ terminal: 'a', block: { ...block, seq: 2 }, output: 'ok\t./...\n' });
  assert.equal(vscode.entries.size, 1); assert.ok(vscode.entries.has(path.join(root, 'b.go')));
  await diagnostics.accept({ terminal: 'b', block: { ...block, command: 'pwd' }, output: root });
  assert.equal(vscode.entries.size, 1);
  // FT12-01: each published error knows the terminal and block it came from.
  assert.deepEqual(diagnostics.originOf(path.join(root, 'b.go'), 3, 'second'), { terminal: 'b', seq: 1, command: 'go test ./...' });
  assert.equal(diagnostics.originOf(path.join(root, 'b.go'), 4, 'second'), null);
  diagnostics.clear(); assert.equal(vscode.entries.size, 0);
  await diagnostics.accept({ terminal: 'b', block, output: 'b.go:3:5: warning: second' });
  diagnostics.remove('b'); assert.equal(vscode.entries.size, 0);
});

function frame(value, kind = 'J') {
  const body = Buffer.isBuffer(value) ? value : Buffer.from(JSON.stringify(value));
  const header = Buffer.alloc(5); header[0] = kind.charCodeAt(0); header.writeUInt32BE(body.length, 1);
  return Buffer.concat([header, body]);
}

test('ptyd source consumes the real f-cmdblocks wire shapes using read-only requests', { timeout: 10000 }, async (t) => {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'loom-source-'));
  const socketPath = path.join(dir, 'ptyd.sock'), sockets = new Set(), requests = [];
  let subscribed;
  const server = net.createServer((socket) => {
    sockets.add(socket); socket.on('close', () => sockets.delete(socket));
    let buffer = Buffer.alloc(0);
    socket.on('data', (bytes) => {
      buffer = Buffer.concat([buffer, bytes]);
      while (buffer.length >= 5 && buffer.length >= buffer.readUInt32BE(1) + 5) {
        const n = buffer.readUInt32BE(1), request = JSON.parse(buffer.subarray(5, n + 5)); buffer = buffer.subarray(n + 5);
        requests.push(request.op);
        if (request.op === 'hello') socket.write(frame({ ok: true, version: 1 }));
        else if (request.op === 'subscribe') { subscribed = socket; socket.write(frame({ ok: true })); }
        else if (request.op === 'list') socket.write(frame({ ok: true, terminals: [{ id: 't1', cwd: '/repo' }] }));
        else if (request.op === 'attach') {
          const output = Buffer.from('a.go:1:2: error: broken\n');
          // Go's omitempty drops "offset": 0 (a fresh terminal), as real ptyd sends it.
          const bytes = Buffer.concat([frame({ ok: true }), frame({ type: 'snapshot', blocks: [{ seq: 1, state: 'done', start: 0, end: output.length, cwd: '/repo', command: 'go test' }] }), frame(output, 'D')]);
          socket.write(bytes.subarray(0, 3)); socket.write(bytes.subarray(3));
        } else assert.fail(`unexpected writable op: ${request.op}`);
      }
    });
  });
  server.listen(socketPath); await once(server, 'listening');
  const source = new PtydCommandSource(socketPath);
  t.after(async () => { source.dispose(); for (const s of sockets) s.destroy(); await new Promise((r) => server.close(r)); await fs.rm(dir, { recursive: true, force: true }); });
  let complete, removed;
  const done = new Promise((r) => { complete = r; }), gone = new Promise((r) => { removed = r; });
  source.start({ onOutput: complete, onRemove: removed, onError: (e) => assert.fail(e.message) });
  const item = await done;
  assert.equal(item.output, 'a.go:1:2: error: broken\n'); assert.equal(item.terminal, 't1');
  subscribed.write(frame({ type: 'removed', id: 't1' }));
  assert.equal(await gone, 't1');
  assert.deepEqual([...new Set(requests)].sort(), ['attach', 'hello', 'list', 'subscribe']);
});
