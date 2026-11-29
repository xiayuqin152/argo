// Pure rules of the read-only multi-Agent consultation pane. Delivery and
// native-answer reads stay injectable so selection, confirmation, correlation,
// partial completion and timeout run under node --test.
import { candidates } from './multisend-model.js';
import { answerable, conclusionsMarkdown } from './agent-answer-model.js';

export const CONSULT_TIMEOUT_MS = 10 * 60 * 1000;
export const CONSULT_MIN_AGENTS = 2;
export const CONSULT_MAX_AGENTS = 8;

// Reuse the composer's live-target ordering and filtering, then keep only
// managed Claude/Codex runs whose native answers the answer API can collect.
export function consultCandidates({ ws, agents, terms }) {
  const c = candidates({ ws, agents, terms, run: '' });
  return [...c.sameTask, ...c.others].filter(answerable);
}

// The manifest's explicit level and the effective profile args both count.
// Unknown/manual/full levels need an explicit confirmation; nothing is changed.
export const readonlyAgent = (a) => a?.autonomy === 'readonly' || a?.permission === 'readonly';
export const nonReadonly = (agents) => (agents || []).filter((a) => !readonlyAgent(a));

export const consultMarker = (consult, reply) => `【只读会诊 ${consult}/${reply}】`;

// readonly:true on deliver adds handoff.DiscussPrefix ahead of this exact
// payload: only read analysis, no file edits or state-changing commands.
export function consultMessage({ question, evidence = '', consult, reply }) {
  const parts = [consultMarker(consult, reply), `问题：${String(question || '').trim()}`];
  if (String(evidence || '').trim()) parts.push(`引用 / 证据：\n${String(evidence).trim()}`);
  parts.push('请独立给出结论摘要和依据。不要创建 worktree，不要选择“胜者”，不要自动采纳任何方案。');
  return parts.join('\n\n');
}

export function followupMessage({ question, consult, reply }) {
  return `${consultMarker(consult, reply)}\n\n追问：${String(question || '').trim()}\n\n请基于你上面的会诊回答继续只读分析，给出更新后的结论摘要和依据。`;
}

export const latestReply = (target) => target?.replies?.at(-1) || null;
export const replyTerminal = (status) => status === 'answered' || status === 'error' || status === 'timeout';

// replyPatchBody is one collector write. `updated` is the revision this
// window read, so loomd refuses the write when another window saved the same
// reply in between (409) instead of letting a late stale poll overwrite it.
export function replyPatchBody(reply, patch = {}) {
  const body = {
    status: patch.status || reply.status,
    error: patch.error ?? reply.error ?? '',
  };
  if (reply.updated) body.updated = reply.updated;
  if (patch.fromTurn !== undefined) body.fromTurn = patch.fromTurn;
  if (patch.prompt !== undefined) body.prompt = patch.prompt;
  if (patch.answer !== undefined) body.answer = patch.answer;
  return body;
}

export function replyWithTimeout(reply, now = Date.now(), timeout = CONSULT_TIMEOUT_MS) {
  if (!reply || replyTerminal(reply.status) || reply.status === 'queued') return reply?.status || 'waiting';
  const at = Date.parse(reply.updated || reply.created || '');
  return Number.isFinite(at) && now - at >= timeout ? 'timeout' : reply.status || 'waiting';
}

// A later native turn proves this one finished. For the latest turn, use the
// card's done/complete state as well as answer.final: a commentary message can
// be the current last assistant record while the Agent is still working.
export function answerReady(view, card) {
  if (!view?.text || !view.final) return false;
  return view.turn < view.turns || card?.state === 'done' || card?.status === 'done' || card?.status === 'complete';
}

export const promptMatches = (view, marker) => !!view?.prompt?.nativeId && String(view.prompt.text || '').includes(marker);

// Find this reply even if another user message became the latest turn first.
// Once found, prompt is persisted and later reads go straight to that turn.
export async function locateReply(api, run, reply, marker) {
  if (reply.prompt) {
    const view = await api.agentAnswer(run, { prompt: reply.prompt });
    return promptMatches(view, marker) ? { view, prompt: reply.prompt } : { view: null, missing: true };
  }
  const latest = await api.agentAnswer(run);
  if (promptMatches(latest, marker)) return { view: latest, prompt: latest.prompt.nativeId };
  for (let turn = latest.turns; turn > (reply.fromTurn || 0); turn--) {
    if (turn === latest.turn) continue;
    let view;
    try { view = await api.agentAnswer(run, { turn }); } catch (e) { if (e?.status === 404) continue; throw e; }
    if (promptMatches(view, marker)) return { view, prompt: view.prompt.nativeId };
  }
  return { view: null, latest };
}

export function consultProgress(record) {
  const out = { answered: 0, failed: 0, pending: 0, total: record?.targets?.length || 0 };
  for (const t of record?.targets || []) {
    const status = latestReply(t)?.status;
    if (status === 'answered') out.answered++;
    else if (status === 'error' || status === 'timeout') out.failed++;
    else out.pending++;
  }
  return out;
}

// 「复制结论」 uses the session conclusions' established Markdown shape. One
// item per column, with its latest non-empty answer; pending columns are named
// explicitly instead of being silently dropped.
export function consultMarkdown(record) {
  const items = (record?.targets || []).map((t) => {
    const answered = [...(t.replies || [])].reverse().find((r) => r.answer);
    const latest = latestReply(t);
    return {
      question: `${t.name} · ${answered?.question || record.question}`,
      text: answered?.answer || `【${latest?.status === 'error' ? '出错' : latest?.status === 'timeout' ? '超时' : '等待回答'}】${latest?.error || ''}`,
    };
  });
  return conclusionsMarkdown(items);
}

export function mergeConsult(list, record) {
  const out = [...(list || [])];
  const i = out.findIndex((c) => c.id === record.id);
  if (i < 0) out.push(record); else out[i] = record;
  return out;
}
