# Rebuild the code view

Use Node.js 22 and npm. Build outside the checkout to keep node_modules out of
the embedded application. From the repository root, run

```sh
work="$(mktemp -d)"
cp web/vendor/code-editor/{package.json,package-lock.json,entry.js,extra.js,patch.js,build.mjs} "$work"/
(cd "$work" && npm ci && node build.mjs)
diff -ru web/vendor/code-editor/dist "$work/dist"
diff -u web/vendor/code-editor/LICENSES.txt "$work/LICENSES.txt"
```

When updating dependencies, replace the entire dist directory and LICENSES.txt
with the outputs. The lockfile pins every dependency. The build script uses
the esbuild output graph to collect the license for each bundled package.
The editor module is lazy and language entrypoints share a single copy of
CodeMirror. The server's import map supplies content hashes for shared chunks.
