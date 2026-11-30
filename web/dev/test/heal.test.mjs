// v1.25 upstream-error self-heal rule matching and editor validation.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { matchingHealRules, matchOf, commandsToText, textToCommands, ruleError, errorHead, cardRules, sameErrorAgents } from '../../js/healrules.js';

const rule = (id, match, command = ['true']) => ({ id, match, command });

test('matches case-insensitively and accepts Go-style (?i)', () => {
  const rules = [rule('a', '429|529'), rule('b', '(?i)overloaded'), rule('c', 'gateway-recover')];
  assert.deepEqual(matchingHealRules('API Error: 429 Too Many Requests', rules).map((r) => r.id), ['a']);
  assert.deepEqual(matchingHealRules('upstream OVERLOADED', rules).map((r) => r.id), ['b']);
  assert.deepEqual(matchingHealRules('gateway-recover-upstream failed', rules).map((r) => r.id), ['c']);
  assert.deepEqual(matchingHealRules('nothing here', rules), []);
  assert.deepEqual(matchingHealRules('', rules), []);
  assert.deepEqual(matchingHealRules('429', null), []);
});

test('an invalid rule is skipped instead of throwing', () => {
  assert.equal(matchOf(rule('bad', '(')), null);
  assert.deepEqual(matchingHealRules('429', [rule('bad', '('), rule('ok', '429')]).map((r) => r.id), ['ok']);
});

test('command editor maps one argument per line', () => {
  assert.equal(commandsToText(['gateway-recover-upstream', 'a b']), 'gateway-recover-upstream\na b');
  assert.deepEqual(textToCommands(' cmd \n\n arg one \n'), ['cmd', 'arg one']);
  assert.deepEqual(textToCommands(''), []);
});

test('editor validation matches the server rules', () => {
  assert.equal(ruleError(rule('ok', '429|529', ['cmd', '--now'])), '');
  for (const bad of [
    null,
    rule('bad id', 'x'),
    rule('ok', ''),
    rule('ok', '('),
    { id: 'ok', match: 'x', command: [] },
    { id: 'ok', match: 'x', command: ['cmd', ''] },
    { id: 'ok', match: 'x', command: ['cmd\nline'] },
    { id: 'ok', match: 'x', command: ['cmd'], timeoutSeconds: 0.5 },
    { id: 'ok', match: 'x', command: ['cmd'], timeoutSeconds: 601 },
    { id: 'ok', match: 'x', command: ['cmd'], description: 'x'.repeat(201) },
  ]) assert.notEqual(ruleError(bad), '', JSON.stringify(bad));
});

// FT100-01: the built-in examples against real error text (14 days of this
// machine's Claude records, IDs and gateway address replaced). Only the
// error's head is matched: a Message ID from the relay or a URL in the text
// must not pick a rule.
test('built-in examples match real errors by their head only', () => {
  // The server's DefaultRules, as internal/heal's golden test keeps them.
  const DEFAULTS = JSON.parse(fs.readFileSync(new URL('../../../internal/heal/testdata/default-rules.json', import.meta.url), 'utf8'));
  const ids = (text) => matchingHealRules(text, DEFAULTS).map((r) => r.id);
  const aup = "API Error: Sonnet 5.5's safeguards flagged this message (https://www.anthropic.com/legal/aup). This sometimes happens with safe, normal conversations. Claude Code can't respond to this message with Sonnet 5.5.\n\nTry rephrasing the request in a new session or change your model.\n\nLearn more: https://support.claude.com/en/articles/8106465\n\nRequest ID: req_0000\n\nMessage ID: msg_gateway_0000";
  assert.deepEqual(ids(aup), [], 'the relay named in the Message ID is not the cause');
  // A rule saved from the old example (match modelgw) is matched the same way.
  assert.deepEqual(matchingHealRules(aup, [rule('old', '(?i)(modelgw|uprelay)')]), [], 'only the head is matched');
  assert.deepEqual(ids('API Error: 503 no eligible upstream account is currently available. This is a server-side issue, usually temporary — try again in a moment. If it persists, check your inference gateway (192.0.2.1:9001).'), ['upstream-refresh']);
  assert.deepEqual(ids('API Error: 503 the upstream request failed and no other eligible upstream account is currently available. This is a server-side issue, usually temporary — try again in a moment. If it persists, check your inference gateway (127.0.0.1:18478).'), ['upstream-refresh']);
  assert.deepEqual(ids('API Error: 401 refresh_required'), ['upstream-refresh']);
  assert.deepEqual(ids('API Error: Request rejected (429) · upstream account quota usage limit has been reached; an account becomes available again at 05:03 UTC (in 39m)'), []);
  assert.deepEqual(ids('getaddrinfo EAI_AGAIN api.example.com'), ['dns-flush']);
  assert.ok(!DEFAULTS.some((r) => r.id === 'gateway-restart'), 'no example for a command this machine does not have');
});

test('errorHead keeps the first paragraph without IDs and URLs', () => {
  assert.equal(errorHead('A (https://x.example/a). B\n\nRequest ID: req_1\n\nMessage ID: msg_gateway_1'), 'A (). B');
  assert.equal(errorHead('Message ID: msg_gateway_1\nreal error'), 'real error');
  assert.equal(errorHead(''), '');
});

test('the card leaves out an example whose command this machine lacks, not a saved rule', () => {
  const rules = [rule('a', '503'), rule('b', '503')];
  const views = [{ id: 'a', available: true }, { id: 'b', available: false }];
  assert.deepEqual(cardRules('API Error: 503', { rules, views, builtin: true }).map((c) => c.rule.id), ['a']);
  assert.deepEqual(cardRules('API Error: 503', { rules, views, builtin: false }).map((c) => [c.rule.id, c.available]), [['a', true], ['b', false]]);
  assert.deepEqual(cardRules('API Error: 503', { rules }).map((c) => c.available), [true, true], 'no views yet: shown');
});

test('FT163-01: the others the heal fixed are in error on the same rule, failed before it ran, and can be continued', () => {
  const rule = { id: 'relay', match: '(?i)refresh_required', command: ['modelgw-recover'] };
  const ran = '2026-11-06T06:10:00Z';
  const agent = (run, over) => ({ run, state: 'error', error: 'API Error: 503 uprelay refresh_required', errorAt: '2026-11-06T06:05:00Z', resumeText: '上一轮…', ...over });
  const all = [
    agent('self'),
    agent('same'),
    agent('other-error', { error: 'API Error: 400 invalid argument' }),
    agent('after', { errorAt: '2026-11-06T06:11:00Z' }),   // failed after the command started
    agent('working', { state: 'working' }),
    agent('gone', { resumeText: '' }),                     // no live terminal: loomd gives no sentence
    agent('id-only', { error: 'API Error: 503\n\nMessage ID: msg_refresh_required' }), // only the boilerplate matches
  ];
  assert.deepEqual(sameErrorAgents(all, 'self', rule, ran).map((a) => a.run), ['same']);
  assert.deepEqual(sameErrorAgents(all, 'self', null, ran), []);
  assert.deepEqual(sameErrorAgents(all, 'self', rule, ''), []);
});
