// Portable demonstration presentation; recording stays in the native shell.
import { mention } from './drop-format.js';

const actions = { click: '点击', dblclick: '双击', contextmenu: '右键', fill: '填写', select: '选择', check: '设置勾选', press: '按键', upload: '选择文件', drag: '拖放', navigate: '跳转', popup: '新标签/弹窗', wait: '等待' };
const quote = s => "'" + String(s).replace(/'/g, "'\\''") + "'";
const label = t => [t?.role, t?.name && `「${t.name}」`].filter(Boolean).join(' ') || t?.css || '';
export const variables = demo => [...new Set([...JSON.stringify(demo).matchAll(/\{\{([A-Za-z_][A-Za-z0-9_]*)\}\}/g)].map(m => m[1]))];
export function stepDescription(step) {
  if (step.action === 'command') return `${step.op} ${step.target ? label(step.target) : JSON.stringify(step.args)}`;
  let out = `${actions[step.action] || step.action} ${step.target ? label(step.target) : step.url || ''}`;
  if (step.action === 'fill') out += ` = ${JSON.stringify(step.text)}`;
  if (step.action === 'select') out += ` = ${JSON.stringify(step.values)}`;
  if (step.action === 'check') out += step.checked ? '：选中' : '：取消';
  if (step.action === 'press') out += ` ${step.key}`;
  if (step.action === 'drag') out += ` → ${step.to ? label(step.to) : `移动 ${JSON.stringify(step.by)}`}`;
  if (step.action === 'upload') out += `（${step.files.join('、')}；回放时提供远程文件路径）`;
  if (step.action === 'wait') out += `${step.text ? `「${step.text}」` : ''}${step.state === 'hidden' ? ' 消失（可选）' : ' 出现（可选）'}`;
  return out;
}
export function demoMarkdown(demo, jsonPath) {
  const vars = variables(demo);
  const flags = vars.map(v => ` --var ${v}=${quote(`{{${v}}}`)}`).join('');
  const command = `argo browser replay ${quote(jsonPath)}`;
  const lines = ['# 用户浏览器演示', '', `演示格式：v${demo.version}；起始页面：${demo.url}`, '',
    '按 testid → role+可访问名称 → CSS 定位，每一步带 frame 路径。敏感值为变量；文件只记录名称。', '',
    '回放前在 Argo 中允许 Agent，并把正在演示的标签交还 Agent。', '', '```sh', command + flags, '```', '',
    '从第 1 步回放会打开起始页面；从中间继续会使用当前页面。--dry-run 只定位，不操作或跳转。', ''];
  demo.steps.forEach((s, i) => {
    const frame = s.target ? `；frame ${JSON.stringify(s.target.framePath)}` : '';
    lines.push(`${i + 1}. ${stepDescription(s)}${frame}`, '');
    if (s.target) lines.push(`   定位：testid=${JSON.stringify(s.target.testId || '')}；role=${s.target.role || ''}；name=${JSON.stringify(s.target.name)}；CSS=${JSON.stringify(s.target.css)}`, '');
    lines.push('   ```sh', `   ${command} --from ${i + 1} --to ${i + 1}${flags}`, '   ```', '');
  });
  return lines.join('\n') + '\n';
}
export const demoDraft = (md, json) => `${mention(md)} ${mention(json)} 按这个演示做：`;

// ---- review before handing over (FT127-01) and the library (FT127-02) ----
const VAR = /^[A-Za-z_][A-Za-z0-9_]*$/;
const wholeVar = /^\{\{[A-Za-z_][A-Za-z0-9_]*\}\}$/;
export const validVarName = (name) => VAR.test(name);
// A typed value the user may turn into a variable: not one already (the
// shell records a password, code or card field as one).
export function canVariable(step) {
  if (step?.action === 'fill') return typeof step.text === 'string' && step.text !== '' && !wholeVar.test(step.text);
  if (step?.action === 'select') return Array.isArray(step.values) && step.values.length > 0 && !step.values.every((v) => wholeVar.test(v));
  return false;
}
// The demo as reviewed: deleted steps gone, chosen values replaced by
// {{name}}. `vars` maps a step's index in the recorded list to its name.
export function editDemo(demo, { deleted = new Set(), vars = new Map() } = {}) {
  const steps = [];
  demo.steps.forEach((s, i) => {
    if (deleted.has(i)) return;
    const name = vars.get(i);
    if (name && validVarName(name) && canVariable(s)) {
      steps.push(s.action === 'fill' ? { ...s, text: `{{${name}}}` } : { ...s, values: [`{{${name}}}`] });
    } else steps.push(s);
  });
  return { ...demo, steps };
}
// 「起始页标题 日期」 in the user's local calendar.
export function defaultDemoName(title, url, now = new Date()) {
  let host = '';
  try { host = new URL(url).host; } catch { /* keep empty */ }
  const day = `${now.getFullYear()}-${String(now.getMonth() + 1).padStart(2, '0')}-${String(now.getDate()).padStart(2, '0')}`;
  return `${String(title || '').trim() || host || '演示'} ${day}`;
}
export const newDemoId = (random = Math.random) => 'd' + Array.from({ length: 12 }, () => '0123456789abcdefghijklmnopqrstuvwxyz'[Math.floor(random() * 36)]).join('');
export const replayCommand = (ref, vars = []) => `argo browser replay ${quote(ref)}${vars.map((v) => ` --var ${v}=${quote(`{{${v}}}`)}`).join('')}`;
