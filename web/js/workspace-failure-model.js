// The terminal area's words when the focused workspace's terminal list could
// not be read (N2). Pure: `node --test` drives it.
//
// A 401 from the page's own daemon is the access-token case (the page URL
// carries the token). A dev machine's 401 means it no longer accepts the
// shell's pairing: the right next step is 「重新配对」 on that host's row, not
// a page token and not a retry that can never succeed.
import { classifyListError } from './workspace-load.js';

const PAIR_TEXT = '这台远程拒绝了 Argo 的凭据，请在侧栏该宿主行点「重新配对」。终端状态未知（没有结束），已保存布局仍然保留。';

// `{ message, pair }`: `pair` means the terminal area should offer the shell's
// pairing action instead of 「重试」.
export function workspaceListFailure(res, { hostID = '', pageHostID = '', canPair = true } = {}) {
  if (res.state === 'invalid') {
    return { message: 'Argo 返回的终端列表格式异常（不是有效的终端数组）。已保存的布局没有改动，终端状态未知；稍后点「重试」。', pair: false };
  }
  const e = res.error;
  const { status, transient } = classifyListError(e);
  if (status === 401) {
    // Only a 401 carrying this host's own X-Loom-Remote-Host came from the dev
    // machine; a bare 401 is the local router refusing the page's token (R4).
    const fromHost = !!hostID && e?.remoteHost === hostID && hostID !== pageHostID;
    if (fromHost) {
      if (!canPair) return { message: '这台远程拒绝了访问凭据；请在 Mac 版 Argo 里重新配对。终端状态未知（没有结束），已保存布局仍然保留。', pair: false };
      return { message: PAIR_TEXT, pair: true };
    }
    return { message: '需要访问口令或口令已失效。终端状态未知（没有结束），已保存布局仍然保留；重新授权后点「重试」。', pair: false };
  }
  if (status === 403) return { message: '没有权限读取这个工作区的终端（HTTP 403）。终端状态未知（没有结束），已保存布局仍然保留；处理权限后点「重试」。', pair: false };
  if (status === 404) return { message: '终端接口不存在（HTTP 404）。终端状态未知（没有结束），已保存布局仍然保留；确认工作区仍在后点「重试」。', pair: false };
  if (transient && res.exhausted) return { message: `无法连接 Argo（${e?.message || '网络错误'}）。自动重连已停止（${res.failures}/${res.max}）；终端状态未知（没有结束），已保存布局仍然保留。恢复网络后点「重试」。`, pair: false };
  if (transient) return { message: `无法连接 Argo（${e?.message || '网络错误'}）。终端状态未知（没有结束），已保存布局仍然保留；恢复连接后点「重试」。`, pair: false };
  return { message: `读取终端列表失败：${e?.message || '未知错误'}。终端状态未知（没有结束），已保存布局仍然保留；点「重试」。`, pair: false };
}
