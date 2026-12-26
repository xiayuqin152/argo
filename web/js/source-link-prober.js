// Shared inert-until-verified source-link prober for AgentChat and SessionPane.
// Batches workspace/worktree file-existence checks via GET /api/stats (zero 404
// spam, lazy viewport IntersectionObserver, bounded LRU cache, clean disposal).
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { probeLocalPaths } from './file-links.js';

const CACHE_MAX = 512;
const BATCH_MAX = 64;
const COALESCE_MS = 45;
const HIT_TTL_MS = 600_000;
const MISS_TTL_MS = 30_000;

export function sourceLinkCacheKey(file) {
  if (!file) return '';
  return JSON.stringify([
    file.hostID || '',
    file.ws || '',
    file.ctx || '',
    file.terminal || '',
    file.path || '',
    file.relPath || '',
  ]);
}

export function createSourceLinkProber({
  hostID = () => activeHostID(),
  container = () => null,
  root = () => null,
  extraContains = null,
  aroundMutate = null,
} = {}) {
  const cache = new Map(); // key -> { verdict: boolean, matchedPath: string, exp: number }
  const pendingByKey = new Map(); // key -> { file, codeTargets: [], proseTargets: [] }
  let observedMeta = new WeakMap(); // Element -> Array<() => void>
  let observer = null;
  let timer = 0;
  let inflight = false;
  let flushGen = 0;
  const inflightCtls = new Set();
  let disposed = false;
  let epoch = 0;
  let mutateDepth = 0;
  let pendingBatch = null;

  const withMutate = (fn) => {
    if (pendingBatch) {
      pendingBatch.push(fn);
      return;
    }
    if (mutateDepth > 0 || typeof aroundMutate !== 'function') {
      fn();
      return;
    }
    mutateDepth++;
    try {
      aroundMutate(fn);
    } finally {
      mutateDepth--;
    }
  };

  const canProbe = () => {
    if (disposed || typeof probeLocalPaths !== 'function') return false;
    const h = hostID() || (typeof activeHostID === 'function' ? activeHostID() : '');
    const hostApi = typeof apiFor === 'function' ? apiFor(h) : null;
    return typeof hostApi?.stats === 'function';
  };

  const isAttached = (el) => {
    if (!el) return false;
    const c = container();
    if (c && typeof c.contains === 'function' && c.contains(el)) return true;
    if (typeof extraContains === 'function' && extraContains(el)) return true;
    return false;
  };

  const getCached = (key) => {
    const hit = cache.get(key);
    if (!hit) return undefined;
    if (hit.exp <= Date.now()) {
      cache.delete(key);
      return undefined;
    }
    cache.delete(key);
    cache.set(key, hit);
    return hit;
  };

  const putCached = (key, entry) => {
    cache.delete(key);
    cache.set(key, entry);
    while (cache.size > CACHE_MAX) {
      cache.delete(cache.keys().next().value);
    }
  };

  const scheduleFlush = () => {
    if (disposed) return;
    if (pendingByKey.size >= BATCH_MAX && !inflight) {
      if (timer && typeof clearTimeout === 'function') {
        clearTimeout(timer);
        timer = 0;
      }
      void flush();
      return;
    }
    if (timer) return;
    if (typeof setTimeout === 'function') {
      timer = setTimeout(() => {
        timer = 0;
        void flush();
      }, COALESCE_MS);
    } else {
      void flush();
    }
  };

  const ensureObserver = () => {
    if (observer || typeof IntersectionObserver !== 'function') return observer;
    observer = new IntersectionObserver((entries) => {
      if (disposed) return;
      const callEpoch = epoch;
      const batch = [];
      const prevBatch = pendingBatch;
      pendingBatch = batch;
      try {
        for (const entry of entries) {
          if (!entry.isIntersecting) continue;
          const el = entry.target;
          observer?.unobserve?.(el);
          const callbacks = observedMeta.get(el);
          if (callbacks) {
            observedMeta.delete(el);
            for (const cb of callbacks) cb();
          }
        }
      } finally {
        pendingBatch = prevBatch;
      }
      if (batch.length && !disposed && callEpoch === epoch) {
        withMutate(() => {
          for (const op of batch) {
            if (disposed || callEpoch !== epoch) break;
            op();
          }
        });
      }
    }, { root: root() || null, rootMargin: '300px 0px' });
    return observer;
  };

  const observeElement = (anchorEl, enqueueFn) => {
    const obs = ensureObserver();
    if (!obs) {
      enqueueFn();
      return;
    }
    let list = observedMeta.get(anchorEl);
    if (!list) {
      list = [];
      observedMeta.set(anchorEl, list);
      obs.observe(anchorEl);
    }
    list.push(enqueueFn);
  };

  const enqueueWhenVisible = (anchorEl, enqueueFn) => {
    const isRealHtmlEl = typeof HTMLElement === 'function' && anchorEl instanceof HTMLElement;
    if (!isRealHtmlEl || typeof IntersectionObserver !== 'function') {
      enqueueFn();
      return;
    }
    const rootEl = root() || null;
    if (!rootEl || typeof rootEl.contains !== 'function') {
      observeElement(anchorEl, enqueueFn);
      return;
    }
    const callEpoch = epoch;
    const attach = () => {
      if (disposed || callEpoch !== epoch) return;
      const curRoot = root() || null;
      if (!curRoot || (typeof curRoot.contains === 'function' && curRoot.contains(anchorEl))) {
        observeElement(anchorEl, enqueueFn);
        return;
      }
      if (isAttached(anchorEl)) {
        enqueueFn();
      }
    };
    if (rootEl.contains(anchorEl) || (typeof extraContains === 'function' && extraContains(anchorEl))) {
      attach();
    } else if (typeof queueMicrotask === 'function') {
      queueMicrotask(attach);
    } else {
      Promise.resolve().then(attach);
    }
  };

  const enqueueCode = (file, codeEl, actions) => {
    if (disposed || !codeEl) return;
    const key = sourceLinkCacheKey(file);
    if (!key) return;
    const hit = getCached(key);
    if (hit !== undefined) {
      if (hit.verdict && isAttached(codeEl)) {
        const apply = () => {
          if (!disposed && isAttached(codeEl)) {
            actions?.promoteToLink?.(hit.matchedPath ? { ...file, path: hit.matchedPath } : file);
          }
        };
        withMutate(apply);
      }
      return;
    }
    let bucket = pendingByKey.get(key);
    if (!bucket) {
      bucket = { file, codeTargets: [], proseTargets: [] };
      pendingByKey.set(key, bucket);
    }
    bucket.codeTargets.push({ codeEl, file, actions });
    scheduleFlush();
  };

  const enqueueProse = (candidates, textNode, snapshot, upgradeFn) => {
    if (disposed || !Array.isArray(candidates) || !candidates.length || !textNode) return;
    const group = {
      textNode,
      snapshot,
      upgradeFn,
      remaining: 0,
      verified: new Map(), // index -> resolvedFile
    };
    const finishOne = () => {
      group.remaining--;
      if (group.remaining <= 0 && !disposed && group.verified.size > 0) {
        const parent = textNode.parentNode;
        if (parent && isAttached(parent)) {
          upgradeFn(group.verified);
        }
      }
    };

    candidates.forEach((cand, idx) => {
      const key = sourceLinkCacheKey(cand.file);
      if (!key) return;
      const hit = getCached(key);
      if (hit !== undefined) {
        if (hit.verdict && hit.matchedPath) {
          group.verified.set(idx, { ...cand.file, path: hit.matchedPath });
        }
        return;
      }
      group.remaining++;
      let bucket = pendingByKey.get(key);
      if (!bucket) {
        bucket = { file: cand.file, codeTargets: [], proseTargets: [] };
        pendingByKey.set(key, bucket);
      }
      bucket.proseTargets.push({
        file: cand.file,
        onResult: (matchedPath) => {
          if (matchedPath) group.verified.set(idx, { ...cand.file, path: matchedPath });
          finishOne();
        },
      });
    });

    if (group.remaining === 0) {
      if (group.verified.size > 0 && !disposed && textNode.parentNode && isAttached(textNode.parentNode)) {
        const apply = () => {
          if (!disposed && textNode.parentNode && isAttached(textNode.parentNode)) {
            upgradeFn(group.verified);
          }
        };
        withMutate(apply);
      }
    } else {
      scheduleFlush();
    }
  };

  async function flush() {
    if (disposed || inflight || !pendingByKey.size || !canProbe()) return;
    const entries = [];
    for (const [key, bucket] of pendingByKey) {
      entries.push([key, bucket]);
      pendingByKey.delete(key);
      if (entries.length >= BATCH_MAX) break;
    }
    if (!entries.length) return;
    inflight = true;
    const myGen = ++flushGen;
    const ctl = new AbortController();
    inflightCtls.add(ctl);
    try {
      const results = await probeLocalPaths(entries.map(([, b]) => b.file), { signal: ctl.signal });
      if (disposed || ctl.signal.aborted || myGen !== flushGen || !Array.isArray(results)) return;
      const now = Date.now();
      const applyBatch = () => {
        for (let i = 0; i < entries.length; i++) {
          const [key, bucket] = entries[i];
          const r = results[i];
          if (!r) continue;
          if (r.matchedPath) {
            putCached(key, { verdict: true, matchedPath: r.matchedPath, exp: now + HIT_TTL_MS });
            for (const t of bucket.codeTargets) {
              if (isAttached(t.codeEl)) {
                t.actions?.promoteToLink?.({ ...t.file, path: r.matchedPath });
              }
            }
            for (const pt of bucket.proseTargets) pt.onResult(r.matchedPath);
          } else {
            // Only cache definitive misses (`{ demote: true }`); `{ unknown: true }`
            // means the file's workspace/host was inactive or transient and must stay uncached.
            if (r.demote === true) {
              putCached(key, { verdict: false, matchedPath: '', exp: now + MISS_TTL_MS });
            }
            for (const pt of bucket.proseTargets) pt.onResult('');
          }
        }
      };
      withMutate(applyBatch);
    } catch (e) {
      if (ctl.signal.aborted || e?.name === 'AbortError' || myGen !== flushGen) return;
    } finally {
      inflightCtls.delete(ctl);
      // clearPending() advanced flushGen and released the lock; a stale probe
      // settling later must not clear a newer flush's inflight flag or reschedule.
      if (myGen === flushGen) {
        inflight = false;
        if (!disposed && pendingByKey.size) scheduleFlush();
      }
    }
  }

  return {
    canProbe,
    cache,
    opts() {
      if (!canProbe()) return {};
      return {
        checkSourceFile: (file) => {
          if (!file?.path && !file?.relPath) return false;
          const hit = getCached(sourceLinkCacheKey(file));
          if (!hit) return undefined;
          if (!hit.verdict) return false;
          return hit.matchedPath ? { ...file, path: hit.matchedPath } : true;
        },
        onCodeSourceCandidate: (file, codeEl, actions) => {
          if (disposed || (!file?.path && !file?.relPath)) return;
          enqueueWhenVisible(codeEl, () => enqueueCode(file, codeEl, actions));
        },
        checkProseSourceFile: (file) => {
          if (!file?.path && !file?.relPath) return false;
          const hit = getCached(sourceLinkCacheKey(file));
          if (!hit) return undefined;
          if (!hit.verdict || !hit.matchedPath) return false;
          return { ...file, path: hit.matchedPath };
        },
        onProseSourceCandidate: (candidates, textNode, snapshot, upgradeFn) => {
          if (disposed || !candidates?.length || !textNode) return;
          const callEpoch = epoch;
          const schedule = () => {
            if (disposed || callEpoch !== epoch) return;
            const parentEl = textNode.parentNode;
            if (!parentEl || !isAttached(parentEl)) return;
            enqueueWhenVisible(parentEl, () => enqueueProse(candidates, textNode, snapshot, upgradeFn));
          };
          if (textNode.parentNode && isAttached(textNode.parentNode)) schedule();
          else if (typeof queueMicrotask === 'function') queueMicrotask(schedule);
          else Promise.resolve().then(schedule);
        },
      };
    },
    clearPending() {
      epoch++;
      flushGen++;
      inflight = false;
      if (timer && typeof clearTimeout === 'function') {
        clearTimeout(timer);
        timer = 0;
      }
      for (const ctl of inflightCtls) {
        try { ctl.abort(); } catch {}
      }
      inflightCtls.clear();
      pendingByKey.clear();
      observer?.disconnect?.();
      observer = null;
      observedMeta = new WeakMap();
    },
    dispose() {
      disposed = true;
      this.clearPending();
      cache.clear();
    },
  };
}
