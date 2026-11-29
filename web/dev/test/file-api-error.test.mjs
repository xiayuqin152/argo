import test from 'node:test';
import assert from 'node:assert/strict';
import { fileApiErrorMessage } from '../../js/file-api-error.js';
import { setHostDirectory, setPageHost } from '../../js/host-client.js';

const REMOTE = '22222222-2222-4222-8222-222222222222';
const oldDaemon = () => ({ status: 404, message: '没有这个接口' });

test('旧远程缺少文件接口时，提示指出要升级的远程', () => {
  setHostDirectory([{ id: REMOTE, name: '构建机', kind: 'remote', state: 'online' }]);
  try {
    assert.equal(fileApiErrorMessage(oldDaemon(), REMOTE),
      '「构建机」上的 Argo 版本较旧，没有查找文件功能。请升级这个 Argo，再重新连接。');
  } finally { setHostDirectory([]); }
});

test('页面自己的旧服务端也给出可操作的提示', () => {
  setPageHost('self');
  assert.equal(fileApiErrorMessage(oldDaemon(), 'self'),
    '「当前服务端」上的 Argo 版本较旧，没有查找文件功能。请升级这个 Argo，再重新连接。');
});

test('业务 404 和其他错误保持原文，不误报为版本过旧', () => {
  setHostDirectory([{ id: REMOTE, name: '构建机', kind: 'remote', state: 'online' }]);
  try {
    assert.equal(fileApiErrorMessage({ status: 404, message: '没有这个工作区' }, REMOTE), '没有这个工作区');
    assert.equal(fileApiErrorMessage({ status: 403, message: '没有这个接口' }, REMOTE), '没有这个接口');
    assert.equal(fileApiErrorMessage(new Error('读取失败'), REMOTE), '读取失败');
  } finally { setHostDirectory([]); }
});
