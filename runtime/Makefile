.PHONY: build agent runtime windows linux mac all release clean FORCE

# Guest outputs as real targets; phony `agent` depends on both (parallel when make uses -j).
GUEST_ARM64 := embed/guest_agent_linux_arm64
GUEST_AMD64 := embed/guest_agent_linux_amd64
GUEST_ARM64_ZST := embed/guest_agent_linux_arm64.zst
GUEST_AMD64_ZST := embed/guest_agent_linux_amd64.zst
# Without prerequisites, embed/guest_agent_* would never rebuild after the first build.
GUEST_AGENT_DEPS := $(wildcard guest-agent/*.go) guest-agent/go.mod guest-agent/go.sum \
	$(wildcard api/agent/v1/*.go) $(wildcard pkg/portutil/*.go)
GUEST_COMPRESS_DEPS := cmd/embedcompress/main.go go.mod go.sum

GOOS := $(shell go env GOOS)
GOARCH := $(shell go env GOARCH)
HOST_GOOS := $(shell go env GOHOSTOS)
HOST_GOARCH := $(shell go env GOHOSTARCH)
RUNTIME_BIN := runtime_$(GOOS)_$(GOARCH)
ifeq ($(GOOS),windows)
RUNTIME_BIN := $(RUNTIME_BIN).exe
endif

LDFLAGS := -ldflags="-s -w"
TRIMPATH := -trimpath
RUNTIME_GO_BUILD ?= go build
AGENT_GO_BUILD ?= go build

# Parallel job count for `make build` / `make all` (override: make PARALLEL_JOBS=8)
PARALLEL_JOBS ?= $(shell getconf _NPROCESSORS_ONLN 2>/dev/null || sysctl -n hw.ncpu 2>/dev/null || echo 4)

# Cross-compiled outputs (real targets for incremental + parallel builds)
RUNTIME_WIN := runtime_windows_amd64.exe
ALL_CROSS_RUNTIMES := $(RUNTIME_WIN) runtime_linux_amd64 runtime_linux_arm64 runtime_darwin_amd64 runtime_darwin_arm64

# Local build: embed guest_agent + runtime_<os>_<arch> (nested make runs guest + runtime in parallel)
build:
	@echo "build: guest_agent + runtime ($(GOOS)/$(GOARCH), parallel $(PARALLEL_JOBS))"
	@$(MAKE) -s -f $(firstword $(MAKEFILE_LIST)) -j$(PARALLEL_JOBS) agent runtime
	@echo "Build complete: $(RUNTIME_BIN), guest agents under embed/"

# All platforms: after guest agents, cross-compile all runtimes (parallelism PARALLEL_JOBS)
all:
	@echo "all: cross-compile all runtimes (parallel $(PARALLEL_JOBS))"
	@$(MAKE) -s -f $(firstword $(MAKEFILE_LIST)) -j$(PARALLEL_JOBS) $(ALL_CROSS_RUNTIMES)
	@echo "Build complete: all cross-compiled runtimes ($(PARALLEL_JOBS) parallel jobs)."
	@echo "  artifacts:"
	@ls -lh $(ALL_CROSS_RUNTIMES)

# All platforms + UPX
release: all
	@echo "release: UPX compress (failures ignored)"
	@upx --best --lzma runtime_linux_amd64 runtime_linux_arm64 runtime_windows_amd64.exe 2>/dev/null || true
	@upx --best --lzma runtime_darwin_amd64 runtime_darwin_arm64 2>/dev/null || echo "  (skipped UPX on darwin if unavailable)"
	@echo "  artifacts:"
	@ls -lh runtime_*

$(RUNTIME_WIN): agent
	@echo "  cross-compile windows/amd64 -> $@"
	@CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(RUNTIME_GO_BUILD) $(LDFLAGS) $(TRIMPATH) -o $@ ./cmd/runtime

runtime_linux_amd64: agent
	@echo "  cross-compile linux/amd64 -> $@"
	@CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(RUNTIME_GO_BUILD) $(LDFLAGS) $(TRIMPATH) -o $@ ./cmd/runtime

runtime_linux_arm64: agent
	@echo "  cross-compile linux/arm64 -> $@"
	@CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(RUNTIME_GO_BUILD) $(LDFLAGS) $(TRIMPATH) -o $@ ./cmd/runtime

runtime_darwin_amd64: agent
	@echo "  cross-compile darwin/amd64 -> $@"
	@CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 $(RUNTIME_GO_BUILD) $(LDFLAGS) $(TRIMPATH) -o $@ ./cmd/runtime

runtime_darwin_arm64: agent
	@echo "  cross-compile darwin/arm64 -> $@"
	@CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(RUNTIME_GO_BUILD) $(LDFLAGS) $(TRIMPATH) -o $@ ./cmd/runtime

# Single-platform targets (linux/mac use -j2 for both archs)
windows:
	@echo "windows: runtime (windows/amd64)"
	@$(MAKE) -s -f $(firstword $(MAKEFILE_LIST)) $(RUNTIME_WIN)

linux:
	@echo "linux: runtime (linux/amd64 + arm64, parallel 2)"
	@$(MAKE) -s -f $(firstword $(MAKEFILE_LIST)) -j2 runtime_linux_amd64 runtime_linux_arm64

mac:
	@echo "mac: runtime (darwin/amd64 + arm64, parallel 2)"
	@$(MAKE) -s -f $(firstword $(MAKEFILE_LIST)) -j2 runtime_darwin_amd64 runtime_darwin_arm64

$(GUEST_ARM64): $(GUEST_AGENT_DEPS)
	@echo "  guest_agent linux/arm64 -> $(GUEST_ARM64)"
	@cd guest-agent && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(AGENT_GO_BUILD) $(LDFLAGS) $(TRIMPATH) -o ../$(GUEST_ARM64) .

$(GUEST_AMD64): $(GUEST_AGENT_DEPS)
	@echo "  guest_agent linux/amd64 -> $(GUEST_AMD64)"
	@cd guest-agent && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(AGENT_GO_BUILD) $(LDFLAGS) $(TRIMPATH) -o ../$(GUEST_AMD64) .

$(GUEST_ARM64_ZST): $(GUEST_ARM64) $(GUEST_COMPRESS_DEPS) FORCE
	@echo "  zstd guest_agent linux/arm64 -> $(GUEST_ARM64_ZST)"
	@GOOS=$(HOST_GOOS) GOARCH=$(HOST_GOARCH) CGO_ENABLED=0 go run ./cmd/embedcompress -input $(GUEST_ARM64) -output $(GUEST_ARM64_ZST)

$(GUEST_AMD64_ZST): $(GUEST_AMD64) $(GUEST_COMPRESS_DEPS) FORCE
	@echo "  zstd guest_agent linux/amd64 -> $(GUEST_AMD64_ZST)"
	@GOOS=$(HOST_GOOS) GOARCH=$(HOST_GOARCH) CGO_ENABLED=0 go run ./cmd/embedcompress -input $(GUEST_AMD64) -output $(GUEST_AMD64_ZST)

agent: $(GUEST_ARM64_ZST) $(GUEST_AMD64_ZST)

runtime: agent
	@echo "  runtime $(GOOS)/$(GOARCH) -> $(RUNTIME_BIN)"
	@CGO_ENABLED=0 $(RUNTIME_GO_BUILD) $(LDFLAGS) $(TRIMPATH) -o $(RUNTIME_BIN) ./cmd/runtime

clean:
	@echo "clean: remove generated runtime and guest_agent binaries"
	@rm -f runtime runtime_* runtime*.exe embed/guest_agent_*
