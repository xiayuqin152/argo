'use strict';

const net = require('net');

// The same-uid control socket used by loomd's CLI. This is a single browser
// call, with no process launch and no access to a user's Agent CLI.
function browserCall(socketPath, params) {
  if (!socketPath) return Promise.reject(new Error('未连接到 Argo，PDF 导出需要 Mac 客户端'));
  return new Promise((resolve, reject) => {
    const socket = net.createConnection(socketPath);
    let buffer = '', settled = false;
    const finish = (error, result) => {
      if (settled) return; settled = true;
      clearTimeout(timer); socket.destroy();
      error ? reject(error) : resolve(result);
    };
    // loomd waits up to 2 min for a capture (browser.CaptureTimeout); give
    // it that plus a margin so its own timeout error is the one shown.
    const timer = setTimeout(() => finish(new Error('PDF 导出等待 Mac 客户端超时')), 130000);
    socket.setEncoding('utf8');
    socket.on('connect', () => socket.write(JSON.stringify({ id: 1, method: 'browser', params }) + '\n'));
    socket.on('data', (data) => {
      buffer += data;
      if (Buffer.byteLength(buffer) > 16 * 1024 * 1024) { finish(new Error('Mac 客户端返回的数据过大')); return; }
      const newline = buffer.indexOf('\n'); if (newline < 0) return;
      try {
        const response = JSON.parse(buffer.slice(0, newline));
        finish(response.error ? new Error(response.error) : null, response.result);
      } catch (error) { finish(error); }
    });
    socket.on('error', (error) => finish(error));
    socket.on('close', () => finish(new Error('Argo control 连接已断开')));
  });
}

module.exports = { browserCall };
