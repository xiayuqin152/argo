// A remote daemon can be older than the page served by the local router. Its
// catch-all 404 means the file API is absent, not that the workspace or file is
// gone; name the host the user has to upgrade instead of showing that raw text.
import { hostDirectory, pageHostID } from './host-client.js';

export function fileApiErrorMessage(error, hostID) {
  const message = typeof error?.message === 'string' ? error.message : String(error);
  if (error?.status !== 404 || message.trim() !== '没有这个接口') return message;
  const host = hostDirectory().get(hostID);
  const name = host?.name || (hostID === pageHostID() ? '当前服务端' : hostID);
  return `「${name}」上的 Argo 版本较旧，没有查找文件功能。请升级这个 Argo，再重新连接。`;
}
