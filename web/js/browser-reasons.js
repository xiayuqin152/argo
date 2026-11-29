// User-facing text for browser host reason/error codes. Internal codes are
// never shown verbatim; unknown ones fall back to one actionable sentence.
export const REASON_TEXT = {
  denied: 'Agent 还不能操作这个浏览器，点右上角「允许 Agent」开启',
  expired: '浏览器操作授权已过期，点右上角「允许 Agent」重新开启',
  revoked: '浏览器操作授权已撤销，点右上角「允许 Agent」重新开启',
  disconnected: '本地浏览器已断开，请确认浏览器和 Argo 客户端仍在运行',
  replaced: '本地浏览器连接已被新的连接替换',
  server_stopped: 'Argo 已停止，浏览器操作不可用',
  host_not_ready: '本地浏览器正在恢复，请稍候',
  workspace_not_found: '这个工作区已不存在',
  usage: '授权请求无效，请重新允许 Agent',
  control_required: 'Agent 还没有浏览器操作授权',
  control_revoked: '浏览器操作授权已撤销',
  client_unavailable: '本地 Argo 客户端不可用',
  timeout: '浏览器操作超时，请重试',
  catalog_stale: '浏览器目录已更新，请重试',
  cancelled: '操作已取消',
  takeover: '你正在操作这个标签，Agent 写操作已暂停',
};

export const reasonText = (code, fallback = '浏览器暂时不可用，请稍后重试') => REASON_TEXT[code] || fallback;
