// FT47-02: loomd answers a write the disk refused (full, over quota,
// read-only) with code disk_full / disk_readonly and the mount point. The
// page shows one banner per mount instead of one toast per refused write.
// No DOM here; disk-banner.js draws it.

export const DISK_CODES = new Set(['disk_full', 'disk_readonly']);
export const isDiskCode = (code) => DISK_CODES.has(code);

// noteRefusal folds one refused write into the banners: the same mount
// keeps one entry with the latest summary and a count. Returns the key.
export function noteRefusal(banners, { code, mount, error }) {
  const key = (mount || '') + '\n' + code;
  const old = banners.get(key);
  banners.set(key, { code, mount: mount || '', summary: error || old?.summary || '', count: (old?.count || 0) + 1 });
  return key;
}

// bannerText is the banner's two lines. The summary is loomd's own sentence
// (mount and space left); the second line says what happened to the writes.
export function bannerText(b) {
  const what = b.count > 1 ? `${b.count} 次写入都没有生效` : '刚才的写入没有生效';
  const next = b.code === 'disk_readonly' ? '确认磁盘恢复可写后再试' : '清理空间后再试';
  return { line: b.summary, detail: `${what}，${next}` };
}
