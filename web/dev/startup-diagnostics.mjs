// Install before navigation. Observe startup without setting any app state;
// both the CDP page adapter and Playwright can read the same failure snapshot.
function observeStartup() {
  const started = performance.now();
  const elapsed = () => Math.round(performance.now() - started);
  const errors = [], completed = [], focus = [], pending = new Map();
  let sequence = 0;
  const errorText = (error) => String(error?.stack || error?.message || error);
  const address = (input) => {
    try {
      const url = new URL(input?.url || String(input), location.href);
      // Never persist the page token, request headers or bodies.
      return { path: url.pathname, ws: url.searchParams.get('ws') };
    } catch { return { path: '(invalid URL)' }; }
  };
  const rememberError = (kind, error, extra = {}) => {
    errors.push({ at: elapsed(), kind, error: errorText(error), ...extra });
    if (errors.length > 100) errors.shift();
  };
  window.addEventListener('error', (event) => {
    if (event.error || event.message) rememberError('error', event.error || event.message);
    else if (event.target?.src || event.target?.href) rememberError('resource', 'resource failed', address(event.target.src || event.target.href));
  }, true);
  window.addEventListener('unhandledrejection', (event) => rememberError('unhandledrejection', event.reason));
  const target = (node) => ({ tag: node?.tagName || null, id: node?.id || null, key: node?.getAttribute?.('data-key') || null, class: node?.getAttribute?.('class') || null });
  for (const kind of ['focusin', 'focusout']) window.addEventListener(kind, (event) => {
    focus.push({ at: elapsed(), kind, target: target(event.target), related: target(event.relatedTarget) });
    if (focus.length > 80) focus.shift();
  });
  const fetch = window.fetch;
  window.fetch = async function (...args) {
    const request = { id: ++sequence, at: elapsed(), phase: 'headers', method: args[1]?.method || args[0]?.method || 'GET', ...address(args[0]) };
    pending.set(request.id, request);
    const finished = (error) => {
      if (!pending.has(request.id)) return;
      if (error) request.error = errorText(error);
      request.phase = error ? 'failed' : 'finished';
      request.finishedAt = elapsed();
      pending.delete(request.id);
      completed.push(request);
      if (completed.length > 150) completed.shift();
    };
    try {
      const response = await Reflect.apply(fetch, this, args);
      request.status = response.status;
      request.headersAt = elapsed();
      request.phase = 'body-unread';
      // fetch resolves at headers. Keep a body read in flight until the
      // application's actual reader finishes; do not clone or consume it.
      if (response.body) {
        const getReader = response.body.getReader;
        response.body.getReader = function (...options) {
          request.phase = 'body';
          const reader = Reflect.apply(getReader, this, options);
          const read = reader.read;
          reader.read = async function (...options) {
            try {
              const chunk = await Reflect.apply(read, this, options);
              request.lastByteAt = elapsed();
              request.bytes = (request.bytes || 0) + (chunk.value?.byteLength || 0);
              if (chunk.done) finished();
              return chunk;
            } catch (error) { finished(error); throw error; }
          };
          return reader;
        };
        for (const method of ['text', 'json', 'arrayBuffer', 'blob', 'formData']) {
          const consume = response[method];
          response[method] = async function (...options) {
            request.phase = 'body';
            try { const value = await Reflect.apply(consume, this, options); finished(); return value; }
            catch (error) { finished(error); throw error; }
          };
        }
      } else finished();
      return response;
    } catch (error) {
      finished(error);
      throw error;
    }
  };
  window.__argoStartupProbe = () => {
    const app = window.__loom?.app;
    return {
      at: elapsed(), readyState: document.readyState, ready: document.documentElement.dataset.ready || null,
      errors: [...errors], pending: [...pending.values()], completed: [...completed],
      focus: { active: target(document.activeElement), events: [...focus] },
      app: app ? {
        host: window.__loom.activeHostID(), wsId: app.wsId,
        workspaceStatus: window.__loom.term.workspaceStatus(),
        workspace: app.ws, workspaces: app.workspaces, projects: app.projects,
        ctx: app.ui.ctx, contexts: app.ui.contexts,
        terminals: [...app.terms.keys()],
      } : null,
    };
  };
}

export const startupDiagnosticsSource = `(${observeStartup.toString()})()`;

export async function startupSnapshot(page, { error = null, pageErrors = [] } = {}) {
  let snapshot;
  try { snapshot = await page.evaluate('window.__argoStartupProbe?.() || { probeMissing: true }'); }
  catch (e) { snapshot = { snapshotError: String(e?.stack || e) }; }
  return { error: error ? String(error?.stack || error) : null, pageErrors, ...snapshot };
}
