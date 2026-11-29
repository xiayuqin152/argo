// Token speed gateway calibration (U163 S6): the address of 模型网关's
// /metrics. That endpoint is read-only and needs no credential, so Argo keeps
// only the address (config.json "tps"); empty turns the calibration off.
import { h } from './util.js';
import { api } from './api.js';
import { toast } from './ui.js';
import { errorLine } from './error-model.js';

export function tpsGatewayRow() {
  const input = h('input.text', {
    type: 'text', spellcheck: 'false', autocomplete: 'off', disabled: true,
    placeholder: 'http://网关地址:9001/metrics', 'aria-label': '网关指标地址', dataset: { key: 'tpsGateway' },
  });
  const err = h('div.error-text', { role: 'alert', hidden: true });
  const fail = (text) => { err.textContent = text; err.hidden = !text; };
  const save = h('button.btn.sm', { type: 'button', disabled: true, onclick: async () => {
    save.disabled = true;
    fail('');
    try {
      const v = await api.updateTpsSettings({ gatewayMetricsURL: input.value.trim() });
      input.value = v.gatewayMetricsURL || '';
      toast(v.gatewayMetricsURL ? '已开启网关校准' : '已关闭网关校准');
    } catch (e) {
      fail(errorLine(e));
    } finally {
      save.disabled = false;
    }
  } }, '保存');
  api.tpsSettings().then((v) => {
    input.value = v.gatewayMetricsURL || '';
    input.disabled = false;
    save.disabled = false;
  }).catch((e) => fail('读取失败：' + errorLine(e)));
  return h('div.set-row',
    h('div.lbl', 'Token 速度：网关校准',
      h('small', '模型网关 的 /metrics 地址；Token 速度里显示网关实测的纯生成速度（接入网关的所有客户端合计）。无需凭据，留空即关闭'),
      err),
    input, save);
}
