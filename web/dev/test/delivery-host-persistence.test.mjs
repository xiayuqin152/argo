// Drive the production selectors through two hosts with the same run ID.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as delivery from '../../js/delivery-model.js';
import * as multisend from '../../js/multisend-model.js';

const read = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const select = (source, start, end) => {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a);
  return source.slice(a, b);
};
const storage = () => {
  const data = new Map();
  return { getItem: (k) => data.get(k) ?? null, setItem: (k, v) => data.set(k, String(v)) };
};

test('drafts, discuss mode and sent history remain isolated by focused host and restore after switching back', () => {
  const localStore = storage(); let host = '';
  const d = read('delivery.js'), m = read('multisend.js');
  const code = `${select(d, 'let draftBox =', "window.addEventListener('storage'")}
    ${select(d, 'let discussStore =', '\n}',) }\n}`;
  const draftFns = vm.runInNewContext(`${code}; ({draftsNow,discussNow})`, { M:delivery, localStore, hostIdentity: () => host });
  const hostHistory = vm.runInNewContext(`${select(m, 'let sent =', '// Another Argo window')} ; hostHistory`, { M:multisend, storage:localStore, hostIdentity: () => host });
  host = 'server-a';
  let a = draftFns.draftsNow(); delivery.setDraft(a.map, localStore, a.key, 'same-run', {text:'A draft',caret:7,refs:[]});
  const ad = draftFns.discussNow(); delivery.setDiscuss(ad.set, localStore, ad.key, 'same-run', true);
  let ah = hostHistory(); multisend.recordSent(ah.list, ['same-run'], {text:'A message',at:1}); multisend.saveHistory(localStore, ah.key, ah.list);
  host = 'server-b';
  let b = draftFns.draftsNow(); assert.equal(b.map.has('same-run'), false);
  delivery.setDraft(b.map, localStore, b.key, 'same-run', {text:'B draft',caret:7,refs:[]});
  assert.equal(draftFns.discussNow().set.has('same-run'), false);
  let bh = hostHistory(); assert.equal(bh.list.has('same-run'), false);
  multisend.recordSent(bh.list, ['same-run'], {text:'B message',at:2}); multisend.saveHistory(localStore, bh.key, bh.list);
  host = 'server-a';
  assert.equal(draftFns.draftsNow().map.get('same-run').text, 'A draft');
  assert.equal(draftFns.discussNow().set.has('same-run'), true);
  assert.equal(hostHistory().list.get('same-run')[0].text, 'A message');
  host = 'server-b';
  assert.equal(draftFns.draftsNow().map.get('same-run').text, 'B draft');
  assert.equal(hostHistory().list.get('same-run')[0].text, 'B message');
});
