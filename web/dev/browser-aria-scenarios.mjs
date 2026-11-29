// Small, dependency-free HTML/ARIA patterns reproduced by real-library dogfood.
// Shared by node:test and mac/Tests/BrowserJS; never imports the real libraries.
import assert from 'node:assert/strict';
export const ariaPages = other => ({
  '/aria-safe-frame': `<!doctype html><iframe title="审批页" src="${other()}/aria-safe-replace" style="width:700px;height:400px"></iframe>`,
  '/aria-leaf': `<!doctype html><meta charset="utf-8"><div role="tree"><div role="treeitem" aria-label="浦东团队" onclick="window.selected=true"><span>浦东团队</span></div></div><script>window.selected=false</script>`,
  '/aria-safe-replace': `<!doctype html><meta charset="utf-8"><ul><li id="a">A<button onclick="this.closest('li').remove()">删除</button></li><li id="b">B<button onclick="this.closest('li').remove()">删除</button></li></ul>
    <button id="confirm" onclick="window.hits++">确定</button>
    <section role="group" aria-label="审批" id="approval"><button id="submit" onclick="window.hits++;this.replaceWith(this.cloneNode(true))">提交</button><input aria-label="草稿"></section>
    <div data-testid="anonymous" id="anonymous"><button id="anonymous-button">继续</button></div>
    <script>window.hits=0;window.replace=id=>{const el=document.getElementById(id);el.replaceWith(el.cloneNode(true))};</script>`,
  '/aria-virtual': `<!doctype html><meta charset="utf-8"><title>虚拟列表</title>
    <section aria-label="客户表" data-testid="table"><div role="grid" aria-label="客户记录" style="height:200px;width:400px;overflow:auto"><div style="height:15600px;position:relative" id="rows"></div></div></section>
    <script>const sc=document.querySelector('[role=grid]');function draw(){let first=Math.floor(sc.scrollTop/24);rows.innerHTML=Array.from({length:10},(_,n)=>{let i=first+n+1;return '<div role="row" style="position:absolute;top:'+((i-1)*24)+'px;height:24px" aria-label="记录 '+i+'"><button>编辑 '+i+'</button></div>'}).join('')}sc.addEventListener('scroll',draw);draw()</script>`,
  '/aria-clip': `<!doctype html><meta charset="utf-8"><div style="height:80px;overflow:hidden;width:300px"><div style="height:1000px;position:relative"><button style="position:absolute;top:120px" onclick="this.textContent='已点击'">裁剪选项</button><button style="position:absolute;top:75px;left:130px;height:40px" onclick="window.partialClicked=true">半可见选项</button></div></div><p>容器外内容</p><div style="height:20px;overflow:hidden"><button style="position:fixed;top:400px;left:100px" onclick="window.fixedClicked=true">浮层按钮</button></div>`,
  '/aria-value': '<!doctype html><meta charset="utf-8"><div role="progressbar" aria-label="上传进度" aria-valuenow="25" aria-valuemin="0" aria-valuemax="100"></div><div role="progressbar" aria-label="等待进度"></div><div role="slider" aria-label="音量" aria-valuenow="3" aria-valuetext="轻声"></div>',
  '/aria-frame': `<!doctype html><meta charset="utf-8"><iframe src="${other()}/aria-virtual"></iframe>`,
  '/aria-label': `<!doctype html><meta charset="utf-8"><style>label{display:block;padding:14px;width:220px;margin:10px} .hidden{display:none}.cover{position:relative}.cover input{position:absolute;width:12px;height:12px;left:12px;top:14px}.cover span{position:relative;background:white;display:block}</style>
    <label><input class="hidden" type="checkbox">同意协议</label>
    <label class="cover"><input type="radio" name="mode"><span>手动模式</span></label>
    <input class="hidden" id="external" type="checkbox"><label for="external">外部标签</label>
    <label><input class="hidden" type="checkbox" disabled>不可选择</label>
    <script>window.events=[];document.addEventListener('change',e=>events.push(e.isTrusted))</script>`,
  '/aria-editor': `<!doctype html><meta charset="utf-8"><section aria-label="编辑区"><div contenteditable="true" style="border:1px solid;min-height:100px"><p><br></p></div></section><div contenteditable="false">只读区域</div>`,
  '/aria-notice': `<!doctype html><meta charset="utf-8"><div role="status" id="existing">旧消息</div><input type="password" value="never-log-me"><div contenteditable>不能收集输入</div>
    <button onclick="const a=document.createElement('div');a.role='alert';a.textContent='保存成功';document.body.append(a);setTimeout(()=>a.remove(),20)">保存</button>
    <button onclick="const a=document.createElement('div');a.textContent='组件未声明 ARIA 的提示';document.body.append(a);setTimeout(()=>a.remove(),20)">普通提示</button>
    <iframe src="${other()}/aria-notice-frame"></iframe>`,
  '/aria-notice-frame': '<!doctype html><meta charset="utf-8"><button onclick="const s=document.createElement(\'div\');s.setAttribute(\'aria-live\',\'polite\');s.textContent=\'框内已保存\';document.body.append(s)">框内保存</button>',
  '/aria-replace': `<!doctype html><meta charset="utf-8"><div role="tree" aria-label="组织"><section role="treeitem" aria-label="东区" id="east"><button data-testid="east-expand" onclick="hits.push('east');document.querySelector('output').textContent=hits.join(',')">展开</button></section><section role="treeitem" aria-label="北区"><button onclick="hits.push('north')">展开</button></section></div><button onclick="replaceTarget('before')">更换节点</button><output></output>
    <script>window.hits=[];window.replacements=0;
    window.replaceTarget=mode=>{const scope=document.querySelector('#east'),old=scope.querySelector('button'),copy=old.cloneNode(true);replacements++;if(mode==='rename')copy.textContent='展开其他';if(mode==='scope'){const c=scope.cloneNode(true);scope.replaceWith(c);return}old.replaceWith(copy);if(mode==='ambiguous')copy.after(copy.cloneNode(true))};
    document.addEventListener('fixture-replace',e=>replaceTarget(e.detail));</script>`,
  '/aria-replace-frame': `<!doctype html><meta charset="utf-8"><button>展开</button><iframe src="${other()}/aria-replace"></iframe>`,
  '/aria-hover': `<!doctype html><meta charset="utf-8"><button id="trigger">操作菜单</button><button id="hint">预算说明</button><script>
    const events=window.events=[];for(const type of ['pointerover','pointerleave','mouseover','mouseout','focus','blur'])document.addEventListener(type,e=>events.push(type+':'+e.target.id),true);
    function attach(ref,text,role){ref.addEventListener('mouseenter',()=>{setTimeout(()=>{if(!ref.matches(':hover'))return;const p=document.createElement('div');p.role=role;p.textContent=text;p.style='position:fixed;top:80px;left:'+ref.getBoundingClientRect().left+'px';document.body.append(p)},20)})}attach(trigger,'导出','menuitem');attach(hint,'预算按日结算','tooltip');</script>`,
});
export function ariaCases(env) {
  const ref = async q => { const r = await env.page.find(q); assert.equal(r.matches.length, 1, JSON.stringify(r)); return r.matches[0].ref; };
  return [
    ['Safe relocation: deleting A never retargets its old ref to B', async () => {
      await env.page.goto(env.A.origin + '/aria-safe-replace');
      const buttons = await env.page.find({ role: 'button', name: '删除', exact: true });
      assert.equal(buttons.matches.length, 2);
      const old = buttons.matches[0].ref;
      await env.page.click(await env.page.frames.actionPoint(old, 'click', 200));
      assert.equal(await env.page.evaluate("!!document.getElementById('a')"), false);
      let error;
      try { await env.page.click(await env.page.frames.actionPoint(old, 'click', 200)); } catch (e) { error = e; }
      assert.equal(await env.page.evaluate("!!document.getElementById('b')"), true, 'B must survive stale-ref retry');
      assert.match(error?.message || '', /snapshot/);
    }],
    ['Safe relocation: a button with no scope and no twin is found again by role+name; twins and scopes stop it', async () => {
      await env.page.goto(env.A.origin + '/aria-safe-replace');
      const old = await ref({ role: 'button', name: '确定', exact: true });
      await env.page.evaluate("replace('confirm')");
      const again = await env.page.frames.actionPoint(old, 'click', 200);
      assert.equal(again.ok, true);
      assert.equal(again.relocated.via, 'role+name'); assert.equal(again.relocated.from, old); assert.notEqual(again.relocated.to, old);
      assert.equal(again.relocated.role, 'button'); assert.equal(again.relocated.name, '确定');
      await env.page.click(again);
      assert.equal(await env.page.evaluate('hits'), 1);
      // The recovered ref took its click: replaced again, it is consumed like any other.
      await env.page.evaluate("replace('confirm')");
      await assert.rejects(env.page.frames.actionPoint(again.relocated.to, 'click', 200), /写操作.*snapshot/);
      // A role+name that was one of two when the ref was issued is not "the one left".
      await env.page.goto(env.A.origin + '/aria-safe-replace');
      const twin = (await env.page.find({ role: 'button', name: '删除', exact: true })).matches[0].ref;
      await env.page.evaluate("document.getElementById('a').remove()");
      await assert.rejects(env.page.frames.actionPoint(twin, 'click', 100), /snapshot/);
      assert.equal(await env.page.evaluate("!!document.getElementById('b')"), true);
      // A twin that appears with the replacement leaves two matches: stop, do not pick.
      await env.page.goto(env.A.origin + '/aria-safe-replace');
      const lone = await ref({ role: 'button', name: '确定', exact: true });
      await env.page.evaluate("replace('confirm');document.body.append(Object.assign(document.createElement('button'),{textContent:'确定'}))");
      await assert.rejects(env.page.frames.actionPoint(lone, 'click', 100), /snapshot/);
      assert.equal(await env.page.evaluate('hits'), 0);
      // Refs from a whole-document snapshot carry the same twin knowledge.
      await env.page.goto(env.A.origin + '/aria-safe-replace');
      const snap = (await env.page.snapshot()).text;
      const submitRef = /button "继续" \[ref=([^\]]+)\]/.exec(snap)[1];
      await env.page.evaluate("replace('anonymous-button')");
      assert.equal((await env.page.frames.actionPoint(submitRef, 'click', 200)).relocated.via, 'role+name');
      await env.page.goto(env.A.origin + '/aria-safe-replace');
      const deleteRefs = [...(await env.page.snapshot()).text.matchAll(/button "删除" \[ref=([^\]]+)\]/g)].map(m => m[1]);
      assert.equal(deleteRefs.length, 2);
      await env.page.evaluate("document.getElementById('a').remove()");
      await assert.rejects(env.page.frames.actionPoint(deleteRefs[0], 'click', 100), /snapshot/);
      // A ref with a named scope means "inside that scope": the one same-named
      // control that is left elsewhere is somebody else's.
      await env.page.goto(env.A.origin + '/aria-safe-replace');
      const inGroup = /button "提交" \[ref=([^\]]+)\]/.exec((await env.page.snapshot()).text)[1];
      await env.page.evaluate("document.getElementById('submit').remove(); document.body.append(Object.assign(document.createElement('button'), { textContent: '提交', id: 'elsewhere' }))");
      await assert.rejects(env.page.frames.actionPoint(inGroup, 'click', 200), /snapshot/);
      assert.equal(await env.page.evaluate('hits'), 0);
      await env.page.goto(env.A.origin + '/aria-safe-replace');
      const anonymous = await ref({ testId: 'anonymous' });
      // An explicit root makes the same otherwise-unnamed container usable.
      const scoped = await ref({ role: 'button', name: '继续', exact: true, root: anonymous });
      await env.page.evaluate("replace('anonymous-button')");
      assert.ok((await env.page.frames.actionPoint(scoped, 'click', 200)).relocated);
      for (const tag of ['body', 'html']) {
        await env.page.evaluate(`document.querySelector('${tag}').dataset.testid='document-root'`);
        const documentRoot = await ref({ testId: 'document-root' });
        const confirm = await ref({ role: 'button', name: '确定', exact: true, root: documentRoot });
        await env.page.evaluate("replace('confirm')");
        await assert.rejects(env.page.frames.actionPoint(confirm, 'click', 200), /整个文档.*snapshot/);
        await env.page.evaluate(`delete document.querySelector('${tag}').dataset.testid`);
      }
    }],
    ['Safe relocation: a submitted ref stays consumed in a named scope', async () => {
      await env.page.goto(env.A.origin + '/aria-safe-replace');
      await env.page.snapshot();
      const old = await ref({ role: 'button', name: '提交', exact: true });
      await env.page.click(await env.page.frames.actionPoint(old, 'click', 200));
      await assert.rejects(env.page.frames.actionPoint(old, 'click', 200), /写操作.*snapshot/);
      assert.equal(await env.page.evaluate('hits'), 1);
    }],
    ['Safe relocation: hover consumes the ref, while geometry alone does not', async () => {
      await env.page.goto(env.A.origin + '/aria-safe-replace'); await env.page.snapshot();
      const old = await ref({ role: 'button', name: '提交', exact: true });
      const at = await env.page.frames.actionPoint(old, 'hover', 200);
      await env.page.hover(at); await env.page.evaluate("replace('submit')");
      await assert.rejects(env.page.frames.actionPoint(old, 'click', 200), /写操作.*snapshot/);
      const fresh = await ref({ role: 'button', name: '提交', exact: true });
      await env.page.frames.actionPoint(fresh, 'click', 200);
      await env.page.evaluate("replace('submit')");
      const recovered = await env.page.frames.actionPoint(fresh, 'click', 200);
      assert.ok(recovered.relocated);
      await env.page.click(recovered);
      await assert.rejects(env.page.frames.actionPoint(fresh, 'click', 200), /写操作.*snapshot/);
      await assert.rejects(env.page.frames.actionPoint(recovered.relocated.to, 'click', 200), /写操作.*snapshot/);
      assert.equal(await env.page.evaluate('hits'), 1);
    }],
    ['Safe relocation: explicit snapshot roots, unique scope and non-pointer input', async () => {
      await env.page.goto(env.A.origin + '/aria-safe-replace');
      const root = await ref({ testId: 'anonymous' });
      const snap = (await env.page.snapshot({ root })).text;
      const at = /button "继续" \[ref=([^\]]+)\]/.exec(snap)[1];
      await env.page.evaluate("replace('anonymous-button')");
      assert.ok((await env.page.frames.actionPoint(at, 'click', 200)).relocated);
      await env.page.snapshot();
      const field = await ref({ role: 'textbox', name: '草稿', exact: true });
      await env.page.call(field, 'fillPrepare', '草稿'); await env.page.insertText('草稿');
      await env.page.evaluate("replace(document.querySelector('input').id='draft')");
      await assert.rejects(env.page.frames.actionPoint(field, 'click', 200), /写操作.*snapshot/);
      const submit = await ref({ role: 'button', name: '提交', exact: true });
      await env.page.evaluate("const g=document.getElementById('approval');g.after(g.cloneNode(true));replace('submit')");
      await assert.rejects(env.page.frames.actionPoint(submit, 'click', 200), /作用域不唯一.*snapshot/);
    }],
    ['Safe relocation: coordinate input and focused cross-frame text consume issued refs', async () => {
      await env.page.goto(env.A.origin + '/aria-safe-replace'); await env.page.snapshot();
      const button = await ref({ role: 'button', name: '提交', exact: true });
      const point = await env.page.frames.actionPoint(button, 'click', 200);
      await env.page.click({ x: point.x, y: point.y });
      await assert.rejects(env.page.frames.actionPoint(button, 'click', 200), /写操作.*snapshot/);
      assert.equal(await env.page.evaluate('hits'), 1);
      await env.page.goto(env.A.origin + '/aria-safe-frame'); await env.page.frames.waitFrames(1);
      await env.page.snapshot();
      const field = await ref({ role: 'textbox', name: '草稿', exact: true });
      assert.match(field, /^f\d+e/);
      // Setup focus without consuming the ref; bare type must find its frame.
      await env.page.frames.refCall(field, 'focus');
      await env.page.insertText('跨源草稿');
      assert.equal(await env.page.call(field, 'valueOf'), '跨源草稿');
      const { executionContextId } = await env.page.send('Page.createIsolatedWorld', { frameId: env.page.frames.route(field).doc.frameId, worldName: 'loom-agent' });
      const replaced = await env.page.send('Runtime.evaluate', { contextId: executionContextId, expression: "document.querySelector('input').replaceWith(document.querySelector('input').cloneNode(true))" });
      assert.equal(replaced.exceptionDetails, undefined);
      await assert.rejects(env.page.frames.actionPoint(field, 'click', 200), /写操作.*snapshot/);
    }],
    ['ARIA tree leaf: use the scoped treeitem instead of a global text ref', async () => {
      const { readTreeBranch } = await import('../../dev/browser-dogfood/tasks.mjs');
      await env.page.goto(env.A.origin + '/aria-leaf');
      const commands = [];
      const cli = async (...args) => {
        commands.push(args);
        if (args[0] === 'find') {
          assert.deepEqual(args, ['find', '--role', 'tree']);
          return { code: 0, out: (await env.page.find({ role: 'tree' })).matches.map(x => x.line).join('\n') };
        }
        assert.equal(args[0], 'snapshot');
        const snap = (await env.page.snapshot({ root: args[args.indexOf('--root') + 1] })).text;
        // The library replaces its leaf after measurement, keeping the tree.
        await env.page.evaluate("const old=document.querySelector('[role=treeitem]');old.replaceWith(old.cloneNode(true))");
        return { code: 0, out: snap };
      };
      const leaf = await readTreeBranch(cli, '浦东团队');
      assert.ok(leaf.ref); assert.equal(leaf.trigger, undefined);
      const at = await env.page.frames.actionPoint(leaf.ref, 'click', 200);
      assert.equal(at.relocated.from, leaf.ref.slice(1));
      await env.page.click(at); assert.equal(await env.page.evaluate('selected'), true);
      assert.equal(commands.length, 2);
    }],
    ['ARIA tree reads: snapshot the stable container, retain the named parent scope', async () => {
      const { readTreeBranch } = await import('../../dev/browser-dogfood/tasks.mjs');
      await env.page.goto(env.A.origin + '/aria-replace');
      const cli = async (...args) => {
        try {
          if (args[0] === 'find') {
            const at = key => args.includes(key) ? args[args.indexOf(key) + 1] : undefined;
            const found = await env.page.find({ role: at('--role'), name: at('--name') });
            await env.page.evaluate("replaceTarget('scope')");
            return { code: 0, out: found.matches.map(x => x.line).join('\n') };
          }
          assert.equal(args[0], 'snapshot');
          return { code: 0, out: (await env.page.snapshot({ root: args[args.indexOf('--root') + 1] })).text };
        } catch (e) { return { code: 1, out: e.message }; }
      };
      const branch = await readTreeBranch(cli, '东区'); assert.ok(branch.trigger);
      await env.page.evaluate("replaceTarget('scope')");
      await assert.rejects(env.page.snapshot({ root: branch.ref }), /页面已变化|snapshot/);
      const at = await env.page.frames.actionPoint(branch.trigger, 'click', 500);
      assert.equal(at.ok, true); assert.ok(at.relocated);
      await env.page.click(at); assert.deepEqual(await env.page.evaluate('hits'), ['east']);
      await assert.rejects(readTreeBranch(cli, '不存在'), /树节点|snapshot/);
      // ai snapshots intentionally omit refs during a pointer-blocked entrance.
      // An already-expanded branch needs no input target to inspect its children.
      await env.page.evaluate("document.querySelector('[role=tree]').style.pointerEvents='none';document.querySelector('#east').setAttribute('aria-expanded','true')");
      const expanded = await readTreeBranch(cli, '东区');
      assert.equal(expanded.expanded, true); assert.equal(expanded.ref, undefined);
      assert.equal(expanded.trigger, undefined);
      await env.page.evaluate("document.querySelector('#east').setAttribute('aria-expanded','false')");
      await assert.rejects(readTreeBranch(cli, '东区'), /尚无可操作 ref.*loomd browser find --role treeitem/);
    }],
    ['ARIA replacement: scoped semantic recovery is unique, once, and document-bound', async () => {
      const prepare = async (page = env.page) => {
        await page.goto(env.A.origin + '/aria-replace');
        const scope = (await page.find({ role: 'tree', name: '组织', exact: true })).matches[0].ref;
        const snap = (await page.snapshot({ root: scope })).text;
        return /button "展开" \[ref=([^\]]+)\]/.exec(snap)[1];
      };
      const armDuringMeasure = async (count, page = env.page) => {
        const tree = await page.send('Page.getFrameTree');
        const world = await page.send('Page.createIsolatedWorld', { frameId: tree.frameTree.frame.id, worldName: 'loom-agent' });
        // DOM method overrides are world-scoped, so arm in the same world as
        // actionability. The fixture replaces after its first box measurement.
        const evaluated = await page.send('Runtime.evaluate', { contextId: world.executionContextId, expression: `(() => {
          let remaining=${count};const arm=el=>{const rect=el.getBoundingClientRect.bind(el);el.getBoundingClientRect=()=>{const r=rect();el.getBoundingClientRect=rect;queueMicrotask(()=>{el.dispatchEvent(new CustomEvent('fixture-replace',{bubbles:true,detail:'before'}));if(--remaining>0)arm(document.querySelector('#east button'))});return r}};arm(document.querySelector('#east button'));
        })()` });
        assert.equal(evaluated.exceptionDetails, undefined);
        return world.executionContextId;
      };
      for (const mode of ['before', 'scope', 'during']) {
        const old = await prepare();
        if (mode === 'during') await armDuringMeasure(1);
        else await env.page.evaluate(`replaceTarget(${JSON.stringify(mode)})`);
        const at = await env.page.frames.actionPoint(old, 'click', 500);
        assert.equal(at.ok, true); assert.ok(at.relocated, mode); assert.equal(at.relocated.from, old); assert.notEqual(at.relocated.to, old);
        assert.equal(at.relocated.name, '展开');
        assert.equal(at.history.action, 'click'); assert.equal(at.history.ref, at.relocated.to);
        await env.page.click(at); assert.deepEqual(await env.page.evaluate('hits'), ['east']);
        await assert.rejects(env.page.call(old, 'focus'), /页面已变化|重新 snapshot/, 'ordinary ref calls stay strict');
      }
      for (const mode of ['ambiguous', 'rename']) {
        const old = await prepare(); await env.page.evaluate(`replaceTarget(${JSON.stringify(mode)})`);
        await assert.rejects(env.page.frames.actionPoint(old, 'click', 100), /重定位.*匹配.*snapshot/);
        assert.deepEqual(await env.page.evaluate('hits'), []);
      }
      const hovered = await prepare(); await env.page.evaluate("replaceTarget('before')");
      assert.equal((await env.page.frames.actionPoint(hovered, 'hover', 500)).relocated.from, hovered);
      const nonPointer = await prepare(); await env.page.evaluate("replaceTarget('before')");
      await assert.rejects(env.page.frames.actionPoint(nonPointer, 'fill', 100), /页面已变化|snapshot/);
      await assert.rejects(env.page.agent('actionable', nonPointer, 'fill', null, true), /页面已变化|snapshot/);
      const repeated = await prepare(); await armDuringMeasure(2);
      await assert.rejects(env.page.frames.actionPoint(repeated, 'click', 100), /页面已变化|snapshot/);
      assert.equal(await env.page.evaluate('replacements'), 2, 'only one semantic recovery per command');
      // Observe the lookup count without adding a production test hook or
      // changing its control flow. A recursive recovery can still fail later
      // while building history, which must not hide a second lookup here.
      const { agentSource } = await import('./browser-agent-page.mjs');
      const source = agentSource();
      const observedSource = source.replace('function relocate(ref) {', 'function relocate(ref) { globalThis.__lookupCount = (globalThis.__lookupCount || 0) + 1;');
      assert.notEqual(observedSource, source);
      const observed = await env.openPage({ frameOptions: { agentSource: observedSource } });
      try {
        const old = await prepare(observed), contextId = await armDuringMeasure(2, observed);
        await assert.rejects(observed.frames.actionPoint(old, 'click', 100), /页面已变化|snapshot/);
        const count = await observed.send('Runtime.evaluate', { contextId, expression: 'globalThis.__lookupCount', returnByValue: true });
        assert.equal(count.result.value, 1, 'one lookup even if later history capture would also fail');
      } finally { await observed.close(); }
      const previous = await prepare(); await env.page.goto(env.A.origin + '/aria-replace');
      await assert.rejects(env.page.frames.actionPoint(previous, 'click', 100), /旧文档|snapshot/);
      const adopted = await prepare();
      await env.page.evaluate("replaceTarget('before');const frame=document.createElement('iframe');document.body.append(frame);frame.contentDocument.body.append(document.querySelector('#east'))");
      await assert.rejects(env.page.frames.actionPoint(adopted, 'click', 100), /文档.*变化.*snapshot/);
      assert.deepEqual(await env.page.evaluate('hits'), []);
      await prepare();
      const replayTarget = await env.page.agent('locate', { testId: 'east-expand', role: 'button', name: '展开' });
      await env.page.evaluate("replaceTarget('before')");
      assert.equal((await env.page.frames.actionPoint(replayTarget.ref, 'click', 500)).relocated.from, replayTarget.ref);
      await env.page.goto(env.A.origin + '/aria-replace-frame'); await env.page.frames.waitFrames(1);
      const scoped = await ref({ role: 'treeitem', name: '东区', exact: true });
      const before = (await env.page.find({ role: 'button', name: '展开', exact: true, root: scoped })).matches[0].ref;
      await env.page.click(await env.page.frames.actionPoint(await ref({ role: 'button', name: '更换节点', exact: true }), 'click'));
      const recovered = await env.page.frames.actionPoint(before, 'click', 500);
      assert.match(recovered.relocated.to, /^f\d+e/); assert.match(recovered.relocated.from, /^f\d+e/);
      await env.page.click(recovered); assert.equal((await env.page.find({ text: 'east', exact: true })).total, 1);
    }],
    ['HTML hover: portal triggers keep their DOM anchor and real hover state', async () => {
      await env.page.goto(env.A.origin + '/aria-hover');
      for (const [name, role, text] of [['操作菜单', 'menuitem', '导出'], ['预算说明', 'tooltip', '预算按日结算']]) {
        const at = await env.page.frames.actionPoint(await ref({ role: 'button', name, exact: true }), 'hover');
        await env.page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: at.x, y: at.y });
        await env.page.evaluate('new Promise(r=>setTimeout(r,40))');
        assert.equal((await env.page.find({ role, name: text, exact: true })).total, 1);
      }
      assert.ok((await env.page.evaluate('events')).some(x => x === 'mouseover:hint'));
    }],
    ['ARIA scroll find: virtual row, scoped budget and progress report', async () => {
      await env.page.goto(env.A.origin + '/aria-virtual');
      const root = await ref({ testId: 'table' });
      assert.equal((await env.page.find({ role: 'button', name: '编辑 500', exact: true, root })).total, 0);
      const limited = await env.page.find({ role: 'button', name: '编辑 500', exact: true, root, scroll: true, scrollSteps: 2 });
      assert.equal(limited.total, 0); assert.equal(limited.search.steps, 2); assert.equal(limited.search.limited, true);
      const found = await env.page.find({ role: 'button', name: '编辑 500', exact: true, root, scroll: true });
      assert.equal(found.matches.length, 1); assert.equal(found.matches[0].name, '编辑 500');
      assert.ok(found.search.steps <= 80); assert.ok(found.search.containers.length > 0);
      const at = await env.page.frames.actionPoint(found.matches[0].ref, 'click'); assert.equal(at.ok, true);
      const missing = await env.page.find({ text: '不存在的记录', exact: true, root, scroll: true, scrollSteps: 1 });
      assert.equal(missing.total, 0); assert.equal(missing.search.limited, true);
    }],
    ['ARIA scroll find: cross-origin frame and an already-rendered target', async () => {
      await env.page.goto(env.A.origin + '/aria-frame'); await env.page.frames.waitFrames(1);
      const first = await env.page.find({ role: 'button', name: '编辑 1', exact: true, scroll: true });
      assert.equal(first.search.steps, 0); assert.match(first.matches[0].ref, /^f\d+e/);
      const found = await env.page.find({ role: 'button', name: '编辑 500', exact: true, scroll: true });
      assert.equal(found.matches.length, 1); assert.match(found.matches[0].ref, /^f\d+e/);
      assert.ok(found.search.containers.some(x => x.frame.startsWith('f')));
    }],
    ['CSS scrollports: a clipped in-window option is revealed before click', async () => {
      await env.page.goto(env.A.origin + '/aria-clip');
      const item = await ref({ role: 'button', name: '裁剪选项', exact: true });
      const searched = await env.page.find({ role: 'button', name: '裁剪选项', exact: true, scroll: true, scrollSteps: 1 });
      assert.equal(searched.matches.length, 1, 'overflow:hidden is programmatically scrollable'); assert.equal(searched.search.steps, 1);
      // Return it to the clipped position to exercise the normal action path.
      await env.page.evaluate("document.querySelector('div').scrollTop=0");
      const at = await env.page.frames.actionPoint(item, 'click'); assert.equal(at.ok, true, JSON.stringify(at));
      await env.page.click(at); assert.ok((await env.page.snapshot()).text.includes('已点击'));
      await env.page.evaluate("document.querySelector('div').scrollTop=0");
      const partial = await ref({ role: 'button', name: '半可见选项', exact: true });
      const part = await env.page.frames.actionPoint(partial, 'click'); assert.equal(part.ok, true, JSON.stringify(part));
      await env.page.click(part); assert.equal(await env.page.evaluate('partialClicked'), true);
      const fixed = await ref({ role: 'button', name: '浮层按钮', exact: true });
      const pt = await env.page.frames.actionPoint(fixed, 'click'); assert.equal(pt.ok, true, JSON.stringify(pt));
      await env.page.click(pt); assert.equal(await env.page.evaluate('fixedClicked'), true);
    }],
    ['ARIA values: find reports progress and value text without guessing indeterminate values', async () => {
      await env.page.goto(env.A.origin + '/aria-value');
      const r = await env.page.find({ role: 'progressbar', name: '上传进度', exact: true });
      for (const marker of ['[value="25"]', '[min="0"]', '[max="100"]']) assert.ok(r.matches[0].line.includes(marker), r.matches[0].line);
      const empty = await env.page.find({ role: 'progressbar', name: '等待进度', exact: true });
      assert.ok(!empty.matches[0].line.includes('[value='));
      assert.ok((await env.page.find({ role: 'slider', name: '音量' })).matches[0].line.includes('[valueText="轻声"]'));
    }],
    ['HTML labels: hidden or covered checkbox/radio uses its associated visible label', async () => {
      await env.page.goto(env.A.origin + '/aria-label');
      for (const name of ['同意协议', '手动模式', '外部标签']) {
        const id = await ref({ label: name, exact: true });
        const at = await env.page.frames.actionPoint(id, 'click', 0); assert.equal(at.ok, true, JSON.stringify(at));
        await env.page.click(at);
      }
      for (const name of ['同意协议', '手动模式', '外部标签']) assert.match((await env.page.find({ label: name, exact: true })).matches[0].line, /\[checked\]/);
      assert.deepEqual(await env.page.evaluate('events'), [true, true, true]);
      const disabled = await env.page.frames.actionPoint(await ref({ label: '不可选择' }), 'click', 0);
      assert.equal(disabled.ok, false); assert.equal(disabled.reason, 'disabled');
    }],
    ['HTML editor: empty contenteditable has an actionable ref in snapshots', async () => {
      await env.page.goto(env.A.origin + '/aria-editor');
      const snap = (await env.page.snapshot({ interactive: true })).text;
      const match = /\[ref=([^\]]+)\].*\[contenteditable\]/.exec(snap); assert.ok(match, snap);
      assert.equal((snap.match(/\[contenteditable\]/g) || []).length, 1, 'only the editing host, not inherited descendants');
      const at = await env.page.frames.actionPoint(match[1], 'fill'); assert.equal(at.ok, true);
      const before = await env.page.call(match[1], 'fillPrepare', '投放计划'); await env.page.insertText('投放计划');
      assert.equal((await env.page.call(match[1], 'fillVerify', '投放计划', before.before)).value, '投放计划');
    }],
    ['Action notices: transient live regions, plain visible text, frame and input privacy', async () => {
      await env.page.goto(env.A.origin + '/aria-notice'); await env.page.frames.waitFrames(1);
      let marks = await env.page.frames.feedbackStart();
      await env.page.evaluate("document.querySelector('input').value='changed-password';document.querySelector('[contenteditable]').textContent='sensitive-editor-value'");
      await env.page.click(await env.page.frames.actionPoint(await ref({ role: 'button', name: '保存', exact: true }), 'click'));
      await env.page.evaluate('new Promise(r=>setTimeout(r,60))');
      const messages = await env.page.frames.feedbackFinish(marks);
      assert.ok(messages.some(x => x.role === 'alert' && x.text === '保存成功'), JSON.stringify(messages));
      assert.ok(!JSON.stringify(messages).includes('never-log-me')); assert.ok(!JSON.stringify(messages).includes('旧消息')); assert.ok(!JSON.stringify(messages).includes('sensitive-editor-value'));
      marks = await env.page.frames.feedbackStart();
      await env.page.evaluate("const live=document.createElement('div');live.role='status';live.innerHTML='<span>请确认</span><div contenteditable>nested-secret-editor</div><textarea>nested-secret-note</textarea><select><option>nested-secret-option</option></select>';document.body.append(live)");
      const nested = await env.page.frames.feedbackFinish(marks);
      assert.ok(nested.some(x => x.role === 'status' && x.text === '请确认'), JSON.stringify(nested));
      assert.ok(!JSON.stringify(nested).includes('nested-secret'), 'aggregate live-region text must exclude input descendants');
      marks = await env.page.frames.feedbackStart();
      await env.page.click(await env.page.frames.actionPoint(await ref({ role: 'button', name: '普通提示', exact: true }), 'click'));
      await env.page.evaluate('new Promise(r=>setTimeout(r,60))');
      assert.ok((await env.page.frames.feedbackFinish(marks)).some(x => x.role === 'text' && x.text === '组件未声明 ARIA 的提示'));
      marks = await env.page.frames.feedbackStart();
      const child = await ref({ role: 'button', name: '框内保存', exact: true });
      await env.page.click(await env.page.frames.actionPoint(child, 'click'));
      const framed = await env.page.frames.feedbackFinish(marks);
      assert.ok(framed.some(x => x.text === '框内已保存' && x.frame.startsWith('f')));
      assert.deepEqual(await env.page.frames.feedbackFinish(marks), [], 'collector is disposed after the action');
      marks = await env.page.frames.feedbackStart();
      await env.page.evaluate("for(let i=0;i<25;i++){const e=document.createElement('div');e.role='status';e.textContent=i+':'+ '长'.repeat(400);document.body.append(e)}");
      const bounded = await env.page.frames.feedbackFinish(marks); assert.equal(bounded.length, 20); assert.ok(bounded.every(x => x.text.length <= 300));
      const local = await env.page.agent('feedbackStart');
      await env.page.evaluate("for(let i=0;i<25;i++){const e=document.createElement('div');e.role='status';e.textContent=i+':'+ '长'.repeat(400);document.body.append(e)}");
      const localBound = await env.page.agent('feedbackFinish', local); assert.equal(localBound.length, 20); assert.ok(localBound.every(x => x.text.length <= 300));
      assert.equal(await env.page.evaluate('typeof __loomAgent'), 'undefined');
    }],
  ];
}
