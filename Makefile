GO ?= go

# Build metadata (PLAN §89): version, git commit, build date, Go version.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE ?= $(shell git log -1 --format=%cI 2>/dev/null || date -u +%Y-%m-%dT%H:%M:%SZ)

# The Go version is reported via runtime.Version() at runtime.
LDFLAGS := \
	-X 'mellomting/internal/version.Version=$(VERSION)' \
	-X 'mellomting/internal/version.Commit=$(COMMIT)' \
	-X 'mellomting/internal/version.Date=$(DATE)'

.PHONY: version
version: ## print the version the build embeds
	@echo '$(VERSION)'

.PHONY: build
build: ## build bin/mellomting with build metadata embedded
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/mellomting ./cmd/mellomting

# Cross-compiled binaries: dist/mellomting-<GOOS>-<GOARCH>, one rule for
# every pair. FORCE hands the up-to-date check to the Go build cache
# instead of make.
.PHONY: FORCE
FORCE:

dist/mellomting-%: FORCE
	mkdir -p dist
	CGO_ENABLED=0 GOOS=$(word 1,$(subst -, ,$*)) GOARCH=$(word 2,$(subst -, ,$*)) $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $@ ./cmd/mellomting

RELEASE_BINARIES := dist/mellomting-linux-amd64 dist/mellomting-linux-arm64 dist/mellomting-darwin-arm64

.PHONY: release-binaries
release-binaries: $(RELEASE_BINARIES) ## cross-compile the release binaries

# SHA256SUMS covers the binaries and any Debian packages already in
# dist/, so `make deb release` checksums everything a release ships.
# The GitHub release workflow (.github/workflows/release.yml) runs
# exactly that on a pushed release tag.
.PHONY: release
release: $(RELEASE_BINARIES) ## cross-compile release artifacts into dist/ (linux/amd64, linux/arm64, darwin/arm64) and write dist/SHA256SUMS
	@cd dist && files="$(notdir $(RELEASE_BINARIES)) $$(ls mellomting_*.deb 2>/dev/null)" && \
	if command -v sha256sum > /dev/null; then sha256sum $$files > SHA256SUMS; else shasum -a 256 $$files > SHA256SUMS; fi

# Debian packages (deploy/nfpm.yaml). nfpm is installed once per pinned
# version into dist/tools with `go install`, which needs nothing but the
# Go toolchain, leaves go.mod untouched, and lets the packages build on
# macOS too.
#
# DEB_VERSION maps `git describe` output onto dpkg ordering: a leading v
# is dropped, a post-tag suffix -3-g8bb19d1 becomes +3.g8bb19d1 (after
# the tag), and any other hyphenated suffix such as -rc1 becomes ~rc1
# (before the tag). It is expanded lazily, so only the deb target pays
# for the extra git describe.
NFPM_VERSION ?= v2.47.0
NFPM := dist/tools/nfpm-$(NFPM_VERSION)
DEB_VERSION = $(shell echo '$(VERSION)' | sed -E -e 's/^v//' -e 's/-dirty$$/.dirty/' -e 's/-([0-9]+)-g([0-9a-f]+)/+\1.g\2/' -e 's/-/~/g')
DEB_ARCHES := amd64 arm64

# The package installs the binary in /usr/bin (Debian policy forbids
# /usr/local), so the unit is rendered from the template `install
# --systemd` renders, with that path in place of its @BINARY_PATH@
# placeholder; the grep fails the build if a placeholder survived.
dist/deb/mellomting.service: internal/systemd/mellomting.service.tmpl
	mkdir -p dist/deb
	sed 's#@BINARY_PATH@#/usr/bin/mellomting#g' $< > $@
	@! grep -q '@BINARY_PATH@' $@ || { echo "unrendered placeholder in $@"; exit 1; }
	@grep -q '^ExecStart=/usr/bin/mellomting ' $@ || { echo "ExecStart missing from $@"; exit 1; }

$(NFPM):
	mkdir -p dist/tools
	GOBIN=$(abspath dist/tools) $(GO) install github.com/goreleaser/nfpm/v2/cmd/nfpm@$(NFPM_VERSION)
	mv dist/tools/nfpm $@

.PHONY: deb-version
deb-version: ## print the version make deb gives the packages
	@echo '$(DEB_VERSION)'

.PHONY: deb
deb: $(DEB_ARCHES:%=dist/mellomting-linux-%) dist/deb/mellomting.service $(NFPM) ## build dist/mellomting_<version>_<arch>.deb for linux/amd64 and linux/arm64
	@echo '$(DEB_VERSION)' | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+' || { \
		echo "deb: VERSION '$(VERSION)' is not derived from a release tag (fetch tags, or pass VERSION=X.Y.Z)"; exit 1; }
	@for arch in $(DEB_ARCHES); do \
		cp dist/mellomting-linux-$$arch dist/deb/mellomting && \
		ARCH=$$arch DEB_VERSION=$(DEB_VERSION) $(NFPM) package --config deploy/nfpm.yaml --packager deb --target dist/ || exit 1; \
	done

.PHONY: test
test:
	$(GO) test ./...
	$(GO) test -race ./...

.PHONY: check
check: ## full quality gate (AGENTS.md)
	@test -z "$$(gofmt -l .)" || { echo "gofmt needed on:"; gofmt -l .; exit 1; }
	$(GO) build ./...
	$(GO) vet ./...
	# The journeys sit behind //go:build integration, so `go vet ./...`
	# never compiles them and a stale CLI invocation in one is invisible
	# until the CI integration job runs it on Linux.
	$(GO) vet -tags integration ./integration/
	$(GO) test ./...
	$(GO) test -race ./...
	# staticcheck/govulncheck are run on the primary linux build when
	# installed (AGENTS.md); CI installs both. SA4023 under GOOS=darwin
	# is a known non-issue (landlock.Apply must fail closed off-Linux,
	# see AGENTS.md); scoping to GOOS=linux keeps the gate free of it.
	@if command -v staticcheck >/dev/null 2>&1; then GOOS=linux staticcheck ./...; else echo "staticcheck not installed; skipping (AGENTS.md)"; fi
	@if command -v govulncheck >/dev/null 2>&1; then govulncheck ./...; else echo "govulncheck not installed; skipping (AGENTS.md)"; fi

.PHONY: clean
clean:
	rm -rf bin dist
