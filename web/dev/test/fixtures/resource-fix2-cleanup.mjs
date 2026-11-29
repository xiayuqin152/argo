import fs from 'node:fs';
import path from 'node:path';

// Go module cache 会留下只读目录。只处理 fixture 自己创建且仍由当前用户
// 拥有的真实目录；符号链接留作叶子节点，由 rmSync unlink 而不跟随。
export function removeFixtureTree(root) {
  let rootStat;
  try { rootStat = fs.lstatSync(root); }
  catch (error) { if (error.code === 'ENOENT') return; throw error; }
  const directories = [root];
  for (let index = 0; index < directories.length; index++) {
    const dir = directories[index], stat = index === 0 ? rootStat : fs.lstatSync(dir);
    if (!stat.isDirectory() || stat.isSymbolicLink()) throw new Error(`fixture cleanup expects a real directory: ${dir}`);
    if (stat.uid !== process.getuid()) throw new Error(`fixture cleanup refuses a foreign-owned directory: ${dir}`);
    fs.chmodSync(dir, (stat.mode & 0o7777) | 0o700);
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      if (entry.isDirectory()) directories.push(path.join(dir, entry.name));
    }
  }
  fs.rmSync(root, { recursive: true, force: true });
}
