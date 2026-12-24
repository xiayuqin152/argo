// A chat turn is a record of successful edits. It is never reconstructed from
// the working tree, which may contain unrelated, newer or concurrent edits.
import { chatDiffCounts } from './agent-chat-model.js';

function patchSections(text) {
  const headers = [...text.matchAll(/^\*\*\* (Add|Update|Delete) File: (.+)$/gm)];
  const end = text.search(/^\*\*\* End Patch$/m);
  return headers.map(([header, action, path], i) => {
    const start = headers[i].index + header.length;
    const body = text.slice(start, headers[i + 1]?.index ?? (end < 0 ? undefined : end)).replace(/^\r?\n/, '');
    const move = body.match(/^\*\*\* Move to: (.+)\n?/);
    const patch = move ? body.slice(move[0].length) : body;
    return {
      path: move ? move[1] : path, oldPath: move ? path : '',
      status: move ? 'R' : action === 'Add' ? 'A' : action === 'Delete' ? 'D' : 'M',
      patch, exact: end >= 0 && action !== 'Delete', truncated: end < 0,
    };
  });
}

function nativeChange(path, change) {
  if (!change || typeof change !== 'object') return null;
  const move = typeof change.move_path === 'string' && change.move_path;
  const status = move ? 'R' : change.type === 'add' ? 'A' : change.type === 'delete' ? 'D' : 'M';
  let patch = typeof change.unified_diff === 'string' ? change.unified_diff : '';
  if (!patch && typeof change.content === 'string' && (status === 'A' || status === 'D')) {
    const sign = status === 'A' ? '+' : '-';
    if (change.content) patch = sign + change.content.replace(/\n$/, '').replaceAll('\n', '\n' + sign);
  }
  return { path: move || path, oldPath: move ? path : '', patch, status, exact: !!patch };
}

function editSections(info, key, args, result) {
  if (key === 'apply_patch') return patchSections(info.diff);
  if (key === '文件改动') {
    return Object.entries(args).map(([path, change]) => nativeChange(path, change)).filter(Boolean);
  }
  const path = info.paths[0];
  if (!path) return [];
  // Write contains the new content, including when overwriting an existing
  // file. A full write is not a count of additions unless it created the file.
  const created = key === 'write' && (result ? info.diff.startsWith('--- /dev/null\n') : /^File created successfully at:/.test(info.output));
  const exact = result || (key === 'write' ? created : !args.replace_all && key !== 'multiedit');
  return [{ path, status: created ? 'A' : 'M', patch: info.diff, exact, write: !result && key === 'write' && !created }];
}

export function toolEdits(info, key, args, resolve, result) {
  if (info.failed || !info.done) return [];
  const source = result || info;
  const clipped = source.truncatedFields
    ? source.truncatedFields.includes('diff') || (!result && source.truncatedFields.includes('text')) : source.truncated;
  const edits = [];
  for (const entry of editSections(info, key, args, result)) {
    if (!entry.path) continue;
    const { path, open } = resolve(info, entry.path);
    const oldPath = entry.oldPath ? resolve(info, entry.oldPath).path : '';
    const truncated = !!(entry.truncated || clipped);
    const counts = entry.exact && !truncated ? chatDiffCounts(entry.patch) : null;
    edits.push({ path, open, oldPath, status: entry.status, patch: entry.patch, truncated, write: entry.write,
      counts: counts && (counts.added || counts.removed) ? counts : null });
  }
  return edits;
}

export function sumCounts(files) {
  let added = 0, removed = 0;
  for (const file of files) {
    if (!file.counts) return null;
    added += file.counts.added;
    removed += file.counts.removed;
  }
  return { added, removed };
}

// Compaction and progress notices can split one assistant turn into several
// visual groups. Attach one summary to its last group, before the next prompt.
export function annotateTurnChanges(groups, { older, later } = {}, previousChanges = null) {
  const cache = new Map();
  let last = null, editTools = [], partialStart = !!older;
  function finish(clipped) {
    if (last && editTools.length) {
      const partialEdge = partialStart || !!clipped;
      const prev = previousChanges?.get(editTools[0]);
      if (prev && prev.partialEdge === partialEdge && prev.tools.length === editTools.length
        && editTools.every((t, i) => t === prev.tools[i])) {
        last.changes = prev.changes;
        cache.set(editTools[0], prev);
      } else {
        const files = new Map(), seen = new Set();
        let partial = partialEdge;
        for (const tool of editTools) {
          if (tool.call) {
            if (seen.has(tool.call)) continue;
            seen.add(tool.call);
          }
          for (const edit of tool.editFiles) {
            const { path, oldPath, status, counts, open } = edit;
            let file = files.get(oldPath || path);
            if (oldPath && file) files.delete(oldPath);
            if (!file) {
              file = { path, oldPath, open, status, counts, edits: [edit] };
            } else {
              // Consecutive edits can overlap. Keep each patch and omit a net
              // count unless the exact net difference is known.
              file.path = path;
              file.open = open;
              if (oldPath) file.oldPath ||= oldPath;
              file.status = status === 'D' ? 'D' : file.oldPath ? 'R' : file.status === 'A' ? 'A' : 'M';
              file.counts = null;
              file.edits.push(edit);
            }
            files.set(path, file);
            partial ||= !!edit.truncated;
          }
        }
        if (files.size) {
          const list = [...files.values()];
          const changes = { files: list, partial, counts: partial ? null : sumCounts(list) };
          last.changes = changes;
          cache.set(editTools[0], { tools: editTools, partialEdge, changes });
        }
      }
    }
    editTools = [];
    last = null;
    partialStart = false;
  }
  for (const group of groups) {
    if (group.kind === 'user') { finish(false); continue; }
    if (group.kind !== 'assistant') continue;
    last = group;
    for (const tool of group.children) {
      if (tool.editFiles?.length) editTools.push(tool);
    }
  }
  finish(later);
  return cache;
}
