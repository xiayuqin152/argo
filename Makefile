.PHONY: build check check-privacy check-js check-js-browser check-scripts check-all install linux-release

BROWSER_JS_TESTS := \
	web/dev/test/browser-agent-actions.test.mjs \
	web/dev/test/browser-agent-aria.test.mjs \
	web/dev/test/browser-agent-demo.test.mjs \
	web/dev/test/browser-agent-drag.test.mjs \
	web/dev/test/browser-agent-effects.test.mjs \
	web/dev/test/browser-agent-frames.test.mjs \
	web/dev/test/browser-agent-history.test.mjs \
	web/dev/test/browser-agent-observe.test.mjs \
	web/dev/test/browser-agent-pick.test.mjs \
	web/dev/test/browser-agent-screenshot.test.mjs \
	web/dev/test/browser-agent-snapshot.test.mjs \
	web/dev/test/browser-agent-upload.test.mjs \
	web/dev/test/browser-ask-point.test.mjs
UNIT_JS_TESTS := $(filter-out $(BROWSER_JS_TESTS),$(wildcard web/dev/test/*.test.mjs))

GO ?= go
INSTALL_DIR ?= $(HOME)/.local/bin
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
# Development builds report build 0 unless the caller supplies LOOM_BUILD;
# mac/build.sh passes the Mac app's monotonic CFBundleVersion.
BUILD ?= $(if $(LOOM_BUILD),$(LOOM_BUILD),0)
LDFLAGS := -X loom/internal/server.Version=$(VERSION) -X loom/internal/server.Commit=$(COMMIT) -X loom/internal/server.buildText=$(BUILD)

build:
	mkdir -p bin
	GO=$(GO) scripts/build-argo.sh $(CURDIR)/bin/argo -ldflags '$(LDFLAGS)'
	python3 scripts/tailcat-notices.py $(CURDIR)/bin/tailcat-licenses

check:
	$(GO) test ./...
	$(GO) vet ./...

check-privacy:
	python3 scripts/privacy_check.py
	python3 -m unittest scripts/privacy_check_test.py

check-js:
	node --test vscode-ext/loom-bridge/test/*.test.js
	node --experimental-vm-modules --test $(UNIT_JS_TESTS)

check-js-browser:
	node --experimental-vm-modules --test $(BROWSER_JS_TESTS)

check-scripts:
	python3 -m unittest scripts/verify_mac_bundle_test.py scripts/build_linux_release_test.py
	bash -n mac/build.sh
	sh scripts/test-argo-install.sh

check-all: check check-privacy check-js check-scripts

# api.md v1.10: copies the binary to ~/.local/share/loom/bin/<version>-<sha8>/
# and switches the $(INSTALL_DIR)/argo symlink to it atomically, keeping the
# previous version. A running argo (or ptyd) keeps its old file.
install: build
	bin/argo install --link $(INSTALL_DIR)/argo

# Independent Linux releases carry the same version and build as the Mac app.
linux-release:
	GO=$(GO) scripts/build-linux-release.sh "dist/linux-$(VERSION)-$(BUILD)" "v$(patsubst v%,%,$(VERSION))" "$(BUILD)" "$$(git rev-parse HEAD)"
