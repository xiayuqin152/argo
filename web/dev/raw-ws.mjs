// Minimal test-only WebSocket client with custom handshake headers. The
// production client uses browser WebSocket; this lets a Node test exercise the
// real loomd HTTP/events path with Bearer auth without the protocol mock.
import net from 'node:net';
import crypto from 'node:crypto';

export class RawWebSocket {
  constructor(url, { headers = {}, transform = null } = {}) {
    this.url = url;
    this.headers = headers;
    this.transform = transform;
    this.readyState = 0;
    this.buffer = Buffer.alloc(0);
    this.handshake = false;
    this.parts = [];
    this.sock = null;
    this._connect();
  }
  _connect() {
    const u = new URL(this.url);
    const key = crypto.randomBytes(16).toString('base64');
    const host = u.host;
    const lines = [
      `GET ${u.pathname}${u.search} HTTP/1.1`,
      `Host: ${host}`,
      'Upgrade: websocket',
      'Connection: Upgrade',
      `Sec-WebSocket-Key: ${key}`,
      'Sec-WebSocket-Version: 13',
    ];
    for (const [k, v] of Object.entries(this.headers)) lines.push(`${k}: ${v}`);
    lines.push('', '');
    this.sock = net.connect(Number(u.port || 80), u.hostname);
    this.sock.on('data', (d) => this._data(d));
    this.sock.on('error', () => this._close());
    this.sock.on('close', () => this._close());
    this.sock.write(lines.join('\r\n'));
  }
  _data(chunk) {
    this.buffer = Buffer.concat([this.buffer, chunk]);
    if (!this.handshake) {
      const end = this.buffer.indexOf('\r\n\r\n');
      if (end < 0) return;
      const head = this.buffer.subarray(0, end).toString('latin1');
      if (!/^HTTP\/1\.1 101\b/.test(head)) {
        this._close();
        return;
      }
      this.buffer = this.buffer.subarray(end + 4);
      this.handshake = true;
      this.readyState = 1;
      this.onopen?.();
    }
    this._frames();
  }
  _frames() {
    for (;;) {
      if (this.buffer.length < 2) return;
      const b1 = this.buffer[0], b2 = this.buffer[1];
      const fin = !!(b1 & 0x80), opcode = b1 & 0x0f, masked = !!(b2 & 0x80);
      let len = b2 & 0x7f, off = 2;
      if (len === 126) { if (this.buffer.length < 4) return; len = this.buffer.readUInt16BE(2); off = 4; }
      else if (len === 127) { if (this.buffer.length < 10) return; len = Number(this.buffer.readBigUInt64BE(2)); off = 10; }
      if (masked) {
        if (this.buffer.length < off + 4 + len) return;
        off += 4;
      }
      if (this.buffer.length < off + len) return;
      const payload = Buffer.from(this.buffer.subarray(off, off + len));
      this.buffer = this.buffer.subarray(off + len);
      if (opcode === 8) { this._close(); return; }
      if (opcode === 9) { this._sendFrame(payload, 10); continue; }
      if (opcode === 10) continue;
      if (opcode === 1 || opcode === 2 || opcode === 0) {
        if (opcode !== 0) this.messageOpcode = opcode;
        this.parts.push(payload);
        if (fin) {
          const message = Buffer.concat(this.parts);
          this.parts = [];
          if (this.messageOpcode === 2) this.onbinary?.(message);
          else {
            let text = message.toString('utf8');
            if (this.transform) text = this.transform(text);
            this.onmessage?.({ data: text });
          }
        }
      }
    }
  }
  _sendFrame(payload, opcode) {
    if (!this.sock || this.readyState !== 1) return;
    const mask = crypto.randomBytes(4);
    let head;
    if (payload.length < 126) { head = Buffer.from([0x80 | opcode, 0x80 | payload.length]); }
    else if (payload.length < 65536) { head = Buffer.alloc(4); head[0] = 0x80 | opcode; head[1] = 0x80 | 126; head.writeUInt16BE(payload.length, 2); }
    else { head = Buffer.alloc(10); head[0] = 0x80 | opcode; head[1] = 0x80 | 127; head.writeBigUInt64BE(BigInt(payload.length), 2); }
    const masked = Buffer.alloc(payload.length);
    for (let i = 0; i < payload.length; i++) masked[i] = payload[i] ^ mask[i & 3];
    this.sock.write(Buffer.concat([head, mask, masked]));
  }
  send(text) { this._sendFrame(Buffer.from(String(text), 'utf8'), 1); }
  sendBinary(buf) { this._sendFrame(Buffer.from(buf), 2); }
  close() { this._close(); }
  _close() {
    if (this.readyState === 3) return;
    this.readyState = 3;
    try { this.sock?.end(); } catch {}
    this.onclose?.();
  }
}
