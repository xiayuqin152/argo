// review-client: the one place that knows loomd's /api/review/* contract
// (internal/review http.go). Every call goes over the bridge socket as
//   {id, type:"review", method, path, body?}
// and resolves to the JSON result or rejects with loomd's error text. loomd
// fills in ws= from the window's binding, so no call passes it.
'use strict';

function qs(params) {
  const parts = [];
  for (const [k, v] of Object.entries(params || {})) {
    if (v === undefined || v === null || v === '') continue;
    for (const x of Array.isArray(v) ? v : [v]) parts.push(`${encodeURIComponent(k)}=${encodeURIComponent(String(x))}`);
  }
  return parts.length ? '?' + parts.join('&') : '';
}

// noteId guards the {id} path segment.
function noteId(id) {
  if (typeof id !== 'string' || !/^[A-Za-z0-9._-]{1,128}$/.test(id)) throw new Error('评论 id 不合法');
  return id;
}

// createClient wraps call(method, path, body) → Promise<result>.
function createClient(call) {
  const get = (p, params) => call('GET', '/api/review/' + p + qs(params));
  const post = (p, body) => call('POST', '/api/review/' + p, body || {});
  return {
    // {compare, files:[{path, oldPath?, status, added, removed, binary?, test}], totals, unchanged?}
    files: (repo, spec, unchanged) => get('files', Object.assign({ repo, unchanged: unchanged ? '1' : '' }, spec)),
    // {ref, matches:[{path, line, text}], truncated}
    grep: (repo, ref, q) => get('grep', { repo, ref, q }),
    // {ref, source, label}: the base a branch comparison uses without one (FT71-01)
    defaultBase: (repo) => get('default-base', { repo }),
    // {paths:[…]}: files whose viewed mark still matches the content at ref ("" = working tree)
    viewed: (repo, ref) => get('viewed', { repo, ref }),
    setViewed: (repo, ref, path, viewed) => post('viewed', { repo, ref, path, viewed }),

    // Local threads (Note): GET returns [Note]. onto (a full commit id, RV-09)
    // adds note.onto {ref, startLine, endLine, outdated} to threads written
    // on an older commit of its history.
    notes: (repo, onto) => get('notes', { repo, onto }),
    createNote: (n) => post('notes', n),
    reply: (id, body) => post(`notes/${noteId(id)}/reply`, { body }),
    updateNote: (id, patch) => call('PUT', `/api/review/notes/${noteId(id)}`, patch),
    deleteNote: (id) => call('DELETE', `/api/review/notes/${noteId(id)}`),
    // send: mode "ask" | "fix", target {target:"terminal", to?} | {target:"new", cli};
    // to {run?, terminal?, name?} is who the page delivers to (RV-04) → {text, task?, ids}
    send: (ids, mode, target, instruction) => post('notes/send', Object.assign({ ids, mode, instruction: instruction || undefined }, target)),
    // Terminal text is marked sent only after the page's requestId result.
    confirmSent: (requestId) => post('notes/send/confirm', { requestId }),

    // MR (extension backend output passed through as JSON). refresh=1 bypasses the
    // backend's read cache for an explicit user refresh or a write guard.
    openMR: (mr, repo, fetch) => post('mr/open', { mr, repo: repo || undefined, fetch: !!fetch }),
    mrGet: (mr, opts) => get('mr/get', { mr, refresh: opts && opts.refresh ? '1' : '' }),
    mrComments: (mr, opts) => get('mr/comments', { mr, refresh: opts && opts.refresh ? '1' : '' }),
    mrFileReview: (mr, opts) => get('mr/file-review', { mr, refresh: opts && opts.refresh ? '1' : '' }),
    mrSetFileReview: (mr, files, viewed) => post('mr/file-review', { mr, files, viewed }),
    mrSubmit: (mr, head, notes, body) => post('mr/submit', { mr, head, notes, body: body || undefined }),
    mrReply: (mr, thread, body) => post('mr/reply', { mr, thread, body }),
    mrResolve: (mr, thread, resolved) => post('mr/resolve', { mr, thread, resolved }),
  };
}

module.exports = { createClient, qs };
