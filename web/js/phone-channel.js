import { api } from './api.js';
import { toast } from './ui.js';
import { register } from './commands.js';

export async function closePhoneChannel() {
  try {
    await api.phoneDisable();
    toast('手机通道已关闭；Agent 下次用手机时会重新开启（Mac 上按档位询问）');
    return true;
  } catch (e) {
    toast(`关闭手机通道失败：${e.message || e}`, 'warn');
    return false;
  }
}

register('closePhoneChannel', { title: '关闭手机通道', icon: 'phone', category: '手机', run: closePhoneChannel });
