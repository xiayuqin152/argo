// FT89-02: a resume command pasted into a fresh Agent's composer
// (`claude --resume <id>`, `claude -r <id>`, `codex resume <id>`, or the
// lines the CLIs print when they exit). Pure helpers for delivery.js; no DOM,
// so they run under `node --test`.
import { engineLabel, shortCwd } from './sessions-model.js';
import { whenText } from './time-text.js';

const UUID = '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}';
// The id may run straight into the user's own words (「…b90c接着这个继续看」),
// so the uuid's fixed shape ends it, not a word boundary.
const COMMANDS = [
  { engine: 'claude', re: new RegExp(`(?<![\\w-])claude\\s+(?:--resume|-r)(?:=|\\s+)(${UUID})(?![0-9a-f])`, 'gi') },
  { engine: 'codex', re: new RegExp(`(?<![\\w-])codex\\s+resume\\s+(${UUID})(?![0-9a-f])`, 'gi') },
];
// What the CLIs print around the command (measured: Claude 2.1.289 「Resume
// this session with:」, Codex 0.163 「To continue this session, run:」 and
// 「Or run codex resume and select <title>.」). A copy that missed the first
// letter (「esume this session with:」) is the same line.
const BOILERPLATE = [
  /R?esume this session with:/gi,
  /To continue this session, run:/gi,
  /Or run codex resume and select [^\n]*?\.(?=\s|$)/gi,
];

// → {engine, id, rest} | null. rest is the user's own words around the
// command. Two different sessions in one text, or none, is no guess.
export function parseResumePaste(text) {
  const s = String(text || '');
  let found = null;
  let rest = s;
  for (const { engine, re } of COMMANDS) {
    for (const m of s.matchAll(re)) {
      const id = m[1].toLowerCase();
      if (found && (found.engine !== engine || found.id !== id)) return null;
      found = { engine, id };
      rest = rest.replace(m[0], ' ');
    }
  }
  if (!found) return null;
  for (const re of BOILERPLATE) rest = rest.replace(re, ' ');
  return { ...found, rest: rest.replace(/[ \t]+/g, ' ').replace(/\s*\n\s*/g, '\n').trim() };
}

// The line above the composer for a resume-check answer (GET
// /api/sessions/{id}/resume-check). → null (nothing to say) | {missing: true,
// text} | {text, refusal, terminal}. Without a refusal the composer offers
// 「在这里接着那个会话」; across CLIs also 「交给这个 Agent 接手」 (canHandOff);
// always 「照原样发送」.
export function resumeOffer(check, now = new Date()) {
  if (!check?.fresh) return null;
  if (!check.found || !check.session) return { missing: true, text: '这台主机上没有这个会话' };
  const s = check.session;
  const meta = [engineLabel(s.engine), whenText(s.updated, now), shortCwd(s.cwd)].filter(Boolean).join(' · ');
  return { text: `这是「${s.title || s.id}」（${meta}）的续接命令`, refusal: check.refusal || '', terminal: check.terminal || '' };
}

// The CLI 「在这里接着那个会话」 starts for session (a resume-check session:
// profile is the CLI it belongs to, "" when loomd cannot tell) from an Agent
// agent ({engine, profile}). The session's own CLI wins; undecided on this
// Agent's engine, this Agent's CLI is the user's pick; otherwise "" and the
// line asks which CLI, as the history library does.
export function resumeProfile(session, agent) {
  if (session?.profile) return session.profile;
  return session?.engine === agent?.engine ? agent.profile || '' : '';
}

// 「交给这个 Agent 接手」 (FT89-02): only across CLIs (the same CLI resumes
// natively) and only for a session of this workspace (the handoff reads it
// through the workspace, like a history fork). A session another writer
// holds can still be handed over: the handoff only reads its transcript.
export function canHandOff(session, agent) {
  return !!session?.context && !!agent?.engine && session.engine !== agent.engine;
}
