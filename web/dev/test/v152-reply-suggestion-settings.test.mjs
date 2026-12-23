import test from 'node:test';
import assert from 'node:assert/strict';
import { all, emit, settle, toastCount } from './support/settings-fixture.mjs';

const { replySuggestionSettings } = await import('../../js/reply-suggestion-settings.js');
const { setHostDirectory, setActiveHost } = await import('../../js/host-client.js');

function findButton(root, label) {
  return all(root).find((el) => el.tagName === 'BUTTON' && el.textContent.trim() === label);
}

function findSwitch(root) {
  return all(root).find((el) => el.getAttribute('role') === 'switch');
}

function findInput(root, ariaLabel) {
  return all(root).find((el) => el.tagName === 'INPUT' && el.getAttribute('aria-label') === ariaLabel);
}

function findSelect(root, ariaLabel) {
  return all(root).find((el) => el.tagName === 'SELECT' && el.getAttribute('aria-label') === ariaLabel);
}

function clearToasts() {
  for (const el of all(document.body).filter((n) => n.classList?.contains('toast'))) {
    clearTimeout(el._timer);
    el.remove();
  }
}

test('replySuggestionSettings supports importing local CLI gateway, selecting fast model, testing latency, and preserving masked key across saves', async (t) => {
  t.after(clearToasts);
  const calls = [];
  let serverState = {
    enabled: true,
    mode: 'auto',
    protocol: 'anthropic',
    baseURL: '',
    model: '',
    hasAPIKey: false,
    apiKeyHint: '',
  };

  const fakeApi = {
    replySuggestionSettings: async () => {
      calls.push({ op: 'get' });
      return { ...serverState };
    },
    importReplySuggestionLocal: async () => {
      calls.push({ op: 'import' });
      serverState = {
        enabled: true,
        mode: 'custom',
        protocol: 'anthropic',
        baseURL: 'https://gateway.example.test',
        model: 'acme-flash-v1',
        hasAPIKey: true,
        apiKeyHint: '••••9f2a',
      };
      return {
        settings: { ...serverState },
        models: ['acme-flash-v1', 'flagship-pro-v1'],
        recommended: 'acme-flash-v1',
      };
    },
    listReplySuggestionModels: async (body) => {
      calls.push({ op: 'models', body });
      return {
        models: ['acme-flash-v1', 'acme-mini-v1', 'flagship-pro-v1'],
        recommended: 'acme-flash-v1',
      };
    },
    testReplySuggestionSettings: async (body) => {
      calls.push({ op: 'test', body });
      return {
        ok: true,
        latencyMs: 680,
        model: body.model,
        suggestion: '好，按这个方案推进',
      };
    },
    updateReplySuggestionSettings: async (body) => {
      calls.push({ op: 'put', body });
      serverState = {
        enabled: body.enabled,
        mode: body.mode,
        protocol: body.protocol,
        baseURL: body.baseURL,
        model: body.model,
        hasAPIKey: !!(body.apiKey || (body.keepAPIKey && serverState.hasAPIKey)),
        apiKeyHint: body.apiKey ? '••••new1' : serverState.apiKeyHint,
      };
      return { ...serverState };
    },
  };

  const root = replySuggestionSettings({ api: fakeApi });
  await settle();
  assert.equal(calls.length, 1);

  // Switch to custom mode -> reveals custom fields without saving incomplete draft yet.
  findButton(root, '统一指定模型').click();
  await settle();
  const customBox = all(root).find((el) => el.classList?.contains('rs-custom-fields'));
  assert.equal(customBox.hidden, false);

  // Switching back to auto when server is already in auto restores UI without sending PUT.
  findButton(root, '自动跟随会话').click();
  await settle();
  assert.equal(customBox.hidden, true);
  assert.equal(calls.filter((c) => c.op === 'put').length, 0);

  findButton(root, '统一指定模型').click();
  await settle();

  // Import from local CLI -> populates Base URL, masked API Key placeholder, and fast model!
  findButton(root, '从当前本地 CLI 导入网关与密钥').click();
  await settle();
  const baseInput = findInput(root, '推荐回复接口地址');
  const keyInput = findInput(root, '推荐回复密钥');
  const modelInput = findInput(root, '推荐回复模型名称');
  assert.equal(baseInput.value, 'https://gateway.example.test');
  assert.equal(modelInput.value, 'acme-flash-v1');
  assert.match(keyInput.placeholder, /••••9f2a/);

  // Test speed without re-typing API key (keepAPIKey === true because origin matches).
  findButton(root, '测试速度').click();
  await settle();
  const lastTest = calls.findLast((c) => c.op === 'test');
  assert.equal(lastTest.body.keepAPIKey, true);
  assert.equal(lastTest.body.apiKey, '');
  const feedback = all(root).find((el) => el.classList?.contains('hc-feedback'));
  assert.match(feedback.textContent, /680 ms/);
  assert.match(feedback.textContent, /好，按这个方案推进/);

  // Change model to acme-mini-v1 and save -> preserves saved API key via keepAPIKey=true.
  modelInput.value = 'acme-mini-v1';
  emit(modelInput, 'input');
  findButton(root, '保存推荐配置').click();
  await settle();
  const lastPut = calls.findLast((c) => c.op === 'put');
  assert.equal(lastPut.body.model, 'acme-mini-v1');
  assert.equal(lastPut.body.keepAPIKey, true);

  // Changing Base URL drops the saved-key placeholder hint and invalidates keepAPIKey!
  baseInput.value = 'https://other-gateway.example.test';
  emit(baseInput, 'input');
  assert.doesNotMatch(keyInput.placeholder, /••••9f2a/, 'placeholder must drop saved-key hint when Base URL changes');
  assert.equal(keyInput.placeholder, '填写 API Key 或 Auth Token');
  findButton(root, '保存推荐配置').click();
  await settle();
  assert.equal(calls.filter((c) => c.op === 'put').length, 1, 'must refuse saving new origin without fresh API key');
  assert.match(feedback.textContent, /密钥/);
});

test('enabled toggle preserves saved server state across open custom drafts and rolls back on PUT failure', async (t) => {
  t.after(clearToasts);
  const puts = [];
  let shouldFail = false;
  let serverState = {
    enabled: true,
    mode: 'custom',
    protocol: 'anthropic',
    baseURL: 'https://saved-gw.example.test',
    model: 'acme-flash-v1',
    hasAPIKey: true,
    apiKeyHint: '••••9f2a',
  };

  const fakeApi = {
    replySuggestionSettings: async () => ({ ...serverState }),
    updateReplySuggestionSettings: async (body) => {
      puts.push(body);
      if (shouldFail) throw new Error('disk full');
      serverState = {
        ...serverState,
        enabled: body.enabled,
        mode: body.mode,
        protocol: body.protocol,
        baseURL: body.baseURL,
        model: body.model,
        hasAPIKey: !!(body.apiKey || (body.keepAPIKey && serverState.hasAPIKey)),
      };
      return { ...serverState };
    },
  };

  const root = replySuggestionSettings({ api: fakeApi });
  await settle();

  const enabledBtn = findSwitch(root);
  const baseInput = findInput(root, '推荐回复接口地址');
  const modelInput = findInput(root, '推荐回复模型名称');

  // Create an unkeyed dirty draft in custom mode.
  baseInput.value = 'https://unsaved-draft.example.test';
  emit(baseInput, 'input');
  modelInput.value = 'unsaved-draft-model';
  emit(modelInput, 'input');

  // Turning off enabled must still send PUT with confirmed savedState and must NOT clobber the open draft.
  enabledBtn.click();
  await settle();
  assert.equal(puts.length, 1);
  assert.deepEqual(puts[0], {
    enabled: false,
    mode: 'custom',
    protocol: 'anthropic',
    baseURL: 'https://saved-gw.example.test',
    model: 'acme-flash-v1',
    apiKey: '',
    keepAPIKey: true,
  });
  assert.equal(enabledBtn.getAttribute('aria-checked'), 'false');
  assert.equal(baseInput.value, 'https://unsaved-draft.example.test');
  assert.equal(modelInput.value, 'unsaved-draft-model');

  // When PUT rejects, enabledBtn must roll back to confirmed server state (false).
  shouldFail = true;
  enabledBtn.click();
  await settle();
  assert.equal(puts.length, 2);
  assert.equal(enabledBtn.getAttribute('aria-checked'), 'false');
  assert.equal(enabledBtn.classList.contains('on'), false);
});

test('switching custom -> auto preserves saved endpoint and key despite dirty draft, and rolls back cleanly on PUT failure', async (t) => {
  t.after(clearToasts);
  const puts = [];
  let shouldFail = true;
  let serverState = {
    enabled: true,
    mode: 'custom',
    protocol: 'anthropic',
    baseURL: 'https://saved-gw.example.test',
    model: 'acme-flash-v1',
    hasAPIKey: true,
    apiKeyHint: '••••9f2a',
  };

  const fakeApi = {
    replySuggestionSettings: async () => ({ ...serverState }),
    updateReplySuggestionSettings: async (body) => {
      puts.push(body);
      if (shouldFail) throw new Error('500 upstream error');
      serverState = {
        ...serverState,
        enabled: body.enabled,
        mode: body.mode,
        protocol: body.protocol,
        baseURL: body.baseURL,
        model: body.model,
        hasAPIKey: !!(body.apiKey || (body.keepAPIKey && serverState.hasAPIKey)),
      };
      return { ...serverState };
    },
  };

  const root = replySuggestionSettings({ api: fakeApi });
  await settle();

  const customBox = all(root).find((el) => el.classList?.contains('rs-custom-fields'));
  const autoBtn = findButton(root, '自动跟随会话');
  const customBtn = findButton(root, '统一指定模型');
  const protocolSelect = findSelect(root, '推荐回复接口协议');
  const baseInput = findInput(root, '推荐回复接口地址');

  // Dirty the custom draft with a malformed URL and different protocol without entering a new key.
  protocolSelect.value = 'openai';
  emit(protocolSelect, 'change');
  baseInput.value = 'not-a-valid-url';
  emit(baseInput, 'input');

  // First click fails -> must revert state.mode to custom so customBox stays visible and retry still works!
  autoBtn.click();
  await settle();
  assert.equal(puts.length, 1);
  assert.deepEqual(puts[0], {
    enabled: true,
    mode: 'auto',
    protocol: 'anthropic',
    baseURL: 'https://saved-gw.example.test',
    model: 'acme-flash-v1',
    apiKey: '',
    keepAPIKey: true,
  });
  assert.equal(customBox.hidden, false);
  assert.equal(autoBtn.getAttribute('aria-pressed'), 'false');
  assert.equal(customBtn.getAttribute('aria-pressed'), 'true');

  // Retry succeeds -> preserves saved custom endpoint & key while switching server to auto!
  shouldFail = false;
  autoBtn.click();
  await settle();
  assert.equal(puts.length, 2);
  assert.equal(puts[1].mode, 'auto');
  assert.equal(puts[1].protocol, 'anthropic');
  assert.equal(puts[1].baseURL, 'https://saved-gw.example.test');
  assert.equal(puts[1].keepAPIKey, true);
  assert.equal(customBox.hidden, true);
  assert.equal(autoBtn.getAttribute('aria-pressed'), 'true');
  assert.equal(serverState.hasAPIKey, true);
  assert.equal(baseInput.value, 'https://saved-gw.example.test');
});

test('initial GET failure keeps write controls locked and renders inline retry button', async (t) => {
  t.after(clearToasts);
  let gets = 0;
  let puts = 0;
  const fakeApi = {
    replySuggestionSettings: async () => {
      gets += 1;
      if (gets === 1) throw new Error('host unreachable');
      return {
        enabled: true,
        mode: 'custom',
        protocol: 'anthropic',
        baseURL: 'https://saved-gw.example.test',
        model: 'acme-flash-v1',
        hasAPIKey: true,
        apiKeyHint: '••••9f2a',
      };
    },
    updateReplySuggestionSettings: async () => {
      puts += 1;
      return {};
    },
  };

  const root = replySuggestionSettings({ api: fakeApi });
  await settle();

  const enabledBtn = findSwitch(root);
  const autoBtn = findButton(root, '自动跟随会话');
  const customBtn = findButton(root, '统一指定模型');
  const saveBtn = findButton(root, '保存推荐配置');

  // All write controls remain disabled until GET succeeds; clicking sends no PUT.
  assert.equal(enabledBtn.disabled, true);
  assert.equal(autoBtn.disabled, true);
  assert.equal(customBtn.disabled, true);
  assert.equal(saveBtn.disabled, true);
  enabledBtn.click();
  await settle();
  assert.equal(puts, 0);

  // Inline retry button re-runs GET and unlocks controls with confirmed server state.
  const retryBtn = findButton(root, '重试');
  assert.ok(retryBtn, 'expected inline retry button after initial GET failure');
  retryBtn.click();
  await settle();
  assert.equal(gets, 2);
  assert.equal(enabledBtn.disabled, false);
  assert.equal(findButton(root, '重试'), undefined, 'retry button disappears after successful load');
  assert.equal(findInput(root, '推荐回复接口地址').value, 'https://saved-gw.example.test');
});

test('modelPicker stays synchronized with modelInput when current model is absent or edited manually', async (t) => {
  t.after(clearToasts);
  const fakeApi = {
    replySuggestionSettings: async () => ({
      enabled: true,
      mode: 'custom',
      protocol: 'anthropic',
      baseURL: 'https://gateway.example.test',
      model: 'legacy-old-model',
      hasAPIKey: true,
      apiKeyHint: '••••9f2a',
    }),
    listReplySuggestionModels: async () => ({
      models: ['acme-flash-v1', 'acme-mini-v1', 'flagship-pro-v1'],
      recommended: 'acme-flash-v1',
    }),
  };

  const root = replySuggestionSettings({ api: fakeApi });
  await settle();

  const modelInput = findInput(root, '推荐回复模型名称');
  const modelPicker = findSelect(root, '从网关选择推荐模型');

  // Fetch models while modelInput holds a model NOT in the returned list ->
  // modelInput keeps its value and modelPicker selects '' (placeholder) so choosing recommended triggers onchange.
  findButton(root, '读取可用模型').click();
  await settle();
  assert.equal(modelPicker.hidden, false);
  assert.equal(modelInput.value, 'legacy-old-model');
  assert.equal(modelPicker.value, '', 'picker must select placeholder when current model is not in list');

  // Selecting the recommended model updates modelInput cleanly.
  modelPicker.value = 'acme-flash-v1';
  emit(modelPicker, 'change');
  assert.equal(modelInput.value, 'acme-flash-v1');

  // Typing a non-listed model into modelInput resets modelPicker.value to ''.
  modelInput.value = 'custom-typed-model';
  emit(modelInput, 'input');
  assert.equal(modelPicker.value, '');

  // Typing a listed model into modelInput syncs modelPicker.value to that model.
  modelInput.value = 'acme-mini-v1';
  emit(modelInput, 'input');
  assert.equal(modelPicker.value, 'acme-mini-v1');

  // When modelInput is empty, fetching models auto-fills both modelInput and modelPicker with recommended.
  modelInput.value = '';
  emit(modelInput, 'input');
  findButton(root, '读取可用模型').click();
  await settle();
  assert.equal(modelInput.value, 'acme-flash-v1');
  assert.equal(modelPicker.value, 'acme-flash-v1');
});

test('multi-host async save and import-local suppress global toast after switching active host', async (t) => {
  const origFetch = globalThis.fetch;
  t.after(() => {
    globalThis.fetch = origFetch;
    setActiveHost('self');
    clearToasts();
  });

  setHostDirectory([
    { id: 'host-a', name: 'A', kind: 'remote', state: 'online' },
    { id: 'host-b', name: 'B', kind: 'remote', state: 'online' },
  ]);
  setActiveHost('host-a');
  clearToasts();

  let releaseImport;
  let releasePut;
  globalThis.fetch = async (url, init = {}) => {
    const method = init.method || 'GET';
    if (method === 'GET' && url.includes('/reply-suggestion')) {
      const data = { enabled: true, mode: 'custom', protocol: 'anthropic', baseURL: 'https://gw.test', model: 'acme-flash-v1', hasAPIKey: true, apiKeyHint: '••••9f2a' };
      return { ok: true, status: 200, headers: new Map(), json: async () => data, text: async () => JSON.stringify(data) };
    }
    if (method === 'POST' && url.includes('/import-local')) {
      return new Promise((resolve) => {
        releaseImport = () => {
          const data = {
            settings: { enabled: true, mode: 'custom', protocol: 'anthropic', baseURL: 'https://gw.test', model: 'acme-flash-v1', hasAPIKey: true, apiKeyHint: '••••9f2a' },
            models: ['acme-flash-v1'],
            recommended: 'acme-flash-v1',
          };
          resolve({ ok: true, status: 200, headers: new Map(), json: async () => data, text: async () => JSON.stringify(data) });
        };
      });
    }
    if (method === 'PUT' && url.includes('/reply-suggestion')) {
      return new Promise((resolve) => {
        releasePut = () => {
          const body = JSON.parse(init.body);
          const data = { ...body, hasAPIKey: true, apiKeyHint: '••••9f2a' };
          resolve({ ok: true, status: 200, headers: new Map(), json: async () => data, text: async () => JSON.stringify(data) });
        };
      });
    }
    return { ok: true, status: 200, headers: new Map(), json: async () => ({}), text: async () => '{}' };
  };

  const root = replySuggestionSettings();
  await settle();

  // Start import-local on host-a, switch to host-b before completion -> no toast on host-b!
  findButton(root, '从当前本地 CLI 导入网关与密钥').click();
  await settle();
  assert.ok(releaseImport, 'import-local request must be in flight');
  setActiveHost('host-b');
  releaseImport();
  await settle();
  assert.equal(toastCount(), 0, 'import-local from host-a must not toast on host-b');

  // Switch back to host-a, start save, switch to host-b before completion -> no toast on host-b!
  setActiveHost('host-a');
  findButton(root, '保存推荐配置').click();
  await settle();
  assert.ok(releasePut, 'PUT request must be in flight');
  setActiveHost('host-b');
  releasePut();
  await settle();
  assert.equal(toastCount(), 0, 'save from host-a must not toast on host-b');
});
