export function forwardDraftFor(c = {}) {
  const kind = c.kind || 'to-mac';
  const target = c.target?.match(/^(?:\[([^\]]+)\]|([^:]+)):(\d+)$/);
  return { name: c.name || '', kind, host: target?.[1] || target?.[2] || '127.0.0.1', port: String(target?.[3] || c.port || ''),
    localPort: String(kind === 'to-mac' ? (c.localPort || c.port || '') : (c.tcp || '')), label: c.label || '',
    tcpEnabled: !c.name || kind !== 'from-mac' || !!c.tcp, original: c.name ? { ...c } : null };
}

export function forwardParams(draft) {
  const number = (value, label, auto = false) => {
    const text = value.trim();
    if (auto && !text) return 0;
    if (!/^\d+$/.test(text) || Number(text) < (auto ? 1024 : 1) || Number(text) > 65535) throw new Error(`${label}应为 ${auto ? '1024' : '1'}–65535${auto ? '，或留空自动分配' : ''}`);
    return Number(text);
  };
  const port = number(draft.port, '目标端口');
  const host = draft.host.trim().replace(/^\[([^\]]+)\]$/, '$1');
  if (!host || /[\s/@?#\\]/.test(host)) throw new Error('请输入目标 host，不包含协议或路径');
  if (draft.kind !== 'to-mac' && draft.kind !== 'from-mac') throw new Error('请选择转发方向');
  if (draft.kind === 'from-mac' && !['127.0.0.1', 'localhost', '::1'].includes(host)) throw new Error('Mac 目标只允许 127.0.0.1、localhost 或 ::1');
  const name = draft.name.trim(), label = draft.label.trim();
  if (name && !/^[a-z0-9][a-z0-9-]{0,31}$/.test(name)) throw new Error('名称只能用小写字母、数字和 -，最多 32 个字符');
  if (/[\u0000-\u001f\u007f-\u009f]/.test(label) || new TextEncoder().encode(label).length > 160) throw new Error('标签最多 160 字节，不能包含控制字符');
  const original = draft.original;
  const sameLegacyPort = draft.kind === 'to-mac' && original?.kind === 'to-mac' && !original.localPort
    && port === original.port && draft.localPort.trim() === String(original.port);
  const omitListener = sameLegacyPort || draft.kind === 'from-mac' && draft.tcpEnabled === false;
  const listener = omitListener ? {} : { localPort: number(draft.localPort, '监听端口', true) };
  const target = draft.kind === 'to-mac'
    ? { toMac: port, ...(!original?.target && original?.kind === 'to-mac' && host === '127.0.0.1' ? {} : { host }) }
    : { fromMac: `${host.includes(':') ? `[${host}]` : host}:${port}` };
  return { name, label, ...listener, ...target };
}
