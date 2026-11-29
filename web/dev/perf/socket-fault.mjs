// Private loopback transport fault. Pages share one origin and storage;
// only marked B requests and real WebSocket connections are cut/refused.
import http from 'node:http';
import net from 'node:net';
export async function socketFaultProxy(port) {
  const peers = new Set(), tagged = new Set();
  let blocked = false;
  const track = (socket) => { peers.add(socket); socket.on('close', () => peers.delete(socket)); return socket; };
  const marked = (req) => new URL(req.url, 'http://private').searchParams.get('__argo_e2e_fault') === 'b';
  const server = http.createServer((req, res) => {
    if (blocked && marked(req)) { req.socket.destroy(); return; }
    const upstream = http.request({ hostname:'127.0.0.1', port, method:req.method, path:req.url, headers:req.headers, agent:false }, (reply) => {
      res.writeHead(reply.statusCode, reply.headers); reply.pipe(res);
    });
    upstream.on('socket', track);
    upstream.on('error', () => res.destroy());
    req.on('aborted', () => upstream.destroy());
    req.pipe(upstream);
  });
  server.on('connection', (socket) => { track(socket); socket.on('error', () => {}); });
  server.on('upgrade', (req, client, head) => {
    if (blocked && marked(req)) { client.destroy(); return; }
    client.pause();
    const upstream = track(net.connect({host:'127.0.0.1',port}));
    const pair = {client,upstream}; if (marked(req)) tagged.add(pair);
    upstream.on('connect', () => {
      upstream.write(`${req.method} ${req.url} HTTP/${req.httpVersion}\r\n` + req.rawHeaders.reduce((s,v,i,a) => i%2 ? s : s+a[i]+': '+a[i+1]+'\r\n', '') + '\r\n');
      if (head.length) upstream.write(head);
      client.pipe(upstream).pipe(client); client.resume();
    });
    upstream.on('error', () => client.destroy());
    client.on('error', () => upstream.destroy());
    upstream.on('close', () => { tagged.delete(pair); client.destroy(); });
    client.on('close', () => { tagged.delete(pair); upstream.destroy(); });
  });
  await new Promise((resolve,reject)=>{server.once('error',reject);server.listen(0,'127.0.0.1',resolve);});
  return {
    url:'http://127.0.0.1:'+server.address().port,
    block(on) {
      blocked=on; const live = on ? [...tagged] : [];
      for(const {client,upstream} of live) { client.destroy(); upstream.destroy(); }
      return live.length;
    },
    close() { for(const peer of peers)peer.destroy();return new Promise(resolve=>server.close(resolve)); },
  };
}
