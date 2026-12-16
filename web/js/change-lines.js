// Keep the actual hunk coordinates. Edit snippets and apply_patch's bare @@
// markers lack line numbers, so only numbered hunks get source links.
export function* changeLines(patch) {
  let from = 0, to = 0, hunk = false, gitHeader = false;
  // Read only the visible batch, including in a patch with many tiny lines.
  for (let start = 0; start < patch.length;) {
    let end = patch.indexOf('\n', start);
    if (end < 0) end = patch.length;
    const text = patch.slice(start, end);
    start = end + 1;
    let oldLine = 0, newLine = 0, kind = '';
    if (text.startsWith('@@')) {
      const range = text.match(/^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/);
      from = Number(range?.[1] || 0);
      to = Number(range?.[2] || 0);
      kind = 'head';
      hunk = true;
    } else if (text.startsWith('diff --git ')) {
      gitHeader = true;
      hunk = false;
      from = to = 0;
      continue;
    } else if (gitHeader && !hunk && /^(?:index |--- |\+\+\+ )/.test(text)) {
      // The selected file is already named in the header. Keep modes, copies
      // and renames, and never filter a line inside the actual hunk.
      continue;
    } else if (!hunk && /^(?:--- (?:a\/|\/dev\/null)|\+\+\+ (?:b\/|\/dev\/null)|(?:new file|deleted file|old|new) mode |(?:copy|rename) (?:from|to) |similarity index )/.test(text)) {
      kind = 'head';
    } else if (text.startsWith('+')) {
      kind = 'add';
      if (to) newLine = to++;
    } else if (text.startsWith('-')) {
      kind = 'del';
      if (from) oldLine = from++;
    } else if (text.startsWith(' ')) {
      if (from) oldLine = from++;
      if (to) newLine = to++;
    }
    yield { text, oldLine, newLine, kind };
  }
}

// Extract only the selected side when a note is submitted. Line numbers
// entered manually may be outside the patch, where there is no preview.
export function patchSelection(patch, side, first, last) {
  const lines = [];
  for (const row of changeLines(patch)) {
    const line = side === 'old' ? row.oldLine : row.newLine;
    if (!line || line < first) continue;
    if (line !== first + lines.length) break;
    lines.push(row.text.slice(1));
    if (line === last) return lines.join('\n');
  }
}
