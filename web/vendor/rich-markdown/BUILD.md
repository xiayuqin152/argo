Build in a throwaway directory (no node_modules in the repository):

    mkdir -p /tmp/argo-rich-markdown-build
    cp web/vendor/rich-markdown/{entry.js,diff3.js,katex.js,build.mjs,package.json,package-lock.json} /tmp/argo-rich-markdown-build/
    npm ci --prefix /tmp/argo-rich-markdown-build
    node /tmp/argo-rich-markdown-build/build.mjs
    mkdir -p web/vendor/rich-markdown/fonts
    cp /tmp/argo-rich-markdown-build/{rich-markdown.mjs,diff3.mjs,katex.mjs,katex.css} web/vendor/rich-markdown/
    cp /tmp/argo-rich-markdown-build/fonts/*.woff2 web/vendor/rich-markdown/fonts/

The lockfile pins npm source URLs and integrity for the complete dependency tree.
LICENSES.txt contains the licenses of the bundled packages. esbuild is a build tool,
not a runtime dependency. No CDN or dynamic remote font download is used; all 20
KaTeX Computer Modern WOFF2 fonts and `katex.css` are served locally with immutable
content hashes.
The build puts the public export statement on its own line for Argo's module
graph checker. The runtime code remains minified.
