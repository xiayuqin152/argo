// Test-only Web Worker surface, backed by real, terminable Node threads.
// This verifies ownership/deadlines, not WebKit module loading or painting.
import { Worker as ThreadWorker, isMainThread, parentPort, workerData } from 'node:worker_threads';

if (!isMainThread && workerData?.terminalSearchAdapter) {
  const NativeRegExp = globalThis.RegExp;
  const compiled = new Map();
  function CountedRegExp(...args) {
    const pattern = String(args[0]);
    compiled.set(pattern, (compiled.get(pattern) || 0) + 1);
    return NativeRegExp(...args);
  }
  CountedRegExp.prototype = NativeRegExp.prototype;
  Object.setPrototypeOf(CountedRegExp, NativeRegExp);
  globalThis.RegExp = CountedRegExp;
  let work;
  let measuredModule;
  const trim = String.prototype.trim;
  String.prototype.trim = function () { if (work) work.trims++; return trim.call(this); };
  globalThis.self = { postMessage: (data) => parentPort.postMessage({ ...data,
    testCompiled: Object.fromEntries(compiled), testWork: work,
    testReady: { at: performance.timeOrigin + performance.now(), heap: process.memoryUsage().heapUsed } }) };
  await import(workerData.moduleURL);
  parentPort.on('message', async (data) => {
    if (data.addonURL && !measuredModule) {
      measuredModule = await import(data.addonURL);
      const translate = measuredModule.SearchLineCache.prototype.translateBufferLineToStringWithWrap;
      measuredModule.SearchLineCache.prototype.translateBufferLineToStringWithWrap = function (...args) {
        work.translatedChains++;
        return translate.apply(this, args);
      };
      const find = measuredModule.SearchEngine.prototype._findInLine;
      measuredModule.SearchEngine.prototype._findInLine = function (...args) {
        work.findCalls++;
        return find.apply(this, args);
      };
    }
    work = { translatedChains: 0, findCalls: 0, trims: 0 };
    parentPort.postMessage({ testReceived: data.id });
    void self.onmessage({ data });
  });
}

export class NodeSearchWorker {
  constructor({ moduleURL = new URL('../js/termsrch-worker.js', import.meta.url).href, resourceLimits } = {}) {
    this.received = [];
    this.requests = [];
    this.waiters = new Map();
    this.thread = new ThreadWorker(new URL(import.meta.url), {
      execArgv: [], resourceLimits, workerData: { terminalSearchAdapter: true, moduleURL },
    });
    this.exited = new Promise((resolve) => this.thread.once('exit', (code) => { this.exitCode = code; resolve(code); }));
    this.thread.on('message', (data) => {
      if (data.testReceived) {
        this.received.push(data.testReceived);
        this.waiters.get(data.testReceived)?.();
        this.waiters.delete(data.testReceived);
      } else {
        this.compiled = data.testCompiled[this.query] || 0; this.work = data.testWork;
        this.replyRangeCount = data.result?.range ? 1 : 0;
        this.ready = data.testReady;
        this.replyAt = performance.now();
        this.onmessage?.({ data });
      }
    });
    this.thread.on('error', (error) => this.onerror?.({ message: error.message, preventDefault() {} }));
  }
  postMessage(request) {
    this.lastID = request.id;
    this.query = request.query;
    this.requests.push({ id: request.id, fullRows: request.snapshot?.rows.length || 0,
      patchRows: request.patch?.rows.length || 0, ops: request.patch?.ops || [],
      sourceGeneration: request.sourceGeneration, direction: request.direction, selection: request.selection, modelURL: request.modelURL });
    if (request.addonURL?.startsWith('/')) request = { ...request, addonURL: new URL(`..${request.addonURL.split('?')[0]}`, import.meta.url).href };
    if (request.modelURL?.startsWith('/')) request = { ...request, modelURL: new URL(`..${request.modelURL.split('?')[0]}`, import.meta.url).href };
    this.thread.postMessage(request);
  }
  async waitForRequest(id = this.lastID) {
    if (this.received.includes(id)) return;
    let timer;
    try {
      await new Promise((resolve, reject) => {
        timer = setTimeout(() => { this.waiters.delete(id); reject(new Error('adapter request not received')); }, 1500);
        this.waiters.set(id, resolve);
      });
    } finally { clearTimeout(timer); }
  }
  terminate() {
    this.terminated = true;
    this.stopped ||= this.thread.terminate();
    return this.stopped;
  }
}
