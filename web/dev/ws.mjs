// Minimal RFC 6455 WebSocket server side for the Loom dev mock (Node 22, no deps).
// Handles the HTTP upgrade handshake, masked client frames, fragmentation,
// ping/pong and close. Server frames are never masked.
import { createHash } from 'node:crypto';
import { EventEmitter } from 'node:events';

const GUID = '258EAFA5-E914-47DA-95CA-C5AB0DC85B11';
const MAX_MESSAGE = 16 << 20;

export function acceptUpgrade(req, socket, head) {
  const key = req.headers['sec-websocket-key'];
  if (req.headers.upgrade?.toLowerCase() !== 'websocket' || !key || req.headers['sec-websocket-version'] !== '13') {
    socket.end('HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n');
    return null;
  }
  const accept = createHash('sha1').update(key + GUID).digest('base64');
  socket.write('HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n' +
    `Sec-WebSocket-Accept: ${accept}\r\n\r\n`);
  socket.setNoDelay(true);
  const conn = new WSConn(socket);
  if (head?.length) conn._feed(head);
  return conn;
}

export function rejectUpgrade(socket, status, message) {
  const body = JSON.stringify({ error: message });
  socket.end(`HTTP/1.1 ${status} ${status === 401 ? 'Unauthorized' : status === 403 ? 'Forbidden' : 'Error'}\r\n` +
    `Content-Type: application/json\r\nContent-Length: ${Buffer.byteLength(body)}\r\nConnection: close\r\n\r\n${body}`);
}

class WSConn extends EventEmitter {
  constructor(socket) {
    super();
    this.socket = socket;
    this.buf = Buffer.alloc(0);
    this.frag = null; // {opcode, parts, size}
    this.open = true;
    socket.on('data', (d) => this._feed(d));
    socket.on('close', () => this._closed());
    socket.on('error', () => this._closed());
  }

  _closed() {
    if (!this.open) return;
    this.open = false;
    this.emit('close');
  }

  _feed(data) {
    this.buf = this.buf.length ? Buffer.concat([this.buf, data]) : data;
    for (;;) {
      if (this.buf.length < 2) return;
      const b0 = this.buf[0], b1 = this.buf[1];
      const fin = (b0 & 0x80) !== 0;
      const opcode = b0 & 0x0f;
      const masked = (b1 & 0x80) !== 0;
      let len = b1 & 0x7f;
      let off = 2;
      if (len === 126) {
        if (this.buf.length < 4) return;
        len = this.buf.readUInt16BE(2); off = 4;
      } else if (len === 127) {
        if (this.buf.length < 10) return;
        const big = this.buf.readBigUInt64BE(2);
        if (big > BigInt(MAX_MESSAGE)) return this._fail(1009);
        len = Number(big); off = 10;
      }
      if (!masked) return this._fail(1002); // clients must mask
      if (len > MAX_MESSAGE) return this._fail(1009);
      if (this.buf.length < off + 4 + len) return;
      const mask = this.buf.subarray(off, off + 4);
      const payload = Buffer.from(this.buf.subarray(off + 4, off + 4 + len));
      for (let i = 0; i < payload.length; i++) payload[i] ^= mask[i & 3];
      this.buf = this.buf.subarray(off + 4 + len);
      this._frame(fin, opcode, payload);
      if (!this.open) return;
    }
  }

  _frame(fin, opcode, payload) {
    if (opcode >= 0x8) {
      if (opcode === 0x8) { this._sendFrame(0x8, payload.subarray(0, 2)); this.socket.end(); this._closed(); }
      else if (opcode === 0x9) this._sendFrame(0xA, payload);
      return;
    }
    if (opcode === 0x0) {
      if (!this.frag) return this._fail(1002);
      this.frag.parts.push(payload);
      this.frag.size += payload.length;
      if (this.frag.size > MAX_MESSAGE) return this._fail(1009);
      if (fin) { const f = this.frag; this.frag = null; this._deliver(f.opcode, Buffer.concat(f.parts)); }
      return;
    }
    if (this.frag) return this._fail(1002);
    if (!fin) { this.frag = { opcode, parts: [payload], size: payload.length }; return; }
    this._deliver(opcode, payload);
  }

  _deliver(opcode, data) {
    if (opcode === 0x1) this.emit('text', data.toString('utf8'));
    else if (opcode === 0x2) this.emit('binary', data);
  }

  _fail(code) {
    const b = Buffer.alloc(2); b.writeUInt16BE(code);
    this._sendFrame(0x8, b);
    this.socket.destroy();
    this._closed();
  }

  _sendFrame(opcode, payload) {
    if (this.socket.destroyed) return;
    const len = payload.length;
    let header;
    if (len < 126) { header = Buffer.from([0x80 | opcode, len]); }
    else if (len < 65536) { header = Buffer.alloc(4); header[0] = 0x80 | opcode; header[1] = 126; header.writeUInt16BE(len, 2); }
    else { header = Buffer.alloc(10); header[0] = 0x80 | opcode; header[1] = 127; header.writeBigUInt64BE(BigInt(len), 2); }
    this.socket.write(Buffer.concat([header, payload]));
  }

  sendText(s) { if (this.open) this._sendFrame(0x1, Buffer.from(s, 'utf8')); }
  sendJSON(o) { this.sendText(JSON.stringify(o)); }
  sendBinary(b) { if (this.open) this._sendFrame(0x2, Buffer.isBuffer(b) ? b : Buffer.from(b)); }
  close(code = 1000) {
    if (!this.open) return;
    const b = Buffer.alloc(2); b.writeUInt16BE(code);
    this._sendFrame(0x8, b);
    this.socket.end();
    this._closed();
  }
}
