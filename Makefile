GOOS ?= $(shell go env GOOS)
GOARCH ?= $(shell go env GOARCH)
SPIDERMONKEY_VERSION ?= v159.0-aistudio2api.7
SPIDERMONKEY_DIR := $(CURDIR)/spidermonkey
LIBWEBP_VERSION ?= v1.6.0-aistudio2api.1
LIBWEBP_DIR := $(CURDIR)/libwebp
ifeq ($(GOOS),darwin)
  EXT := .dylib
  SM_PLATFORM := $(GOOS)-$(GOARCH)
  EXTLDFLAGS := -Wl,-exported_symbols_list,$(CURDIR)/cmd/aistudio2api-plugin/exports_darwin.txt -Wl,-dead_strip
else ifeq ($(GOOS),windows)
  EXT := .dll
  SM_PLATFORM := $(GOOS)-$(GOARCH)
  EXTLDFLAGS := -Wl,--exclude-all-symbols -Wl,--exclude-libs,ALL -Wl,$(CURDIR)/cmd/aistudio2api-plugin/exports_windows.def -Wl,--gc-sections
else
  EXT := .so
  EXTLDFLAGS := -Wl,--version-script=$(CURDIR)/cmd/aistudio2api-plugin/exports_linux.map -Wl,--gc-sections
  ifeq ($(GOARCH),amd64)
    ifeq ($(LINUX_GLIBC),2.28)
      SM_PLATFORM := linux-amd64-glibc228
    else
      SM_PLATFORM := linux-amd64-gnu
    endif
  else ifeq ($(GOARCH),arm64)
    SM_PLATFORM := linux-arm64-glibc228
  else
    SM_PLATFORM := $(GOOS)-$(GOARCH)
  endif
endif

ifneq (,$(filter windows-arm64 linux-amd64-glibc228 linux-arm64-glibc228,$(SM_PLATFORM)))
  SM_URL := https://github.com/jianli9158/cpa-plugin-aistudio2api/releases/download/deps-v1/spidermonkey-$(SPIDERMONKEY_VERSION)-$(SM_PLATFORM).tar.gz
  WEBP_URL := https://github.com/jianli9158/cpa-plugin-aistudio2api/releases/download/deps-v1/libwebp-$(LIBWEBP_VERSION)-$(SM_PLATFORM).tar.gz
else
  SM_URL := https://github.com/Mag1cFall/firefox/releases/download/$(SPIDERMONKEY_VERSION)/spidermonkey-$(SPIDERMONKEY_VERSION)-$(SM_PLATFORM).tar.gz
  WEBP_URL := https://github.com/Mag1cFall/libwebp/releases/download/$(LIBWEBP_VERSION)/libwebp-$(LIBWEBP_VERSION)-$(SM_PLATFORM).tar.gz
endif
OUT_DIR := dist/plugins/$(GOOS)/$(GOARCH)
OUT_FILE := $(OUT_DIR)/aistudio2api$(EXT)

.PHONY: all spidermonkey build test install clean

all: build

spidermonkey:
	@if [ ! -d "$(SPIDERMONKEY_DIR)/lib" ] || [ "$$(cat "$(SPIDERMONKEY_DIR)/.version" 2>/dev/null)" != "$(SPIDERMONKEY_VERSION)" ]; then \
		tmp_dir="$(SPIDERMONKEY_DIR).tmp"; \
		tmp_tgz="$(SPIDERMONKEY_DIR).tar.gz"; \
		rm -rf "$$tmp_dir" "$$tmp_tgz" && mkdir -p "$$tmp_dir" && \
		curl -fsSL --retry 3 -o "$$tmp_tgz" "$(SM_URL)" && \
		tar -xzf "$$tmp_tgz" -C "$$tmp_dir" && \
		rm -f "$$tmp_tgz" && \
		printf '%s\n' "$(SPIDERMONKEY_VERSION)" > "$$tmp_dir/.version" && \
		rm -rf "$(SPIDERMONKEY_DIR)" && mv "$$tmp_dir" "$(SPIDERMONKEY_DIR)"; \
	fi
	@if [ ! -d "$(LIBWEBP_DIR)/lib" ] || [ "$$(cat "$(LIBWEBP_DIR)/.version" 2>/dev/null)" != "$(LIBWEBP_VERSION)" ]; then \
		tmp_dir="$(LIBWEBP_DIR).tmp"; \
		tmp_tgz="$(LIBWEBP_DIR).tar.gz"; \
		rm -rf "$$tmp_dir" "$$tmp_tgz" && mkdir -p "$$tmp_dir" && \
		curl -fsSL --retry 3 -o "$$tmp_tgz" "$(WEBP_URL)" && \
		tar -xzf "$$tmp_tgz" -C "$$tmp_dir" && \
		rm -f "$$tmp_tgz" && \
		printf '%s\n' "$(LIBWEBP_VERSION)" > "$$tmp_dir/.version" && \
		rm -rf "$(LIBWEBP_DIR)" && mv "$$tmp_dir" "$(LIBWEBP_DIR)"; \
	fi

build: spidermonkey
	mkdir -p $(OUT_DIR)
	CGO_ENABLED=1 \
	CGO_CPPFLAGS="-I$(SPIDERMONKEY_DIR)/include -I$(LIBWEBP_DIR)/include" \
	CGO_LDFLAGS="-L$(SPIDERMONKEY_DIR)/lib -L$(LIBWEBP_DIR)/lib" \
	go build -trimpath -ldflags="-s -w $(if $(EXTLDFLAGS),-extldflags '$(EXTLDFLAGS)')" -buildmode=c-shared -o $(OUT_FILE) ./cmd/aistudio2api-plugin

test: spidermonkey
	export CGO_ENABLED=1 \
		CGO_CPPFLAGS="-I$(SPIDERMONKEY_DIR)/include -I$(LIBWEBP_DIR)/include" \
		CGO_LDFLAGS="-L$(SPIDERMONKEY_DIR)/lib -L$(LIBWEBP_DIR)/lib" && \
	go vet ./... && \
	go test ./internal/aistudio ./internal/api ./internal/app ./internal/base64simd ./internal/camoufoxnative ./internal/config ./internal/cpa ./internal/i18n ./internal/imagecodec/... ./internal/jsonscan ./internal/proxydial ./internal/resample ./internal/waa/...

INSTALL_DIR ?= $(HOME)/Library/Application Support/com.cpa.gui/cpa-core/plugins/$(GOOS)/$(GOARCH)
install: build
	mkdir -p "$(INSTALL_DIR)"
	cp -f $(OUT_FILE) "$(INSTALL_DIR)/aistudio2api$(EXT)"
clean:
	rm -rf dist
