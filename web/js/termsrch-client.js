// A deadline surrounds actual Worker execution, including module startup.
// Cancellation kills the Worker: a synchronous RegExp cannot observe an abort.
import { createTerminalSearchWorker } from './host-client.js';
import { asset } from './util.js';

export class SearchCancelled extends Error {
  constructor() { super('搜索已取消'); this.name = 'SearchCancelled'; }
}

export class SearchWorkerClient {
  constructor({ workerFactory = () => createTerminalSearchWorker(asset), deadline = 2000 } = {}) {
    this.workerFactory = workerFactory;
    this.deadline = deadline;
    this.sequence = 0;
  }

  run(request) {
    if (this.disposed) return Promise.reject(new SearchCancelled());
    if (this.pending) this.cancel();
    const id = ++this.sequence;
    return new Promise((resolve, reject) => {
      this.pending = { id, resolve, reject };
      this.timer = setTimeout(() => this.fail(new Error('终端搜索超时，请修改查询后重试')), this.deadline);
      try {
        if (!this.worker) {
          const worker = this.worker = this.workerFactory();
          worker.onmessage = ({ data }) => {
            if (worker !== this.worker || data.id !== this.pending?.id) return;
            if (data.error) { this.finish(null, new Error(data.error)); return; }
            this.finish(data.result);
          };
          worker.onerror = (event) => {
            event.preventDefault?.();
            if (worker === this.worker) this.fail(new Error(event.message || '终端搜索 Worker 失败'));
          };
          worker.onmessageerror = () => {
            if (worker === this.worker) this.fail(new Error('无法读取终端搜索结果'));
          };
        }
        this.worker.postMessage({ ...request, id });
      } catch (error) { this.fail(error); }
    });
  }

  finish(result, error) {
    clearTimeout(this.timer);
    this.timer = null;
    const pending = this.pending;
    this.pending = null;
    if (error) pending?.reject(error); else pending?.resolve(result);
  }

  fail(error) {
    const worker = this.worker;
    this.worker = null;
    worker?.terminate();
    this.finish(null, error);
  }

  cancel() { this.fail(new SearchCancelled()); }
  dispose() { this.disposed = true; this.cancel(); }
}
