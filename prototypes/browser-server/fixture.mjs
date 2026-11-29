import http from 'node:http';
import fs from 'node:fs';

export async function startFixture({port=0}={}) {
  const requests = [];
  const html = fs.readFileSync(new URL('./fixture.html', import.meta.url));
  const server = http.createServer((req, res) => {
    requests.push({ url: req.url, remoteAddress: req.socket.remoteAddress, at: Date.now(), userAgent: req.headers['user-agent'] });
    res.setHeader('Cache-Control', 'no-store');
    if (req.url.startsWith('/echo')) {
      res.setHeader('Content-Type', 'application/json');
      res.end(JSON.stringify({ from: 'server-direct-fixture', peer: req.socket.remoteAddress }));
    } else if (req.url.startsWith('/fixture')) {
      res.setHeader('Content-Type', 'text/html; charset=utf-8'); res.end(html);
    } else { res.statusCode = 404; res.end(); }
  });
  await new Promise((resolve,reject) => { server.once('error',reject); server.listen(port, '127.0.0.1', resolve); });
  const boundPort = server.address().port;
  return { server, port:boundPort, url: `http://127.0.0.1:${boundPort}/fixture`, requests,
    close: () => new Promise(resolve => { server.closeAllConnections(); server.close(resolve); }) };
}
