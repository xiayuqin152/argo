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
    this.offset = null; this.prefix = 0; this.chunks = []; this.head = 0; this.size = 0;
    this.blocks = new Map(); this.doneCount = 0; this.last = 0;
  }
  setBlock(b) {
    const prev = this.blocks.get(b.seq);
    if (prev && prev.state === 'done') this.doneCount--;
    this.blocks.set(b.seq, b);
    if (b.state === 'done') this.doneCount++;
  }
  deleteBlock(seq) {
    const prev = this.blocks.get(seq);
    if (!prev) return;
    if (prev.state === 'done') this.doneCount--;
    this.blocks.delete(seq);
  }
  event(event) {
    if (event.type === 'gap') { this.reset(); return; }
    if (event.type === 'snapshot') {
      // ptyd encodes offset and prefix with omitempty: a terminal whose
      // replay still starts at stream offset 0 sends no "offset" at all.
      this.reset(); this.offset = event.offset || 0; this.prefix = event.prefix || 0;
      if (!Number.isSafeInteger(this.offset) || this.offset < 0) { this.offset = null; return; }
      for (const b of event.blocks || []) if (b.state !== 'prompt') this.setBlock(b);
    } else if (event.type === 'block' && event.block && event.block.state !== 'prompt') {
      this.setBlock(event.block);
    }
    this.flush();
  }
  data(bytes) {
    if (!bytes.length) return;
    if (this.prefix > 0) {
      if (bytes.length <= this.prefix) { this.prefix -= bytes.length; return; }
      bytes = bytes.subarray(this.prefix);
      this.prefix = 0;
    }
    if (this.offset === null) return;
    this.offset += bytes.length;
    // Other terminals may cd into this window's roots later. Observe their
    // marks, but do not retain idle prompts or output without a command block.
    if (!this.blocks.size) return;
    this.chunks.push(bytes); this.size += bytes.length;
    while (this.size > REPLAY && this.head < this.chunks.length) {
      const first = this.chunks[this.head], drop = Math.min(this.size - REPLAY, first.length);
      if (drop === first.length) this.chunks[this.head++] = undefined;
      else this.chunks[this.head] = first.subarray(drop);
      this.size -= drop;
    }
    if (this.head === this.chunks.length) {
      this.chunks = []; this.head = 0;
    } else if (this.head >= 1024 && this.head * 2 >= this.chunks.length) {
      this.chunks = this.chunks.slice(this.head);
      this.head = 0;
    }
    if (this.doneCount > 0) this.flush();
  }
  slice(from, to) {
    if (to <= from) return '';
    let pos = 0, single = null, parts = null;
    for (let i = this.head; i < this.chunks.length && pos < to; i++) {
      const c = this.chunks[i];
      const next = pos + c.length;
      if (next > from) {
        const s = from > pos ? from - pos : 0;
        const e = to < next ? to - pos : c.length;
        const piece = s === 0 && e === c.length ? c : c.subarray(s, e);
        if (single === null && parts === null) single = piece;
        else {
          if (parts === null) { parts = [single]; single = null; }
          parts.push(piece);
        }
      }
      pos = next;
    }
    if (parts) return Buffer.concat(parts, to - from).toString('utf8');
    return single ? single.toString('utf8') : '';
  }
  flush() {
    if (this.offset === null) return;
    for (const [seq, b] of this.blocks) {
      if (seq <= this.last) { this.deleteBlock(seq); continue; }
      if (b.state !== 'done' || !Number.isSafeInteger(b.start) || !Number.isSafeInteger(b.end) || b.end > this.offset) continue;
      const start = this.offset - this.size;
      if (b.end >= start && b.end >= b.start) {
        const output = this.slice(Math.max(0, b.start - start), b.end - start);
        this.complete({ terminal: this.terminal, block: b, output, truncated: b.start < start });
      }
      this.last = seq; this.deleteBlock(seq);
    }
    if (!this.blocks.size) { this.chunks = []; this.head = 0; this.size = 0; }
  }
}

// Read-only connection to ptyd. Only hello/list/subscribe/attach are sent.
function channel(socketPath, request, receive, closed) {
  const socket = net.createConnection(socketPath);
  let chunks = [], head = 0, offset = 0, totalLen = 0, stage = 0;
  const hdr = Buffer.allocUnsafe(5);
  const compact = () => {
    if (head === chunks.length) {
      chunks = []; head = 0; offset = 0;
    } else if (head >= 64 && head * 2 >= chunks.length) {
      chunks = chunks.slice(head);
      head = 0;
    }
  };
  const peekHeader = () => {
    const first = chunks[head];
    if (first.length - offset >= 5) {
      return { kind: first[offset], n: first.readUInt32BE(offset + 1) };
    }
    let copied = 0, i = head, off = offset;
    while (copied < 5) {
      const c = chunks[i];
      const avail = c.length - off;
      const need = Math.min(5 - copied, avail);
      c.copy(hdr, copied, off, off + need);
      copied += need;
      i++;
      off = 0;
    }
    return { kind: hdr[0], n: hdr.readUInt32BE(1) };
  };
  const skip = (len) => {
    let rem = len;
    totalLen -= len;
    while (rem > 0) {
      const first = chunks[head];
      const avail = first.length - offset;
      if (rem < avail) {
        offset += rem;
        rem = 0;
      } else {
        rem -= avail;
        chunks[head++] = undefined;
        offset = 0;
      }
    }
    compact();
  };
  const take = (len, detach) => {
    if (len === 0) return Buffer.alloc(0);
    const first = chunks[head];
    const avail = first.length - offset;
    if (avail >= len) {
      let out = first.subarray(offset, offset + len);
      if (detach && len * 4 < first.buffer.byteLength && first.buffer.byteLength > 8192) {
        out = Buffer.from(out);
      }
      totalLen -= len;
      if (avail === len) {
        chunks[head++] = undefined;
        offset = 0;
        compact();
      } else {
        offset += len;
      }
      return out;
    }
    const out = Buffer.allocUnsafe(len);
    let copied = 0;
    totalLen -= len;
    while (copied < len) {
      const c = chunks[head];
      const cAvail = c.length - offset;
      const need = Math.min(len - copied, cAvail);
      c.copy(out, copied, offset, offset + need);
      copied += need;
      if (need === cAvail) {
        chunks[head++] = undefined;
        offset = 0;
      } else {
        offset += need;
      }
    }
    compact();
    return out;
  };
  const send = (value) => {
    const body = Buffer.from(JSON.stringify(value)), header = Buffer.alloc(5);
    header[0] = 74; header.writeUInt32BE(body.length, 1);
    socket.write(Buffer.concat([header, body]));
  };
  const timer = setTimeout(() => socket.destroy(new Error('ptyd 没有响应')), 10000);
  socket.on('connect', () => send({ op: 'hello', version: 1 }));
  socket.on('data', (data) => {
    if (!data.length) return;
    chunks.push(data);
    totalLen += data.length;
    try {
      while (totalLen >= 5) {
        const { kind, n } = peekHeader();
        if (n > MAX_FRAME || (kind !== 74 && kind !== 68)) throw new Error('无效的 ptyd 帧');
        if (totalLen < n + 5) break;
        skip(5);
        const payload = take(n, kind === 68);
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
  socket.on('close', () => {
    clearTimeout(timer);
    chunks = []; head = 0; offset = 0; totalLen = 0;
    closed(failure);
  });
  return socket;
}

// Source contract: start({onOutput,onRemove,onError}), dispose(). Consumers
// can inject a source of completed blocks without depending on ptyd's types.
class PtydCommandSource {
  constructor(socketPath) {
    this.socketPath = socketPath;
    this.sockets = new Set(); this.terminals = new Map(); this.known = new Set(); this.timers = new Set();
    this.stopped = false; this.delay = 500;
    this.listing = false; this.listPending = false;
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
      if (event.type === 'created' || event.type === 'agent-released') this.list();
      if (event.type === 'removed') {
        const old = this.terminals.get(event.id);
        this.terminals.delete(event.id); this.known.delete(event.id); old?.destroy();
        this.handlers.onRemove(event.id);
      }
    }, (error) => {
      this.connected = false;
      this.listing = false; this.listPending = false;
      if (error) this.handlers.onError(error);
      for (const s of this.sockets) s.destroy();
      this.terminals.clear();
      this.later(() => this.subscribe(), this.delay);
      this.delay = Math.min(10000, this.delay * 2);
    });
  }
  list() {
    if (this.stopped) return;
    if (this.listing) { this.listPending = true; return; }
    this.listing = true;
    const finishList = () => {
      this.listing = false;
      if (this.listPending && this.connected && !this.stopped) {
        this.listPending = false;
        this.list();
      }
    };
    const socket = this.open({ op: 'list' }, (_, event) => {
      const eligible = (event.terminals || []).filter((t) => !t.agent);
      const ids = new Set(eligible.map((t) => t.id));
      for (const id of [...this.known]) if (!ids.has(id)) {
        const old = this.terminals.get(id);
        this.terminals.delete(id); this.known.delete(id); old?.destroy();
        this.handlers.onRemove(id);
      }
      for (const info of eligible) {
        if (!this.stopped && !this.terminals.has(info.id)) this.attach(info);
      }
      socket.destroy();
    }, (error) => {
      finishList();
      if (error) this.handlers.onError(error);
    });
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
    this.known.add(info.id);
  }
  dispose() {
    this.stopped = true;
    for (const timer of this.timers) clearTimeout(timer);
    for (const socket of this.sockets) socket.destroy();
    this.sockets.clear(); this.terminals.clear(); this.known.clear(); this.timers.clear();
  }
}

module.exports = { CommandOutput, PtydCommandSource };
