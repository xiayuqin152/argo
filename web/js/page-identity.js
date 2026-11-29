import { asset } from './util.js';
import { boot } from './caps.js';
import { pageHostID, activeHostID, pageOrigin } from './host-client.js';
import { shellInfo } from './bridge.js';

const served = Object.freeze({ version: boot.version ?? null, commit: boot.commit ?? null, build: boot.build ?? null, host: boot.host ?? null });
let executedMain = null;

function resource(raw, expectedPath) {
  try {
    const url = new URL(raw, pageOrigin());
    if (!['http:', 'https:'].includes(url.protocol)) return null;
    if (expectedPath && url.pathname !== expectedPath) return null;
    const hash = url.searchParams.get('v');
    return { origin: `${url.protocol}//${url.host}`, path: url.pathname, hash: /^[a-f0-9]{24}$/.test(hash || '') ? hash : null };
  } catch { return null; }
}

const safeAsset = (fn) => { try { return resource(fn()); } catch { return null; } };
const declared = [
  safeAsset(() => asset('/js/main.js')),
  safeAsset(() => asset('/js/terminals.js')),
  safeAsset(() => asset('/vendor/xterm/xterm.mjs')),
  safeAsset(() => asset('/vendor/xterm/addon-webgl.mjs')),
  safeAsset(() => asset('/js/termfont.js')),
  safeAsset(() => asset('/js/termmask.js')),
];

export function recordPageMain(url) {
  executedMain ??= resource(url, declared[0]?.path);
}

export function pageIdentity() {
  const expected = declared[0];
  const comparable = executedMain?.hash && expected?.hash;
  return {
    served: { ...served },
    pageHostID: pageHostID(), activeHostID: activeHostID(), shellBuild: shellInfo()?.build || null,
    main: {
      executed: executedMain && { ...executedMain },
      matchesDeclaration: comparable ? executedMain.origin === expected.origin && executedMain.hash === expected.hash : null,
    },
    declaredResources: declared.map((entry) => entry && { ...entry }),
    evidence: 'served 记录首屏服务版本；main.executed 记录主模块执行时的 import.meta.url；declaredResources 记录本页 import map 声明。其余模块的执行、缓存字节及 GPU 像素需要另行采集。',
  };
}
