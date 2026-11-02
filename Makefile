# Makefile — leap-gateway dev / deploy targets.
#
# Quick reference:
#   make help              # list targets
#   make setup-ssh         # 一次性：推公钥 + NOPASSWD sudo（先跑这个！）
#   make test              # go vet + go test
#   make ui                # 构建 Web 控制台（web/ → internal/api/ui/）
#   make deploy-92         # binary-only deploy to 92 (~10s)
#   make deploy-yaml       # 仅推 gateway.yaml（不换二进制）
#   make redeploy-92       # ★ 全量重装到 92（先拉 92 的 yaml + stage + install）
#   make redeploy-full NODE=<user>@<host>  # 同上，自定义节点
#   make status            # /api/status
#   make health            # /api/proxies/active
#   make nodes             # /api/nodes/health
#   make logs              # tail leap-gateway 日志
#   make ssh               # ssh 进节点
#
# 首次使用：
#   make setup-ssh NODE=<user>@<host>

# 92 is the only live node — 89 was decommissioned 2026-08-31.
# Node identity is operator-specific, so it lives in local.mk (gitignored):
#   LEAP_NODE ?= <user>@<host>
# A bare `make deploy-fast` / `make status` therefore targets production;
# override with NODE=<user>@<host> for any other host.
-include local.mk
NODE        ?= $(LEAP_NODE)
NODE_92     := $(NODE)
NODE_USER   := $(word 1,$(subst @, ,$(NODE)))
NODE_HOST   := $(word 2,$(subst @, ,$(NODE)))
LEAP_API    ?= https://$(NODE_HOST):18080
# The API is HTTPS on a self-signed cert, so curl checks the key's pin
# instead of a CA chain (-k skips the chain check; --pinnedpubkey is the
# check, enforced before any request is sent). The pin is read over SSH —
# the one authenticated channel to the node — unless local.mk sets it:
#   LEAP_TLS_PIN = sha256//...     (get it with `make tls-pin`)
# Setting it saves one SSH round trip per command. Recursive `=`, so the
# SSH call only runs for targets that actually use it.
LEAP_TLS_PIN ?= $(shell $(SSH) "sudo -n bash -c '/usr/local/bin/leap-gateway --config /etc/leap/gateway.yaml --print-tls-pin'" 2>/dev/null)
# An empty pin must fail the handshake, not disable pinning: substitute a
# pin no key can match.
LEAP_CURL    = curl -s --max-time 5 -k --pinnedpubkey "$(or $(LEAP_TLS_PIN),sha256//no-pin-available)"
# Bearer token for the control-plane API. Empty → no Authorization header,
# correct only while the node has no token. Set it in local.mk — ideally
# read from a 0600 file outside this repo, since the repo directory may be
# cloud-synced (see local.mk.example) — or export it in your shell.
LEAP_TOKEN  ?=
LEAP_AUTH   := $(if $(LEAP_TOKEN),-H "Authorization: Bearer $(LEAP_TOKEN)",)
# Exported so deploy.sh / redeploy-full.sh see it: they read LEAP_TOKEN from
# the environment, and make does not pass its variables down otherwise —
# with a token on the node, redeploy's post-install check would get 401.
# Via the environment, not argv: recipe lines (and `make -n`) never show it.
export LEAP_TOKEN
GATEWAY_YAML?= ./gateway.yaml
GOOS        ?= linux
GOARCH      ?= amd64
VERSION     := $(shell git describe --tags --always --dirty 2>/dev/null || git rev-parse --short HEAD)
LDFLAGS     := -s -w -X main.Version=$(VERSION)

SSH_OPTS    := -o StrictHostKeyChecking=no -o ConnectTimeout=8 -o BatchMode=yes
SSH         := ssh $(SSH_OPTS) $(NODE)
SCP         := scp $(SSH_OPTS)

.DEFAULT_GOAL := help

.PHONY: help
help:  ## 列出所有 target
	@awk 'BEGIN{FS=":.*##"} /^[a-zA-Z0-9_-]+:.*##/ {printf "  \033[36m%-22s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

# ---------------------------------------------------------------------------
# Build
# ---------------------------------------------------------------------------

.PHONY: build
build:  ## 本地构建 (macOS dev)
	go build -o build/leap-gateway ./cmd/gateway

.PHONY: build-linux
build-linux:  ## 交叉编译 linux/amd64（部署用）
	@mkdir -p build
	GOOS=$(GOOS) GOARCH=$(GOARCH) CGO_ENABLED=0 go build \
	  -ldflags='$(LDFLAGS)' \
	  -o build/leap-gateway-linux-amd64 ./cmd/gateway
	@echo "  built build/leap-gateway-linux-amd64  version=$(VERSION)"

.PHONY: ui
ui:  ## 构建 Web 控制台：web/ → internal/api/ui/（需 Node 20.19+；产物要一起提交）
	cd web && npm ci && npm run build

.PHONY: ui-mock
ui-mock:  ## 本地起控制台 + mock 数据，不需要节点  http://localhost:5173/
	cd web && npm ci && npm run mock

.PHONY: test
test:  ## go vet + go test ./... + scripts/ tests
	go vet ./...
	go test ./...
	python3 -B scripts/test_leaptls.py
	/bin/bash scripts/test_redeploy.sh

.PHONY: stage
stage:  ## 打全量部署 tarball (build/leap-stage.tgz)
	./scripts/stage.sh

# ---------------------------------------------------------------------------
# Deploy
# ---------------------------------------------------------------------------

.PHONY: deploy-fast
deploy-fast: build-linux  ## ⚡ 热替换二进制 + 重启 (~10s)  NODE=<user>@<host>
	@test -n "$(NODE_HOST)" || { echo "NODE is unset: cp local.mk.example local.mk && set LEAP_NODE=<user>@<host>" >&2; exit 1; }
	REMOTE_USER=$(NODE_USER) scripts/deploy.sh --skip-build $(NODE_HOST)

.PHONY: deploy-92
deploy-92: build-linux  ## deploy to the production node (NODE from local.mk)
	@test -n "$(NODE_HOST)" || { echo "NODE is unset: cp local.mk.example local.mk && set LEAP_NODE=<user>@<host>" >&2; exit 1; }
	REMOTE_USER=$(NODE_USER) scripts/deploy.sh --skip-build $(NODE_HOST)

.PHONY: deploy-yaml
deploy-yaml:  ## 仅推 gateway.yaml + 重启  GATEWAY_YAML=./path/to/yaml
	@test -f $(GATEWAY_YAML) || (echo "GATEWAY_YAML not found: $(GATEWAY_YAML)" && exit 1)
	$(SCP) $(GATEWAY_YAML) $(NODE):/tmp/gateway.yaml.new
	$(SSH) 'sudo install -m0640 /tmp/gateway.yaml.new /etc/leap/gateway.yaml && \
	  sudo systemctl restart leap-gateway && rm -f /tmp/gateway.yaml.new && \
	  sleep 1 && sudo journalctl -u leap-gateway -n 5 --no-pager'

.PHONY: redeploy-full
redeploy-full:  ## ★ 安全全量重装：先拉节点 yaml，再 stage+install+verify  NODE=<user>@<host>
	REMOTE_USER=$(NODE_USER) ./scripts/redeploy-full.sh $(NODE_HOST)

.PHONY: redeploy-92
redeploy-92:  ## redeploy-full to the production node (NODE from local.mk)
	@test -n "$(NODE_HOST)" || { echo "NODE is unset: cp local.mk.example local.mk && set LEAP_NODE=<user>@<host>" >&2; exit 1; }
	REMOTE_USER=$(NODE_USER) ./scripts/redeploy-full.sh $(NODE_HOST)

.PHONY: deploy-full-LOCAL-YAML
deploy-full-LOCAL-YAML: stage  ## ⚠️ 全量重装，使用本地 ./gateway.yaml（容易踩雷；优先用 redeploy-full）
	$(SCP) build/leap-stage.tgz $(NODE):/tmp/
	$(SSH) 'cd /tmp && rm -rf leap-stage && tar --no-same-owner -xzf leap-stage.tgz && \
	  sudo bash leap-stage/install.sh'

# ---------------------------------------------------------------------------
# Observe
# ---------------------------------------------------------------------------

.PHONY: status
status:  ## GET /api/status
	@$(LEAP_CURL) $(LEAP_AUTH) $(LEAP_API)/api/status | python3 -m json.tool

.PHONY: health
health:  ## GET /api/proxies/active
	@$(LEAP_CURL) $(LEAP_AUTH) $(LEAP_API)/api/proxies/active | python3 -m json.tool

.PHONY: nodes
nodes:  ## GET /api/nodes/health (probe + passive stats)
	@$(LEAP_CURL) $(LEAP_AUTH) $(LEAP_API)/api/nodes/health | python3 -m json.tool

.PHONY: tls-pin
tls-pin:  ## 打印节点 API 证书的 SPKI pin（经 SSH 读取）；写进 local.mk 的 LEAP_TLS_PIN
	@$(SSH) "sudo -n bash -c '/usr/local/bin/leap-gateway --config /etc/leap/gateway.yaml --print-tls-pin'"

.PHONY: logs
logs:  ## tail leap-gateway 日志
	$(SSH) 'sudo journalctl -fu leap-gateway --no-pager'

.PHONY: mihomo-logs
mihomo-logs:  ## tail leap-mihomo 日志
	$(SSH) 'sudo journalctl -fu leap-mihomo --no-pager'

.PHONY: ssh
ssh:  ## 直接 ssh 进节点  NODE=<user>@<host>
	@ssh -o StrictHostKeyChecking=no -o ConnectTimeout=8 $(NODE)

.PHONY: nft
nft:  ## 查看 leap nft table
	$(SSH) 'sudo nft list table inet leap'

# ---------------------------------------------------------------------------
# One-time bootstrap (run once per node before anything else)
# ---------------------------------------------------------------------------

.PHONY: setup-ssh
setup-ssh:  ## ★ 一次性推公钥 + NOPASSWD sudo（先跑！）  NODE=<user>@<host>
	./scripts/setup-ssh.sh $(NODE)

.PHONY: clean
clean:  ## 清理 build 产物
	rm -rf build/

# ---------------------------------------------------------------------------
# Hygiene
# ---------------------------------------------------------------------------

.PHONY: check-secrets
check-secrets:  ## 扫描工作区 + git 历史中的凭据（需要 gitleaks）
	@command -v gitleaks >/dev/null || { echo "gitleaks not installed: brew install gitleaks" >&2; exit 1; }
	gitleaks dir . --config .gitleaks.toml --redact --no-banner
	gitleaks git . --config .gitleaks.toml --redact --no-banner
