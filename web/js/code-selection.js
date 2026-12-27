import { positionAt, sourceLanguage } from './code-source-model.js';

const LIMIT = 64 << 10;
export function sourceReference(state, path, version, dirty) {
  const { doc, selection: { main: { from, to, empty } } } = state;
  if (to - from > LIMIT) return null;
  const text = doc.sliceString(from, to);
  if (text.length > LIMIT / 4 && new TextEncoder().encode(text).length > LIMIT) return null;
  const start = positionAt(doc, from), end = positionAt(doc, to);
  return { path, version, dirty, text, language: sourceLanguage(path).toLowerCase(), hasSelection: !empty,
    startLine: start.line, endLine: !empty && end.column === 1 ? end.line - 1 : end.line,
    selectionEndLine: end.line, startCharacter: start.column - 1, endCharacter: end.column - 1 };
}

// Selection notifications share a single destination per workspace. Order
// clears and selections across file switches, even on a slow connection.
export function selectionReporter(send) {
  const streams = new Map();
  return function publish(source, ref) {
    const { hostID, ws, path } = source;
    const key = JSON.stringify([hostID, ws]);
    let stream = streams.get(key);
    if (!ref?.text && stream?.owner !== source) return;
    if (!stream) {
      stream = { pending: Promise.resolve() };
      streams.set(key, stream);
    }
    const selection = ref?.text ? {
      text: ref.text, startLine: ref.startLine, endLine: ref.selectionEndLine,
      startCharacter: ref.startCharacter, endCharacter: ref.endCharacter,
    } : { text: '', startLine: 1, endLine: 1, startCharacter: 0, endCharacter: 0 };
    stream.owner = selection.text ? source : null;
    const done = stream.pending = stream.pending.then(() => send(hostID, { ws, path, ...selection }))
      .catch(err => console.warn('同步选区失败', err.message))
      .finally(() => { if (stream.pending === done && !stream.owner) streams.delete(key); });
    return done;
  };
}
