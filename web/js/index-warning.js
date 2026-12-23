// Coverage warnings are kept separate from index progress: a ready index
// may still have a watch quota limit, a coverage gap, or invalid Git metadata.
const WATCH_HINT = '保存文件、Git 变更或切换上下文时更新索引。';

function watchDetailLine(x) {
  const err = x.watchError || x.error;
  return `${x.root}：已监听 ${x.watched} 个目录，上限 ${x.limit}${err ? '；' + err : ''}`;
}

function invalidGitDetailLine(x) {
  const fallback = x.state === 'error'
    ? '已按普通文件夹建立目录监听，符号索引构建失败'
    : '已按普通文件夹建立索引和目录监听';
  return `${x.root}：${x.gitError}（${fallback}）`;
}

export function indexWarning(list) {
  if (!Array.isArray(list) || !list.length) return null;
  const quota = list.filter((x) => x.truncated && x.watchReason === 'quota');
  const gap = list.filter((x) => x.truncated && x.watchReason !== 'quota');
  const invalidGit = list.filter((x) => Boolean(x.gitError));
  const filesCapped = list.filter((x) => x.filesTruncated);

  const labels = [];
  const sections = [];

  if (quota.length) {
    labels.push('监听配额已耗尽');
    sections.push(...quota.map(watchDetailLine));
  }
  if (gap.length) {
    labels.push('目录监听覆盖不完整');
    sections.push(...gap.map(watchDetailLine));
  }
  if (quota.length || gap.length) {
    sections.push(WATCH_HINT);
  }
  if (invalidGit.length) {
    labels.push('Git 元数据无效');
    sections.push(...invalidGit.map(invalidGitDetailLine));
  }

  if (labels.length) {
    if (filesCapped.length) {
      sections.push('索引文件数已达上限：部分文件未进入符号索引');
    }
    return {
      text: labels.join(' · '),
      title: sections.join('\n'),
    };
  }
  if (filesCapped.length) {
    return { text: '索引文件数已达上限', title: '部分文件未进入符号索引' };
  }
  return null;
}

// WF-12: the ready item names the generated code the index took in from
// index.include, so a bigger index has a visible reason.
export function indexReady(list) {
  const symbols = list.reduce((n, x) => n + (x.symbols || 0), 0);
  const generated = list.reduce((n, x) => n + (x.generated || 0), 0);
  if (!generated) return { text: '索引就绪', title: `${symbols} 个符号` };
  const capped = list.some((x) => x.generatedTruncated);
  return {
    text: `索引就绪 · 生成代码 ${generated}`,
    title: `${symbols} 个符号；其中生成代码 ${generated} 个文件（config.json 的 index.include）${capped ? '，已达上限，部分未纳入' : ''}`,
  };
}
