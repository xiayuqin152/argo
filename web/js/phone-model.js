// Device channel summary shared by Settings.
// isPhoneChannel is the dev machine's deviceSpec / the Mac's needsPhone:
// adb and its forwards, hdc, usbmux, and from-mac to the adb/hdc ports.
export function isPhoneChannel(c) {
  if (!c) return false;
  if (['adb', 'phone', 'hdc', 'usbmux'].includes(c.kind)) return true;
  return c.kind === 'from-mac' && /:(5037|8710)$/.test(String(c.target || ''));
}

// phoneChannelText describes the phone channels for Settings › 手机 (PM-10):
// the same set 「关闭手机通道」 and the Mac menu close (BG72-03). Turning off
// 「为 Agent 自动注册手机工具」 does not close them.
export function phoneChannelText(channels) {
  const open = Array.isArray(channels) ? channels.filter(isPhoneChannel) : [];
  if (!open.length) return { open: false, text: '未开启。Agent 第一次用手机时开启' };
  const conns = open.reduce((n, c) => n + (Number(c.conns) || 0), 0);
  const names = open.map((c) => c.name).join('、');
  return { open: true, text: `已开启：${names}${conns ? `，${conns} 个连接` : ''}；关掉上面的开关不会关闭它们，已在运行的 Agent 仍可使用手机，直到关闭通道` };
}
