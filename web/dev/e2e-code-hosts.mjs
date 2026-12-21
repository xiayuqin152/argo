#!/usr/bin/env node
// One current desktop router, two repositories with the same filename.
// ARGO_E2E_PREVIOUS_SERVER can point at an executable pre-navigation release.
import fs from 'node:fs';
import path from 'node:path';
import { createFixture } from './multihost-fixture.mjs';
import { loomdBinary, shotsDir } from './e2e-args.mjs';

const argv = process.argv.slice(2);
const binary = loomdBinary(argv);
const out = shotsDir(argv, '/tmp/argo-code-hosts');
fs.mkdirSync(out, { recursive: true });
const desktop = createFixture({ binary, out, prefix: 'argo-code-local-' });
const server = createFixture({ binary: process.env.ARGO_E2E_PREVIOUS_SERVER || binary, out, prefix: 'argo-code-remote-' });
const { openRegister, command, call, project, wait, ok, token } = desktop;
const here = '11111111-1111-4111-8111-111111111111';
const there = '22222222-2222-4222-8222-222222222222';
const local = desktop.envFor('local');
const remote = server.envFor('remote');
const name = '相同.go';
const file = host => path.join(host.work, 'sample', name);
const text = host => `package sample\nconst Host = "${host.name}"\n`;
const json = JSON.stringify;
const doc = '__loom.term.focusedPane()?.activeDocument';
const code = doc + '?.code';
const errors = [], requests = [];
try {
  local.token = token('a');
  remote.token = token('b');
  await desktop.startHost(local, { local: true });
  await server.startHost(remote, { local: false });
  const setup = async host => {
    const item = await project(host, 'Sample', path.dirname(file(host)), { terminal: true });
    fs.writeFileSync(file(host), text(host));
    return item.workspace.id;
  };
  const home = await setup(local), away = await setup(remote);
  const { capabilities, version } = await call(remote, 'GET', '/api/health');
  const navigation = capabilities.includes('files.source');
  console.log(`remote ${version}, symbol navigation ${navigation}`);
  const reg = await openRegister(local);
  for (const [host, hostID] of [[local, here], [remote, there]]) {
    await command(reg, { op: 'register', hostID, name: host.name, kind: host.name,
      endpoint: `127.0.0.1:${host.port}`, bearer: host.token, capabilities: ['projects', 'terminals.flow'] });
  }
  const page = await desktop.openPage(await desktop.launchBrowser());
  const ev = expr => page.evaluate(expr);
  const until = (expr, what) => wait(() => ev(expr), what, 12000);
  page.on('Runtime.exceptionThrown', ({ exceptionDetails: d }) => errors.push(d.exception?.description || d.text));
  page.on('Network.requestWillBeSent', ({ request }) => requests.push(new URL(request.url)));
  for (const domain of ['Page', 'Runtime', 'Network']) await page.send(domain + '.enable');
  await page.send('Page.navigate', { url: local.base + '/?t=' + local.token });
  await until(`document.documentElement.dataset.ready === '1' && __loom.hostDirectory().has(${json(there)})`, 'registered hosts ready');

  async function show(host, id, ws, canNavigate, expected) {
    await ev(`__loom.focusHost(${json(id)}, { ws: ${json(ws)}, focus: true })`);
    await until(`__loom.activeHostID() === ${json(id)} && __loom.app.wsId === ${json(ws)} && !!__loom.app.ui.ctx`, 'selected ' + host.name);
    await ev(`__loom.bus.emit('open-path', { path: ${json(file(host))}, line: 2, column: 7 })`);
    await until(`${code}?.location().path === ${json(file(host))} && ${code}.view.state.doc.toString() === ${json(expected)}`, 'source ' + host.name);
    ok(await ev(`${code}.location().line === 2 && ${doc}.file.ws === ${json(ws)} &&
      ${doc}.file.hostID === ${json(id)} && !!${doc}.el.querySelector('.code-outline').getClientRects().length === ${canNavigate}`),
      'file, line and navigation belong to ' + host.name);
  }
  await show(local, 'self', home, true, text(local));
  await show(remote, there, away, navigation, text(remote));
  if (!navigation) {
    await ev(`${code}.navigate('definition')`);
    await until(`[...document.querySelectorAll('.toast')].some(t => t.textContent.includes('更新当前主机'))`, 'unsupported navigation explained');
  }
  const changed = '// remote edit\n' + text(remote);
  await ev(`${code}.view.dispatch({ changes: { from: 0, insert: '// remote edit\\n' } })`);
  await ev(`${doc}.save()`);
  await until(`!${doc}.edit.dirty && !${doc}.edit.saving`, 'remote save');
  ok(fs.readFileSync(file(remote), 'utf8') === changed && fs.readFileSync(file(local), 'utf8') === text(local), 'only the remote file changed');
  await show(local, 'self', home, true, text(local));
  await show(remote, there, away, navigation, changed);
  const routed = requests.filter(url => url.pathname.startsWith('/api/hosts/' + there + '/'));
  ok(routed.some(url => url.pathname.endsWith('/files/text') && url.searchParams.get('ws') === away), 'source request routed to remote workspace');
  ok(navigation || !routed.some(url => /\/index\/(definition|outline|symbols)/.test(url.pathname) || url.searchParams.get('mode') === 'references'), 'no unsupported navigation request');
  ok(!requests.some(url => /\/vscode\/|\/editor$/.test(url.pathname)), 'no IDE window, registration or download');
  ok(!errors.length, errors.join('\n') || 'no page errors');
} finally {
  await Promise.all([desktop.cleanup(), server.cleanup()]);
}
