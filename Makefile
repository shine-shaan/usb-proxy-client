BINARY_NAME := usb-proxy-client
DIST_DIR    := build_output
VERSION     := $(shell git describe --tags --dirty --always 2>/dev/null || echo "dev")
BUILDER     := $(shell git config user.email || git config user.name)
DATE        := $(shell date -u '+%Y-%m-%d %H:%M:%S UTC')
LDFLAGS     := -ldflags="-s -w -X 'main.Version=$(VERSION)' -X 'main.Builder=$(BUILDER)' -X 'main.BuildDate=$(DATE)'"

# 빌드할 OS/ARCH 조합 목록
PLATFORMS := \
	linux/amd64 \
	linux/arm64 \
	darwin/amd64 \
	darwin/arm64 \
	windows/amd64

# 플랫폼별 타겟 이름 생성 (예: build-linux-amd64)
TARGETS := $(addprefix build-,$(subst /,-,$(PLATFORMS)))

.PHONY: build-all clean $(TARGETS)

# 모든 플랫폼 동시 빌드
build-all: $(TARGETS)

# 각 플랫폼별 빌드 규칙 동적 생성 (Windows는 자동으로 .exe 확장자 추가)
define BUILD_RULE
build-$(1)-$(2):
	@mkdir -p $(DIST_DIR)
	@echo "Building $(1)/$(2)..."
	CGO_ENABLED=0 GOOS=$(1) GOARCH=$(2) go build $(LDFLAGS) \
		-o $(DIST_DIR)/$(BINARY_NAME)-$(1)-$(2)$(if $(filter windows,$(1)),.exe,) .
endef

$(foreach p,$(PLATFORMS),$(eval $(call BUILD_RULE,$(word 1,$(subst /, ,$(p))),$(word 2,$(subst /, ,$(p))))))

clean:
	rm -rf $(DIST_DIR)
