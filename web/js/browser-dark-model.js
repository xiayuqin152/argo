// Pure model for 「网页暗色」 and the toolbar page menu. The Mac shell accepts
// the same normalized hostnames and modes in BrowserDarkMode.swift (LoomKit),
// which also decides what is darkened from the mode and Argo's appearance:
//
//   app   跟随 Argo 外观 (default): pages are darkened while Argo is dark, left alone while it is light
//   dark  始终暗色: pages are darkened whatever Argo looks like
//   site  跟随网站: every page keeps its own theme
// Site exceptions apply to both darkening modes.
export const BROWSER_DARK_MODES = Object.freeze(['app', 'dark', 'site']);
export const DEFAULT_BROWSER_DARK_MODE = 'app';
export const BROWSER_DARK_LABELS = Object.freeze({ app: '跟随 Argo 外观', dark: '始终暗色', site: '跟随网站' });
// Before Argo had a light appearance, `force` was the one darkening mode and
// the window was always dark, so it meant exactly what `app` means now. Stored
// settings and exported files carry it; it is read as `app` and written back
// as `app`.
export const browserDarkMigrate = (value) => (value === 'force' ? 'app' : value);
export const browserDarkMode = (value) => {
  const mode = browserDarkMigrate(value);
  return BROWSER_DARK_MODES.includes(mode) ? mode : DEFAULT_BROWSER_DARK_MODE;
};

export function browserDarkHost(value) {
  if (typeof value !== 'string' || !value || value.length > 253 || value !== value.toLowerCase() || !/^[a-z0-9.-]+$/.test(value)) return null;
  try {
    const url = new URL(`https://${value}`);
    return url.hostname === value && !url.port && !url.username && !url.password && url.pathname === '/' && !url.search && !url.hash ? value : null;
  } catch { return null; }
}

export function browserDarkSite(value) {
  try {
    const url = new URL(value);
    return /^https?:$/.test(url.protocol) ? browserDarkHost(url.hostname.toLowerCase()) : null;
  } catch { return null; }
}

export function validBrowserDarkExceptions(value) {
  return Array.isArray(value) && value.length <= 1000 && value.every((host) => browserDarkHost(host) === host);
}

export function browserDarkExceptionItem(settings, url) {
  const site = browserDarkSite(url);
  const exceptions = validBrowserDarkExceptions(settings?.browserDarkExceptions) ? settings.browserDarkExceptions : [];
  const mode = browserDarkMode(settings?.browserDarkMode);
  return {
    label: '此站点不强制暗色',
    sub: site || '当前页面不是 HTTP(S) 网站',
    checked: !!site && exceptions.includes(site),
    disabled: !site || mode === 'site',
    title: mode === 'site' ? '全局已选择「跟随网站」' : site ? `按站点保存：${site}` : '',
  };
}
