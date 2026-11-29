// Pure, allow-listed fields for 「复制失败诊断…」. No prompt, transcript, cwd,
// environment, headers, logs, request body or free-form server message/detail
// is read or copied here.

const text = (value) => {
  if (typeof value === 'string') return value.trim();
  if (typeof value === 'number' && Number.isFinite(value)) return String(value);
  if (typeof value === 'boolean') return value ? '是' : '否';
  return '';
};

// failureContext snapshots identity at the error card's render time. In
// particular, it never falls back to whichever host/workspace has focus later.
export function failureContext(fields = {}) {
  const out = {};
  for (const key of ['hostID', 'workspace', 'run', 'task', 'terminal', 'state', 'exitCode', 'errorCode', 'gateway', 'upstream']) {
    const value = text(fields[key]);
    if (value) out[key] = value;
  }
  return Object.freeze(out);
}

// request is already the existing "METHOD /path" string. Keep only that
// method and the endpoint before '?'; never inspect or serialize a request body.
export function requestParts(request) {
  const raw = text(request);
  const space = raw.indexOf(' ');
  const method = (space < 0 ? raw : raw.slice(0, space)).trim();
  const target = (space < 0 ? '' : raw.slice(space + 1)).trim();
  const query = target.indexOf('?');
  return { method, endpoint: query < 0 ? target : target.slice(0, query) };
}

function add(lines, label, value) {
  const item = text(value);
  if (item) lines.push(`${label}：${item}`);
}

// version contains only version/commit/build/clientBuild from the existing
// health/components APIs and native shell. The composed text is redacted next.
export function failureDiagnosticText({ error, prefix = '', context = {}, version = {}, versionError = false, at = '' } = {}) {
  const request = requestParts(error?.request), code = text(error?.code) || text(context.errorCode);
  const lines = ['Argo 失败诊断'];
  add(lines, '生成时间', at);
  add(lines, '操作', prefix);
  add(lines, '主机', context.hostID);
  add(lines, '工作区', context.workspace);
  add(lines, 'Run', context.run);
  add(lines, '任务', context.task);
  add(lines, '终端', context.terminal);
  if (versionError) add(lines, '版本', '未知（读取失败）');
  else {
    add(lines, '版本', version.version);
    add(lines, 'Commit', version.commit);
    add(lines, 'Build', version.build);
  }
  add(lines, '客户端 Build', version.clientBuild || '未知');
  add(lines, '状态', context.state);
  add(lines, '退出码', context.exitCode);
  add(lines, '上游/网关', context.gateway);
  add(lines, '上游错误', context.upstream);
  add(lines, 'HTTP status', error?.status);
  add(lines, '失败阶段', ({ headers: '等待响应头', idle: '响应体读取空闲' })[error?.phase]);
  if (Number.isFinite(error?.elapsedMs)) add(lines, '总耗时（含重试）', Math.max(0, Math.round(error.elapsedMs)) + ' ms');
  if (Number.isInteger(error?.attempts) && error.attempts > 0) add(lines, '请求尝试', `${error.attempts} 次（重试 ${error.attempts - 1} 次）`);
  add(lines, '错误码', code);
  if (request.method || request.endpoint) lines.push(`请求：${[request.method, request.endpoint].filter(Boolean).join(' ')}`);
  // Server message/detail and every prefixed variant are free text, not a
  // structured diagnostic field. Without a stable code, say only that the safe
  // summary is unknown; users may add text explicitly in the editable preview.
  if (!code) add(lines, '错误', '未提供可安全显示的错误摘要');
  return lines.join('\n') + '\n';
}
