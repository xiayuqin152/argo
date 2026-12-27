export const localSearchHint = '请在运行 Argo 服务的主机上安装 ripgrep。将 rg 加入 PATH 或放到 ~/.local/bin/rg，即可搜索对话正文。';

// Search tool install failures. The daemon puts the whole Go
// error, often including a proxy suggestion, into `status.error`. The page
// shows one short Chinese line, keeps the technical error behind a disclosure,
// and removes the repeated proxy advice because the same panel offers the
// network settings itself (OR-011).
const ADVICE = /HTTPS_PROXY|https_proxy|~\/\.config\/loom\/config\.json|proxy\s*后重试|代理[^。]*重试/i;

const oneLine = (s) => String(s || '').replace(/\s+/g, ' ').trim();
const clip = (s, max = 120) => (s.length > max ? s.slice(0, max - 1) + '…' : s);

// splitSentences keeps the Go error's own sentence boundaries, including the
// ASCII period in a host name only when it is followed by whitespace.
function sentences(s) {
  return oneLine(s).split(/(?<=[。！？!?])\s*/).map((x) => x.trim()).filter(Boolean);
}

// classify returns a one-line summary and whether the next step is a network
// setting. Unknown errors still get a readable one-line summary.
export function dependencyError(raw) {
  const text = oneLine(raw);
  const facts = [...new Set(sentences(text).filter((s) => !ADVICE.test(s)))];
  const detail = facts.join(' ') || text;
  const all = text;
  let summary;
  let network = false;
  if (/lookup\s+\S+\s+on\s|no such host/i.test(all)) {
    summary = '远程连不上下载地址（DNS 解析失败）'; network = true;
  } else if (/network is unreachable/i.test(all)) {
    summary = '远程连不上下载地址（网络不可达）'; network = true;
  } else if (/connection refused/i.test(all)) {
    summary = '远程连不上下载地址（连接被拒绝）'; network = true;
  } else if (/proxyconnect|proxy.*(?:refused|failed)/i.test(all)) {
    summary = '下载失败（代理拒绝连接）'; network = true;
  } else if (/i\/o timeout|timed out|timeout/i.test(all)) {
    summary = '下载超时'; network = true;
  } else if (/certificate|x509|TLS handshake/i.test(all)) {
    summary = '下载失败（证书校验不通过）'; network = true;
  } else if (/(?:HTTP|status(?: code)?)\s*(\d{3})/i.test(all)) {
    // Keep the familiar HTTP 503 text: it is what the user sees in logs.
    summary = 'HTTP ' + all.match(/(?:HTTP|status(?: code)?)\s*(\d{3})/i)[1];
  } else if (/checksum|sha256|hash mismatch|校验/i.test(all)) {
    summary = '下载内容校验失败';
  } else {
    summary = clip(facts[0] || text || '远程未返回失败原因');
  }
  return { summary, detail, network };
}
