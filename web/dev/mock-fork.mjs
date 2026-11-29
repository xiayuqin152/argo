// Mock of loomd's agent fork (docs/api.md v1.20) for the web page:
//   POST /api/agents/{run}/fork {prompt?, cli?, placement?, readonly?, mode?} → terminal + {fork}
// The source's CLI may have exited (FT34-01); mode handoff on the same
// engine is a new session with the handoff text (FT36-02).
// The new mock agent gets its first message typed in after a short "ready"
// delay, like loomd does once the CLI is ready.
//   GET /api/agents/{run}/handoff?omit=&from= → {text, chars, sections, turns} (FT34-03)
//   PUT|DELETE /api/agents/{run}/handed → mark / take back the hand-off (FT34-04)
// Mock-only: POST /__mock/fork/self {run, cli?, prompt?} forks as `loomd agent fork`
// would (the page learns of it only through the window socket's "agents" feed);
// GET /__mock/fork/log lists every fork with the message it typed in.
import { forkMode, forkBody } from '../js/fork-model.js';

const HEADER = '以下是另一个 Agent 的工作上下文，以工作区现状为准。';
const READONLY = '只读调查，不修改文件。';

const OPTIONAL = ['conversation', 'files', 'terminal'];

// deps: {agents, terminals, PROFILES, startAgent(w, cwd, profile, context, fork), getWs, termInput, viewTerminal, readBody, sendJSON, fail, fast, bumpAgent}
export function createForkMock(deps) {
  const { agents, terminals, PROFILES, startAgent, getWs, termInput, viewTerminal, readBody, sendJSON, fail, fast, bumpAgent } = deps;
  const log = [];
  const handedLog = []; // {run, action, to}
  // The sections loomd's handoff.Sections would list for a mock agent.
  const hasTranscript = (a) => ['claude', 'codex'].includes(a.engine);
  function sections(a, omit = [], context = 'focused') {
    if (!['focused', 'full'].includes(context)) fail(400, '交接方式只能是 focused 或 full');
    if (context === 'full' && !hasTranscript(a)) fail(400, '原会话还没有保存记录，暂时只能聚焦交接');
    const src = terminals.get(a.terminal);
    const lead = a.members[0];
    const all = [
      { key: 'task', title: '任务', body: a.title || a.autoTitle || '（未记录）' },
      { key: 'conversation', title: '最新指令与进展', body: '（没有已完成的消息）' },
      ...(hasTranscript(a) ? [{ key: 'transcript', title: '原会话记录', body: `记录文件："/mock/sessions/${a.run}.jsonl"\n${context === 'full' ? '继续之前，先读取完整的原会话记录。' : '只在缺少细节时按需读取原会话的相关部分。'}\n原会话仅供只读参考，不要修改、删除或恢复原会话。` }] : []),
      { key: 'files', title: '改过的文件', body: lead.changes.map((c) => '- ' + c.path).join('\n') || '（无）' },
      ...(!hasTranscript(a) ? [{ key: 'terminal', title: `终端最后 200 行${src?.alive ? '' : '（进程已退出）'}（未找到已保存的会话记录，仅提供有界片段）`, body: '（无输出）' }] : []),
      { key: 'continue', title: '接手要求', body: '先核对 git status 和相关工作区文件；简要说明上个会话停在哪里，任务未完成就继续；已完成就说明并等待。' },
    ];
    for (const k of omit) if (!OPTIONAL.includes(k)) fail(400, `请求无效：不能省略「${k}」`);
    return { all, kept: all.filter((x) => !omit.includes(x.key)) };
  }
  const textOf = (kept) => `${HEADER}\n\n` + kept.map((x) => `## ${x.title}\n${x.body}\n`).join('\n');
  function fork(run, b) {
    const a = agents.get(run);
    if (!a) fail(404, '没有这个 Agent');
    let body;
    try { body = forkBody(b || {}); } catch (e) { fail(400, '请求无效：' + e.message); }
    const src = terminals.get(a.terminal);
    if (!src) fail(404, '没有这个 Agent');
    const target = body.cli ? PROFILES.find((p) => p.name === body.cli || p.command === body.cli) : PROFILES.find((p) => p.name === a.profile);
    if (!target) fail(400, `请求无效：没有名为 "${body.cli}" 的 Agent 配置`);
    if (b?.mode && !['native', 'handoff'].includes(b.mode)) fail(400, '请求无效：mode 只能是 native 或 handoff');
    if (b?.mode === 'native' && forkMode(a.engine, target) !== 'native') fail(400, `请求无效：${target.name} 不能原生分叉这个 Agent，只能带交接文本`);
    const mode = b?.mode === 'handoff' ? 'handoff' : forkMode(a.engine, target);
    const prompt = body.prompt || '';
    const instruction = (body.readonly ? READONLY : '') + prompt;
    let text = '', submit = false;
    if (mode === 'native') { text = instruction; submit = !!prompt; }
    else {
      text = `${textOf(sections(a, b?.handoff?.omit || [], b?.handoff?.context || 'focused').kept)}\n---\n${prompt ? '用户的新指令：' + instruction : (body.readonly ? READONLY : '') + '从以上最新进展和当前工作区继续；只在现有信息不足以推进时向用户提问。'}`;
      submit = true;
    }
    const w = getWs(a.ws);
    const t = startAgent(w, src.cwdNow || src.cwd, target.name, src.context, { run: a.run, title: a.title || a.autoTitle || a.label });
    if (text) setTimeout(() => { if (t.alive) termInput(t, Buffer.from('\x1b[200~' + text + '\x1b[201~' + (submit ? '\r' : ''), 'utf8')); }, fast ? 250 : 900);
    const info = { source: a.run, sourceTerminal: a.terminal, mode, placement: body.placement, message: !!text, handedOff: false };
    if (b?.handOff && mode === 'handoff' && !body.readonly) {
      a.handedTo = { run: t.agent.run, name: target.name, at: new Date().toISOString() };
      info.handedOff = true;
      bumpAgent(a.run);
    }
    log.push({ run: t.agent.run, terminal: t.id, cli: target.name, text, submit, handoff: b?.handoff || null, handOff: !!b?.handOff, ...info });
    return { ...viewTerminal(t), fork: info };
  }
  async function api(req, res, url) {
    const p = url.pathname, m = req.method;
    let mm;
    if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/fork$/)) && m === 'POST') { sendJSON(res, 200, fork(mm[1], await readBody(req))); return true; }
    if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/handoff$/)) && m === 'GET') {
      const a = agents.get(mm[1]);
      if (!a) fail(404, '没有这个 Agent');
      const omit = (url.searchParams.get('omit') || '').split(',').filter(Boolean);
      const { all, kept } = sections(a, omit, url.searchParams.get('context') || 'focused');
      const text = textOf(kept);
      sendJSON(res, 200, { text, chars: [...text].length, sections: all.map((x) => ({ key: x.key, title: x.title, chars: [...x.body].length, optional: OPTIONAL.includes(x.key) })), turns: [a.title || a.autoTitle || ''].filter(Boolean), hasTranscript: hasTranscript(a) });
      return true;
    }
    if ((mm = p.match(/^\/api\/agents\/([\w-]+)\/handed$/)) && (m === 'PUT' || m === 'DELETE')) {
      const a = agents.get(mm[1]);
      if (!a) fail(404, '没有这个 Agent');
      const b = m === 'PUT' ? await readBody(req) : {};
      a.handedTo = m === 'PUT' ? { run: b.run, name: agents.get(b.run)?.profile || '', at: new Date().toISOString() } : null;
      handedLog.push({ run: a.run, action: m, to: b.run || '' });
      bumpAgent(a.run);
      if (m === 'DELETE') { res.writeHead(204); res.end(); } else sendJSON(res, 200, { run: a.run, handedTo: b.run });
      return true;
    }
    if (p === '/__mock/fork/handed' && m === 'GET') { sendJSON(res, 200, { log: handedLog }); return true; }
    if (p === '/__mock/fork/self' && m === 'POST') { const b = await readBody(req); sendJSON(res, 200, fork(b.run, { cli: b.cli, prompt: b.prompt })); return true; }
    if (p === '/__mock/fork/log' && m === 'GET') { sendJSON(res, 200, { log }); return true; }
    return false;
  }
  return { api };
}
