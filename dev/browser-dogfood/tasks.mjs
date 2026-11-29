// Agent task policy. All state, refs, action results and verification come
// from loomd browser output. No DOM evaluation or screenshot recognition.
export async function readTreeBranch(cli, label) {
  const command = async (...args) => {
    const r = await cli(...args); if (r.code !== 0) throw new Error(r.out.trim()); return r.out;
  };
  const found = await command('find', '--role', 'tree');
  const roots = [...found.matchAll(/\[ref=([^\]]+)\]/g)].map(x => x[1]);
  if (roots.length !== 1) throw new Error('需要唯一的 tree 容器；下一步：loomd browser snapshot --max 120\n' + found);
  const root = roots[0];
  const snap = await command('snapshot', '--root', '@' + root, '--max', '120');
  const lines = snap.split('\n');
  const branches = lines.flatMap((line, index) => {
    const m = /^(\s*)- treeitem ("(?:[^"\\]|\\.)*")/.exec(line);
    return m && JSON.parse(m[2]).includes(label) ? [{ line, index, indent: m[1].length }] : [];
  });
  if (branches.length !== 1) throw new Error(`找到 ${branches.length} 个树节点 ${label}；下一步：loomd browser snapshot --max 120`);
  const branch = branches[0], children = [];
  for (let i = branch.index + 1; i < lines.length && lines[i].length - lines[i].trimStart().length > branch.indent; i++) children.push(lines[i]);
  const ref = /\[ref=([^\]]+)\]/.exec(branch.line)?.[1];
  const expanded = branch.line.includes('[expanded]');
  const trigger = /(?:button|img)[^\n]*\[ref=([^\]]+)\]/.exec(children.join('\n'))?.[1];
  if (!expanded && !ref && !trigger) throw new Error(`树节点 ${label} 尚无可操作 ref；下一步：loomd browser find --role treeitem --name ${JSON.stringify(label)} --root @${root}`);
  return { ref: ref ? '@' + ref : undefined, expanded, trigger };
}

export async function runTasks({ cli, origin, project, shots, setScenario, args }) {
  const option = k => args.includes(k) ? args[args.indexOf(k) + 1] : null;
  const after = option('--phase') === 'after';
  const results = [];
  const command = async (...a) => { const r = await cli(...a); if (r.code !== 0) throw new Error(r.out.trim()); return r.out; };
  const find = async (...q) => { const out = await command('find', ...q); const refs = [...out.matchAll(/\[ref=([^\]]+)\]/g)].map(m => '@' + m[1]); if (!refs.length) throw new Error(out.trim()); return refs[0]; };
  const button = async name => { try { return await find('--role', 'button', '--name', name, '--exact'); } catch { return text(name); } };
  const click = async name => command('click', await button(name), '--diff');
  const text = (name, ...rest) => find('--text', name, '--exact', ...rest);
  const findMenu = async name => { try { return await find('--role', 'menuitem', '--name', name, '--exact'); } catch { return text(name); } };
  const expect = async value => { const snap = await command('snapshot'); if (!snap.includes(value)) { const plain = after ? await command('text') : ''; if (!plain.includes(value)) throw new Error('快照没有预期结果：' + value + '\n' + snap); } return snap; };
  const progress = async () => {
    for (let n = 0; n < 25; n++) {
      const out = await command('find', '--role', 'progressbar');
      const ref = /\[ref=([^\]]+)\]/.exec(out)?.[1];
      if (ref) { await command('snapshot', '--root', '@' + ref); if (!out.includes('[value=\"25\"]')) throw new Error('没有读到 25% 的上传进度：' + out); return; }
    }
    throw new Error('没有读到上传进度');
  };
  const run = async (lib, task, name, fn) => {
    if (option('--lib') && option('--lib') !== lib || option('--task') && Number(option('--task')) !== task) return;
    const scenario = `${lib}/${task}/${name}`;
    setScenario(scenario);
    let ok = false, reason = '';
    try { await command('goto', `${origin}/?lib=${lib}&task=${task}`); await fn(lib); ok = true; }
    catch (e) { reason = e.message; await cli('snapshot', '--max', '100'); }
    results.push({ scenario, lib, task, ok, reason });
    console.log(`${ok ? 'PASS' : 'GAP '} ${scenario}${ok ? '' : ': ' + reason.split('\n')[0]}`);
  };
  for (const lib of ['arco', 'semi', 'ant']) {
    for (const [name, value] of [['单选客户', '客户 0500'], ['多选客户', '客户 0450'], ['搜索客户', '客户 0350']]) await run(lib, 1, name, async () => {
      const root = await find('--testid', name);
      let combo;
      try { combo = await find('--role', 'combobox', '--root', root); } catch { combo = root; }
      if (args.includes('--inspect-select')) { await command('click', combo); await command('wait', '--text', '客户 0001'); await command('snapshot'); return; }
      const choose = async label => {
        if (!after) { await command('select', combo, label); return; }
        const visible = await command('snapshot', '--root', root, '--max', '35');
        if (!visible.includes('[expanded]')) {
          const trigger = /\[ref=([^\]]+)\].*\[cursor=pointer\]/.exec(visible)?.[1];
          await command('click', trigger ? '@' + trigger : combo);
          await command('wait', '--text', '客户 0001');
        }
        if (name === '搜索客户') {
          let input; try { input = await find('--role', 'textbox', '--root', combo); } catch { input = combo; }
          await command('fill', input, label);
        }
        let option;
        try { option = await find('--role', 'option', '--name', label, '--scroll', '--scroll-steps', '1'); } catch { option = await find('--text', label, '--exact', '--scroll', '--scroll-steps', '200'); }
        await command('click', option);
      };
      await choose(value);
      if (name === '多选客户') await choose('客户 0451');
      await expect(name === '单选客户' ? '单选：500' : name === '多选客户' ? '多选：450,451' : '搜索：350');
    });
    for (const name of ['级联组织', '树形组织']) await run(lib, 2, name, async () => {
      const root = await find('--testid', name);
      // A labelled group gives the same discoverable scope as an Agent's
      // snapshot, including libraries with an unnamed combobox trigger.
      let at;
      try { at = await find('--role', 'combobox', '--root', root); } catch { at = await find('--placeholder', name); }
      await command('click', at);
      for (const label of ['华东区', '上海市', '浦东团队']) {
        if (name !== '树形组织') { await command('click', await text(label)); continue; }
        const branch = await readTreeBranch(cli, label);
        if (label === '浦东团队') {
          if (!branch.ref) throw new Error('叶节点尚无可操作 ref；下一步：loomd browser snapshot --max 120');
          await command('click', branch.ref); continue;
        }
        if (!branch.expanded) {
          if (branch.trigger) await command('click', '@' + branch.trigger);
          else await command('press', branch.ref, 'ArrowRight');
        }
        await command('wait', '--text', label === '华东区' ? '上海市' : '浦东团队');
      }
      await expect('pudong');
    });
    await run(lib, 3, '输入日期', async () => {
      const ref = await find('--placeholder', '拜访日期');
      await command('fill', ref, '2026-11-16'); await command('press', ref, 'Enter');
      await expect('2026-11-16');
    });
    await run(lib, 3, '日期面板', async () => {
      await command('click', await find('--placeholder', '拜访日期'));
      await command('click', await text('18'));
      await expect('2026-11-18');
    });
    await run(lib, 3, '输入日期范围', async () => {
      const start = await find('--placeholder', '开始日期');
      await command('fill', start, '2026-11-16'); await command('press', start, 'Tab');
      const end = await find('--placeholder', '结束日期');
      await command('fill', end, '2026-11-20'); await command('press', end, 'Enter');
      await expect('2026-11-20');
    });
    await run(lib, 4, '校验修正提交', async () => {
      const email = await find('--label', '邮箱'), name = await find('--label', '姓名');
      await command('fill', email, 'invalid'); await command('fill', name, '测试客户');
      await click('提交表单'); await expect('请输入有效邮箱地址');
      await command('fill', email, 'agent@example.test'); await click('提交表单'); await expect('表单提交成功');
    });
    await run(lib, 5, '弹窗', async () => {
      await click('新建客户'); await command('fill', await find('--placeholder', '弹窗客户名'), '华东客户'); await click('保存客户'); await expect('弹窗已保存：华东客户');
    });
    await run(lib, 5, '抽屉', async () => {
      await click('打开详情抽屉'); await command('fill', await find('--placeholder', '抽屉备注'), '已联系'); await click('保存详情'); await expect('抽屉已保存：已联系');
    });
    await run(lib, 6, '虚拟第500行', async () => {
      const root = await find('--testid', '客户长表格');
      let row;
      if (after) row = await find('--text', '客户记录 0500', '--exact', '--root', root, '--scroll', '--scroll-steps', '200');
      else {
        for (let n = 0; n <= 65; n++) {
          const out = await command('find', '--text', '客户记录 0500', '--exact', '--root', root);
          if (out.includes('[ref=')) { row = '@' + /\[ref=([^\]]+)\]/.exec(out)[1]; break; }
          // Use only the visible text cell discovered by snapshot, then its
          // nearest scroll container; no knowledge of library DOM/CSS.
          const snap = await command('snapshot', '--root', root, '--viewport', '--max', '40');
          const cell = /(?:cell|generic|text) [^\n]*客户记录[^\n]*\[ref=([^\]]+)\]/.exec(snap)?.[1] || /generic \[ref=([^\]]+)\]: 客户记录/.exec(snap)?.[1];
          if (!cell) throw new Error('快照没有可滚动的记录 ref\n' + snap);
          await command('scroll', '@' + cell, '0', '500');
        }
      }
      if (!row) throw new Error('65 次滚动仍没找到第 500 行');
      const edit = await button('编辑 500'); await command('click', edit); await expect('已编辑：500');
    });
    await run(lib, 6, '横向滚动与分页', async () => {
      const edit = await button('编辑 1'); await command('scroll', edit, '1100', '0'); await command('click', edit); await expect('已编辑：1');
      // Pagination is inspected semantically; exact visible page text is
      // available even if the library omitted a named pagination button.
      await command('click', await text('2')); await expect('当前页：2');
    });
    for (const [name, message] of [['保存并提示', '客户保存成功'], ['失败并提示', '客户保存失败：余额不足']]) await run(lib, 7, name, async () => {
      const out = await command('click', await button(name));
      if (!out.includes(message)) throw new Error('动作反馈遗漏瞬时消息：' + message + '\n' + out);
      await shots(`${lib}-${name}`);
    });
    await run(lib, 8, '开关复选单选', async () => {
      await command('click', await find('--role', 'switch')); await command('click', after ? await text('接受协议') : await find('--role', 'checkbox', '--name', '接受协议'));
      await command('click', after ? await text('手动') : await find('--role', 'radio', '--name', '手动')); await expect('[checked]');
    });
    await run(lib, 8, '数字滑块', async () => {
      const number = await find('--placeholder', '预算'); await command('fill', number, '88'); await command('press', number, 'Tab');
      const slider = await find('--role', 'slider'); await command('press', slider, 'ArrowRight'); await expect('88');
    });
    await run(lib, 8, '标签页', async () => { await command('click', await find('--role', 'tab', '--name', '报表', '--exact')); await expect('报表内容'); });
    await run(lib, 8, 'hover二级菜单', async () => { await command('hover', await find('--role', 'heading', '--name', '常用控件')); await command('hover', await button('更多操作')); await command('wait', '--text', '导出'); await command('hover', await findMenu('导出')); await command('wait', '--text', '导出 CSV'); await command('click', await findMenu('导出 CSV')); });
    await run(lib, 8, 'tooltip', async () => { await command('hover', await find('--role', 'heading', '--name', '常用控件')); await command('hover', await button('预算说明')); await command('wait', '--text', '预算按日结算'); await expect('预算按日结算'); });
  }
  await run('ant', 9, 'Quill编辑', async () => {
    const snap = await command('snapshot');
    const ref = /(?:textbox|generic) [^\n]*\[ref=([^\]]+)\][^\n]*(?:contenteditable|editable)/.exec(snap)?.[1];
    if (!ref) throw new Error('快照没有可识别的 contenteditable 输入目标\n' + snap);
    await command('fill', '@' + ref, '投放计划'); await command('press', '@' + ref, 'Control+A'); await command('press', 'Control+B'); await command('press', 'End'); await command('press', 'Enter'); await command('press', 'Control+B'); await command('type', '-'); await command('press', 'Space'); await command('type', '第一项'); await expect('<strong>'); await expect('<ul>');
  });
  await run('ant', 10, 'dnd-kit排序', async () => { await command('drag', await button('任务甲'), await button('任务丙')); await expect('顺序：任务乙 → 任务丙 → 任务甲'); });
  await run('ant', 11, '按钮上传', async () => { await command('upload', await button('上传文件'), project + '/sample.txt'); await progress(); await command('wait', '--text', '上传完成：sample.txt'); await expect('sample.txt'); });
  await run('ant', 11, '拖拽区上传', async () => { const zone = await text('将文件拖到这里'); await command('upload', zone, project + '/sample.txt'); await progress(); await command('wait', '--text', '上传完成：sample.txt'); await expect('sample.txt'); });
  await run('ant', 12, '弹窗授权', async () => {
    const tabs = await command('tabs'); const main = /\*\s+(t\d+)/.exec(tabs)?.[1];
    await click('公司账号登录');
    const opened = await command('tabs'); const popup = /\s(t\d+)\t[^\n]*(?:公司账号授权|authorize\.html)/.exec(opened)?.[1];
    if (!popup) throw new Error('标签目录没有授权弹窗\n' + opened);
    await command('use', popup); await command('click', await button('确认授权')); await command('use', main); await expect('已登录：测试用户');
  });
  return results;
}
