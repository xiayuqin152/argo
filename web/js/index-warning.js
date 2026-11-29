// Coverage warnings are kept separate from index progress: a ready index
// may still have a partial directory watch.
export function indexWarning(list) {
  const partial = list.filter((x) => x.truncated);
  if (partial.length) return {
    text: '目录监听覆盖不完整',
    title: partial.map((x) => `${x.root}：已监听 ${x.watched} 个目录，上限 ${x.limit}${x.error ? '；' + x.error : ''}`).join('\n')
      + '\n保存文件、Git 变更或切换上下文时更新索引。',
  };
  if (list.some((x) => x.filesTruncated)) return { text: '索引文件数已达上限', title: '部分文件未进入符号索引' };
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
