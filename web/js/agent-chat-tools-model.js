// Native tool arguments are data, never evaluated (including Codex code mode).
import { chatDiffCounts } from './agent-chat-model.js';
import { annotateTurnChanges, toolEdits } from './agent-chat-changes.js';
import { plainMarkdownExcerpt } from './markdown-model.js';

export function thinkingSummaryText(raw, max = 64) {
  const s = String(raw ?? '').trim();
  if (!s) return '';
  const firstBlock = s.split(/\r?\n\s*\r?\n/)[0] || s;
  const excerpt = typeof plainMarkdownExcerpt === 'function'
    ? plainMarkdownExcerpt(firstBlock, max)
    : firstBlock.replace(/^\s*(?:#{1,6}|>|[-*+]|\d+[.)])\s+/gm, '').replace(/[*_~`]/g, '').replace(/\s+/g, ' ').trim().slice(0, max);
  return excerpt || '';
}
const compact = (v, n = 100) => String(v ?? '').replace(/\s+/g, ' ').trim().slice(0, n);
const object = (v) => v && typeof v === 'object' && !Array.isArray(v) ? v : {};
const IMAGE_EXT_RE = /\.(?:png|jpe?g|gif|webp|svg)$/i;
function tagItemImages(images, itemId, offset) {
  if (!Array.isArray(images) || !images.length) return null;
  return images.map((img) => ({ ...img, itemId, offset }));
}
export function toolArgs(text) {
  try { return object(JSON.parse(text)); } catch { return {}; }
}
const commandTools = ['bash', 'exec_command', 'commandexecution', 'shell', 'shell_command', '命令'];
const isCommand = (key, args) => commandTools.includes(key) || key === 'exec' && !!(args.cmd || args.command);
export function isUserNoticeToolName(name) {
  return name === 'send_message_to_user_async' || name === 'functions.send_message_to_user_async';
}
const isUserNoticeTool = (name, args) => isUserNoticeToolName(name)
  && typeof args.message === 'string' && !!args.message.trim();

export function extractTruncatedNoticeMessage(text) {
  if (typeof text !== 'string') return '';
  let i = 0;
  const n = text.length;
  const end = n > 0 && text[n - 1] === '…' ? n - 1 : n;
  const atTruncEnd = () => i >= end;
  const skipWS = () => {
    while (i < n && (text[i] === ' ' || text[i] === '\t' || text[i] === '\r' || text[i] === '\n')) i++;
  };
  const isHex = (c) => (c >= 48 && c <= 57) || (c >= 65 && c <= 70) || (c >= 97 && c <= 102);
  const hex4 = (pos) => {
    if (pos + 4 > n) return -1;
    let v = 0;
    for (let k = 0; k < 4; k++) {
      const c = text.charCodeAt(pos + k);
      if (c >= 48 && c <= 57) v = (v << 4) | (c - 48);
      else if (c >= 65 && c <= 70) v = (v << 4) | (c - 55);
      else if (c >= 97 && c <= 102) v = (v << 4) | (c - 87);
      else return -1;
    }
    return v;
  };
  const isTruncHexPrefix = (pos) => {
    if (pos > end || end - pos >= 4) return false;
    for (let k = pos; k < end; k++) {
      if (!isHex(text.charCodeAt(k))) return false;
    }
    return true;
  };
  const isTruncLowSurrogateEscape = (pos) => {
    if (pos > end || end - pos >= 6) return false;
    return /^(?:\\(?:u(?:[dD](?:[c-fC-F][0-9a-fA-F]?)?)?)?)?$/.test(text.slice(pos, end));
  };
  const parseString = (allowTruncated) => {
    if (i >= n || text[i] !== '"') return { ok: false, closed: false, value: '' };
    i++;
    let out = '';
    while (i < n) {
      const ch = text[i];
      if (ch === '"') {
        i++;
        return { ok: true, closed: true, value: out };
      }
      if (ch === '\\') {
        if (i + 1 >= n) return allowTruncated ? { ok: true, closed: false, value: out } : { ok: false, closed: false, value: '' };
        const esc = text[i + 1];
        switch (esc) {
          case '"': out += '"'; i += 2; break;
          case '\\': out += '\\'; i += 2; break;
          case '/': out += '/'; i += 2; break;
          case 'b': out += '\b'; i += 2; break;
          case 'f': out += '\f'; i += 2; break;
          case 'n': out += '\n'; i += 2; break;
          case 'r': out += '\r'; i += 2; break;
          case 't': out += '\t'; i += 2; break;
          case 'u': {
            const code = hex4(i + 2);
            if (code < 0) {
              return allowTruncated && isTruncHexPrefix(i + 2)
                ? { ok: true, closed: false, value: out }
                : { ok: false, closed: false, value: '' };
            }
            if (code >= 0xD800 && code <= 0xDBFF) {
              if (i + 12 <= n && text[i + 6] === '\\' && text[i + 7] === 'u') {
                const low = hex4(i + 8);
                if (low >= 0xDC00 && low <= 0xDFFF) {
                  out += String.fromCharCode(code, low);
                  i += 12;
                  break;
                }
              }
              return allowTruncated && isTruncLowSurrogateEscape(i + 6)
                ? { ok: true, closed: false, value: out }
                : { ok: false, closed: false, value: '' };
            }
            if (code >= 0xDC00 && code <= 0xDFFF) {
              return { ok: false, closed: false, value: '' };
            }
            out += String.fromCharCode(code);
            i += 6;
            break;
          }
          default:
            return allowTruncated && esc === '…' && i + 2 === n
              ? { ok: true, closed: false, value: out }
              : { ok: false, closed: false, value: '' };
        }
        continue;
      }
      const code = text.charCodeAt(i);
      if (code < 0x20) {
        return { ok: false, closed: false, value: '' };
      }
      if (code >= 0xD800 && code <= 0xDBFF) {
        if (i + 1 < n) {
          const low = text.charCodeAt(i + 1);
          if (low >= 0xDC00 && low <= 0xDFFF) {
            out += text.slice(i, i + 2);
            i += 2;
            continue;
          }
        }
        return allowTruncated && i + 1 === end
          ? { ok: true, closed: false, value: out }
          : { ok: false, closed: false, value: '' };
      }
      if (code >= 0xDC00 && code <= 0xDFFF) {
        return { ok: false, closed: false, value: '' };
      }
      out += ch;
      i++;
    }
    return allowTruncated ? { ok: true, closed: false, value: out } : { ok: false, closed: false, value: '' };
  };
  const numRe = /-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?/y;
  const truncNumRe = /^-?(?:0|[1-9]\d*)(?:\.$|(?:\.\d+)?[eE][+-]?$)/;
  const matchLiteral = (lit, allowTruncated) => {
    if (text.startsWith(lit, i)) {
      i += lit.length;
      return 'ok';
    }
    if (allowTruncated && i < end && end - i < lit.length && lit.startsWith(text.slice(i, end))) {
      i = n;
      return 'truncated';
    }
    return null;
  };
  const skipValue = (depth, allowTruncated) => {
    if (depth > 32) return 'error';
    skipWS();
    if (atTruncEnd()) return allowTruncated ? 'truncated' : 'error';
    const ch = text[i];
    if (ch === '"') {
      const str = parseString(allowTruncated);
      if (!str.ok) return 'error';
      return str.closed ? 'ok' : 'truncated';
    }
    if (ch === '{') {
      i++;
      let first = true;
      while (i < n) {
        skipWS();
        if (atTruncEnd()) return allowTruncated ? 'truncated' : 'error';
        if (text[i] === '}') { i++; return 'ok'; }
        if (!first) {
          if (text[i] !== ',') return 'error';
          i++;
          skipWS();
          if (atTruncEnd()) return allowTruncated ? 'truncated' : 'error';
        }
        first = false;
        const k = parseString(allowTruncated);
        if (!k.ok) return 'error';
        if (!k.closed) return 'truncated';
        skipWS();
        if (atTruncEnd()) return allowTruncated ? 'truncated' : 'error';
        if (text[i] !== ':') return 'error';
        i++;
        const st = skipValue(depth + 1, allowTruncated);
        if (st !== 'ok') return st;
      }
      return allowTruncated ? 'truncated' : 'error';
    }
    if (ch === '[') {
      i++;
      let first = true;
      while (i < n) {
        skipWS();
        if (atTruncEnd()) return allowTruncated ? 'truncated' : 'error';
        if (text[i] === ']') { i++; return 'ok'; }
        if (!first) {
          if (text[i] !== ',') return 'error';
          i++;
          skipWS();
          if (atTruncEnd()) return allowTruncated ? 'truncated' : 'error';
        }
        first = false;
        const st = skipValue(depth + 1, allowTruncated);
        if (st !== 'ok') return st;
      }
      return allowTruncated ? 'truncated' : 'error';
    }
    const lit = matchLiteral('true', allowTruncated) || matchLiteral('false', allowTruncated) || matchLiteral('null', allowTruncated);
    if (lit) return lit;
    numRe.lastIndex = i;
    const num = numRe.exec(text);
    if (num) {
      const next = i + num[0].length;
      if (allowTruncated && next < end && (text[next] === '.' || text[next] === 'e' || text[next] === 'E')) {
        if (truncNumRe.test(text.slice(i, end))) {
          i = n;
          return 'truncated';
        }
      }
      i = next;
      return 'ok';
    }
    if (allowTruncated && i + 1 === end && text[i] === '-') {
      i = n;
      return 'truncated';
    }
    return 'error';
  };

  skipWS();
  if (i >= n || text[i] !== '{') return '';
  i++;
  let found = false;
  let message = '';
  let first = true;
  while (i < n) {
    skipWS();
    if (atTruncEnd()) break;
    if (text[i] === '}') {
      i++;
      skipWS();
      if (!atTruncEnd()) return '';
      break;
    }
    if (!first) {
      if (text[i] !== ',') return '';
      i++;
      skipWS();
      if (atTruncEnd()) break;
    }
    first = false;
    if (text[i] !== '"') return '';
    const key = parseString(found);
    if (!key.ok) return '';
    if (!key.closed) break;
    skipWS();
    if (atTruncEnd()) break;
    if (text[i] !== ':') return '';
    i++;
    skipWS();
    if (atTruncEnd()) break;
    if (key.value === 'message') {
      if (text[i] !== '"') return '';
      const val = parseString(true);
      if (!val.ok) return '';
      if (!val.closed) {
        if (!val.value.trim()) return '';
        return val.value.endsWith('…') ? val.value : `${val.value}…`;
      }
      found = true;
      message = val.value;
    } else {
      const st = skipValue(0, found);
      if (st === 'error') return '';
      if (st === 'truncated') break;
    }
  }
  return found && message.trim() ? message : '';
}
function outputOf(it, result, key, args) {
  const userNotice = isUserNoticeTool(it.name, args);
  const raw = userNotice && result && !result.output && result.text ? result.text : result?.output ?? result?.text ?? it.output ?? '';
  const textResult = result && result.output === undefined;
  // Claude Bash returns plain stdout; its native is_error is already Failed.
  const command = key !== 'bash' && (isCommand(key, args) || key === 'write_stdin');
  const mcp = /^(?:functions\.)?mcp(?:__|\.)/.test(it.name || '');
  // The provider has normalized native objects into Output/Failed/Exit.
  // Only serialized Codex command/MCP results and the exact user-notice tool
  // need envelope parsing; normalized Output and command stdout stay plain data.
  const parsed = userNotice || textResult && (command || mcp) ? toolArgs(raw) : {};
  let output = typeof parsed.output === 'string' ? parsed.output : Array.isArray(parsed.content)
    ? parsed.content.filter((b) => b?.type === 'text' && typeof b.text === 'string').map((b) => b.text).join('\n') : raw;
  const error = parsed.error;
  const hasError = !!error && (typeof error !== 'string' || !!error.trim());
  if (hasError) {
    const message = typeof error === 'string' ? error : typeof error.message === 'string' ? error.message : JSON.stringify(error);
    output = output === raw && !('output' in parsed) && !Array.isArray(parsed.content) ? message : [output, message].filter(Boolean).join('\n');
  }
  let exit = [result?.exit, it.exit, parsed.metadata?.exit_code, parsed.exit_code].find(Number.isInteger) ?? null;
  let scriptFailed = false;
  if (textResult && !Object.keys(parsed).length) {
    // Codex command metadata precedes Output; never scan the stdout below it.
    // Claude's Exit code header is meaningful only on a native failed result.
    const header = command && raw.match(/^(?:(?:Chunk ID: [^\r\n]+|Wall time: [^\r\n]+)\r?\n)*Process exited with code (-?\d+)(?:\r?\n|$)/)
      || key === 'bash' && result.failed && raw.match(/^Exit code:? (-?\d+)(?:\r?\n|$)/);
    if (header) {
      exit ??= Number(header[1]);
      output = raw.slice(header[0].length).replace(/^(?:Final output:|Output:)(?:\r?\n|$)/, '');
    }
    // A code-mode script's own outcome is separate from any command it prints.
    scriptFailed = key === 'exec' && !command && /^Script failed(?:\r?\n|$)/.test(raw);
  }
  // Older hosts returned the literal first line of an apply_patch receipt.
  const rejected = key === 'apply_patch' && /^(?:patch rejected by user(?:\r?\n|$)|apply_patch (?:verification failed|rejected):)/.test(raw);
  return { output, exit, failed: !!(it.failed || result?.failed || rejected || parsed.isError === true || hasError || userNotice && parsed.accepted === false || scriptFailed || exit !== null && exit !== 0) };
}
// A deliberately small shell subset: classify only a single known read-only
// executable with literal arguments. Operators/expansions keep the command
// presentation; no shell code is executed or inferred from a substring.
export function readonlyCommand(command) {
  if (/[|;&<>$`*?\[\]{}~\n\r\\]/.test(command)) return null;
  const tokens = command.match(/'[^']*'|"[^"]*"|[^\s'"]+/g) || [];
  if (tokens.join(' ').replace(/\s+/g, ' ') !== command.trim().replace(/\s+/g, ' ')) return null;
  const words = tokens.map((w) => /^['"]/.test(w) ? w.slice(1, -1) : w);
  const exe = words.shift(); let paths = [], kind, pattern = '';
  if (exe === 'cat' && words.length) {
    paths = words.filter((w) => w !== '--');
    if (paths.some((w) => w.startsWith('-'))) return null;
    kind = 'read';
  } else if (exe === 'sed' && words[0] === '-n' && /^\d+(?:,\d+)?p$/.test(words[1] || '') && words.length === 3 && !words[2].startsWith('-')) {
    paths = [words[2]]; kind = 'read';
  } else if ((exe === 'head' || exe === 'tail') && words[0] === '-n' && /^\d+$/.test(words[1] || '') && words.length === 3 && !words[2].startsWith('-')) {
    paths = [words[2]]; kind = 'read';
  } else if (exe === 'ls' && words.every((w) => !w.startsWith('-') || /^-[alhR1]+$/.test(w) || ['--', '--all', '--long'].includes(w))) {
    paths = words.filter((w) => !w.startsWith('-')); kind = 'list';
  } else if (exe === 'rg' || exe === 'grep') {
    const args = [...words];
    while (args[0]?.startsWith('-') && args[0] !== '--') {
      if (!['-n', '-i', '-l', '-F', '-S', '--line-number', '--ignore-case', '--fixed-strings', '--files-with-matches'].includes(args.shift())) return null;
    }
    if (args[0] === '--') args.shift();
    if (!args.length || args.some((w) => w.startsWith('-'))) return null;
    pattern = args.shift(); paths = args; kind = 'search';
  } else return null;
  if (!paths.length && kind === 'read') return null;
  const label = kind === 'read' ? `读取 ${paths.join('、')}` : kind === 'list' ? `列出 ${paths.join('、') || '目录'}` : `搜索 “${compact(pattern)}”`;
  return { kind, paths, label, readonly: true };
}
function searchCount(info, args) {
  if (info.kind !== 'search' || !info.done) return;
  const count = info.output.match(/(?:Found|找到)\s*(\d+)\s*(?:total |匹配)?(?:matches|files|处|个)/i);
  if (count) info.label += `（${count[1]} ${/files/i.test(count[0]) ? '个文件' : '处'}）`;
  else if ((args.output_mode === 'content' || args.output_mode === 'files_with_matches') && info.output.trim()) info.label += `（${info.output.trim().split('\n').length} 项）`;
}
const scalarText = (value) => typeof value === 'string' ? value.trim() : '';

// A launch receipt is not the worker's reply. Only join a live member by its
// native identifier, never by a display name or a nearby timestamp.
function nativeDispatch(info, args, result, key) {
  const claude = key === 'agent' || key === 'task';
  const follow = key === 'followup_task';
  if (!claude && !follow && key !== 'spawn_agent') return null;
  const prompt = scalarText(claude ? args.prompt : args.message);
  if (!prompt || !/^(?:(?:functions|collaboration)\.)?(?:agent|task|followup_task|spawn_agent)$/i.test(info.name)) return null;
  const receipt = claude ? {} : toolArgs(info.output);
  const id = claude ? result?.childID || info.childID
    : scalarText(receipt.agent_id) || scalarText(receipt.id) || (follow && scalarText(args.target));
  const title = scalarText(args.description) || scalarText(args.task_name) || scalarText(receipt.nickname)
    || scalarText(args.subagent_type) || scalarText(args.agent_type) || compact(prompt, 72);
  const status = result?.childStatus || info.childStatus;
  const launched = !claude || status === 'active' || args.run_in_background === true && !status;
  const failed = info.failed || status === 'error' || !!receipt.error;
  const reply = failed ? scalarText(receipt.error?.message) || scalarText(receipt.error) || (claude ? info.output : '未能派发任务')
    : launched ? '' : info.output.replace(/\n?agentId:\s*\S+\s+\(for resuming [^\n]+\)\s*$/i, '').trim();
  return { id: failed ? '' : id || '', title, prompt, model: scalarText(args.model), reply,
    tone: failed ? 'error' : !info.done ? 'starting' : status === 'stopped' ? 'stopped' : launched ? 'sent' : 'done' };
}

function taskDispatch(info) {
  if (info.failed || !/^\s*argo(?:-cli)?\s+task\s+(?:start|send)(?=\s)/.test(info.command)) return null;
  const receipt = /^(t\d{4}-\d{6}-[a-f0-9]{8})\r?\n(已在后台启动|已排队|已在 )([^\r\n]*)/.exec(info.output);
  if (!receipt || !receipt[3].includes(`argo task wait ${receipt[1]}`)) return null;
  return { id: `task:${receipt[1]}`, task: receipt[1], title: /「([^」]+)」/.exec(receipt[3])?.[1] || '后台任务', tone: 'sent' };
}

export function toolPresentation(it, result) {
  let a = toolArgs(it.text);
  const name = (it.name || '').split('.').pop(), key = it.name === 'web.run' ? 'web' : name.toLowerCase();
  const textTruncated = Array.isArray(it.truncatedFields)
    ? it.truncatedFields.includes('text')
    : it.truncated === true;
  if (isUserNoticeToolName(it.name) && !isUserNoticeTool(it.name, a) && textTruncated) {
    const message = extractTruncatedNoticeMessage(it.text);
    if (message.trim()) a = { message };
  }
  const info = { ...it, ...outputOf(it, result, key, a), kind: 'other', label: name || '工具', detail: '', paths: [], readonly: false, done: !!result || it.completed === true || it.output !== undefined || it.exit !== undefined };
  const dispatch = nativeDispatch(info, a, result, key);
  if (dispatch) info.delegate = dispatch;
  const resultImages = tagItemImages(result?.images, result?.id, result?.offset);
  if (resultImages) info.images = resultImages;
  const invalid = () => ({ ...info, kind: 'other', label: `${name} · 参数格式无法识别`, readonly: false });
  if (isUserNoticeTool(it.name, a)) {
    info.kind = 'user-notice';
    info.label = '发送消息';
    info.message = a.message;
    return info;
  }
  // FileChange carries a dictionary keyed by path (a file may be named "path").
  const nativeFiles = key === '文件改动';
  const path = nativeFiles ? '' : a.file_path || a.path || a.image_path || a.file || '';
  if (typeof path !== 'string') return invalid();
  let patch = nativeFiles ? it.diff || '' : a.patch || a.input || it.diff || '';
  if (typeof patch !== 'string') return invalid();
  if (key === 'apply_patch' && !patch) patch = it.text;
  if (['edit', 'write', 'multiedit', 'apply_patch', '文件改动'].includes(key)) {
    info.kind = 'edit';
    info.paths = path ? [path] : [...String(patch).matchAll(/^(?:\*\*\* (?:Update|Add|Delete) File: |\+\+\+ b\/)(.+)$/gm)].map((m) => m[1]);
    info.paths = [...new Set(info.paths)];
    const resultPatch = !info.failed && ['edit', 'multiedit', 'write'].includes(key)
      && typeof result?.diff === 'string' && result.diff;
    if (resultPatch) patch = resultPatch;
    info.diff = patch;
    info.editFiles = toolEdits(info, key, a, resolveToolFile, resultPatch ? result : null);
    if (info.editFiles.length && nativeFiles) info.paths = info.editFiles.map(file => file.path);
    const counts = chatDiffCounts(patch);
    info.added = counts.added;
    info.removed = counts.removed;
    info.hasDeletion = /^\*\*\* Delete File: /m.test(patch);
    info.label = `${key === 'write' ? '写入' : '编辑'} ${info.paths.join('、') || '文件'}`;
    info.verb = key === 'write' ? '写入' : '编辑';
  } else if (isCommand(key, a)) {
    info.kind = 'command';
    if (Array.isArray(a.command) && a.command.some((c) => typeof c !== 'string')) return invalid();
    info.command = Array.isArray(a.command) ? a.command.join(' ') : a.cmd || a.command || it.text;
    if (typeof info.command !== 'string') return invalid();
    info.label = `运行 ${compact(info.command, 180)}`;
    info.detail = info.command;
    const task = taskDispatch(info);
    if (task) info.delegate = task;
    const read = readonlyCommand(info.command);
    if (read) { Object.assign(info, read); searchCount(info, a); }
  } else if (key === 'exec') {
    info.kind = 'command'; info.label = '执行 JavaScript'; info.detail = it.text;
  } else if (['read', 'read_file', 'readfile', 'view_image', 'imageview', 'list_dir', 'ls', 'glob', 'grep', 'search'].includes(key) || key.endsWith('__view_image')) {
    info.kind = ['grep', 'search'].includes(key) ? 'search' : ['glob', 'ls', 'list_dir'].includes(key) ? 'list' : 'read';
    info.readonly = true;
    info.paths = path ? [path] : [];
    if (info.kind === 'read' && path && IMAGE_EXT_RE.test(path)) {
      info.imagePath = path;
      info.imageOffset = it.offset;
    }
    const pattern = a.pattern || a.query || a.search_term || '';
    info.label = info.kind === 'read' ? `读取 ${path || '文件'}` : info.kind === 'list' ? `列出 ${path || pattern || '目录'}` : `搜索 “${compact(pattern)}”`;
    searchCount(info, a);
    info.detail = [path, pattern, a.offset ? `从第 ${a.offset} 行` : '', a.limit ? `最多 ${a.limit} 行` : ''].filter(Boolean).join(' · ');
  } else if (['askuserquestion', 'request_user_input', 'request_user_input_async'].includes(key)) {
    if (!Array.isArray(a.questions) || a.questions.some((q) => !q || typeof q !== 'object' || typeof (q.question || q.title) !== 'string'
      || q.options && (!Array.isArray(q.options) || q.options.some((o) => typeof o !== 'string' && (!o || typeof o.label !== 'string'
        || (o.description != null && typeof o.description !== 'string')
        || (o.preview != null && typeof o.preview !== 'string')))))) return invalid();
    info.kind = 'question'; info.label = '询问你'; info.questions = a.questions;
  } else if (key === 'exitplanmode' && typeof a.plan === 'string' && a.plan.trim()) {
    info.kind = 'plan-doc';
    info.label = '提交计划';
    info.planText = a.plan;
    info.planFilePath = typeof a.planFilePath === 'string' ? a.planFilePath : '';
  } else if (['todowrite', 'update_plan'].includes(key)) {
    info.kind = 'plan'; info.label = '更新计划'; info.steps = a.todos || a.plan || []; info.detail = a.explanation || '';
    if (!Array.isArray(info.steps) || info.steps.some((s) => !s || typeof s !== 'object' || typeof (s.step || s.content) !== 'string') || typeof info.detail !== 'string') return invalid();
  } else if (['websearch', 'webfetch', 'web', 'web_search', 'search_query', 'open'].includes(key)) {
    const opened = Array.isArray(a.open) ? a.open.map((o) => o?.ref_id).join('、') : '';
    info.kind = 'web'; info.label = `${a.url || a.ref_id || opened ? '浏览' : '搜索网页'} ${compact(a.query || a.url || a.ref_id || opened || (Array.isArray(a.search_query) ? a.search_query.map((q) => q?.search).join('、') : ''))}`;
  } else {
    // Unknown objects get a short scalar value, never their serialized JSON.
    const scalar = Object.values(a).find((v) => typeof v === 'string' || typeof v === 'number');
    const summary = scalar ?? (Object.keys(a).length ? Object.keys(a).join('、') : /^[\[{]/.test(it.text.trim()) ? '参数详情' : compact(it.text));
    info.label += summary ? ` · ${compact(summary, 90)}` : '';
  }
  return info;
}

function cleanPosixPath(abs) {
  const out = [];
  for (const seg of abs.split('/')) {
    if (!seg || seg === '.') continue;
    if (seg === '..') out.pop();
    else out.push(seg);
  }
  return '/' + out.join('/');
}

// Resolve only a reliable native absolute cwd (or explicit home for ~/ paths).
// A relative path without one stays unopenable instead of being guessed from the terminal's current cwd.
export function resolveToolFile(it, path, home = '') {
  if (typeof path !== 'string' || !path) return { path: String(path ?? ''), open: false };
  if (path.startsWith('~/')) {
    const h = typeof home === 'string' ? home : '';
    if (h.startsWith('/')) {
      const base = h.replace(/\/+$/, '');
      return { path: cleanPosixPath(`${base}${path.slice(1)}`), open: true };
    }
    if (/^[A-Za-z]:[\\/]/.test(h)) return { path: `${h.replace(/[\\/]+$/, '')}/${path.slice(2)}`, open: true };
    return { path, open: false };
  }
  if (path.startsWith('/')) return { path: cleanPosixPath(path), open: true };
  if (/^[A-Za-z]:[\\/]/.test(path)) return { path, open: true };
  const cwd = typeof it?.cwd === 'string' ? it.cwd : '';
  if (cwd.startsWith('/')) return { path: cleanPosixPath(`${cwd.replace(/\/+$/, '')}/${path}`), open: true };
  if (/^[A-Za-z]:[\\/]/.test(cwd)) return { path: `${cwd.replace(/[\\/]+$/, '')}/${path}`, open: true };
  return { path, open: false };
}

const isCompactCommandText = (text) => (String(text || '').trim().split(/\s+/)[0] || '').toLowerCase() === '/compact';
const isCompactOutputText = (text) => {
  const first = (String(text || '').trim().split(/\r?\n/)[0] || '').trim();
  return /^Compacted(?:\s*\(ctrl\+o to see full summary\))?(?:\s*[:：]|$)/i.test(first)
    || (/^Compacted\b/i.test(first) && /\(ctrl\+o to see full summary\)\s*$/i.test(first));
};

export function formatCompactText(text) {
  return String(text || '').replace(/压缩前\s+(\d+)\s*tokens?\b/gi, (_m, digits) => {
    const n = Number(digits);
    if (!Number.isFinite(n) || n < 10000) return `压缩前 ${digits} tokens`;
    if (n >= 1e8) return `压缩前 ${(n / 1e8).toFixed(1).replace(/\.0$/, '')} 亿`;
    const wan = (n / 1e4).toFixed(1).replace(/\.0$/, '');
    return wan === '10000' ? '压缩前 1 亿' : `压缩前 ${wan} 万`;
  });
}

export function cleanCompactSummary(text) {
  const lines = String(text || '').replace(/\r\n?/g, '\n').split('\n');
  const kept = [];
  for (const raw of lines) {
    const trimmed = raw.trim();
    if (!trimmed) {
      if (kept.length) kept.push('');
      continue;
    }
    if (/^Compacted(?:\s*\(ctrl\+o to see full summary\))?\s*$/i.test(trimmed)) continue;
    if (/^\(ctrl\+o to see full summary\)\s*$/i.test(trimmed)) continue;
    let line = raw.trimEnd();
    const cleaned = trimmed
      .replace(/^Compacted(?:\s*\(ctrl\+o to see full summary\))?\s*[:：]\s*/i, '')
      .replace(/\s*\(ctrl\+o to see full summary\)\s*$/i, '')
      .trim();
    if (!cleaned) continue;
    if (cleaned !== trimmed) line = cleaned;
    kept.push(line);
  }
  while (kept.length && !kept[kept.length - 1].trim()) kept.pop();
  return kept.join('\n').trim();
}

const isBareCompactEvent = (row) => row?.type === 'event' && row.name === 'compact'
  && !row.failed && String(row.text || '').trim() === '已压缩上下文';
function compactEventsClose(a, b) {
  const ta = a?.at ? Date.parse(a.at) : NaN;
  const tb = b?.at ? Date.parse(b.at) : NaN;
  if (!Number.isFinite(ta) || !Number.isFinite(tb)) return true;
  return Math.abs(tb - ta) <= 5000;
}

function nextNonResult(rows, from, skipped) {
  let j = from;
  while (j < rows.length && (rows[j].type === 'result' || skipped?.has(rows[j]))) j++;
  return j < rows.length ? j : -1;
}

const codexFunctionCalls = new Set(['exec_command', 'shell', 'functions.exec_command', 'functions.shell']);
function codexCommandKey(it) {
  const args = toolArgs(it.text);
  let command = args.cmd || args.command;
  if (Array.isArray(command)) {
    if (command.some((part) => typeof part !== 'string')) return '';
    if (command.length === 3 && (command[1] === '-lc' || command[1] === '-c')) command = command[2];
    else command = command.join(' ');
  }
  return typeof command === 'string' ? command.trim() : '';
}

// A rollout writes one ordinary shell invocation as both function_call and
// CommandExecution. Pair only their distinct native shapes with one call ID and
// the same command; code-mode exec-* records and ambiguous repeats stay intact.
function pairCodexCommands(rows, previous) {
  const candidates = new Map(), paired = new Map(), completed = new Set();
  for (const it of rows) {
    if (it.type !== 'tool' || !it.id || !it.call) continue;
    const functionCall = codexFunctionCalls.has(it.name) && it.id !== it.call && it.output === undefined && it.exit === undefined;
    const execution = it.name === 'exec_command' && it.id === it.call
      && (it.completed === true || it.output !== undefined || it.exit !== undefined || it.failed !== undefined);
    if (!functionCall && !execution) continue;
    let entry = candidates.get(it.call);
    if (!entry) { entry = {}; candidates.set(it.call, entry); }
    const key = functionCall ? 'call' : 'execution';
    if (entry[key]) entry.ambiguous = true;
    else entry[key] = it;
  }
  for (const entry of candidates.values()) {
    if (entry.ambiguous || !entry.call || !entry.execution) continue;
    if (previous?.tools?.get(entry.call)?.execution === entry.execution) {
      paired.set(entry.call, entry.execution);
      completed.add(entry.execution);
      continue;
    }
    const command = codexCommandKey(entry.call);
    if (!command || command !== codexCommandKey(entry.execution)) continue;
    paired.set(entry.call, entry.execution);
    completed.add(entry.execution);
  }
  return { paired, completed };
}

// Pair before grouping: a native result may arrive in a later poll, or after
// another call. It must update its own row instead of becoming assistant prose.
export function projectChat(rows, previous, edges) {
  const results = new Map(), calls = new Set(), commandPairs = pairCodexCommands(rows, previous);
  for (const it of rows) {
    if (it.type === 'result' && it.call) results.set(it.call, it);
    if (it.type === 'tool' && it.call) calls.add(it.call);
  }
  // Keep only this window's native identities. A replacement with the same
  // ID still needs a fresh view, including when only its result changed.
  const tools = new Map(), reads = new Map(), readsByMember = new Map(), users = new Map(), userBlocks = new Map();
  const events = new Map(), eventBlocks = new Map();
  for (const group of previous?.groups || []) for (const child of group.children || []) {
    if (child.kind === 'reads') {
      reads.set(child.children[0], child);
      for (const sub of child.children || []) {
        if (sub?.id && !readsByMember.has(sub.id)) readsByMember.set(sub.id, child.id);
      }
    }
  }
  const groups = []; let group, lastReply, dispatches;
  // A compact or command event splits assistant blocks, not the user's
  // request. Attach all dispatches to the last answer before the next prompt.
  function finishReply() {
    if (dispatches) {
      if (lastReply) lastReply.children.push(...dispatches);
      else groups.push({ id: `turn:${dispatches[0].id}`, kind: 'assistant', children: dispatches });
    }
    lastReply = dispatches = null;
  }
  for (let i = 0; i < rows.length; i++) {
    const it = rows[i];
    if (it.type === 'result' || commandPairs.completed.has(it)) continue;
    if (it.type === 'event') {
      const run = [it];
      let compactBlock = it.name === 'compact' ? it : null;
      let compactOut = null;
      if (it.name === 'compact') {
        if (isBareCompactEvent(it)) {
          let next = nextNonResult(rows, i + 1, commandPairs.completed);
          while (next >= 0 && isBareCompactEvent(rows[next]) && compactEventsClose(it, rows[next])) {
            run.push(rows[next]);
            i = next;
            next = nextNonResult(rows, i + 1, commandPairs.completed);
          }
        }
        const j = nextNonResult(rows, i + 1, commandPairs.completed);
        if (j >= 0 && rows[j].type === 'event') {
          if (rows[j].name === 'command' && !rows[j].failed && isCompactCommandText(rows[j].text)
            && !/^已自动压缩/.test(String(it.text || '').trim())) {
            const k = nextNonResult(rows, j + 1, commandPairs.completed);
            if (k >= 0 && rows[k].type === 'event' && rows[k].name === 'command_output') {
              if (!rows[k].failed) {
                run.push(rows[j]);
                i = j;
                if (isCompactOutputText(rows[k].text)) {
                  run.push(rows[k]);
                  compactOut = rows[k];
                  i = k;
                }
              }
            } else if (!(k >= 0 && rows[k].type === 'event' && rows[k].name === 'compact')) {
              run.push(rows[j]);
              i = j;
            }
          } else if (rows[j].name === 'command_output' && !rows[j].failed && isCompactOutputText(rows[j].text)) {
            run.push(rows[j]);
            compactOut = rows[j];
            i = j;
          }
        }
      } else if (it.name === 'command') {
        const j = nextNonResult(rows, i + 1, commandPairs.completed);
        if (!it.failed && isCompactCommandText(it.text) && j >= 0 && rows[j].type === 'event' && rows[j].name === 'compact') {
          compactBlock = rows[j];
          run.push(rows[j]);
          i = j;
          const k = nextNonResult(rows, j + 1, commandPairs.completed);
          if (k >= 0 && rows[k].type === 'event' && rows[k].name === 'command_output' && !rows[k].failed && isCompactOutputText(rows[k].text)) {
            run.push(rows[k]);
            compactOut = rows[k];
            i = k;
          }
        } else if (!it.failed && isCompactCommandText(it.text) && j >= 0 && rows[j].type === 'event' && rows[j].name === 'command_output' && !rows[j].failed && isCompactOutputText(rows[j].text)) {
          const k = nextNonResult(rows, j + 1, commandPairs.completed);
          if (k >= 0 && rows[k].type === 'event' && rows[k].name === 'compact') {
            compactBlock = rows[k];
            compactOut = rows[j];
            run.push(rows[j], rows[k]);
            i = k;
          } else {
            run.push(rows[j]);
            compactOut = rows[j];
            i = j;
          }
        } else if (j >= 0 && rows[j].type === 'event' && rows[j].name === 'command_output') {
          run.push(rows[j]);
          i = j;
        }
      } else if (it.name === 'command_output' && !it.failed && isCompactOutputText(it.text)) {
        compactOut = it;
      }
      const cached = previous?.events?.get(run[0]);
      const prevRun = cached ? previous?.eventBlocks?.get(cached) : null;
      let ev;
      if (cached && prevRun && prevRun.length === run.length && run.every((b, idx) => b === prevRun[idx])) {
        ev = cached;
      } else if (compactBlock || compactOut) {
        const anchor = compactBlock || run[0];
        const summary = compactOut ? cleanCompactSummary(compactOut.text) : '';
        ev = {
          kind: 'event',
          type: 'event',
          id: anchor.id,
          name: 'compact',
          text: compactBlock
            ? formatCompactText(compactBlock.text || '')
            : (run[0].name === 'command' ? '已手动压缩上下文' : '已压缩上下文'),
          ...(summary ? { summary } : {}),
          failed: !!anchor.failed,
          offset: anchor.offset,
          at: compactOut?.at || anchor.at || run.at(-1).at || run[0].at || '',
          mergedIds: run.map((b) => b.id),
        };
      } else if (run.length === 2) {
        const [cmd, out] = run;
        ev = {
          kind: 'event',
          type: 'event',
          id: cmd.id,
          name: 'command',
          command: cmd.text || '',
          text: out.text || '',
          failed: !!out.failed,
          offset: cmd.offset,
          at: out.at || cmd.at || '',
          mergedIds: [cmd.id, out.id],
        };
      } else {
        ev = {
          kind: 'event',
          type: 'event',
          id: it.id,
          name: it.name || 'event',
          ...(it.name === 'command' ? { command: it.text || '', text: '' } : { text: it.text || '' }),
          failed: !!it.failed,
          offset: it.offset,
          at: it.at || '',
          mergedIds: [it.id],
        };
      }
      for (const b of run) events.set(b, ev);
      eventBlocks.set(ev, run);
      groups.push(ev);
      group = null;
      continue;
    }
    if (it.type === 'message' && it.role === 'user') {
      finishReply();
      const run = [it];
      const numericOffset = typeof it.offset === 'number' && Number.isFinite(it.offset);
      if (numericOffset) {
        let j = i + 1;
        while (j < rows.length) {
          if (rows[j].type === 'result' || commandPairs.completed.has(rows[j])) { j++; continue; }
          if (rows[j].type === 'message' && rows[j].role === 'user' && rows[j].offset === it.offset) {
            run.push(rows[j]);
            i = j;
            j++;
          } else break;
        }
      }
      const cached = previous?.users?.get(run[0]);
      const prevRun = cached ? previous?.userBlocks?.get(cached) : null;
      let user;
      if (cached && prevRun && prevRun.length === run.length && run.every((b, idx) => b === prevRun[idx])) {
        user = cached;
      } else if (run.length === 1) {
        const imgs = tagItemImages(it.images, it.id, it.offset);
        user = { ...it, kind: 'user', ...(imgs ? { images: imgs } : {}), mergedIds: [it.id] };
      } else {
        const primary = run.find((b) => typeof b.text === 'string' && b.text !== '') || run[0];
        const texts = [];
        const imgs = [];
        const files = [];
        const seenFiles = new Set();
        const mergedIds = [];
        let at = primary.at || '';
        let cwd = primary.cwd || '';
        for (const b of run) {
          mergedIds.push(b.id);
          if (!at && b.at) at = b.at;
          if (!cwd && b.cwd) cwd = b.cwd;
          if (typeof b.text === 'string' && b.text !== '') texts.push(b.text);
          const tagged = tagItemImages(b.images, b.id, b.offset);
          if (tagged) imgs.push(...tagged);
          if (Array.isArray(b.files)) {
            for (const f of b.files) {
              const fk = f?.path || '';
              if (fk && !seenFiles.has(fk)) { seenFiles.add(fk); files.push(f); }
            }
          }
        }
        user = {
          ...primary,
          kind: 'user',
          id: primary.id,
          text: texts.join('\n'),
          ...(at ? { at } : {}),
          ...(cwd ? { cwd } : {}),
          ...(imgs.length ? { images: imgs } : {}),
          ...(files.length ? { files } : {}),
          mergedIds,
        };
      }
      for (const b of run) users.set(b, user);
      userBlocks.set(user, run);
      groups.push(user);
      group = null;
      continue;
    }
    let item = it;
    if (it.type === 'tool') {
      const result = results.get(it.call), execution = commandPairs.paired.get(it), cached = previous?.tools?.get(it);
      let source = it;
      if (execution) {
        source = { ...it };
        for (const field of ['output', 'failed', 'exit', 'completed', 'images']) {
          if (Object.hasOwn(execution, field)) source[field] = execution[field];
        }
        if (execution.truncatedFields?.includes('output')) {
          source.truncated = true;
          source.truncatedFields = [...new Set([...(it.truncatedFields || []), 'output'])];
        }
      }
      item = cached && cached.result === result && cached.execution === execution ? cached.view : toolPresentation(source, result);
      tools.set(it, { result, execution, view: item });
    }
    if (item.delegate) {
      (dispatches ??= []).push(item);
      continue;
    }
    if (!group) {
      const first = !lastReply && dispatches ? dispatches[0] : it;
      lastReply = group = { id: `turn:${first.id}`, kind: 'assistant', children: [] };
      groups.push(group);
    }
    const last = group.children.at(-1);
    if (item.readonly && (last?.readonly || last?.kind === 'reads')) {
      if (last.kind === 'reads') last.children.push(item);
      else group.children.splice(-1, 1, { id: `reads:${last.id}`, kind: 'reads', children: [last, item] });
    } else group.children.push(item);
  }
  finishReply();
  const claimedReads = new Set();
  const resolvedReads = new Set();
  for (const group of groups) for (const [index, child] of (group.children || []).entries()) {
    if (child.kind !== 'reads') continue;
    const before = reads.get(child.children[0]);
    if (before && !claimedReads.has(before.id) && before.children.length === child.children.length && child.children.every((item, i) => item === before.children[i])) {
      group.children[index] = before;
      resolvedReads.add(before);
      claimedReads.add(before.id);
    }
  }
  if (readsByMember.size || claimedReads.size) {
    for (const group of groups) for (const child of group.children || []) {
      if (child.kind !== 'reads' || resolvedReads.has(child)) continue;
      if (!claimedReads.has(child.id) && (child.children || []).some((sub) => sub?.id && readsByMember.get(sub.id) === child.id)) {
        resolvedReads.add(child);
        claimedReads.add(child.id);
      }
    }
    for (const group of groups) for (const child of group.children || []) {
      if (child.kind !== 'reads' || resolvedReads.has(child)) continue;
      let assigned = false;
      for (const sub of child.children || []) {
        const prevId = sub?.id ? readsByMember.get(sub.id) : '';
        if (prevId && !claimedReads.has(prevId)) {
          child.id = prevId;
          assigned = true;
          break;
        }
      }
      if (!assigned && claimedReads.has(child.id)) {
        let fallback = '';
        for (const sub of child.children || []) {
          const candidate = sub?.id ? `reads:${sub.id}` : '';
          if (candidate && !claimedReads.has(candidate)) {
            fallback = candidate;
            break;
          }
        }
        if (fallback) {
          child.id = fallback;
        } else {
          const base = child.id;
          let suffix = 2;
          while (claimedReads.has(`${base}#${suffix}`)) suffix++;
          child.id = `${base}#${suffix}`;
        }
      }
      claimedReads.add(child.id);
    }
  }
  const changes = annotateTurnChanges(groups, edges, previous?.changes);
  let orphans = 0;
  for (const id of results.keys()) if (!calls.has(id)) orphans++;
  return { groups, tools, users, userBlocks, events, eventBlocks, changes, orphans };
}

export function readRunLabel(items) {
  if (items.every((it) => it.kind === 'read')) return `读取了 ${new Set(items.flatMap((it) => it.paths)).size || items.length} 个文件`;
  return `读取与搜索 · ${items.length} 项`;
}
export function chatElapsed(since, now = Date.now()) {
  const start = Date.parse(since);
  if (!Number.isFinite(start)) return '计时中';
  const sec = Math.max(0, Math.floor((now - start) / 1000));
  return sec < 60 ? `${sec} 秒` : `${Math.floor(sec / 60)} 分 ${sec % 60} 秒`;
}
