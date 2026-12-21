// Settings › Agent › 推荐回复.
// Configures global post-turn reply prediction on the active host: either
// auto-following each session's CLI config or routing all sessions through one
// dedicated fast model endpoint.
import { h, put, bus } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { toast } from './ui.js';
import { errorLine } from './error-model.js';

export function replySuggestionSettings(opts = {}) {
  const hostID = activeHostID();
  const hostApi = opts.api || apiFor(hostID);
  const showToast = (msg) => {
    if (opts.api || activeHostID() === hostID) toast(msg);
  };
  let loadSeq = 0;
  let busy = false;
  let loaded = false;
  let pickerModels = [];
  let savedState = {
    enabled: true,
    mode: 'auto',
    protocol: 'anthropic',
    baseURL: '',
    model: '',
    hasAPIKey: false,
    apiKeyHint: '',
  };
  let state = {
    enabled: true,
    mode: 'auto',
    protocol: 'anthropic',
    baseURL: '',
    model: '',
  };

  const enabledBtn = h('button.switch', {
    type: 'button',
    role: 'switch',
    'aria-checked': 'true',
    'aria-label': '开启推荐回复',
    dataset: { key: 'replySuggestionEnabled' },
    onclick: () => void toggleEnabled(),
  }, h('span.knob'));

  const modeAutoBtn = h('button', {
    type: 'button',
    onclick: () => void switchToAuto(),
  }, '自动跟随会话');

  const modeCustomBtn = h('button', {
    type: 'button',
    onclick: () => {
      if (busy || !loaded || state.mode === 'custom') return;
      state.mode = 'custom';
      syncControls();
    },
  }, '统一指定模型');

  const modeSeg = h('div.seg', { role: 'group', 'aria-label': '推荐回复模型来源' }, modeAutoBtn, modeCustomBtn);

  const importBtn = h('button.btn.sm', {
    type: 'button',
    onclick: () => void runImportLocal(),
  }, '从当前本地 CLI 导入网关与密钥');

  const protocolSelect = h('select.text', {
    'aria-label': '推荐回复接口协议',
    onchange: () => {
      state.protocol = protocolSelect.value === 'openai' ? 'openai' : 'anthropic';
      syncKeyPlaceholder();
    },
  },
    h('option', { value: 'anthropic' }, 'Anthropic Messages (/v1/messages)'),
    h('option', { value: 'openai' }, 'OpenAI Chat (/v1/chat/completions)'));

  const baseURLInput = h('input.text', {
    type: 'text',
    spellcheck: 'false',
    autocomplete: 'off',
    placeholder: 'https://example.com',
    'aria-label': '推荐回复接口地址',
    oninput: () => {
      state.baseURL = baseURLInput.value.trim();
      syncKeyPlaceholder();
    },
  });

  const apiKeyInput = h('input.text', {
    type: 'password',
    spellcheck: 'false',
    autocomplete: 'off',
    placeholder: '填写 API Key 或 Auth Token',
    'aria-label': '推荐回复密钥',
  });

  const modelInput = h('input.text', {
    type: 'text',
    spellcheck: 'false',
    autocomplete: 'off',
    placeholder: '填写轻量模型 ID（如 flash / haiku / mini）',
    'aria-label': '推荐回复模型名称',
    oninput: () => {
      state.model = modelInput.value.trim();
      syncModelPickerSelection();
    },
  });

  const modelPicker = h('select.text', {
    hidden: true,
    'aria-label': '从网关选择推荐模型',
    onchange: () => {
      if (modelPicker.value) {
        modelInput.value = modelPicker.value;
        state.model = modelPicker.value;
      }
    },
  });

  const fetchModelsBtn = h('button.btn.sm', {
    type: 'button',
    onclick: () => void runFetchModels(),
  }, '读取可用模型');

  const testBtn = h('button.btn.sm', {
    type: 'button',
    onclick: () => void runTest(),
  }, '测试速度');

  const saveBtn = h('button.btn.sm.primary', {
    type: 'button',
    onclick: () => void saveSettings({ silentToast: false }),
  }, '保存推荐配置');

  const feedback = h('p.hc-feedback', { role: 'status', 'aria-live': 'polite', hidden: true });
  const retryActions = h('div.net-actions', { hidden: true });

  const setFeedback = (text, kind = 'info') => {
    const msg = String(text ?? '').trim();
    feedback.hidden = !msg;
    feedback.dataset.kind = kind;
    feedback.setAttribute('role', kind === 'error' ? 'alert' : 'status');
    put(feedback, msg || null);
  };

  const canReuseSavedKey = () => savedState.hasAPIKey
    && state.protocol === savedState.protocol
    && baseURLInput.value.trim() === savedState.baseURL;

  const syncKeyPlaceholder = () => {
    if (canReuseSavedKey()) {
      apiKeyInput.placeholder = `已保存密钥（${savedState.apiKeyHint || '••••••••'}，留空保持不变）`;
    } else {
      apiKeyInput.placeholder = '填写 API Key 或 Auth Token';
    }
  };

  const syncModelPickerSelection = () => {
    if (!pickerModels.length) return;
    const current = modelInput.value.trim();
    modelPicker.value = pickerModels.includes(current) ? current : '';
  };

  const customBox = h('div.rs-custom-fields', { hidden: true },
    h('div.set-row.set-sub',
      h('div.lbl', '快捷填入', h('small', '直接从当前主机已运行的 CLI 配置导入网关地址与密钥（密钥在服务端保存，不回传明文），并自动探测轻量模型。')),
      importBtn),
    h('div.set-row.set-sub',
      h('div.lbl', '接口协议', h('small', 'Anthropic 兼容网关选 Messages；OpenAI 兼容网关选 Chat Completions。')),
      protocolSelect),
    h('div.set-row.set-sub',
      h('div.lbl', '接口地址（Base URL）', h('small', '自动补全 /v1/messages 或 /v1/chat/completions。')),
      baseURLInput),
    h('div.set-row.set-sub',
      h('div.lbl', '密钥（API Key / Token）', h('small', '仅保存在当前主机 0600 配置文件中，导出配置时自动剔除。')),
      apiKeyInput),
    h('div.set-row.set-sub',
      h('div.lbl', '推荐模型（Model）', h('small', '建议选择 Flash / Haiku / Lite / Mini 轻量模型，通常 0.5–1 秒即可返回。'), modelPicker),
      modelInput, fetchModelsBtn),
    h('div.set-row.set-sub',
      h('div.lbl', '验证与保存', h('small', '保存后当前主机上的所有 Claude 与 Codex 会话统一使用该模型生成推荐回复。')),
      testBtn, saveBtn));

  const syncControls = () => {
    enabledBtn.setAttribute('aria-checked', state.enabled ? 'true' : 'false');
    enabledBtn.classList.toggle('on', !!state.enabled);
    modeAutoBtn.classList.toggle('on', state.mode !== 'custom');
    modeAutoBtn.setAttribute('aria-pressed', state.mode !== 'custom' ? 'true' : 'false');
    modeCustomBtn.classList.toggle('on', state.mode === 'custom');
    modeCustomBtn.setAttribute('aria-pressed', state.mode === 'custom' ? 'true' : 'false');
    protocolSelect.value = state.protocol === 'openai' ? 'openai' : 'anthropic';
    customBox.hidden = state.mode !== 'custom';
    syncKeyPlaceholder();
    const dis = busy || !loaded;
    enabledBtn.disabled = dis;
    modeAutoBtn.disabled = dis;
    modeCustomBtn.disabled = dis;
    importBtn.disabled = dis;
    protocolSelect.disabled = dis;
    baseURLInput.disabled = dis;
    apiKeyInput.disabled = dis;
    modelInput.disabled = dis;
    modelPicker.disabled = dis;
    fetchModelsBtn.disabled = dis;
    testBtn.disabled = dis;
    saveBtn.disabled = dis;
  };

  const normalizeServerState = (raw) => ({
    enabled: raw.enabled !== false,
    mode: raw.mode === 'custom' ? 'custom' : 'auto',
    protocol: raw.protocol === 'openai' ? 'openai' : 'anthropic',
    baseURL: String(raw.baseURL || ''),
    model: String(raw.model || ''),
    hasAPIKey: !!raw.hasAPIKey,
    apiKeyHint: String(raw.apiKeyHint || ''),
  });

  const applyServerState = (raw) => {
    if (!raw || typeof raw !== 'object') return;
    savedState = normalizeServerState(raw);
    state = {
      enabled: savedState.enabled,
      mode: savedState.mode,
      protocol: savedState.protocol,
      baseURL: savedState.baseURL,
      model: savedState.model,
    };
    baseURLInput.value = state.baseURL;
    modelInput.value = state.model;
    apiKeyInput.value = '';
    syncModelPickerSelection();
    loaded = true;
    syncControls();
  };

  const populateModelPicker = (models, recommended = '') => {
    const list = Array.isArray(models)
      ? models.map((m) => (typeof m === 'string' ? m.trim() : '')).filter(Boolean)
      : [];
    pickerModels = list;
    if (!list.length) {
      modelPicker.hidden = true;
      modelPicker.value = '';
      put(modelPicker);
      return;
    }
    const current = modelInput.value.trim();
    const chosen = recommended && list.includes(recommended) ? recommended : list[0];
    put(modelPicker,
      h('option', { value: '' }, `选择网关可用模型（共 ${list.length} 个）…`),
      ...list.map((id) => h('option', { value: id }, id)));
    if (!current && chosen) {
      modelInput.value = chosen;
      state.model = chosen;
      modelPicker.value = chosen;
    } else if (current && list.includes(current)) {
      modelPicker.value = current;
    } else {
      modelPicker.value = '';
    }
    modelPicker.hidden = false;
  };

  const draftPayload = () => {
    const typedKey = apiKeyInput.value.trim();
    return {
      enabled: !!state.enabled,
      mode: state.mode === 'custom' ? 'custom' : 'auto',
      protocol: protocolSelect.value === 'openai' ? 'openai' : 'anthropic',
      baseURL: baseURLInput.value.trim(),
      model: modelInput.value.trim(),
      apiKey: typedKey,
      keepAPIKey: !typedKey && canReuseSavedKey(),
    };
  };

  const savedFeedbackText = (cfg) => (!cfg.enabled
    ? '推荐回复已关闭'
    : cfg.mode === 'custom'
      ? `已保存：所有会话统一使用 ${cfg.model}`
      : '已保存：自动跟随各会话配置');

  const savedToastText = (cfg) => (!cfg.enabled
    ? '已关闭推荐回复'
    : cfg.mode === 'custom'
      ? `推荐回复已统一指定为 ${cfg.model}`
      : '推荐回复已切换为自动跟随会话');

  const toggleEnabled = async () => {
    if (busy || !loaded) return;
    const prevEnabled = state.enabled;
    const nextEnabled = !savedState.enabled;
    state.enabled = nextEnabled;
    busy = true;
    syncControls();
    setFeedback('');
    try {
      const saved = await hostApi.updateReplySuggestionSettings({
        enabled: nextEnabled,
        mode: savedState.mode,
        protocol: savedState.protocol,
        baseURL: savedState.baseURL,
        model: savedState.model,
        apiKey: '',
        keepAPIKey: savedState.hasAPIKey,
      });
      if (saved && typeof saved === 'object') {
        savedState = normalizeServerState(saved);
        state.enabled = savedState.enabled;
      } else {
        savedState.enabled = nextEnabled;
        state.enabled = nextEnabled;
      }
      showToast(savedToastText(savedState));
      setFeedback(savedFeedbackText(savedState));
      bus?.emit?.('reply-suggestion-settings-changed', { hostID });
    } catch (e) {
      state.enabled = prevEnabled;
      setFeedback(`保存失败：${errorLine(e)}`, 'error');
    } finally {
      busy = false;
      syncControls();
    }
  };

  const switchToAuto = async () => {
    if (busy || !loaded) return;
    if (savedState.mode === 'auto') {
      if (state.mode === 'auto') return;
      state.mode = 'auto';
      setFeedback('');
      syncControls();
      return;
    }
    state.mode = 'auto';
    busy = true;
    syncControls();
    setFeedback('');
    try {
      const saved = await hostApi.updateReplySuggestionSettings({
        enabled: savedState.enabled,
        mode: 'auto',
        protocol: savedState.protocol,
        baseURL: savedState.baseURL,
        model: savedState.model,
        apiKey: '',
        keepAPIKey: savedState.hasAPIKey,
      });
      applyServerState(saved);
      showToast(savedToastText(savedState));
      setFeedback(savedFeedbackText(savedState));
      bus?.emit?.('reply-suggestion-settings-changed', { hostID });
    } catch (e) {
      state.mode = savedState.mode;
      setFeedback(`保存失败：${errorLine(e)}`, 'error');
    } finally {
      busy = false;
      syncControls();
    }
  };

  const saveSettings = async ({ silentToast = false } = {}) => {
    if (busy || !loaded) return;
    const payload = draftPayload();
    if (payload.mode === 'custom') {
      if (!payload.baseURL) { setFeedback('请填写推荐回复接口地址（Base URL），或点击「从当前本地 CLI 导入网关与密钥」', 'error'); return; }
      if (!payload.model) { setFeedback('请填写或选择推荐回复使用的模型名称', 'error'); return; }
      if (!payload.apiKey && !payload.keepAPIKey) { setFeedback('请填写新接口地址对应的密钥（API Key / Token）', 'error'); return; }
    }
    busy = true;
    syncControls();
    setFeedback('');
    try {
      const saved = await hostApi.updateReplySuggestionSettings(payload);
      applyServerState(saved);
      if (!silentToast) {
        showToast(savedToastText(savedState));
      }
      setFeedback(savedFeedbackText(savedState));
      bus?.emit?.('reply-suggestion-settings-changed', { hostID });
    } catch (e) {
      setFeedback(`保存失败：${errorLine(e)}`, 'error');
    } finally {
      busy = false;
      syncControls();
    }
  };

  const runImportLocal = async () => {
    if (busy || !loaded) return;
    busy = true;
    syncControls();
    setFeedback('正在从当前主机本地 CLI 配置导入…');
    try {
      const res = await hostApi.importReplySuggestionLocal();
      if (res?.settings) applyServerState(res.settings);
      populateModelPicker(res?.models, res?.recommended || res?.settings?.model || '');
      showToast('已导入网关与密钥');
      setFeedback(`已导入网关与密钥，当前推荐模型：${state.model || '请选择模型'}`);
      bus?.emit?.('reply-suggestion-settings-changed', { hostID });
    } catch (e) {
      setFeedback(`导入失败：${errorLine(e)}`, 'error');
    } finally {
      busy = false;
      syncControls();
    }
  };

  const runFetchModels = async () => {
    if (busy || !loaded) return;
    const payload = draftPayload();
    if (!payload.baseURL) { setFeedback('请先填写接口地址（Base URL）', 'error'); return; }
    if (!payload.apiKey && !payload.keepAPIKey) { setFeedback('请先填写密钥（API Key / Token）', 'error'); return; }
    busy = true;
    syncControls();
    setFeedback('正在读取网关模型列表…');
    try {
      const res = await hostApi.listReplySuggestionModels(payload);
      const list = Array.isArray(res?.models) ? res.models : [];
      populateModelPicker(list, res?.recommended || '');
      setFeedback(list.length ? `已读取 ${list.length} 个可用模型${res?.recommended ? `，推荐轻量模型：${res.recommended}` : ''}` : '网关未返回模型列表，可手动输入模型名称');
    } catch (e) {
      setFeedback(`读取模型列表失败：${errorLine(e)}`, 'error');
    } finally {
      busy = false;
      syncControls();
    }
  };

  const runTest = async () => {
    if (busy || !loaded) return;
    const payload = draftPayload();
    if (!payload.baseURL || !payload.model || (!payload.apiKey && !payload.keepAPIKey)) {
      setFeedback('测试前请填写完整的接口地址、密钥与模型名称', 'error');
      return;
    }
    busy = true;
    syncControls();
    setFeedback('正在测试推荐回复延迟…');
    try {
      const res = await hostApi.testReplySuggestionSettings(payload);
      const sample = res?.suggestion ? ` · 示例：「${res.suggestion}」` : '';
      setFeedback(`连通成功 · ${res?.latencyMs ?? 0} ms · 模型 ${res?.model || payload.model}${sample}`);
    } catch (e) {
      setFeedback(`测试失败：${errorLine(e)}`, 'error');
    } finally {
      busy = false;
      syncControls();
    }
  };

  const load = async () => {
    const seq = ++loadSeq;
    retryActions.hidden = true;
    put(retryActions);
    try {
      const data = await hostApi.replySuggestionSettings();
      if (seq !== loadSeq) return;
      setFeedback('');
      applyServerState(data);
    } catch (e) {
      if (seq !== loadSeq) return;
      loaded = false;
      syncControls();
      setFeedback(`读取推荐回复设置失败：${errorLine(e)}`, 'error');
      put(retryActions, h('button.btn.sm', {
        type: 'button',
        onclick: () => {
          setFeedback('正在读取推荐回复设置…');
          void load();
        },
      }, '重试'));
      retryActions.hidden = false;
    }
  };

  syncControls();
  void load();

  return h('div.set-group',
    h('h3', { id: 'reply-suggestion-h' }, '推荐回复'),
    h('p.settings-desc', 'Agent 本轮回复结束且输入框为空时，自动生成单行灰字推荐回复（按 Tab 或点击填入，Esc 收起）。单次仅截取最近最多 4 轮摘要（约 300–1200 输入 Token、约 10 输出 Token），后台未打开的会话不请求。'),
    h('div.set-row',
      h('div.lbl', '开启推荐回复', h('small', '由会话所在主机执行；关闭后仅保留 CLI 终端原生灰字提示。')),
      enabledBtn),
    h('div.set-row',
      h('div.lbl', '推荐回复模型来源', h('small', '选择「统一指定模型」后，当前主机上的所有 Claude 与 Codex（含托管与手动启动）统一使用下方指定的轻量模型。')),
      modeSeg),
    customBox,
    feedback,
    retryActions);
}
