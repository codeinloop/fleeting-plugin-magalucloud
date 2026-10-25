.DEFAULT_GOAL := build

NAME      := fleeting-plugin-magalucloud
OUT_PATH  ?= out
DIST_PATH ?= dist
OS_ARCHS  ?= linux/amd64 linux/arm64
GOLANGCI_LINT_VERSION := v2.12.2

export CGO_ENABLED ?= 0

VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
REVISION  ?= $(shell git rev-parse --short=8 HEAD 2>/dev/null || echo unknown)
REFERENCE ?= $(shell git describe --tags --exact-match 2>/dev/null || git rev-parse --abbrev-ref HEAD 2>/dev/null || echo unknown)
BUILT     ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
PKG       := gitlab.com/codeinloop/fleeting-plugin-magalucloud

GO_LDFLAGS ?= -s -w \
	-X $(PKG).NAME=$(NAME) \
	-X $(PKG).VERSION=$(VERSION) \
	-X $(PKG).REVISION=$(REVISION) \
	-X $(PKG).BUILT=$(BUILT) \
	-X $(PKG).REFERENCE=$(REFERENCE)

TARGETS := $(foreach OSARCH,$(OS_ARCHS),$(OUT_PATH)/$(NAME)-$(subst /,-,$(OSARCH)))

# Build every platform in OS_ARCHS, or a single one with
# `make out/fleeting-plugin-magalucloud-linux-arm64`.
.PHONY: build
build: $(TARGETS)

# The platform comes from the target name: <out>/<name>-<os>-<arch>.
$(OUT_PATH)/$(NAME)-%: FORCE
	@mkdir -p $(OUT_PATH)
	GOOS=$(firstword $(subst -, ,$*)) GOARCH=$(lastword $(subst -, ,$*)) \
		go build -trimpath -ldflags "$(GO_LDFLAGS)" -o $@ ./cmd/$(NAME)

.PHONY: FORCE
FORCE:

# Lay the binaries out as fleeting-artifact expects: dist/<os>/<arch>/plugin.
# Run after `make build`; it never rebuilds and never publishes.
.PHONY: dist
dist:
	@for osarch in $(OS_ARCHS); do \
		os=$${osarch%/*}; arch=$${osarch#*/}; \
		src="$(OUT_PATH)/$(NAME)-$$os-$$arch"; \
		if [ ! -f "$$src" ]; then echo "missing $$src (run make build first)" >&2; exit 1; fi; \
		mkdir -p "$(DIST_PATH)/$$os/$$arch"; \
		cp "$$src" "$(DIST_PATH)/$$os/$$arch/plugin"; \
		chmod 0755 "$(DIST_PATH)/$$os/$$arch/plugin"; \
	done

.PHONY: print-version
print-version:
	@echo $(VERSION)

.PHONY: vet
vet:
	go vet ./...

.PHONY: test
test:
	go test -count=1 ./...

.PHONY: lint
lint:
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run ./...

.PHONY: clean
clean:
	rm -rf $(OUT_PATH) $(DIST_PATH) coverage.txt coverage.xml
