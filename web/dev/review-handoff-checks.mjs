import fs from 'node:fs';
import { createProjectFixture } from './project-fixture.mjs';

export async function verifyHandoff({ page, terms, ws, root, env, api, ok, until }) {
  const text = 'Why did the line change? R839.';
  const target = terms.find(t => t.label === 'codex-managed');
  const { agent } = await api('GET', '/api/terminals/' + target.id);
  const scope = { ws: ws.id, repo: root, path: 'example.go' };
  const get = () => api('GET', '/api/review/notes?' + new URLSearchParams(scope));
  await api('POST', '/api/review/notes', { ...scope, startLine: 2, endLine: 2, body: text });
  const [note] = await get();
  const events = [];
  page.on('request', request => {
    const route = new URL(request.url()).pathname;
    if (route.includes('/review/notes/send')) events.push({ ...request.postDataJSON(), route });
  });
  await page.evaluate(({ repo, id }) => {
    __loom.term.focusTerminal(id);
    void import('/js/review.js').then(m => m.openReview(__loom.app.ui.ctx, { mode: 'worktree', repo }));
  }, { repo: root, id: target.id });
  await page.locator('.change-notes-toggle').click();
  const thread = page.locator(`.change-thread[data-note="${note.id}"]`);
  await until(async () => (await thread.textContent()).includes(text), 'the thread is attached to the reviewed file');
  const pick = async (kind, value) => {
    await thread.getByRole('button', { name: '问 Agent' }).click();
    const picker = page.locator('.dialog').filter({ has: page.locator('#pa-agent') });
    await picker.locator(`input[name="pa-kind"][value="${kind}"]`).check();
    const select = kind === 'agent' ? '#pa-agent' : '#pa-cli';
    await picker.locator(select).selectOption(value);
    await picker.getByRole('button', { name: '发送', exact: true }).click();
  };
  await pick('agent', agent.run);
  const input = t => fs.readFileSync(`${env.HOME}/${t.label}-input`, 'utf8');
  await until(() => input(target).includes('R839'), 'the selected live session receives the note');
  await until(async () => (await get())[0].sentTo?.run === agent.run, 'delivery is recorded for the same session');
  ok(input(target).split('R839').length === 2 && terms.filter(t => t !== target).every(t => !input(t).includes('R839')),
    'only the selected Agent receives the question, once');
  ok(events.length === 2 && events[0].target === 'terminal' && events[0].requestId &&
    events[1].route.endsWith('/confirm') && events[1].requestId === events[0].requestId, 'one confirmation for the same request');
  await pick('new', 'FakeCodex');
  const meta = `${env.HOME}/answer-task.json`;
  await until(() => fs.existsSync(meta), 'a separate Codex task answers the question');
  const launch = JSON.parse(fs.readFileSync(meta, 'utf8'));
  ok(launch.cwd === root && launch.args.includes('read-only'), 'read-only CLI runs in the selected repository');
  await until(async () => (await get())[0].sentTo?.cli === 'FakeCodex', 'follow-up remembers the chosen CLI');
  ok(events.length === 3 && events[2].target === 'new' && events[2].requestId !== events[0].requestId &&
    input(target).split('R839').length === 2, 'a new answer task never redelivers the terminal question');
  await page.locator('.change-dialog .dlg-close').click();
  // Supply only the remote MR lookup. Comparison and patch requests must
  // still use the real local checkout and cannot include the uncommitted file.
  const mr = 'https://code.example.com/sample/merge_requests/35';
  const lookups = [];
  await page.route('**/api/review/mr/open', route => {
    lookups.push(route.request().postDataJSON());
    return route.fulfill({ json: { repo: root, spec: { kind: 'mr', base: 'HEAD^', head: 'HEAD' } } });
  });
  await page.evaluate(({ repo, mr }) => {
    void import('/js/review.js').then(m => m.showChanges({ repo, review: { mode: 'mr', repo, mr } }));
  }, { repo: root, mr });
  await until(async () => (await page.locator('.change-dialog .change-detail').innerText()).includes('MR revision'), 'MR patch is loaded');
  ok(lookups.length === 1 && lookups[0].ws === ws.id && lookups[0].repo === root && lookups[0].mr === mr,
    'MR resolves only in the requested workspace and repository');
  ok(await page.locator('.change-file[title="tracked.txt"]').count() === 1 &&
    await page.locator('.change-file[title="example.go"]').count() === 0, 'MR excludes the uncommitted worktree file');
  await page.locator('.change-dialog .dlg-close').click();

  const otherRoot = root + '-second';
  fs.mkdirSync(otherRoot);
  const other = await createProjectFixture((p, b, m) => api(m, p, b), 'Another project', [otherRoot]);
  await page.evaluate(({ repo, note }) => {
    void import('/js/review.js').then(m => m.openReview(__loom.app.ui.ctx, { mode: 'worktree', repo, note }));
  }, { repo: root, note: note.id });
  await thread.getByRole('button', { name: '问 Agent' }).click();
  await page.locator('#pa-agent').waitFor();
  await page.evaluate(id => __loom.switchWorkspace(id), other.id);
  await until(() => page.evaluate(id => __loom.app.wsId === id, other.id), 'second workspace active');
  const send = page.locator('.dialog').filter({ has: page.locator('#pa-agent') }).getByRole('button', { name: '发送', exact: true });
  if (await send.isVisible()) await send.click();
  ok(events.length === 3 && !await page.locator('.change-dialog').count(), 'changing workspace invalidates the old handoff');
}
