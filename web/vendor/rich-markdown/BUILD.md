Build in a throwaway directory (no node_modules in the repository):

    mkdir -p /tmp/argo-rich-markdown-build
    cp web/vendor/rich-markdown/{entry.js,build.mjs,package.json,package-lock.json} /tmp/argo-rich-markdown-build/
    /home/dev/.agents/skills/sg-internet-access/scripts/-- npm ci --prefix /tmp/argo-rich-markdown-build
    node /tmp/argo-rich-markdown-build/build.mjs
    cp /tmp/argo-rich-markdown-build/rich-markdown.mjs web/vendor/rich-markdown/

The lockfile pins npm source URLs and integrity for the complete dependency tree.
LICENSES.txt contains the licenses of the bundled packages. esbuild is a build tool,
not a runtime dependency. No CDN, dynamic package import, or font download is used.
KaTeX emits native MathML, so its webfonts and CSS are unnecessary.
The build puts the public export statement on its own line for Argo's module
graph checker. The runtime code remains minified.
