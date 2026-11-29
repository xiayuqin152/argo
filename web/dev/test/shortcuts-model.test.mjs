// node --test web/dev/test/ — FT8-01 「键盘快捷键」 list.
import test from 'node:test';
import assert from 'node:assert/strict';
import { shortcutList } from '../../js/shortcuts-model.js';

test('快捷键一览：只列有快捷键的命令，按类别分组，类别和组内都保持注册顺序', () => {
  const k = [{ spec: 'Mod+T' }];
  const cmds = [
    { id: 'a', title: '新建终端', category: '终端', keys: k },
    { id: 'b', title: '切换上下文', category: '上下文', keys: k },
    { id: 'c', title: '没有键', category: '终端', keys: [] },
    { id: 'd', title: '拆分', category: '终端', keys: k },
    { id: 'e', title: '隐藏的', category: '终端', keys: k, hidden: true },
    { id: 'f', title: '动态隐藏', category: '视图', keys: k, hidden: () => true },
    { id: 'g', title: '', category: '视图', keys: k },
    { id: 'h', title: '无类别', keys: k },
  ];
  assert.deepEqual(shortcutList(cmds).map((c) => c.id), ['a', 'd', 'b', 'h']);
});
