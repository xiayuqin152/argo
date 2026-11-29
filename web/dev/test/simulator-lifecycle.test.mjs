import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath, pathToFileURL } from 'node:url';

const root = process.env.LOOM_ROOT || path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../..');
assert.ok(root, 'LOOM_ROOT must point at the source tree');
const model = await import(pathToFileURL(path.join(root, 'web/js/simulator-model.js')));
const source = fs.readFileSync(path.join(root, 'web/js/simulator.js'), 'utf8');
const start = source.indexOf('class SimulatorPane {');
const end = source.indexOf('\nregisterPaneType(', start);
assert.ok(start >= 0 && end > start, 'SimulatorPane source must remain directly inspectable');
const context = vm.createContext({
  performance: { now: () => 1000 },
  document: { hidden: false },
  app: { wsId: 'ws-a' },
  activeHostID: () => 'mac-a',
  simulatorPoint: model.simulatorPoint,
  simulatorTarget: model.simulatorTarget,
});
vm.runInContext(source.slice(start, end) + '\nglobalThis.SimulatorPane = SimulatorPane;', context);
const Pane = context.SimulatorPane;
const sessions = {
  a: { id: '11111111-1111-4111-8111-111111111111', device: { udid: 'AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA', name: 'iPhone A', version: '18.5' } },
  b: { id: '22222222-2222-4222-8222-222222222222', device: { udid: 'BBBBBBBB-BBBB-4BBB-8BBB-BBBBBBBBBBBB', name: 'iPhone B', version: '18.5' } },
};
const frame = (which, png = which, width = 180, height = 360) => ({ session: sessions[which].id, udid: sessions[which].device.udid, png, width, height });
const event = (pointerId, x, y) => ({ button: 0, pointerId, clientX: x, clientY: y, preventDefault() {} });

function fixture(which = 'a') {
  const p = Object.create(Pane.prototype);
  p.hostID = 'mac-a'; p.ws = 'ws-a'; p.session = sessions[which]; p.disposed = false;
  p.busy = false; p.loading = false; p.connectingSession = null; p.epoch = 0; p.pointer = null;
  p.frame = frame(which);
  p.device = { value: p.session.device.udid, selectedOptions: [{ disabled: false }] };
  p.connect = {}; p.disconnect = {}; p.refresh = {};
  p.buttons = Array.from({ length: 6 }, () => ({}));
  p.actions = { querySelectorAll: () => p.buttons };
  p.input = {}; p.textButton = {}; p.path = {}; p.bundle = {}; p.installButton = {}; p.launchButton = {};
  p.image = {
    hidden: false, complete: true, naturalWidth: p.frame.width, src: 'data:image/png;base64,' + p.frame.png,
    onload: null, onerror: null, rect: { left: 0, top: 0, width: p.frame.width, height: p.frame.height },
    getBoundingClientRect() { return this.rect; }, setPointerCapture() {},
    removeAttribute(name) { if (name === 'src') { this.src = ''; this.complete = false; this.naturalWidth = 0; } },
  };
  p.poller = { stopped: false, stop() { this.stopped = true; } };
  p.visible = () => true;
  p.calls = [];
  p.action = async (op, args) => { p.calls.push({ op, args }); return true; };
  p.render();
  return p;
}

function decode(p, next) {
  p.image.complete = true; p.image.naturalWidth = next.width;
  p.image.rect = { left: 0, top: 0, width: next.width, height: next.height };
  assert.equal(typeof p.image.onload, 'function');
  p.image.onload();
}

test('A/B switch drops the late A image callback and its pointer without disabling B', () => {
  const p = fixture('a');
  p.pointerDown(event(7, 45, 90));
  const lateA = frame('a', 'late-a');
  p.showFrame(lateA);
  const oldOnload = p.image.onload;
  p.session = sessions.b;
  p.clearFrame();
  p.showFrame(lateA);
  oldOnload();
  assert.equal(p.frame, null);
  const currentB = frame('b', 'current-b');
  p.showFrame(currentB);
  decode(p, currentB);
  p.pointerUp(event(7, 180, 90));
  assert.equal(p.calls.length, 0);
  assert.equal(p.frame.session, sessions.b.id);
  assert.equal(p.input.disabled, false);
});

test('rotation cannot join a portrait pointerdown to a landscape pointerup', () => {
  const p = fixture('a');
  p.pointerDown(event(7, 45, 90));
  assert.deepEqual({ x: p.pointer.x, y: p.pointer.y }, { x: .25, y: .25 });
  const landscape = frame('a', 'landscape', 360, 180);
  p.showFrame(landscape);
  const duringDecode = { pointer: p.pointer && { x: p.pointer.x, y: p.pointer.y }, frame: p.frame && { width: p.frame.width, height: p.frame.height }, inputDisabled: p.input.disabled };
  decode(p, landscape);
  p.pointerUp(event(7, 180, 90));
  assert.equal(p.calls.length, 0, 'mixed-orientation input: ' + JSON.stringify({ duringDecode, calls: p.calls }));
  assert.equal(duringDecode.pointer, null);
  assert.equal(duringDecode.frame, null);
  assert.equal(duringDecode.inputDisabled, true);
  p.pointerDown(event(8, 90, 45));
  p.pointerUp(event(8, 90, 45));
  assert.equal(p.calls.length, 1);
  assert.equal(JSON.stringify(p.calls[0]), JSON.stringify({ op: 'input', args: { kind: 'tap', x: .25, y: .25 } }));
  assert.equal(p.input.disabled, false);
});

for (const stage of ['established', 'connecting']) test(`closing ${stage} pane aborts reads and releases its exact lease once`, async () => {
  const p = fixture('a');
  if (stage === 'connecting') { p.session = null; p.frame = null; p.connectingSession = sessions.a.id; p.render(); }
  p.controller = new AbortController();
  let unbound = 0, observed = 0, removed = 0;
  p.unbind = () => { unbound++; };
  p.observer = { disconnect() { observed++; } };
  p.el = { remove() { removed++; } };
  const released = [];
  p.api = { simulator: async (ws, op, args) => { released.push({ ws, op, args }); return { disconnected: true }; } };
  p.dispose({ closed: true });
  p.dispose({ closed: true });
  await new Promise(setImmediate);
  assert.equal(p.controller.signal.aborted, true);
  assert.equal(JSON.stringify(released), JSON.stringify([{ ws: 'ws-a', op: 'disconnect', args: { session: sessions.a.id } }]));
  assert.deepEqual({ unbound, observed, removed }, { unbound: 1, observed: 1, removed: 1 });
});
