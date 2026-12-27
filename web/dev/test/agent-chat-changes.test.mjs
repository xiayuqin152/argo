import test from 'node:test';
import assert from 'node:assert/strict';
import { projectChat } from '../../js/agent-chat-tools-model.js';
import { changeLines, patchSelection } from '../../js/change-lines.js';

const message = id => ({ id, type: 'message', role: 'user', text: 'update files' });
const tool = (id, name, args, extra = {}) => ({ id, name, type: 'tool', call: id, cwd: '/work', text: JSON.stringify(args), ...extra });
const result = (call, extra = {}) => ({ id: 'result:' + call, type: 'result', call, text: 'ok', ...extra });
const patch = (id, content, extra) => tool(id, 'apply_patch', { input: `*** Begin Patch\n${content}\n*** End Patch` }, extra);
const changes = (items, edges) => projectChat(items, null, edges).groups.filter(g => g.changes).map(g => g.changes);

test('a turn gets one summary after progress, compaction and a final answer', () => {
  const edit = patch('a', '*** Update File: ./a/x.go\n@@\n-old\n+new\n+extra\n*** Add File: b/x.go\n+foo');
  const rows = [message('u'), edit, result('a'), { type: 'event', name: 'compact', id: 'compact', text: 'compact' },
    { type: 'message', id: 'm', role: 'assistant', text: 'done' }, message('u2'), tool('r', 'Read', { path: 'x.go' })];
  const projection = projectChat(rows);
  const visible = projection.groups.filter(g => g.changes);
  assert.equal(visible.length, 1);
  assert.equal(visible[0].id, 'turn:m');
  assert.deepEqual(visible[0].changes.files.map(f => f.path), ['/work/a/x.go', '/work/b/x.go']);
  assert.deepEqual(visible[0].changes.counts, { added: 3, removed: 1 });
  assert.doesNotMatch(visible[0].changes.files[0].edits[0].patch, /foo/);
  assert.deepEqual(changes([message('u'), edit]), []);
  assert.deepEqual(changes([message('u'), edit, result('a', { failed: true })]), []);
  assert.deepEqual(changes([tool('b', 'exec', { input: edit.text }), result('b')]), []);
});

test('renames keep both names, resolve against the recorded cwd and preserve the patch order', () => {
  const start = patch('a', '*** Update File: pkg/one\n@@\n-o\n+n', { completed: true });
  const move = patch('b', '*** Update File: /work/pkg/one\n*** Move to: pkg/two\n@@\n-n\n+m', { completed: true });
  const [turn] = changes([start, { ...start, id: 'replayed' }, move]);
  assert.equal(turn.files.length, 1);
  assert.equal(turn.files[0].oldPath, '/work/pkg/one');
  assert.equal(turn.files[0].path, '/work/pkg/two');
  assert.equal(turn.files[0].status, 'R');
  assert.equal(turn.files[0].edits.length, 2);
  assert.equal(turn.counts, null);
  assert.equal(changes([start, message('new'), move]).length, 2);
  const [removed] = changes([patch('c', '*** Delete File: a', { completed: true })]);
  assert.equal(removed.files[0].status, 'D');
  assert.equal(removed.counts, null);
});

test('native files use the keyed JSON including reserved names and moves, without inventing source coordinates', () => {
  const row = tool('fc', '文件改动', {
    path: { type: 'update', unified_diff: '@@ -11 +12 @@\n-x\n+y', move_path: 'next' },
    input: { type: 'add', content: 'x\ny\n' },
    file: { type: 'delete', content: 'gone\n' },
  }, { completed: true, cwd: '' });
  const [turn] = changes([row]);
  assert.deepEqual(turn.files.map(f => [f.path, f.status, f.open]), [['next','R',false], ['input','A',false], ['file','D',false]]);
  assert.deepEqual(turn.counts, { added: 3, removed: 2 });
  assert.equal(changes([{ ...row, failed: true }]).length, 0);
});

test('Claude overwrites, replace-all and MultiEdit require a result patch for net line counts', () => {
  const diff = '--- /dev/null\n+++ b/a\n+body\n';
  for (const name of ['Write', 'MultiEdit', 'Edit']) {
    const call = tool('x', name, { file_path: 'a', replace_all: true }, { diff });
    const [estimated] = changes([call, result('x')]);
    assert.equal(estimated.counts, null);
    assert.equal(estimated.files[0].status, 'M');
    const exact = '--- a/a\n+++ b/a\n@@ -1 +1,2 @@\n-a\n+b\n+c\n';
    const [reported] = changes([call, result('x', { diff: exact })]);
    assert.equal(reported.files[0].edits[0].patch, exact);
    assert.deepEqual(reported.counts, { added: 2, removed: 1 });
  }
  const [created] = changes([tool('create', 'Write', { file_path: 'a' }, { diff }), result('create', { text: 'File created successfully at: /work/a' })]);
  assert.equal(created.files[0].status, 'A');
  assert.deepEqual(created.counts, { added: 1, removed: 0 });
});

test('clipped windows use partial labels only for the affected turns and never count hidden edits', () => {
  const call = patch('x', '*** Add File: test.txt\n+line', { completed: true });
  const rows = [call, message('m'), { ...call, id: 'y', call: 'y' }];
  const before = changes(rows, { older: true });
  assert.deepEqual(before.map(c => c.partial), [true, false]);
  assert.equal(before[0].counts, null);
  assert.deepEqual(changes(rows, { later: true }).map(c => c.partial), [false, true]);
  assert.equal(changes([{ ...call, truncated: true, truncatedFields: ['diff'] }])[0].counts, null);
  assert.deepEqual(changes([{ ...call, truncated: true, truncatedFields: ['output'] }])[0].counts, { added: 1, removed: 0 });
});

test('unified diff lines jump only to retained new-side coordinates', () => {
  const rows = [...changeLines('--- a/x\n+++ b/x\n@@ -3,2 +5,3 @@ name\n before\n--- a/not-a-header\n+++ b/not-a-header\n+new\n\\ No newline at end of file\n@@ -12 +15 @@\n-old\n+tail\n')];
  assert.deepEqual(rows.map(r => r.newLine), [0,0,0,5,0,6,7,0,0,0,15]);
  assert.deepEqual(rows.map(r => r.oldLine), [0,0,0,3,4,0,0,0,0,12,0]);
  assert.deepEqual(rows.slice(4, 6).map(r => r.kind), ['del','add']);
  assert.equal([...changeLines('@@\n+body')][1].newLine, 0);
});

test('only an apply_patch rejection on the first receipt line cancels the edit', () => {
  const edit = patch('x', '*** Add File: a\n+line');
  for (const text of ['apply_patch verification failed: missing', 'patch rejected by user\r\nmore', 'apply_patch rejected: edit']) {
    assert.deepEqual(changes([edit, result('x', { text })]), []);
    assert.deepEqual(changes([{ ...edit, output: text }]), []);
    assert.equal(changes([edit, result('x', { text: 'ok\n' + text })]).length, 1);
  }
  const write = tool('w', 'Edit', { file_path:'test', old_string:'old', new_string:'new' });
  assert.equal(changes([write, result('w', {text:'patch rejected by user'})]).length, 1);
});

test('Git headers hide repeated file names but preserve modes, rename details and hunk content', () => {
  const patch = 'diff --git a/a b/b\nold mode 100644\nnew mode 100755\nrename from a\nrename to b\nindex a..b\n--- a/a\n+++ b/b\n@@ -1 +1 @@\n--- a/old\n+++ b/new';
  const lines = [...changeLines(patch)];
  assert.deepEqual(lines.map(r => r.text), ['old mode 100644','new mode 100755','rename from a','rename to b','@@ -1 +1 @@','--- a/old','+++ b/new']);
  assert.deepEqual(lines.slice(-2).map(r => [r.kind, r.oldLine, r.newLine]), [['del',1,0],['add',0,1]]);
});

test('review selections keep the side, empty lines and indentation without inventing gaps', () => {
  const diff = '@@ -2,3 +2,4 @@\n a\n- old\n+ new\n+\n c\n@@ -10 +11 @@\n-he\n+she\n';
  assert.equal(patchSelection(diff, 'old', 2, 4), 'a\n old\nc');
  assert.equal(patchSelection(diff, 'new', 2, 5), 'a\n new\n\nc');
  assert.equal(patchSelection(diff, 'new', 4, 4), '');
  assert.equal(patchSelection(diff, 'new', 11, 11), 'she');
  assert.equal(patchSelection(diff, 'new', 5, 11), undefined);
});
