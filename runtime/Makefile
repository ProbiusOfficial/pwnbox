.DEFAULT_GOAL := build

GO ?= go
UPX ?= upx
RUNTIME_GO_BUILD ?= $(GO) build
AGENT_GO_BUILD ?= $(GO) build

GOOS := $(shell $(GO) env GOOS)
GOARCH := $(shell $(GO) env GOARCH)
HOST_GOOS := $(shell $(GO) env GOHOSTOS)
HOST_GOARCH := $(shell $(GO) env GOHOSTARCH)

ifeq ($(GOOS),windows)
NATIVE_RUNTIME := runtime_$(GOOS)_$(GOARCH).exe
else
NATIVE_RUNTIME := runtime_$(GOOS)_$(GOARCH)
endif

WINDOWS_RUNTIMES := runtime_windows_amd64.exe runtime_windows_arm64.exe
LINUX_RUNTIMES := runtime_linux_amd64 runtime_linux_arm64
DARWIN_RUNTIMES := runtime_darwin_amd64 runtime_darwin_arm64
ALL_RUNTIMES := $(WINDOWS_RUNTIMES) $(LINUX_RUNTIMES) $(DARWIN_RUNTIMES)

GUEST_AMD64 := embed/guest_agent_linux_amd64
GUEST_ARM64 := embed/guest_agent_linux_arm64
GUEST_BINS := $(GUEST_AMD64) $(GUEST_ARM64)
GUEST_AMD64_ZST := $(GUEST_AMD64).zst
GUEST_ARM64_ZST := $(GUEST_ARM64).zst
GUEST_ZSTS := $(GUEST_AMD64_ZST) $(GUEST_ARM64_ZST)

BUILD_FLAGS := -mod=readonly -buildvcs=false -ldflags="-s -w" -trimpath
GUEST_AGENT_DEPS := $(wildcard guest-agent/*.go) guest-agent/go.mod guest-agent/go.sum \
	$(wildcard api/agent/v1/*.go) go.mod go.sum Makefile
EMBEDCOMPRESS_DEPS := cmd/embedcompress/main.go go.mod go.sum Makefile
RUNTIME_DEPS := $(wildcard cmd/runtime/*.go) $(wildcard embed/*.go) \
	$(wildcard api/agent/v1/*.go) $(wildcard pkg/*/*.go) $(wildcard pkg/*/*/*.go) \
	go.mod go.sum Makefile $(GUEST_ZSTS)

.PHONY: build agent runtime windows linux mac all release clean distclean

build: runtime
	@echo "Build complete: $(NATIVE_RUNTIME); guest agents under embed/"

agent: $(GUEST_ZSTS)
	@echo "Guest agents ready: $(GUEST_ZSTS)"

runtime: $(NATIVE_RUNTIME)
	@echo "Runtime ready: $(NATIVE_RUNTIME)"

windows: $(WINDOWS_RUNTIMES)
	@echo "Windows runtimes ready: $(WINDOWS_RUNTIMES)"

linux: $(LINUX_RUNTIMES)
	@echo "Linux runtimes ready: $(LINUX_RUNTIMES)"

mac: $(DARWIN_RUNTIMES)
	@echo "macOS runtimes ready: $(DARWIN_RUNTIMES)"

all: $(ALL_RUNTIMES)
	@echo "All runtimes ready: $(ALL_RUNTIMES)"

release: all
	@echo "Compressing release runtimes with UPX (unsupported formats are skipped)"
	@command -v "$(UPX)" >/dev/null 2>&1 || { echo "UPX not found; keeping stripped Go binaries"; exit 0; }
	@set -eu; for file in $(ALL_RUNTIMES); do \
		output=$$("$(UPX)" --best --lzma "$$file" 2>&1) && { printf '%s\n' "$$output"; continue; }; \
		status=$$?; printf '%s\n' "$$output"; \
		case "$$output" in *AlreadyPackedException*|*CantPackException*|*"not supported"*|*"Not supported"*|*"not yet supported"*) ;; \
			*) exit $$status ;; esac; \
	done

runtime_windows_amd64.exe: $(RUNTIME_DEPS)
	@echo "  runtime windows/amd64 -> $@"
	@rm -f "$@.tmp"
	@CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(RUNTIME_GO_BUILD) $(BUILD_FLAGS) -o "$@.tmp" ./cmd/runtime
	@mv -f "$@.tmp" "$@"

runtime_windows_arm64.exe: $(RUNTIME_DEPS)
	@echo "  runtime windows/arm64 -> $@"
	@rm -f "$@.tmp"
	@CGO_ENABLED=0 GOOS=windows GOARCH=arm64 $(RUNTIME_GO_BUILD) $(BUILD_FLAGS) -o "$@.tmp" ./cmd/runtime
	@mv -f "$@.tmp" "$@"

runtime_linux_amd64: $(RUNTIME_DEPS)
	@echo "  runtime linux/amd64 -> $@"
	@rm -f "$@.tmp"
	@CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(RUNTIME_GO_BUILD) $(BUILD_FLAGS) -o "$@.tmp" ./cmd/runtime
	@mv -f "$@.tmp" "$@"

runtime_linux_arm64: $(RUNTIME_DEPS)
	@echo "  runtime linux/arm64 -> $@"
	@rm -f "$@.tmp"
	@CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(RUNTIME_GO_BUILD) $(BUILD_FLAGS) -o "$@.tmp" ./cmd/runtime
	@mv -f "$@.tmp" "$@"

runtime_darwin_amd64: $(RUNTIME_DEPS)
	@echo "  runtime darwin/amd64 -> $@"
	@rm -f "$@.tmp"
	@CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 $(RUNTIME_GO_BUILD) $(BUILD_FLAGS) -o "$@.tmp" ./cmd/runtime
	@mv -f "$@.tmp" "$@"

runtime_darwin_arm64: $(RUNTIME_DEPS)
	@echo "  runtime darwin/arm64 -> $@"
	@rm -f "$@.tmp"
	@CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(RUNTIME_GO_BUILD) $(BUILD_FLAGS) -o "$@.tmp" ./cmd/runtime
	@mv -f "$@.tmp" "$@"

$(GUEST_BINS): embed/guest_agent_linux_%: $(GUEST_AGENT_DEPS)
	@echo "  guest-agent linux/$* -> $@"
	@rm -f "$@.tmp"
	@cd guest-agent && CGO_ENABLED=0 GOOS=linux GOARCH=$* $(AGENT_GO_BUILD) $(BUILD_FLAGS) -o "../$@.tmp" .
	@mv -f "$@.tmp" "$@"

$(GUEST_ZSTS): embed/guest_agent_linux_%.zst: embed/guest_agent_linux_% $(EMBEDCOMPRESS_DEPS)
	@echo "  zstd guest-agent linux/$* -> $@"
	@rm -f "$@.tmp"
	@GOOS=$(HOST_GOOS) GOARCH=$(HOST_GOARCH) CGO_ENABLED=0 \
		$(GO) run ./cmd/embedcompress -input "$<" -output "$@.tmp"
	@mv -f "$@.tmp" "$@"

clean:
	@echo "clean: remove generated binaries (tracked .zst files are kept)"
	@rm -f runtime runtime.exe $(ALL_RUNTIMES) $(GUEST_BINS) \
		$(addsuffix .tmp,$(ALL_RUNTIMES) $(GUEST_BINS) $(GUEST_ZSTS))

distclean: clean
	@echo "distclean: remove tracked compressed guest-agent assets"
	@rm -f $(GUEST_ZSTS)
