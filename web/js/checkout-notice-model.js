// Checkout notices (FT33-03/04), the parts without DOM: the text of one
// notice for the Agent pane head and which notice to show. loomd sends a
// run's notices as `checkout` (internal/server/checkout_watch.go).
// node --test web/dev/test/checkout-notice.test.mjs
import { whenText } from './time-text.js';

const name = (a) => (a?.title ? `「${a.title}」` : '「Agent」');
const clock = (at) => whenText(at);
const who = (n) => (n.by ? `由${name(n.by)}执行` : '执行者未知');
const fileList = (files) => {
  const list = (files || []).slice(0, 6).join('、');
  return files?.length > 6 ? `${list} 等 ${files.length} 个` : list;
};

// {short, title, action: 'commit'|'dismiss'}
export function noticeText(n) {
  const t = clock(n.at);
  // BG67-01: files whose earlier commits could not be read count too, and
  // the hint says they are unchecked.
  const unchecked = n.unchecked || [];
  const k = (n.files?.length || 0) + unchecked.length;
  const why = n.kind === 'discard' ? '可能没有被撤销' : '可能已经提交过';
  const partial = unchecked.length ? `；部分文件未核对（git 查询超时，${why}）：${fileList(unchecked)}` : '';
  const all = fileList([...(n.files || []), ...unchecked]);
  const mark = unchecked.length ? '（部分未核对）' : '';
  const sha = (n.commit || '').slice(0, 7);
  switch (n.kind) {
    case 'commit':
      return n.self
        ? { short: `提交含 ${n.owner?.title || 'Agent'} 的 ${k} 个文件${mark}`, action: 'commit',
          title: `你的提交 ${sha} 带走了${name(n.owner)}改过的 ${k} 个文件：${fileList([...(n.files || []), ...unchecked])}（${t}）${partial}\n点击查看这次提交` }
        : { short: `${n.by?.title || 'Agent'} 提交了你的 ${k} 个文件${mark}`, action: 'commit',
          title: `${name(n.by)}的提交 ${sha} 带走了你改过的 ${k} 个文件：${fileList([...(n.files || []), ...unchecked])}（${t}）。这部分不会再出现在 git diff 里${partial}\n点击查看这次提交` };
    case 'discard': // BG67-02: git checkout -- f / checkout . / restore
      return n.self
        ? { short: `撤销了 ${n.owner?.title || 'Agent'} 的 ${k} 个文件${mark}`, action: 'dismiss',
          title: `你的撤销改动把${name(n.owner)}改过的 ${k} 个文件放回了 HEAD：${all}（${t}）${partial}\n点击知道了` }
        : { short: `${n.by?.title || 'Agent'} 撤销了你的 ${k} 个文件${mark}`, action: 'dismiss',
          title: `${name(n.by)}执行了撤销改动（git checkout / restore，${t}），你改过的 ${k} 个文件回到了 HEAD：${all}。这些改动没有提交过${partial}\n点击知道了` };
    case 'update':
      return { short: `代码被 ${n.op} 更新`, action: 'dismiss', title: `工作区的代码被 git ${n.op} 改了（${who(n)}，${t}）\n点击知道了` };
    case 'branch':
      return { short: `分支 → ${n.to}`, action: 'dismiss', title: `分支从 ${n.from} 切到了 ${n.to}（${who(n)}，${t}）\n点击知道了` };
    case 'stash':
      return { short: '改动被暂存', action: 'dismiss', title: `工作区的未提交改动被 git stash 收走了，可能包括你的（${who(n)}，${t}）\n点击知道了` };
    case 'reset':
      return { short: '工作区被重置', action: 'dismiss', title: `工作区被重置到 ${n.to}（${who(n)}，${t}）\n点击知道了` };
  }
  return null;
}

// The newest notice not yet seen, or null.
export function currentNotice(list, seen) {
  for (let i = (list || []).length - 1; i >= 0; i--) {
    const n = list[i];
    if (n?.id && !seen.has(n.id) && noticeText(n)) return n;
  }
  return null;
}

// The ids seen, newest last, bounded.
export const rememberSeen = (ids, id, max = 200) => [...ids.filter((x) => x !== id), id].slice(-max);
