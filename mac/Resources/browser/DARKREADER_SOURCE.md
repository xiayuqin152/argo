# Dark Reader 离线资源

- 版本：**4.9.134**，许可证：MIT（完整文本在 `darkreader-LICENSE.txt`，随 App 打包）。
- `darkreader.js`：来自 npm `darkreader@4.9.134` 的官方动态主题 API 包。
- `darkreader-detector.js`：来自同一版本 GitHub tag `v4.9.134` 的官方 `src/inject/detector.ts`，用 esbuild 0.25.11 打包。npm 公开 API 不含网站原生暗色检测，因此单独带上这个官方模块，不另行实现检测算法。
- `loom-dark.js`：Argo 的配置与生命周期胶水，不是反色主题实现。

两个上游包的 SHA256 固定在 `mac/browser-dark-vendor.sh`。更新时修改脚本里的 Dark Reader 版本、两个包校验值及 esbuild 版本，然后运行：

```bash
mac/browser-dark-vendor.sh
node mac/Tests/BrowserDarkWebKit/run.mjs --out /tmp/argo-browser-dark
```

也可把已下载的 npm tarball 和 GitHub source tarball 作为脚本的第一个、第二个参数离线重建。提交生成的 JS、`DARKREADER_VERSION` 和 LICENSE；不要在运行时访问 CDN。
