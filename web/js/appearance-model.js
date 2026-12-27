// 「界面外观」: 暗色 / 亮色 / 跟随系统. Pure; appearance.js applies it to the
// page and tells the Mac shell. web/js/appearance-boot.js repeats resolve() in
// a classic script (the first paint cannot wait for modules);
// web/dev/test/appearance.test.mjs runs both against the same cases.
export const APPEARANCES = Object.freeze(['dark', 'light', 'system']);
export const APPEARANCE_LABELS = Object.freeze({ dark: '暗色', light: '亮色', system: '跟随系统' });
// Upgrading users keep the dark window they have always had.
export const DEFAULT_APPEARANCE = 'dark';
export const validAppearance = (value) => APPEARANCES.includes(value);

// The appearance on screen: 'dark' or 'light'.
export const resolveAppearance = (setting, systemPrefersDark) => {
  if (setting === 'system') return systemPrefersDark ? 'dark' : 'light';
  return setting === 'light' ? 'light' : 'dark';
};

export const CHAT_WIDTHS = [
  ['compact', '紧凑', '780 px'], ['comfortable', '舒适', '900 px'],
  ['wide', '宽屏', '1080 px'], ['full', '铺满', '使用整个窗格'],
];
export const CHAT_SIZES = [['small', '小'], ['standard', '标准'], ['large', '大']];
