.PHONY: web-novnc web-xterm web-deps web-mv all build build-debug build-android build-all build-windows test-windows build-windows-gui wails-build debug test lint mutate flaky check clean agent-start agent-stop install install-plugin plugins-deps app-check web-build web-test web-check web-lint web-weak package package-windows package-android android-icons android-icons

BINARY := gbot
ifeq ($(OS),Windows_NT)
	BINARY := gbot.exe
endif
BINARY_DEBUG := gbot-debug
CMD := ./cmd/gbot/
PKG := ./pkg/...
ALL := ./pkg/... ./cmd/...
GBOT_HOME := $(HOME)/.gbot
VERSION ?= 0.0.0-dev
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS := -X 'github.com/liuy/gbot/pkg/app.version=$(VERSION)' -X 'github.com/liuy/gbot/pkg/app.commit=$(COMMIT)'

# -N: disable optimization (keeps locals alive for inspection)
# -l: disable inlining (preserves real call frames)
DEBUG_GCFLAGS := -gcflags="all=-N -l"

all: build
	./$(BINARY)

# build compiles frontend (web/ui) + backend (Go binary).
build: web-build
	go build -ldflags="$(LDFLAGS)" -o $(BINARY) $(CMD)

# build-android compiles a binary that can replace the GBot APK's gbot
# on-device (Termux). Run this on the phone, then cp to /usr/bin/gbot.
build-android: web-build
	CGO_ENABLED=1 go build -tags android,production,netcgo \
		-trimpath -ldflags="-w -s $(LDFLAGS)" \
		-o gbot-android ./cmd/gbot/

build-debug:
	go build $(DEBUG_GCFLAGS) -o $(BINARY_DEBUG) $(CMD)

# build-windows cross-compiles shared code for windows/amd64.
# Catches any Unix-only symbol leaking into shared bash code.
# The vet pass is the plan's (D14): windows-only packages are never
# type-checked on the guest test run, so GOOS=windows vet is the Linux gate.
build-windows:
	GOOS=windows GOARCH=amd64 go build ./pkg/... ./cmd/gbot/
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go vet ./pkg/cua/... ./pkg/app/...

# test-windows runs the engine's windows-only test allowlist on the win11
# guest (plan D14): cross-compile here, stage on the share, poll for results.
test-windows:
	bash scripts/test-windows.sh

# build-windows-gui cross-compiles the Windows GUI entry point (wails window
# via gui_windows.go build tag). May fail on non-Windows hosts due to Wails
# CGO/webkitgtk deps. Uses leading '-' so failure is non-fatal in `make check`.
build-windows-gui:
	-GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o /dev/null ./cmd/gbot/ 2>/dev/null || \
		echo "NOTE: cmd/gbot windows cross-compile skipped (build on Windows for production)"

# icon.ico is auto-generated from icon.png so users only maintain one file.
# PIL generates multi-resolution ICO with proper RGBA alpha and PNG frames;
# the syso embeds it into the exe so the titlebar/desktop carry the icon.
$(CMD)icon.ico: $(CMD)icon.png scripts/gen-icon.py
	python3 scripts/gen-icon.py
# gen-icon.py is the single geometry source for the Android res bitmaps too
# (mipmaps + drawable-nodpi/ic_gbot.png); run this after editing the script or
# icon.png so the Android surfaces never drift from the master glyph.
android-icons: scripts/gen-icon.py $(CMD)icon.png
	python3 scripts/gen-icon.py
$(CMD)rsrc_windows_amd64.syso: $(CMD)icon.ico $(CMD)gbot.manifest scripts/gen-ico.sh
	bash scripts/gen-ico.sh

# Alias for clarity when only one is wanted.
build-all: build

# debug launches gbot-debug under dlv (interactive REPL).
# gbot runs as a child of dlv, so ptrace_scope=1 is fine.
# Connect from another terminal with: dlv connect :2345
debug: build-debug
	dlv exec ./$(BINARY_DEBUG) --headless --api-version=2 --listen=127.0.0.1:2345

test:
ifeq ($(shell go env GOARCH),arm64)
	go test $(PKG) ./cmd/... -count=1 -timeout 180s -coverprofile=coverage.out
else
	go test $(PKG) ./cmd/... -race -count=1 -timeout 180s -coverprofile=coverage.out
endif
	go test ./test/ -count=1 -timeout 180s
	@echo ""
	@echo "Coverage:"
	@go tool cover -func=coverage.out
	@echo ""
	@echo "Total coverage:"
	@go tool cover -func=coverage.out | tail -1
	@rm -f coverage.out

lint:
	golangci-lint run $(ALL)

ifeq ($(shell go env GOOS),android)
CHECK_PARALLEL := test web-test lint web-lint web-weak
else
CHECK_PARALLEL := build-windows build-windows-gui test web-test lint web-lint web-weak
endif

# mutate rewrites one expression at a time on the lines changed since MUTATE_BASE
# and re-runs the tests: an escaped mutant is code no test asserts, which coverage
# cannot show. Standalone on purpose -- it is NOT in CHECK_TARGETS.
#
# Diff mode walks MUTATE_SCOPE and mutates only the changed lines inside it;
# the recipe prints the scope it resolved. The scope is the whole module, not
# PKG (./pkg/...): a staged change outside pkg/ -- cmd/, test/ --
# then scored "no mutants on the lines changed since HEAD", a silent no-op
# whatever the diff said.
#
# The mutant numbers below are for MUTATE_BASE=HEAD~1 (one commit): 60 mutants --
# --dry-run's count, an upper bound, so MUTATE_MAX trips slightly early -- scoring
# 29 killed / 31 escaped, MSI 48.3%. HEAD is the default because the gate reviews
# the change about to be committed (CLAUDE.md runs it after `git add`, before `git
# commit`); an origin/master base also scores whatever other agents' commits landed
# on the shared tree in the meantime. Wall clock
# depends on the flag set: the pre-coefficient runs measured 52s on a warm build
# cache and 3m30s cold, a run with the coefficient 3m35s cold. Cost is dominated by
# escaped mutants, each of which pays the full suite of its package (~20s for
# pkg/engine) on top of recompiling the mutated one. --per-test was measured slower
# (6m45s): building the per-test coverage map does not amortize at this mutant count.
#
# The tool runs its own `go test` with -vet=off and without -race (unlike
# `make test`), so MSI says nothing about data races.
#
# --timeout-coefficient is here because a mutant that merely runs slow is scored
# KILLED: `go test` panics at its -timeout, exits 1, and exit 1 means killed, which
# inflates MSI. Without the coefficient the per-mutant timeout is the 10s
# --exec-timeout default, which is below the clean run of the slower packages here;
# 3 gives each mutant 3x the slowest targeted package's measured clean run, so no
# hand-tuned number goes stale as the suite grows. The green-baseline pre-flight
# uses neither: it gets a fixed 300s and exits 3 when a package is not already
# green. No --min-msi: a handful of mutants makes the percentage meaningless (both
# thresholds default to -1, so --ignore-msi-with-no-mutations would suppress
# nothing).
#
# test/mutesting-blacklist.txt carries the MD5 of survivors that no test may
# kill: production magnitudes of the package-var timers (tests shorten them by
# design, so the value itself is untestable), semantically equivalent mutants
# (a deferred Unlock turned into an immediate one is benign single-goroutine),
# and unreachable error paths (loopback :0 cannot fail to listen). The
# checksums are the [checksum: ...] field of the escaped lines; each entry's
# class is recorded beside it in the file that listed it, never here — the
# blacklist file itself is checksums only (the tool rejects other content).
#
# The recipe must stay ONE \-continued command: `exit 0` in its own recipe line
# ends only that line's shell and make runs the next line anyway, which would drop
# the skip guards straight into go-mutesting.
MUTATE_BASE ?= HEAD
MUTATE_MAX ?= 400
# The tool's own default is all 72 CPUs on this box; 16 caps contention, it is not a
# speed win. Tunable: make mutate MUTATE_WORKERS=8.
MUTATE_WORKERS ?= 16
# MUTATE_SCOPE is diff mode's walk (a go list pattern) -- the changed-lines
# filter does the real scoping; narrow it (MUTATE_SCOPE=./pkg/app) only to
# keep a run short. It must not be empty: the tool takes no empty pattern.
MUTATE_SCOPE ?= ./...
# MUTATE_PKG=<pkg> switches mutate from diff mode to a whole-package health check
# (periodic: ~35 min for pkg/llm). The awk collapses the ~1000-line ESCAPED dump
# into top hotspots (line -> survivor count) plus the tool's own score line; the
# raw dump is unreadable at that volume.
mutate:
ifdef MUTATE_PKG
	@command -v go-mutesting >/dev/null 2>&1 || { \
	  echo "NOTE: go-mutesting not installed, skipping mutation testing"; \
	  echo '      go install github.com/jonbaldie/go-mutesting/v2/cmd/go-mutesting@latest'; \
	  exit 0; }; \
	echo "mutate: package mode, scope $(MUTATE_PKG)"; \
	GOCACHE=$$(mktemp -d /tmp/mutate-cache.XXXXXX); export GOCACHE; trap 'rm -rf "$$GOCACHE"' EXIT; \
	go-mutesting --config test/mutesting.yaml --workers $(MUTATE_WORKERS) --no-diffs --quiet --logger-agentic-json --timeout-coefficient=3 $(MUTATE_PKG) 2>&1
else
	@command -v go-mutesting >/dev/null 2>&1 || { \
	  echo "NOTE: go-mutesting not installed, skipping mutation testing"; \
	  echo '      go install github.com/jonbaldie/go-mutesting/v2/cmd/go-mutesting@latest'; \
	  exit 0; }; \
	git rev-parse --verify -q '$(MUTATE_BASE)' >/dev/null || { \
	  echo "NOTE: $(MUTATE_BASE) not found, skipping (make mutate MUTATE_BASE=<ref>)"; \
	  exit 0; }; \
	echo "mutate: diff mode, scope $(MUTATE_SCOPE), base $(MUTATE_BASE)"; \
	git diff --unified=0 $(MUTATE_BASE) | awk '/^\+\+\+ b\//{f=$$2} length($$0)>65000{print "ERROR: " f " has a >64KB diff line (go-mutesting parser limit) — mutation would silently no-op. Commit or stash it first."; exit 1}' || exit 1; \
	n=$$(go-mutesting --config test/mutesting.yaml --git-diff-lines --git-diff-base='$(MUTATE_BASE)' --dry-run $(MUTATE_SCOPE) | awk '/^Total:/{print $$2}'); \
	if [ "$${n:-0}" -eq 0 ]; then \
	  echo "NOTE: no mutants on the lines changed since $(MUTATE_BASE) inside $(MUTATE_SCOPE), nothing to mutate"; \
	  exit 0; \
	fi; \
	if [ "$${n:-0}" -gt $(MUTATE_MAX) ] && [ -z "$(FORCE)" ]; then \
	  echo "NOTE: $${n:-0} mutants on the changed lines (> $(MUTATE_MAX)), skipping"; \
	  echo "      make mutate FORCE=1 to run them anyway"; \
	  exit 0; \
	fi; \
	GOCACHE=$$(mktemp -d "$${TMPDIR:-/tmp}/mutate-cache.XXXXXX"); export GOCACHE; trap 'rm -rf "$$GOCACHE"' EXIT; \
	go-mutesting --config test/mutesting.yaml --git-diff-lines --git-diff-base='$(MUTATE_BASE)' \
	  --blacklist test/mutesting-blacklist.txt \
	  --workers $(MUTATE_WORKERS) --quiet --logger-agentic-json \
	  --timeout-coefficient=3 $(MUTATE_SCOPE)
endif

# flaky amplifies runs to separate flakes from real failures: same binary, many
# runs, a test whose outcomes are not all-pass is flaky (all-fail is a real
# failure and reported as FAIL). Diagnostic only, never in CHECK_TARGETS.
# Default = diff mode: only test functions changed since FLAKY_BASE, xFLAKY_COUNT
# — iteration guard, seconds to minutes. git's Go diff driver puts the enclosing
# func in the @@ hunk header; newly added funcs come from the +func lines.
# Like make mutate: git add first — untracked test files are invisible to the diff.
# FLAKY_PKG=<pkg> = package mode: whole package x FLAKY_COUNT per shuffle seed —
# the order-interaction sweep diff mode cannot see (the victim test is often not
# the one you changed). The -json stream at that volume is unreadable, so a
# jq/awk pipe reduces it to per-test verdicts.
FLAKY_BASE ?= HEAD
FLAKY_COUNT ?= 5
FLAKY_SEEDS ?= 1 2 3
flaky:
	@command -v jq >/dev/null 2>&1 || { echo "NOTE: jq not installed, skipping"; exit 0; }; \
	if [ -n "$(FLAKY_PKG)" ]; then \
	  for seed in $(FLAKY_SEEDS); do \
	    echo "== $(FLAKY_PKG) seed $$seed =="; \
	    go test $(FLAKY_PKG) -race -count=$(FLAKY_COUNT) -shuffle=$$seed -timeout 600s -json 2>&1 \
	    | jq -r 'select(.Test and (.Action=="pass" or .Action=="fail")) | "\(.Action) \(.Test)"' \
	    | sort -u \
	    | awk '{a[$$2]=a[$$2]" "$$1} END{for(t in a){n=split(a[t],p," "); if(n>1) print "FLAKY",t,a[t]; else if(p[1]=="fail") print "FAIL",t}}'; \
	  done; \
	  exit 0; \
	fi; \
	tests=$$( { git diff --unified=0 $(FLAKY_BASE) -- '*_test.go' | sed -n 's/.*@@ func \(Test[A-Za-z0-9_]*\).*/\1/p'; \
	            git diff --unified=0 $(FLAKY_BASE) -- '*_test.go' | sed -n 's/^+func \(Test[A-Za-z0-9_]*\).*/\1/p'; } | sort -u | paste -sd'|' - ); \
	if [ -z "$$tests" ]; then echo "no test-function changes since $(FLAKY_BASE)"; exit 0; fi; \
	echo "amplifying x$(FLAKY_COUNT): $$tests"; \
	go test ./pkg/... -race -count=$(FLAKY_COUNT) -run "^($$tests)$$" -timeout 600s

# build and fix run first, sequentially: fix rewrites sources (gofmt -w, go
# fix) and must not race the compilers inside test/lint. The rest run in
# parallel under per-target output sync; go test -race dominates wall time,
# so js/lint/cross-compile hide underneath it.
check: build fix
	$(MAKE) --output-sync=target -j4 check-parallel
check-parallel: $(CHECK_PARALLEL)
	@echo "✓ ALL CHECKS PASSED"

fix:
	@gofmt -w $(shell find ./pkg ./cmd -name '*.go')
	@# go fix reports exit 1 whenever one analyzer suggestion conflicts with
	@# another at the same spot ("1 of N fixes skipped"), even on a converged
	@# tree with nothing left to apply -- its exit code cannot gate anything.
	go fix ./pkg/... ./cmd/... 2>/dev/null || true

clean:
	rm -f $(BINARY) $(BINARY_DEBUG) coverage.out *.out *.prof *.test
	rm -f /tmp/gbot-screen.raw /tmp/gbot-agent.pid /tmp/gbot-input
	rm -rf /tmp/Test*
	screen -S gbot -X quit 2>/dev/null || true
	go clean
	@echo "cleaned"

# package builds the Windows NSIS installer into dist/.
# Linux/macOS packaging is future work.
package: package-windows

# The syso prerequisite (not just the ICO) is load-bearing: gen-ico.sh
# writes both, and `go build ./cmd/gbot/` in package-wails.sh links whatever
# syso is on disk — without it, fresh clones package an iconless exe and
# stale checkouts silently repackage the old icon (2026-12-12 review).
package-windows: $(CMD)rsrc_windows_amd64.syso
	bash scripts/package-wails.sh $(VERSION)

# package-android builds the self-contained Android APK. Requires Android
# SDK + NDK 26.3.x + JDK 21. Sideload only (targetSdk 28 for W^X exemption).
# The script owns the whole pipeline (WUI build + NDK cross-compile + assemble);
# build-android is a Termux on-device target and must not run on the desktop host.
package-android:
	bash scripts/package-android.sh $(VERSION)

wails-build: web-build
	go build -ldflags="$(LDFLAGS)" -o $(BINARY) ./cmd/gbot/

# e2e
agent-start: build
	./gbot-agent start --no-build

agent-stop:
	./gbot-agent stop

# plugins-deps installs the browser plugin's vendored MCP server from its
# lockfile (npm ci never rewrites it); same stamp rule as web-deps. The tree
# carries no platform binaries, so it is what the Windows installer ships.
plugins-deps:
	@cd plugins/browser && stamp=$$(cat package-lock.json package.json | md5sum | cut -d" " -f1); \
	if [ "$$(cat node_modules/.gbot-deps-stamp 2>/dev/null)" != "$$stamp" ] || \
	   [ ! -f node_modules/@playwright/mcp/cli.js ]; then \
	  echo "plugins-deps: npm ci --omit=dev"; \
	  npm ci --omit=dev --ignore-scripts --prefer-offline && echo "$$stamp" > node_modules/.gbot-deps-stamp; \
	fi

# Mirrored, not overlaid: a renamed or removed plugin file must not linger in
# the installed copy (plugin data lives under plugins/data, never here).
#
# The pinned connector binary is fetched here — by this shell, never by the
# daemon (the runtime only resolves <binDir>/<name>). Idempotent: a sidecar
# records the installed version, so re-runs skip the ~250 MB download unless
# plugins/apps/plugin.json pinned a different one; the download lands via
# temp+rename so a partial fetch never clobbers a working binary.
install-plugin: plugins-deps
	@mkdir -p $(GBOT_HOME)/plugins
	@rm -rf $(GBOT_HOME)/plugins/browser
	@cp -r plugins/browser $(GBOT_HOME)/plugins/browser
	@echo "Installed browser plugin to $(GBOT_HOME)/plugins/browser"
	@rm -rf $(GBOT_HOME)/plugins/apps
	@cp -r plugins/apps $(GBOT_HOME)/plugins/apps
	@echo "Installed apps plugin to $(GBOT_HOME)/plugins/apps"
	@rm -rf $(GBOT_HOME)/plugins/terminal
	@cp -r plugins/terminal $(GBOT_HOME)/plugins/terminal
	@echo "Installed terminal plugin to $(GBOT_HOME)/plugins/terminal"
	@if command -v python3 >/dev/null 2>&1; then \
	  mkdir -p $(GBOT_HOME)/bin; \
	  oc_version=$$(python3 -c "import json;print(json.load(open('plugins/apps/plugin.json'))['services']['oc']['binary']['version'])"); \
	  oc_name=$$(python3 -c "import json;print(json.load(open('plugins/apps/plugin.json'))['services']['oc']['binary']['name'])"); \
	  bin="$(GBOT_HOME)/bin/$$oc_name"; sidecar="$(GBOT_HOME)/bin/$$oc_name.version"; \
	  if [ "$$(cat $$sidecar 2>/dev/null)" = "$$oc_version" ] && [ -e "$$bin" ]; then \
	    echo "Connector $$oc_version already installed at $$bin"; \
	  else \
	    goarch=$$(go env GOARCH); \
	    case $$goarch in amd64) asset_arch=x64;; 386) asset_arch=x86;; *) asset_arch=$$goarch;; esac; \
	    host_os=$$(go env GOOS); \
	    host_exe=""; [ "$$host_os" = "windows" ] && host_exe=".exe"; \
	    url=$$(python3 -c "import json;print(json.load(open('plugins/apps/plugin.json'))['services']['oc']['binary']['url'])" | sed -e "s/\$${OS}/$$host_os/g" -e "s/\$${ARCH}/$$asset_arch/g" -e "s/\$${EXE}/$$host_exe/g"); \
	    sums=$$(python3 -c "import json;print(json.load(open('plugins/apps/plugin.json'))['services']['oc']['binary']['sha256sums'])"); \
	    tmp=$$(mktemp -d); \
	    echo "Fetching connector $$oc_version from $$url"; \
	    curl -fL --retry 3 -o "$$tmp/asset" "$$url" || { rm -rf "$$tmp"; exit 1; }; \
	    curl -fL --retry 3 -o "$$tmp/SHA256SUMS" "$$sums" || { rm -rf "$$tmp"; exit 1; }; \
	    awk -v n="$$(basename "$$url")" -v f="$$tmp/asset" '{sub(/^\*/,"",$$2)} $$2==n{print $$1"  "f}' "$$tmp/SHA256SUMS" | sha256sum -c --quiet - || { echo "connector checksum mismatch" >&2; rm -rf "$$tmp"; exit 1; }; \
	    cp "$$tmp/asset" "$$bin.tmp" && chmod 0755 "$$bin.tmp" && mv "$$bin.tmp" "$$bin"; \
	    echo "$$oc_version" > "$$sidecar.tmp" && mv "$$sidecar.tmp" "$$sidecar"; \
	    rm -rf "$$tmp"; \
	    echo "Installed connector $$oc_version to $$bin"; \
	  fi; \
	else \
	  echo "WARNING: python3 not found; the connector binary was not fetched (the service reports missing until it is installed)." >&2; \
	fi

install: build install-plugin
	@mkdir -p $(GBOT_HOME)/bin $(GBOT_HOME)/agents $(GBOT_HOME)/skills
	@cp $(BINARY) $(GBOT_HOME)/bin/.$(BINARY).tmp && mv $(GBOT_HOME)/bin/.$(BINARY).tmp $(GBOT_HOME)/bin/$(BINARY)
	@echo "Installed binary to $(GBOT_HOME)/bin/$(BINARY)"
	@if command -v rg >/dev/null 2>&1; then \
		echo "rg: $$(rg --version | head -1)"; \
	else \
		echo "WARNING: ripgrep not found (gbot search tools depend on it)."; \
		echo "  debian/ubuntu: apt install ripgrep"; \
		echo "  fedora/rhel:   dnf install ripgrep"; \
		echo "  arch:          pacman -S ripgrep"; \
	fi
	@missing=""; \
	for cmd in ls cat cp mv rm mkdir sed awk; do \
		command -v $$cmd >/dev/null 2>&1 || missing="$$missing $$cmd"; \
	done; \
	if [ -n "$$missing" ]; then \
		echo "WARNING: missing base commands:$$missing — install coreutils."; \
	fi
	@if ! echo ":$$PATH:" | grep -q ":$(GBOT_HOME)/bin:"; then \
		for rc in $$HOME/.bashrc $$HOME/.zshrc; do \
			[ -f "$$rc" ] || continue; \
			grep -q 'PATH=.*\.gbot/bin' "$$rc" && continue; \
			printf '\n# added by gbot install\nexport PATH="%s/bin:$$PATH"\n' "$(GBOT_HOME)" >> "$$rc"; \
			echo "PATH: appended $(GBOT_HOME)/bin to $$rc (reopen shell to apply)"; \
		done; \
	fi
	@if [ -d agents ]; then \
		cp agents/*.md $(GBOT_HOME)/agents/; \
		echo "Installed agents to $(GBOT_HOME)/agents/"; \
	fi
	@for dir in skills/*/; do \
		if [ -f "$${dir}SKILL.md" ]; then \
			skill_name=$$(basename $$dir); \
			mkdir -p $(GBOT_HOME)/skills/$$skill_name; \
			cp $${dir}SKILL.md $(GBOT_HOME)/skills/$$skill_name/; \
			echo "Installed skill: $$skill_name"; \
		fi; \
	done
	@echo "Done. Run 'gbot'."

# Android app checks (lint + test)
app-check:
	$(MAKE) -C app/android check

# web-build regenerates the React SPA embedded into the Go binary.
# Assets are checked into pkg/wui/assets/ so go build works
# without Node. Run this after changing web/ui source.
# web-build used to run `npm ci` unconditionally: rm -rf on every check, so an
# interrupted check left a half-corrupt tree (empty .bin, missing platform
# pkgs) — the repeated ENOENT failures. Reinstall only when the dep files
# changed (stamp) or a binary the web targets exec is gone.
# npm ci --prefer-offline keeps 7eedf975's intent: strict install from the
# lock, never rewrites it.
web-deps:
	@cd web/ui && stamp=$$(cat package-lock.json package.json | md5sum | cut -d" " -f1); \
	if [ "$$(cat node_modules/.gbot-deps-stamp 2>/dev/null)" != "$$stamp" ] || \
	   [ ! -x node_modules/.bin/esbuild ] || [ ! -x node_modules/.bin/vitest ] || [ ! -x node_modules/.bin/vite ]; then \
	  echo "web-deps: deps changed or node_modules broken — npm ci --prefer-offline"; \
	  npm ci --prefer-offline && echo "$$stamp" > node_modules/.gbot-deps-stamp; \
	fi
web-build: web-deps web-mv-gen
	cd web/ui && export LD_PRELOAD="$${LD_PRELOAD:-$${PREFIX:+$$PREFIX/lib/libtermux-exec.so}}" && npm run build
	gzip -kf pkg/wui/assets/index.html

web-test: web-deps
	cd web/ui && npm test

web-check: web-build web-test web-lint web-weak web-novnc web-xterm web-mv

web-novnc:
	cd web/ui && npm run check:novnc

web-xterm: web-deps
	cd web/ui && npm run check:xterm

web-mv:
	cd web/ui && npm run check:mv

# Regenerates (not checks) the model-viewer bundle so `make build` can never
# embed a stale one — fork source edits need no remembered pre-step.
web-mv-gen: web-deps
	cd web/ui && npm run build:mv

web-lint: web-deps
	cd web/ui && npm run lint

web-weak: web-deps
	cd web/ui && npx vitest run test/weak.test.ts
web-mutate: web-deps
	cd web/ui && node scripts/stryker-diff.mjs $(MUTATE_BASE)
web-mutate-file: web-deps
	cd web/ui && npx stryker run --mutate $(FILE)
