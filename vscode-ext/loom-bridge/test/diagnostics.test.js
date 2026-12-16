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
const { Diagnostics, resolveRoots } = require('../diagnostics');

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

test('diagnostic-parser handles trailing whitespace on ESLint headers and control chars after CR', () => {
  assert.equal(plainOutput('progress\r\x07'), '');
  assert.equal(plainOutput('progress\r\r'), 'progress');
  assert.equal(plainOutput('a\r\nb\r\n'), 'a\nb\n');
  const eslintOut = '/repo/src/view.js   \n  4:2  error  bad name  no-undef\n';
  const res = parseOutput(eslintOut, '/repo');
  assert.equal(res.length, 1);
  assert.deepEqual(res[0], { path: '/repo/src/view.js', line: 4, column: 2, severity: 'error', message: 'bad name', code: 'no-undef' });
  const compactMixed = 'file.js: LINE 7, COL 3, warning - lowercase\n';
  const res2 = parseOutput(compactMixed, '/repo');
  assert.equal(res2.length, 1);
  assert.equal(res2[0].line, 7);
  assert.equal(res2[0].severity, 'warning');
});

test('Diagnostics skips publish on passing checkCommand without prior errors and preempts stale in-flight accept', async (t) => {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'loom-diag-opt-'));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  const root = path.join(dir, 'repo'); await fs.mkdir(root);
  await fs.writeFile(path.join(root, 'a.go'), 'package a\n');

  let clearCount = 0, setCount = 0;
  const entries = new Map();
  const vscode = {
    workspace: { workspaceFolders: [{ uri: { fsPath: root } }] },
    languages: {
      createDiagnosticCollection: () => ({
        clear: () => { clearCount++; entries.clear(); },
        set: (items) => { setCount++; for (const [u, d] of items) entries.set(u, d); },
        dispose: () => entries.clear(),
      }),
    },
    Range: class { constructor(a, b, c, d) { this.start = { line: a, character: b }; this.end = { line: c, character: d }; } },
    Diagnostic: class { constructor(range, message, severity) { Object.assign(this, { range, message, severity }); } },
    DiagnosticSeverity: { Error: 0, Warning: 1 },
  };
  const diagnostics = new Diagnostics(vscode, { uriFor: (p) => p, log: () => {} });
  t.after(() => diagnostics.dispose());

  // Passing checkCommand with 0 prior errors skips collection.clear()/set().
  await diagnostics.accept({ terminal: 't1', block: { cwd: root, command: 'go test ./...', seq: 1, exit: 0 }, output: 'ok\t./...\n' });
  assert.equal(clearCount, 0);
  assert.equal(setCount, 0);

  // Failing checkCommand publishes; subsequent passing checkCommand clears.
  await diagnostics.accept({ terminal: 't1', block: { cwd: root, command: 'go test ./...', seq: 2, exit: 1 }, output: 'a.go:1:2: error: oops\n' });
  assert.equal(clearCount, 1);
  assert.equal(entries.size, 1);
  await diagnostics.accept({ terminal: 't1', block: { cwd: root, command: 'go test ./...', seq: 3, exit: 0 }, output: 'ok\t./...\n' });
  assert.equal(clearCount, 2);
  assert.equal(entries.size, 0);

  // Concurrent revision preemption: newer passing block invalidates in-flight failing block.
  let releaseRealpath;
  const origRealpath = fs.realpath;
  const slow = new Promise((r) => { releaseRealpath = r; });
  let intercepted = false;
  fs.realpath = async (...args) => {
    if (!intercepted && args[0] === path.join(root, 'a.go')) {
      intercepted = true;
      await slow;
    }
    return origRealpath(...args);
  };
  try {
    const failing = diagnostics.accept({ terminal: 't1', block: { cwd: root, command: 'go test ./...', seq: 4, exit: 1 }, output: 'a.go:1:2: error: stale\n' });
    await new Promise((r) => setImmediate(r));
    await diagnostics.accept({ terminal: 't1', block: { cwd: root, command: 'go test ./...', seq: 5, exit: 0 }, output: 'ok\t./...\n' });
    releaseRealpath();
    await failing;
  } finally {
    fs.realpath = origRealpath;
  }
  assert.equal(entries.size, 0, 'stale failing accept must not overwrite newer passing revision');
});

test('CommandOutput handles multi-block slicing, split UTF-8, >1024-chunk compaction, and split 5-byte channel headers', { timeout: 10000 }, async (t) => {
  // 1. Multi-block replay slicing & split UTF-8 across chunks
  const completed = [];
  const stream = new CommandOutput('term', (v) => completed.push(v));
  const b1 = Buffer.from('你好世界\n');
  const b2 = Buffer.from('🚀ok\n');
  stream.event({
    type: 'snapshot', offset: 10, blocks: [
      { seq: 1, state: 'done', start: 10, end: 10 + b1.length, cwd: '/r' },
      { seq: 2, state: 'done', start: 10 + b1.length, end: 10 + b1.length + b2.length, cwd: '/r' },
    ],
  });
  const combined = Buffer.concat([b1, b2]);
  // Feed 1 byte at a time to split every multi-byte UTF-8 character across chunks.
  for (let i = 0; i < combined.length; i++) stream.data(combined.subarray(i, i + 1));
  assert.equal(completed.length, 2);
  assert.equal(completed[0].output, '你好世界\n');
  assert.equal(completed[1].output, '🚀ok\n');
  assert.equal(stream.doneCount, 0);
  assert.equal(stream.size, 0);

  // 2. >1024-chunk eviction and compaction
  const completed2 = [];
  const stream2 = new CommandOutput('term', (v) => completed2.push(v));
  stream2.event({ type: 'snapshot', offset: 0, blocks: [] });
  stream2.event({ type: 'block', block: { seq: 1, state: 'running', start: 0, cwd: '/r' } });
  const chunk = Buffer.alloc(1024, 65); // 1 KiB
  for (let i = 0; i < 2200; i++) stream2.data(chunk); // > 2 MiB, evicts > 1100 chunks and triggers compaction
  assert.equal(stream2.size, 1024 * 1024);
  assert.ok(stream2.head < 1024, `expected head compacted, got ${stream2.head}`);
  stream2.event({ type: 'block', block: { seq: 1, state: 'done', start: 0, end: 2200 * 1024, cwd: '/r' } });
  assert.equal(completed2.length, 1);
  assert.equal(completed2[0].truncated, true);
  assert.equal(completed2[0].output.length, 1024 * 1024);
  assert.equal(stream2.chunks.length, 0);
  assert.equal(stream2.head, 0);

  // 3. Split 5-byte headers across 1-byte TCP writes & immediate bad-frame rejection
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'loom-hdr-'));
  const socketPath = path.join(dir, 'ptyd.sock');
  const sockets = new Set();
  let mode = 'split';
  const server = net.createServer((socket) => {
    sockets.add(socket); socket.on('close', () => sockets.delete(socket));
    let buffer = Buffer.alloc(0);
    socket.on('data', (bytes) => {
      buffer = Buffer.concat([buffer, bytes]);
      while (buffer.length >= 5 && buffer.length >= buffer.readUInt32BE(1) + 5) {
        const n = buffer.readUInt32BE(1), req = JSON.parse(buffer.subarray(5, n + 5));
        buffer = buffer.subarray(n + 5);
        if (req.op === 'hello') {
          if (mode === 'bad') {
            // Invalid frame kind 'X' with huge payload length: must reject immediately after 5 bytes.
            const badHdr = Buffer.alloc(5);
            badHdr[0] = 88;
            badHdr.writeUInt32BE(99999999, 1);
            socket.write(badHdr.subarray(0, 2));
            socket.write(badHdr.subarray(2));
            return;
          }
          const f = frame({ ok: true, version: 1 });
          for (let i = 0; i < f.length; i++) socket.write(f.subarray(i, i + 1));
        } else if (req.op === 'subscribe') socket.write(frame({ ok: true }));
        else if (req.op === 'list') socket.write(frame({ ok: true, terminals: [{ id: 't1', cwd: '/r' }] }));
        else if (req.op === 'attach') {
          const out = Buffer.from('a.go:1:1: error: split\n');
          const all = Buffer.concat([
            frame({ ok: true }),
            frame({ type: 'snapshot', blocks: [{ seq: 1, state: 'done', start: 0, end: out.length, cwd: '/r', command: 'go test' }] }),
            frame(out, 'D'),
          ]);
          for (let i = 0; i < all.length; i++) socket.write(all.subarray(i, i + 1));
        }
      }
    });
  });
  server.listen(socketPath); await once(server, 'listening');
  t.after(async () => { for (const s of sockets) s.destroy(); await new Promise((r) => server.close(r)); await fs.rm(dir, { recursive: true, force: true }); });

  const src1 = new PtydCommandSource(socketPath);
  t.after(() => src1.dispose());
  const item = await new Promise((resolve, reject) => {
    src1.start({ onOutput: resolve, onRemove: () => {}, onError: reject });
  });
  assert.equal(item.output, 'a.go:1:1: error: split\n');
  src1.dispose();

  mode = 'bad';
  const src2 = new PtydCommandSource(socketPath);
  t.after(() => src2.dispose());
  const err = await new Promise((resolve) => {
    src2.start({ onOutput: () => {}, onRemove: () => {}, onError: resolve });
  });
  assert.match(err.message, /无效的 ptyd 帧/);
});

test('CommandOutput slices partial prefix chunk and PtydCommandSource skips agent terminals until agent-released', async (t) => {
  const completed = [];
  const stream = new CommandOutput('term', (v) => completed.push(v));
  const payload = Buffer.from('a.go:3:4: error: after-prefix\n');
  stream.event({ type: 'snapshot', offset: 10, prefix: 5, blocks: [{ seq: 1, state: 'done', start: 10, end: 10 + payload.length, cwd: '/repo', command: 'go test' }] });
  // Single chunk straddling the 5-byte prefix and the post-prefix payload:
  stream.data(Buffer.concat([Buffer.from('12345'), payload]));
  assert.equal(completed.length, 1);
  assert.equal(completed[0].output, payload.toString('utf8'));

  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'loom-agent-skip-'));
  const socketPath = path.join(dir, 'ptyd.sock');
  const frame = (v) => { const b = Buffer.from(JSON.stringify(v)), h = Buffer.alloc(5); h[0] = 74; h.writeUInt32BE(b.length, 1); return Buffer.concat([h, b]); };
  const data = (s) => { const b = Buffer.from(s), h = Buffer.alloc(5); h[0] = 68; h.writeUInt32BE(b.length, 1); return Buffer.concat([h, b]); };
  const attached = [];
  let subSocket = null;
  let released = false;
  const sockets = new Set();
  const server = net.createServer((s) => {
    sockets.add(s); s.on('close', () => sockets.delete(s));
    let buf = Buffer.alloc(0);
    s.on('data', (chunk) => {
      buf = Buffer.concat([buf, chunk]);
      while (buf.length >= 5) {
        const n = buf.readUInt32BE(1);
        if (buf.length < n + 5) break;
        const req = JSON.parse(buf.subarray(5, n + 5).toString('utf8'));
        buf = buf.subarray(n + 5);
        if (req.op === 'hello') s.write(frame({ ok: true }));
        else if (req.op === 'subscribe') { subSocket = s; s.write(frame({ ok: true })); }
        else if (req.op === 'list') {
          s.write(frame({
            ok: true,
            terminals: [
              { id: 't-agent', agent: released ? undefined : { run: 'r1' } },
              { id: 't-shell' },
            ],
          }));
        } else if (req.op === 'attach') {
          attached.push(req.id);
          s.write(frame({ ok: true }));
          const out = `b.go:1:1: error: ${req.id}\n`;
          s.write(frame({ type: 'snapshot', offset: 0, blocks: [{ seq: 1, state: 'done', start: 0, end: Buffer.byteLength(out), cwd: '/repo', command: 'go test' }] }));
          s.write(data(out));
        }
      }
    });
  });
  server.listen(socketPath); await once(server, 'listening');
  const src = new PtydCommandSource(socketPath);
  t.after(async () => { src.dispose(); for (const s of sockets) s.destroy(); await new Promise((r) => server.close(r)); await fs.rm(dir, { recursive: true, force: true }); });

  const outputs = [];
  let resolveTwo;
  const gotTwo = new Promise((r) => { resolveTwo = r; });
  src.start({
    onOutput: (item) => {
      outputs.push(item.terminal);
      if (outputs.length === 1) {
        assert.deepEqual(attached, ['t-shell'], 'managed agent terminal must not be attached while active');
        released = true;
        subSocket.write(frame({ type: 'agent-released', id: 't-agent' }));
      } else if (outputs.length === 2) {
        resolveTwo();
      }
    },
    onRemove: () => {},
    onError: (e) => assert.fail(e.message),
  });
  await gotTwo;
  assert.deepEqual(outputs, ['t-shell', 't-agent']);
});

test('VSC-04: resolveRoots skips deleted/virtual folders, Diagnostics remaps symlinked/nested roots, preserves internal symlinks, and rejects escapes', async (t) => {
  const dir = await fs.realpath(await fs.mkdtemp(path.join(os.tmpdir(), 'loom-diag-vsc04-')));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));

  const realOuter = path.join(dir, 'real', 'outer');
  const realInner = path.join(realOuter, 'sub', 'inner');
  const realTarget = path.join(realOuter, 'real_pkg');
  const outsideDir = path.join(dir, 'outside');
  await fs.mkdir(realInner, { recursive: true });
  await fs.mkdir(realTarget, { recursive: true });
  await fs.mkdir(outsideDir, { recursive: true });
  await fs.writeFile(path.join(realOuter, 'top.go'), 'package outer\n');
  await fs.writeFile(path.join(realInner, 'deep.go'), 'package inner\n');
  await fs.writeFile(path.join(realTarget, 'in.go'), 'package pkg\n');
  await fs.writeFile(path.join(outsideDir, 'secret.go'), 'package secret\n');

  const linkOuter = path.join(dir, 'ws-outer');
  const linkOuterAlt = path.join(dir, 'ws-outer-alt');
  const linkInner = path.join(dir, 'ws-inner');
  await fs.symlink(realOuter, linkOuter);
  await fs.symlink(realOuter, linkOuterAlt);
  await fs.symlink(realInner, linkInner);
  await fs.symlink(realTarget, path.join(realOuter, 'internal-link'));
  await fs.symlink(outsideDir, path.join(realOuter, 'escape-link'));

  const missingDir = path.join(dir, 'does-not-exist');
  const logs = [];
  const folders = [
    { uri: { scheme: 'vscode-vfs', fsPath: '/vfs/ignored' } },
    { uri: { scheme: 'untitled', fsPath: '/untitled/ignored' } },
    { uri: { scheme: 'file', fsPath: missingDir } },
    { uri: { scheme: 'file', fsPath: linkOuter } },
    { uri: { scheme: 'vscode-remote', fsPath: linkOuterAlt } },
    { uri: { fsPath: linkInner } }, // omitted scheme allowed for test stubs
  ];

  // 1) resolveRoots filters virtual schemes, logs/skips missing roots, resolves valid ones.
  const resolved = await resolveRoots(folders, (m) => logs.push(m));
  assert.deepEqual(resolved, [
    { folderPath: linkOuter, realRoot: realOuter },
    { folderPath: linkOuterAlt, realRoot: realOuter },
    { folderPath: linkInner, realRoot: realInner },
  ]);
  assert.equal(logs.length, 1);
  assert.match(logs[0], /does-not-exist/);

  // Fail-closed when all folders are missing or virtual.
  assert.deepEqual(await resolveRoots([
    { uri: { scheme: 'vscode-vfs', fsPath: '/vfs/x' } },
    { uri: { scheme: 'file', fsPath: missingDir } },
  ]), []);

  // 2) Diagnostics.accept with mixed deleted/virtual/symlinked/nested folders.
  const vscode = fakeVSCode(linkOuter);
  vscode.workspace.workspaceFolders = folders;
  const diag = new Diagnostics(vscode, { uriFor: (p) => p, log: (m) => logs.push(m) });
  t.after(() => diag.dispose());

  const output = [
    // Canonical realpath under outer -> remapped to first matching symlink folder (linkOuter).
    `${path.join(realOuter, 'top.go')}:4:2: error: canonical top`,
    // Canonical realpath under nested inner -> deepest match wins (linkInner, not linkOuter).
    `${path.join(realInner, 'deep.go')}:8:1: error: nested deep`,
    // Raw path already under second symlink alias (linkOuterAlt) -> tie-breaker keeps linkOuterAlt.
    `${path.join(linkOuterAlt, 'top.go')}:9:3: warning: alt alias`,
    // Internal symlink within linkOuter -> preserved, not rewritten to real_pkg.
    `${path.join(linkOuter, 'internal-link', 'in.go')}:2:1: error: internal link`,
    // Symlink escape pointing outside all roots -> rejected.
    `${path.join(linkOuter, 'escape-link', 'secret.go')}:1:1: error: escape`,
  ].join('\n');

  await diag.accept({ terminal: 't1', block: { cwd: realOuter, command: 'go test ./...', seq: 7 }, output });

  assert.equal(vscode.entries.has(path.join(linkOuter, 'top.go')), true, 'canonical realpath remapped to linkOuter');
  assert.equal(vscode.entries.has(path.join(realOuter, 'top.go')), false, 'raw realpath not published');
  assert.equal(vscode.entries.has(path.join(linkInner, 'deep.go')), true, 'nested root deepest match remapped to linkInner');
  assert.equal(vscode.entries.has(path.join(linkOuter, 'sub', 'inner', 'deep.go')), false, 'outer root does not shadow nested inner root');
  assert.equal(vscode.entries.has(path.join(linkOuterAlt, 'top.go')), true, 'tie-breaker keeps matching folderPath linkOuterAlt');
  assert.equal(vscode.entries.has(path.join(linkOuter, 'internal-link', 'in.go')), true, 'internal symlink preserved');
  assert.equal(vscode.entries.has(path.join(linkOuter, 'real_pkg', 'in.go')), false, 'internal symlink not collapsed');
  assert.equal(vscode.entries.has(path.join(linkOuter, 'escape-link', 'secret.go')), false, 'symlink escape rejected');
  assert.equal(vscode.entries.has(path.join(outsideDir, 'secret.go')), false, 'escape target rejected');
  assert.equal(vscode.entries.size, 4);

  // originOf aligns with the remapped workspace URIs.
  assert.deepEqual(diag.originOf(path.join(linkOuter, 'top.go'), 4, 'canonical top'), { terminal: 't1', seq: 7, command: 'go test ./...' });
  assert.deepEqual(diag.originOf(path.join(linkInner, 'deep.go'), 8, 'nested deep'), { terminal: 't1', seq: 7, command: 'go test ./...' });
  assert.deepEqual(diag.originOf(path.join(linkOuter, 'internal-link', 'in.go'), 2, 'internal link'), { terminal: 't1', seq: 7, command: 'go test ./...' });
  assert.equal(diag.originOf(path.join(realOuter, 'top.go'), 4, 'canonical top'), null);
});

async function waitUntil(fn, timeoutMs = 6000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (fn()) return;
    await new Promise((r) => setTimeout(r, 25));
  }
  assert.fail('timed out waiting for condition');
}

test('PtydCommandSource reconciles dead terminals after subscribe disconnect/restart while preserving surviving ones', { timeout: 10000 }, async (t) => {
  const dir = await fs.realpath(await fs.mkdtemp(path.join(os.tmpdir(), 'loom-diag-reconcile-')));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  const root = path.join(dir, 'repo');
  await fs.mkdir(root);
  const goneFile = path.join(root, 'gone.go');
  const aliveFile = path.join(root, 'alive.go');
  await fs.writeFile(goneFile, 'package r\n');
  await fs.writeFile(aliveFile, 'package r\n');

  const socketPath = path.join(dir, 'ptyd.sock');
  const sockets = new Set();
  let subSocket = null;
  let survivorReattached = false;
  let phase = 1; // 1: both live with errors, 2: t-gone exited & t-alive has empty replay, 3: all gone
  let listCount = 0;

  const server = net.createServer((socket) => {
    sockets.add(socket); socket.on('close', () => sockets.delete(socket));
    let buffer = Buffer.alloc(0);
    socket.on('data', (bytes) => {
      buffer = Buffer.concat([buffer, bytes]);
      while (buffer.length >= 5 && buffer.length >= buffer.readUInt32BE(1) + 5) {
        const n = buffer.readUInt32BE(1), req = JSON.parse(buffer.subarray(5, n + 5));
        buffer = buffer.subarray(n + 5);
        if (req.op === 'hello') socket.write(frame({ ok: true, version: 1 }));
        else if (req.op === 'subscribe') { subSocket = socket; socket.write(frame({ ok: true })); }
        else if (req.op === 'list') {
          listCount++;
          const terminals = phase === 1
            ? [{ id: 't-gone', cwd: root }, { id: 't-alive', cwd: root }]
            : phase === 2
              ? [{ id: 't-alive', cwd: root }]
              : [];
          socket.write(frame({ ok: true, terminals }));
        } else if (req.op === 'attach') {
          socket.write(frame({ ok: true }));
          if (phase === 1) {
            const out = Buffer.from(req.id === 't-gone' ? 'gone.go:1:1: error: gone err\n' : 'alive.go:2:1: error: alive err\n');
            socket.write(frame({ type: 'snapshot', offset: 0, blocks: [{ seq: 1, state: 'done', start: 0, end: out.length, cwd: root, command: 'go test' }] }));
            socket.write(frame(out, 'D'));
          } else {
            // The next restart must wait through the empty replay, not just
            // the list response. Otherwise it can cut off the hello write.
            assert.equal(req.id, 't-alive');
            socket.write(frame({ type: 'snapshot', offset: 0, blocks: [] }), () => { survivorReattached = true; });
          }
        }
      }
    });
  });
  server.listen(socketPath); await once(server, 'listening');

  const vscode = fakeVSCode(root);
  const source = new PtydCommandSource(socketPath);
  const diagnostics = new Diagnostics(vscode, { uriFor: (p) => p, log: () => {} }, source);
  t.after(async () => { diagnostics.dispose(); for (const s of sockets) s.destroy(); await new Promise((r) => server.close(r)); });

  await waitUntil(() => vscode.entries.has(goneFile) && vscode.entries.has(aliveFile));
  assert.equal(diagnostics.results.size, 2);
  assert.equal(diagnostics.origins.size, 2);

  // Drop subscribe socket while t-gone exits and t-alive survives without replay.
  phase = 2;
  const listsBeforeDrop = listCount;
  subSocket.destroy();
  await waitUntil(() => listCount > listsBeforeDrop && survivorReattached && !vscode.entries.has(goneFile));
  assert.equal(vscode.entries.has(goneFile), false, 'dead terminal diagnostics must be removed after reconnect');
  assert.equal(diagnostics.results.has('t-gone'), false);
  assert.equal(diagnostics.origins.has('t-gone'), false);
  assert.equal(vscode.entries.has(aliveFile), true, 'surviving terminal diagnostics must be preserved across reconnect');
  assert.equal(diagnostics.results.has('t-alive'), true);

  // Full ptyd restart where no pre-restart terminals remain.
  phase = 3;
  const listsBeforeRestart = listCount;
  subSocket.destroy();
  await waitUntil(() => listCount > listsBeforeRestart && vscode.entries.size === 0);
  assert.equal(diagnostics.results.size, 0);
  assert.equal(diagnostics.origins.size, 0);
});

test('PtydCommandSource reconciles dead terminal after attach socket closes without a removed event', { timeout: 10000 }, async (t) => {
  const dir = await fs.realpath(await fs.mkdtemp(path.join(os.tmpdir(), 'loom-diag-attach-drop-')));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  const root = path.join(dir, 'repo');
  await fs.mkdir(root);
  const dropFile = path.join(root, 'drop.go');
  await fs.writeFile(dropFile, 'package r\n');

  const socketPath = path.join(dir, 'ptyd.sock');
  const sockets = new Set();
  let attachSocket = null;
  let alive = true;

  const server = net.createServer((socket) => {
    sockets.add(socket); socket.on('close', () => sockets.delete(socket));
    let buffer = Buffer.alloc(0);
    socket.on('data', (bytes) => {
      buffer = Buffer.concat([buffer, bytes]);
      while (buffer.length >= 5 && buffer.length >= buffer.readUInt32BE(1) + 5) {
        const n = buffer.readUInt32BE(1), req = JSON.parse(buffer.subarray(5, n + 5));
        buffer = buffer.subarray(n + 5);
        if (req.op === 'hello') socket.write(frame({ ok: true, version: 1 }));
        else if (req.op === 'subscribe') socket.write(frame({ ok: true }));
        else if (req.op === 'list') socket.write(frame({ ok: true, terminals: alive ? [{ id: 't-drop', cwd: root }] : [] }));
        else if (req.op === 'attach') {
          attachSocket = socket;
          socket.write(frame({ ok: true }));
          const out = Buffer.from('drop.go:1:1: error: dropped err\n');
          socket.write(frame({ type: 'snapshot', offset: 0, blocks: [{ seq: 1, state: 'done', start: 0, end: out.length, cwd: root, command: 'go test' }] }));
          socket.write(frame(out, 'D'));
        }
      }
    });
  });
  server.listen(socketPath); await once(server, 'listening');

  const vscode = fakeVSCode(root);
  const source = new PtydCommandSource(socketPath);
  const diagnostics = new Diagnostics(vscode, { uriFor: (p) => p, log: () => {} }, source);
  t.after(async () => { diagnostics.dispose(); for (const s of sockets) s.destroy(); await new Promise((r) => server.close(r)); });

  await waitUntil(() => vscode.entries.has(dropFile));
  assert.equal(diagnostics.results.has('t-drop'), true);

  // Terminal exits and attach socket closes without emitting a subscribe 'removed' event.
  alive = false;
  attachSocket.destroy();
  await waitUntil(() => vscode.entries.size === 0);
  assert.equal(diagnostics.results.size, 0);
  assert.equal(diagnostics.origins.size, 0);
});
