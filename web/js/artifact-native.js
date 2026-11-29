import { post } from './bridge.js';
import { toast } from './ui.js';

const pending = new Map();
let seq = 0;
export function nativeArtifact(op, fields) {
  return new Promise((resolve, reject) => {
    // An artifact message is routed by host: the shell only hands it to the
    // tunnel of the host this file belongs to (H2).
    if (typeof fields?.hostID !== 'string') { reject(new Error('产物操作缺少宿主标识')); return; }
    const id = 'artifact-' + (++seq);
    const timer = setTimeout(() => { pending.delete(id); reject(new Error('Mac 产物操作超时')); }, 8000);
    pending.set(id, { resolve, reject, timer });
    if (!post({ type: 'artifact', id, op, hostID: fields.hostID, ...fields })) {
      clearTimeout(timer); pending.delete(id); reject(new Error('Mac 客户端未连接'));
    }
  });
}
window.addEventListener('loom:artifact-result', ({ detail: r }) => {
  const p = pending.get(r?.id);
  if (!p) { if (r?.ok === false) toast(r.error || '产物操作失败', 'err'); return; }
  pending.delete(r.id); clearTimeout(p.timer);
  if (r.ok) p.resolve(); else p.reject(new Error(r.error || '产物操作失败'));
});
