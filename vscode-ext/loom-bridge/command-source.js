'use strict';

const net = require('net');
const MAX_FRAME = 4 * 1024 * 1024;
const REPLAY = 1024 * 1024; // ptyd's replay window

// The f-cmdblocks interface is ptyd v1: snapshot {offset,prefix,blocks},
// {type:'block',block:{seq,state,start,end,cwd,command,...}}, raw byte frames.
// This adapter owns only byte slicing. No OSC parsing or command execution.
class CommandOutput {
  constructor(terminal, complete) {
    this.terminal = terminal;
    this.complete = complete;
    this.reset();
  }
  reset() {
    this.offset = null; this.prefix = 0; this.chunks = []; this.size = 0;
    this.blocks = new Map(); this.last = 0;
  }
  event(event) {
    if (event.type === 'gap') { this.reset(); return; }
    if (event.type === 'snapshot') {
      // ptyd encodes offset and prefix with omitempty: a terminal whose
      // replay still starts at stream offset 0 sends no "offset" at all.
      this.reset(); this.offset = event.offset || 0; this.prefix = event.prefix || 0;
      if (!Number.isSafeInteger(this.offset) || this.offset < 0) { this.offset = null; return; }
      for (const b of event.blocks || []) if (b.state !== 'prompt') this.blocks.set(b.seq, b);
    } else if (event.type === 'block' && event.block && event.block.state !== 'prompt') {
      this.blocks.set(event.block.seq, event.block);
    }
    this.flush();
  }
  data(bytes) {
    if (this.prefix) { this.prefix -= bytes.length; return; }
    if (this.offset === null) return;
    this.offset += bytes.length;
    // Other terminals may cd into this window's roots later. Observe their
    // marks, but do not retain idle prompts or output without a command block.
    if (!this.blocks.size) return;
    this.chunks.push(bytes); this.size += bytes.length;
    while (this.size > REPLAY && this.chunks.length) {
      const first = this.chunks[0], drop = Math.min(this.size - REPLAY, first.length);
      if (drop === first.length) this.chunks.shift();
      else this.chunks[0] = first.subarray(drop);
      this.size -= drop;
    }
    this.flush();
  }
  flush() {
    if (this.offset === null) return;
    for (const [seq, b] of this.blocks) {
      if (seq <= this.last) { this.blocks.delete(seq); continue; }
      if (b.state !== 'done' || !Number.isSafeInteger(b.start) || !Number.isSafeInteger(b.end) || b.end > this.offset) continue;
      const start = this.offset - this.size;
      if (b.end >= start && b.end >= b.start) {
        const output = Buffer.concat(this.chunks, this.size).subarray(Math.max(0, b.start - start), b.end - start).toString('utf8');
        this.complete({ terminal: this.terminal, block: b, output, truncated: b.start < start });
      }
      this.last = seq; this.blocks.delete(seq);
    }
    if (!this.blocks.size) { this.chunks = []; this.size = 0; }
  }
}

// Read-only connection to ptyd. Only hello/list/subscribe/attach are sent.
function channel(socketPath, request, receive, closed) {
  const socket = net.createConnection(socketPath);
  let buffer = Buffer.alloc(0), stage = 0;
  const send = (value) => {
    const body = Buffer.from(JSON.stringify(value)), header = Buffer.alloc(5);
    header[0] = 74; header.writeUInt32BE(body.length, 1);
    socket.write(Buffer.concat([header, body]));
  };
  const timer = setTimeout(() => socket.destroy(new Error('ptyd 没有响应')), 10000);
  socket.on('connect', () => send({ op: 'hello', version: 1 }));
  socket.on('data', (data) => {
    buffer = buffer.length ? Buffer.concat([buffer, data]) : data;
    try {
      while (buffer.length >= 5) {
        const n = buffer.readUInt32BE(1), kind = buffer[0];
        if (n > MAX_FRAME || (kind !== 74 && kind !== 68)) throw new Error('无效的 ptyd 帧');
        if (buffer.length < n + 5) break;
        const payload = buffer.subarray(5, n + 5); buffer = buffer.subarray(n + 5);
        const event = kind === 74 ? JSON.parse(payload.toString('utf8')) : null;
        if (stage < 2) {
          if (!event?.ok) throw new Error(event?.error || 'ptyd 握手失败');
          if (stage++ === 0) send(request);
          else { clearTimeout(timer); receive(null, event); }
        } else receive(kind === 68 ? payload : null, event);
      }
    } catch (error) { socket.destroy(error); }
  });
  let failure;
  socket.on('error', (error) => { failure = error; });
  socket.on('close', () => { clearTimeout(timer); closed(failure); });
  return socket;
}

// Source contract: start({onOutput,onRemove,onError}), dispose(). Consumers
// can inject a source of completed blocks without depending on ptyd's types.
class PtydCommandSource {
  constructor(socketPath) {
    this.socketPath = socketPath;
    this.sockets = new Set(); this.terminals = new Map(); this.timers = new Set();
    this.stopped = false; this.delay = 500;
  }
  start(handlers) { this.handlers = handlers; this.subscribe(); }
  later(fn, delay) {
    const t = setTimeout(() => { this.timers.delete(t); if (!this.stopped) fn(); }, delay);
    this.timers.add(t);
  }
  open(request, receive, closed = () => {}) {
    const socket = channel(this.socketPath, request, receive, (error) => {
      this.sockets.delete(socket);
      if (!this.stopped) closed(error);
    });
    this.sockets.add(socket); return socket;
  }
  subscribe() {
    let ready = false;
    this.open({ op: 'subscribe' }, (_, event) => {
      if (!ready) { ready = true; this.connected = true; this.delay = 500; this.list(); return; }
      if (event.type === 'created') this.list();
      if (event.type === 'removed') {
        const old = this.terminals.get(event.id);
        this.terminals.delete(event.id); old?.destroy();
        this.handlers.onRemove(event.id);
      }
    }, (error) => {
      this.connected = false;
      if (error) this.handlers.onError(error);
      for (const s of this.sockets) s.destroy();
      this.terminals.clear();
      this.later(() => this.subscribe(), this.delay);
      this.delay = Math.min(10000, this.delay * 2);
    });
  }
  list() {
    const socket = this.open({ op: 'list' }, (_, event) => {
      const ids = new Set((event.terminals || []).map((t) => t.id));
      for (const [id, old] of this.terminals) if (!ids.has(id)) {
        this.terminals.delete(id); old.destroy(); this.handlers.onRemove(id);
      }
      for (const info of event.terminals || []) {
        if (!this.terminals.has(info.id)) this.attach(info);
      }
      socket.destroy();
    }, (error) => { if (error) this.handlers.onError(error); });
  }
  attach(info) {
    const output = new CommandOutput(info.id, this.handlers.onOutput);
    const socket = this.open({ op: 'attach', id: info.id }, (data, event) => {
      if (data) output.data(data); else if (event?.type) output.event(event);
    }, (error) => {
      if (this.terminals.get(info.id) !== socket) return;
      this.terminals.delete(info.id);
      if (error) this.handlers.onError(error);
      if (this.connected) this.later(() => this.list(), 1000);
    });
    this.terminals.set(info.id, socket);
  }
  dispose() {
    this.stopped = true;
    for (const timer of this.timers) clearTimeout(timer);
    for (const socket of this.sockets) socket.destroy();
    this.sockets.clear(); this.terminals.clear(); this.timers.clear();
  }
}

module.exports = { CommandOutput, PtydCommandSource };
