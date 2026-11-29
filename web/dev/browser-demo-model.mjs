// Chromium mirror of LoomKit BrowserDemo/BrowserDesignSelector. Production
// recording is normalized on the Mac; the shared scenarios exercise both.
export function selectorFormat(steps) {
  const esc = s => [...s].map((c, i) => /[a-zA-Z_\-\u0080-\uffff]/.test(c) || (i > 0 && /[0-9]/.test(c)) ? c : `\\${c.codePointAt(0).toString(16)} `).join('');
  const attr = s => s.replace(/\\/g, '\\\\').replace(/"/g, '\\"').replace(/\n/g, '\\a ').replace(/\r/g, '\\d ');
  const anchor = s => !!((s.id && s.idUnique) || (s.testId && s.testIdUnique));
  let at = steps.findLastIndex(anchor); if (at < 0) at = 0;
  return steps.slice(at).map((s, i) => {
    if (!i && anchor(s)) return s.id && s.idUnique ? '#' + esc(s.id) : `[data-testid="${attr(s.testId)}"]`;
    let out = /^[a-z][\w-]*$/.test(s.tag) ? s.tag : '*';
    for (const c of s.classes.slice(0, 2)) if (/^[a-zA-Z_\-][a-zA-Z0-9_\-]*$/.test(c)) out += '.' + esc(c);
    return out + (s.count > 1 ? `:nth-of-type(${s.index})` : '');
  }).join(' > ');
}
const SECRET = /^(?:access_?token|id_?token|refresh_?token|token|auth|authorization|code|password|passwd|pwd|secret|client_?secret|session|session_?id|sid|key|api_?key|apikey|signature|sig|x-amz-signature|x-amz-credential|x-amz-security-token|ticket|credential|jwt|assertion|otp)$/i;
const tokenish = v => /^eyJ[\w-]+\.[\w-]+\.[\w-]*$/.test(v) || (v.length >= 32 && /^[\w\-+/=.]+$/.test(v) && /[A-Z]/.test(v) && /[a-z]/.test(v) && /\d/.test(v));
export function redactURL(raw) {
  let s = raw.replace(/^([a-z][a-z0-9+.-]*:\/\/)[^/?#@]*@/i, '$1');
  const params = q => q.split('&').map(p => {
    const eq = p.indexOf('='); if (eq < 0) return p;
    const name = p.slice(0, eq), value = p.slice(eq + 1); let decoded = value;
    try { decoded = decodeURIComponent(value.replace(/\+/g, ' ')); } catch { /* keep raw */ }
    return name + '=' + (SECRET.test(name) || tokenish(decoded) ? '***' : value);
  }).join('&');
  const hash = s.indexOf('#'); let frag = '';
  if (hash >= 0) { frag = s.slice(hash + 1); s = s.slice(0, hash); }
  const q = s.indexOf('?'); if (q >= 0) s = s.slice(0, q + 1) + params(s.slice(q + 1));
  return s + (hash >= 0 ? '#' + (frag.includes('=') ? params(frag) : frag) : '');
}
export const normalizeTarget = t => ({ role: t.role, name: t.name, testId: t.testId, css: selectorFormat(t.selectorPath), framePath: t.framePath, frameURL: redactURL(t.frameURL) });
export class DemoRecording {
  constructor(url) { this.demo = { version: 1, url: redactURL(url), steps: [] }; this.edit = null; this.click = null; this.files = 0; }
  append({ step: raw, token = 'native' }) {
    const { edit, eventId, replaces, ...step } = raw;
    for (const k of ['target', 'to']) if (step[k]) step[k] = normalizeTarget(step[k]);
    if (step.secret) { if(step.action==='select') step.values=[`{{${step.secret}}}`]; else step.text = `{{${step.secret}}}`; }
    if (step.url) step.url = redactURL(step.url);
    if (step.files) step.paths = step.files.map(() => `{{file_${++this.files}}}`);
    if (step.action === 'fill' && edit !== undefined && this.edit === token + '/' + edit) this.demo.steps[this.editIndex] = step;
    else if (step.action === 'dblclick' && this.click === token + '/' + replaces) this.demo.steps[this.clickIndex] = step;
    else this.demo.steps.push(step);
    if (step.action !== 'wait') { this.edit = step.action === 'fill' ? token + '/' + edit : null; this.editIndex = this.demo.steps.length - 1; }
    if (step.action !== 'wait') { this.click = eventId ? token + '/' + eventId : null; this.clickIndex = this.demo.steps.length - 1; }
  }
}
