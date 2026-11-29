// UD-11: the text of 设置 › 网络 › 网关 from GET /api/gateway/refusals.
// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { GATEWAY_NOTE, REFUSAL_LABELS, gatewaySummary, refusalReasons, refusalRows } from '../../js/gateway-refusals.js';

const now = new Date(2026, 10, 5, 11, 50, 0);
const at = (h, m, s) => new Date(2026, 10, 5, h, m, s).toISOString();

test('reasons follow the gateway order and keep unknown kinds', () => {
  assert.equal(refusalReasons({ malformed: 19, tls: 17, no_header: 19, banned: 0 }), 'TLS 握手失败 17 · 没有请求头 19 · 请求头格式错误 19');
  assert.equal(refusalReasons({ future: 2, auth: 1 }), '设备凭据无效 1 · future 2');
  assert.equal(refusalReasons(undefined), '');
  assert.deepEqual(Object.keys(REFUSAL_LABELS), ['tls', 'no_header', 'malformed', 'auth', 'pair', 'busy', 'banned']);
});

test('rows say whether a source is banned and until when', () => {
  const rows = refusalRows({ sources: [
    { address: '192.0.2.10', counts: { tls: 17, no_header: 19, malformed: 19 }, total: 55, first: at(11, 47, 17), last: at(11, 49, 16), banned: true, bannedUntil: at(11, 59, 16) },
    { address: '127.0.0.1', counts: { no_header: 2 }, total: 2, first: at(9, 0, 0), last: at(9, 1, 0), banned: false },
  ] }, now);
  assert.deepEqual(rows[0], { address: '192.0.2.10', reasons: 'TLS 握手失败 17 · 没有请求头 19 · 请求头格式错误 19', total: 55, banned: true,
    status: '已封禁，11:59:16 自动解除', last: '11:49:16', first: '11:47:17' });
  assert.equal(rows[1].status, '未封禁');
  assert.equal(rows[1].banned, false);
  assert.deepEqual(refusalRows({}), []);
});

test('the note and the limits', () => {
  assert.equal(GATEWAY_NOTE, '网关对内网开放，没有凭据的连接都会被拒绝。');
  assert.equal(gatewaySummary({ listen: '0.0.0.0:6780', failLimit: 20, failWindowSeconds: 60, banSeconds: 600 }), '监听 0.0.0.0:6780；同一地址每分钟失败超过 20 次封禁 10 分钟。');
  assert.equal(gatewaySummary({ failLimit: 20, tlsFailLimit: 60, failWindowSeconds: 60, banSeconds: 600 }), '同一地址每分钟失败超过 20 次（TLS 握手失败另计，超过 60 次；已配对设备用过的地址不计）封禁 10 分钟。');
  assert.equal(gatewaySummary({}), '');
});
