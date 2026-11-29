#!/bin/bash
# Invoke with isolated HOME/XDG/GOCACHE, no live loomd required. All endpoints
# are private random loopback listeners, including the actual DERP relay.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d "${TMPDIR:-/tmp}/argo-tailcat-test.XXXXXXXX")"
trap 'rm -rf "$work"' EXIT
"$root/scripts/build-tailcat.sh" "$work/helper" linux "$(go env GOARCH)"
"$root/scripts/build-argo.sh" "$work/loomd"
(cd "$root" && go test -c -o "$work/gateway.test" ./internal/tailtransport)
tags="$(tr '\n' ',' < "$root/tools/tailcat-helper/build-tags.txt")"
(cd "$root/tools/tailcat-helper" && GOMODCACHE="${TAILCAT_MODCACHE:-$(go env GOMODCACHE)}" TAILCAT_GATEWAY_TEST_BINARY="$work/gateway.test" TAILCAT_HELPER_BINARY="$work/helper" TAILCAT_LOOMD_BINARY="$work/loomd" "${TAILCAT_GO:-go}" test -mod=readonly -tags "$tags" -v -timeout=120s ./...)
