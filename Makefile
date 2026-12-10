# llmgw 构建与开发任务入口。
#
# 常用目标：
#   make build       编译当前平台的二进制到 ./llmgw（仅供本地验证与 CI，
#                    服务和命令行请用 make install / make deploy，
#                    否则会多出一套没人更新的旧二进制）
#   make test        跑单元测试
#   make test-race   跑竞态检测
#   make check       提交前的全量检查（格式 + vet + 测试）
#   make dist        交叉编译各平台产物到 dist/（与 goreleaser 命名一致）
#   make install     安装到 ~/.local/bin（命令行与服务用同一个二进制）
#   make deploy      本机部署新版本：安装 + 重启 systemd 用户单元
#
# 版本号注入规则（解决「源码构建得到 0.6.0，与发行版 0.6.1 不一致」）：
#   1. 有 tag 且 HEAD 正好在 tag 上：版本取 tag（去掉 v 前缀）
#   2. 有 tag 但 HEAD 在 tag 之后：版本取 <tag>-<距 tag 提交数>.<commit>
#   3. 没有任何 tag：版本取 0.0.0-dev.<commit>
#   4. 脏工作区（未提交的改动）：版本追加 .dirty
# 显式传入 VERSION=... 可覆盖以上推导。

SHELL := /bin/bash
.DEFAULT_GOAL := help

GO      ?= $(firstword $(wildcard $(HOME)/sdk/go*/go/bin/go) go)
BINARY  ?= llmgw
PKG     ?= ./cmd/llmgw
DIST    ?= dist
# 安装目录。默认装到 ~/.local/bin：命令行（llmgw）与 systemd 服务
# 指向同一个二进制，避免两套版本各自漂移。go env GOBIN 默认是 ~/go/bin，
# 多数人不在 PATH 里，所以不用它。
BINDIR  ?= $(HOME)/.local/bin
# 本机 systemd 用户单元名，make deploy-user 用它重启服务。
UNIT    ?= llmgw.service
# 系统级安装目录与 systemd 单元名，make deploy 用它们。
# 系统级是当前推荐的部署形态：二进制在 /usr/bin，任意用户任意目录都能执行。
SYSDIR  ?= /usr/bin
SYSUNIT ?= llmgw.service
# 构建中间产物目录：系统级安装时 /usr/bin 只有 root 能写，先落到这里再 sudo 安装。
BUILDTMP ?= /tmp

# 版本推导。VERSION 可由外部覆盖（发布流水线会显式传）。
#
# 有 tag：git describe --tags --dirty --always 给出 <tag>-<提交数>.<commit> 或 <tag>-dirty。
# 无 tag：--always 只给短哈希，需要自己拼成 0.0.0-dev.<commit>。
GIT_DESCRIBE := $(shell git describe --tags --dirty --always 2>/dev/null)
ifeq ($(strip $(GIT_DESCRIBE)),)
VERSION := 0.0.0-dev.$(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
else ifeq ($(shell git tag --points-at HEAD 2>/dev/null),)
# 没有 tag 指向 HEAD：git describe 的输出已是 <tag>-<n>.<hash> 或纯 <hash>，
# 纯哈希的情况补上 0.0.0-dev 前缀，便于与正式版本区分。
VERSION := $(if $(findstring -,$(GIT_DESCRIBE)),$(GIT_DESCRIBE),0.0.0-dev.$(GIT_DESCRIBE))
else
VERSION := $(GIT_DESCRIBE)
endif
VERSION := $(patsubst v%,%,$(VERSION))

# 构建时间用 UTC，格式与 goreleaser 的 .Date 对齐。
BUILD_TIME ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

LDFLAGS := -s -w \
	-X main.version=$(VERSION) \
	-X main.buildTime=$(BUILD_TIME)

# 纯 Go（modernc.org/sqlite 无 CGO），静态交叉编译。
export CGO_ENABLED := 0

.PHONY: help
help: ## 显示本帮助
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) \
		| awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}'

.PHONY: build
build: ## 编译当前平台的二进制到 ./llmgw
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) $(PKG)
	@echo "已构建 $(BINARY) （版本 $(VERSION)）"

.PHONY: install
install: ## 安装到 BINDIR（默认 ~/.local/bin，仅本地调试用）
	@mkdir -p $(BINDIR)
	@# 先构建到 .new 再 rename：直接覆盖正在运行的二进制会 ETXTBSY 失败，
	@# rename 是原子的，替换瞬间老进程仍能跑完，新请求由新进程接手。
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BINDIR)/$(BINARY).new $(PKG)
	@mv -f $(BINDIR)/$(BINARY).new $(BINDIR)/$(BINARY)
	@echo "已安装到 $(BINDIR)/$(BINARY) （版本 $(VERSION)）"

.PHONY: install-system
install-system: ## 系统级安装到 SYSDIR（默认 /usr/bin），需要 sudo
	@# 先构建到临时目录：/usr/bin 只有 root 能写，直接输出过去会 permission denied。
	@# 服务与命令行指向同一个二进制，避免出现两套版本各自漂移。
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BUILDTMP)/$(BINARY).new $(PKG)
	sudo install -m 0755 -o root -g root $(BUILDTMP)/$(BINARY).new $(SYSDIR)/$(BINARY)
	@rm -f $(BUILDTMP)/$(BINARY).new
	@echo "已安装到 $(SYSDIR)/$(BINARY) （版本 $(VERSION)）"

.PHONY: deploy
deploy: install-system ## 系统级部署新版本：装到 /usr/bin 并重启 systemd 服务
	sudo systemctl restart $(SYSUNIT)
	@sleep 1
	@sudo systemctl is-active $(SYSUNIT) && echo "已重启 $(SYSUNIT)"
	@$(SYSDIR)/$(BINARY) version

.PHONY: deploy-user
deploy-user: install ## 旧的用户级部署：装到 ~/.local/bin 并重启用户单元
	@systemctl --user daemon-reload
	@systemctl --user restart $(UNIT)
	@sleep 1
	@systemctl --user is-active $(UNIT) && echo "已重启 $(UNIT)"
	@$(BINDIR)/$(BINARY) version

.PHONY: test
test: ## 跑单元测试
	$(GO) test ./...

.PHONY: test-race
test-race: ## 跑竞态检测
	$(GO) test -race ./...

.PHONY: cover
cover: ## 跑测试并输出覆盖率
	$(GO) test ./... -cover

.PHONY: fmt
fmt: ## 格式化代码
	$(GO) fmt ./...

.PHONY: fmt-check
fmt-check: ## 检查格式，不通过则退出码非 0（CI 用）
	@unformatted="$$(gofmt -l . | grep -v '^vendor/' || true)"
	@if [ -n "$$unformatted" ]; then \
		echo "以下文件未格式化："; echo "$$unformatted"; exit 1; \
	fi
	@echo "格式检查通过"

.PHONY: vet
vet: ## 静态检查
	$(GO) vet ./...

.PHONY: check
check: fmt-check vet test ## 提交前全量检查（格式 + vet + 测试）

.PHONY: ci
ci: fmt-check vet test-race ## 与 CI 流水线一致的检查（额外含竞态检测）

.PHONY: dist
dist: ## 交叉编译各平台产物到 dist/
	@scripts/build-dist.sh "$(VERSION)"

.PHONY: clean
clean: ## 清理构建产物
	rm -rf $(DIST) $(BINARY) $(BINARY).exe
	$(GO) clean -testcache

.PHONY: version
version: ## 显示当前推导出的版本号
	@echo "VERSION=$(VERSION)"
	@echo "BUILD_TIME=$(BUILD_TIME)"
