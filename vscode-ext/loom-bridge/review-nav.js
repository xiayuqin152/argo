// review-nav: keyboard order of the review view (RV-15) — the next file to
// look at and the next open comment, across files and repositories, in the
// order the view lists them. Pure functions, covered by node --test.
'use strict';

const model = require('./review-model');

// fileOrder lists the files of the loaded groups in the tree's order (the
// same filter and layout), each with its group; notes feed is:commented and
// is:untouched as in the tree.
function fileOrder(groups, opts) {
  const o = Object.assign({ filter: '', layout: 'tree', notes: [] }, opts);
  const out = [];
  const walk = (group, nodes) => {
    for (const n of nodes) {
      if (n.kind === 'dir') walk(group, n.children);
      else out.push({ group, repo: group.repo, path: n.file.path, file: n.file });
    }
  };
  for (const g of groups) {
    if (!g.compare) continue;
    const files = model.fileEntries(g, { filter: o.filter, commented: commentCounts(o.notes, g.repo), untouched: untouchedPaths(o.notes, g.repo) });
    // FT71-02: as the view lists them, generated files after the others.
    walk(g, model.buildTree(files.filter((f) => !f.generated), o.layout));
    walk(g, model.buildTree(files.filter((f) => f.generated), 'flat'));
  }
  return out;
}

// needsLook: a changed file that can carry a 「已看」 mark and has none.
// Generated files (FT71-02) need none.
function needsLook(e) {
  return !e.file.unchanged && !e.file.generated && e.file.status !== 'D' && !e.group.viewed.has(e.path);
}

// nextUnviewed is the first file after cur (dir 1) or before it (dir -1)
// that still needs a look, wrapping around; cur itself only when it is the
// last one left. cur {repo, path} may be null or not in the list.
function nextUnviewed(order, cur, dir = 1) {
  const n = order.length;
  if (!n) return null;
  const at = cur ? order.findIndex((e) => e.repo === cur.repo && e.path === cur.path) : -1;
  const start = at >= 0 ? at : (dir > 0 ? -1 : n);
  for (let k = 1; k <= n; k++) {
    const e = order[(((start + dir * k) % n) + n) % n];
    if (needsLook(e)) return e;
  }
  return null;
}

// noteOrder is the comments the keyboard visits: unresolved or with a new
// answer, by file and line like the view's 「评论」 group.
function noteOrder(notes) {
  return notes.filter((n) => n.status !== 'resolved' || n.unread).map((n) => ({ note: n, abs: model.joinPath(n.repo, n.path) }))
    .sort((a, b) => (a.abs !== b.abs ? (a.abs < b.abs ? -1 : 1) : a.note.startLine - b.note.startLine));
}

// nextNote steps from cur {id?, abs?, line?}: from that comment when the
// cursor still sits on it (two comments may share a line), else from the
// cursor position; wraps around.
function nextNote(list, cur, dir = 1) {
  const n = list.length;
  if (!n) return null;
  const c = cur || {};
  let at = c.id ? list.findIndex((e) => e.note.id === c.id) : -1;
  if (at >= 0 && c.abs && (list[at].abs !== c.abs || (list[at].note.outdated ? 1 : list[at].note.startLine) !== c.line)) at = -1;
  if (at >= 0) return list[(((at + dir) % n) + n) % n].note;
  if (!c.abs) return (dir > 0 ? list[0] : list[n - 1]).note;
  const cmp = (e) => (e.abs !== c.abs ? (e.abs < c.abs ? -1 : 1) : e.note.startLine - c.line);
  if (dir > 0) return (list.find((e) => cmp(e) > 0) || list[0]).note;
  for (let i = n - 1; i >= 0; i--) if (cmp(list[i]) < 0) return list[i].note;
  return list[n - 1].note;
}

// notesInView is what the 「评论」 group lists (RV-12): by default the
// unresolved comments on the files of the loaded comparison, and every new
// answer wherever it is; scope.resolved adds resolved ones, scope.others the
// ones on other files of the window's repositories. Without a loaded
// comparison every file counts.
function notesInView(notes, groups, scope, filter) {
  // FT71-03: is:untouched lists exactly the comments whose code the Agent
  // did not change after 让 Agent 改, on any file.
  if (model.parseFilter(filter).is.includes('untouched')) return notes.filter(model.untouched);
  const s = scope || {};
  const loaded = groups.filter((g) => g.compare);
  const files = new Set();
  for (const g of loaded) for (const f of g.files || []) files.add(model.joinPath(g.repo, f.path));
  return notes.filter((n) => n.unread || ((s.resolved || n.status !== 'resolved')
    && (s.others || !loaded.length || files.has(model.joinPath(n.repo, n.path)))));
}

function noteScopeText(scope) {
  const s = scope || {};
  return `显示：${s.others ? '所有文件' : '当前对比的文件'}上${s.resolved ? '全部' : '未解决'}的评论`;
}

// viewedCount is the 「已看 x/y」 progress of the loaded groups: files that
// can carry the mark, and how many have it.
function viewedCount(groups) {
  let viewed = 0, total = 0;
  for (const g of groups) {
    for (const f of g.files || []) {
      if (f.status === 'D' || f.generated) continue; // FT71-02: generated files ask for no look
      total++;
      if (g.viewed && g.viewed.has(f.path)) viewed++;
    }
  }
  return { viewed, total };
}

// commentCounts maps the paths of repo to their number of open comments.
function commentCounts(notes, repo) {
  const out = new Map();
  for (const n of notes) if (n.repo === repo && n.status !== 'resolved') out.set(n.path, (out.get(n.path) || 0) + 1);
  return out;
}

// untouchedPaths are the paths of repo with a comment is:untouched finds.
function untouchedPaths(notes, repo) {
  return new Set(notes.filter((n) => n.repo === repo && model.untouched(n)).map((n) => n.path));
}

module.exports = { fileOrder, needsLook, nextUnviewed, noteOrder, nextNote, notesInView, noteScopeText, viewedCount, commentCounts, untouchedPaths };
