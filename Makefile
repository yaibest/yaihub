# SPDX-License-Identifier: Apache-2.0
VERSION ?= 0.1.0-rc.1
LDFLAGS := -s -w -X github.com/yaibest/yaihub/internal/version.Version=$(VERSION)
TEST_DB_PORT ?= 25439
export YAIHUB_TEST_DB ?= postgres://postgres:test@127.0.0.1:$(TEST_DB_PORT)/postgres

.PHONY: all build tools generate check-generate recipes-snapshot console lint license test unit monitoring services check-launch test-db test-db-stop bin-linux images release-images dev dev-down e2e faults ha offline real soak-images soak

all: build

## 构建全部程序：控制台、控制面/网关/命令行、节点代理、测试工具
build: console
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/ ./cmd/... ./test/fake-engine ./test/fake-device-plugin
	CGO_ENABLED=1 CGO_CFLAGS=-Wno-deprecated-declarations go build -trimpath -ldflags "$(LDFLAGS)" -o bin/yaihub-plugin-nvidia ./plugins/nvidia

console:
	cd web/console && pnpm install --frozen-lockfile && pnpm build

tools:
	cd tools && GOBIN=$(CURDIR)/.bin go install tool

## 从 OpenAPI 和 proto 生成代码
generate:
	cd api/openapi && ../../.bin/oapi-codegen -config gen.yaml openapi.yaml
	.bin/buf lint
	.bin/buf generate
	cd web/console && pnpm generate
	go run ./internal/catalog/stamp

## 更新安装包里的官方配方快照，发版前运行
recipes-snapshot:
	go run ./cmd/yaihub catalog download -o catalog/upstream/vllm-recipes.json.gz

## 生成的代码必须与规范一致
check-generate: generate
	git diff --exit-code -- internal/apiv1 internal/pb web/console/src/api catalog/RELEASED

license:
	./tools/check-license.sh

lint: license
	test -z "$$(gofmt -l cmd internal plugins test catalog)"
	golangci-lint run ./...
	GOOS=linux CGO_ENABLED=0 golangci-lint run ./... # 只在 Linux 上编译的文件，CI 会检查
	cd helpers/python && ruff check . && ruff format --check .

## 启动测试用的 PostgreSQL（数据在内存里）
test-db:
	@docker inspect yaihub-testdb >/dev/null 2>&1 || docker run -d --name yaihub-testdb -e POSTGRES_PASSWORD=test -p 127.0.0.1:$(TEST_DB_PORT):5432 --tmpfs /var/lib/postgresql postgres:18 -c fsync=off -c max_connections=400 >/dev/null
	@for i in $$(seq 60); do docker exec yaihub-testdb pg_isready -q -U postgres -h 127.0.0.1 && exit 0; sleep .5; done; exit 1

test-db-stop:
	docker rm -f yaihub-testdb

test: test-db
	go test ./...

ARCH ?= $(shell go env GOARCH)

## 交叉编译 Linux 程序，供打包镜像用
bin-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) go build -trimpath -ldflags "$(LDFLAGS)" -o bin/linux-$(ARCH)/ ./cmd/yaihub ./test/fake-engine ./test/fake-device-plugin

## 构建要发布的两个镜像。IMAGE_TAG 默认 dev，发版时用版本号
REGISTRY ?= ghcr.io/yaibest/yaihub
IMAGE_TAG ?= dev
release-images: console bin-linux
	docker build -q -f deploy/images/server.Dockerfile -t $(REGISTRY)-server:$(IMAGE_TAG) bin
	docker build -q -f deploy/images/node.Dockerfile --build-arg VERSION=$(VERSION) -t $(REGISTRY)-node:$(IMAGE_TAG) .

## 再加上测试用的假引擎和带假设备插件的节点镜像
images: release-images
	docker build -q -f deploy/images/fake-engine.Dockerfile -t $(REGISTRY)-fake-engine:$(IMAGE_TAG) bin
	docker build -q -f deploy/images/node-dev.Dockerfile --build-arg BASE=$(REGISTRY)-node:$(IMAGE_TAG) -t $(REGISTRY)-node-dev:$(IMAGE_TAG) bin

## 检查 Prometheus 告警规则的语法，再用假数据跑一遍规则的测试
monitoring:
	docker run --rm -v "$(CURDIR)/deploy/monitoring:/rules:ro" --workdir /rules --entrypoint sh prom/prometheus:v3.17.0 -c 'promtool check rules alerts.yaml && promtool test rules alerts_test.yaml'

## 和真的 OpenLDAP、Samba 的 AD 域控、Keycloak、Loki、OpenTelemetry Collector、syslog-ng、Mailpit 对一遍，一分钟左右；首次要拉约 1 GB 镜像
services: test-db
	go test -tags services -count=1 -timeout 10m -run '^TestLive' -v ./internal/controlplane

## 联网核对新模型有没有启动方式，发版前运行。用真的 Hugging Face 和官方配方网站，一分半钟左右
check-launch: test-db
	go test -tags online -count=1 -run TestLaunchCoverage -v ./internal/controlplane

## 起停整套开发环境（先 make images）
dev:
	./test/e2e/env.sh up
dev-down:
	./test/e2e/env.sh down

## 端到端测试；faults 是故障注入套件（先 make images）
e2e:
	go test -tags e2e -count=1 -timeout 20m -run 'TestE2E|TestGroup|TestShared|TestStaged' -v ./test/e2e
faults:
	go test -tags e2e -count=1 -timeout 40m -run 'TestFault' -v ./test/e2e
## 真的 vLLM（CPU 版），不用显卡：对话、Responses、Messages、工具调用、LoRA 和用量（先 make images）。
## MODEL_DIR 是下载好的 Qwen/Qwen3-0.6B；要装好 uv，Docker 至少留 12 GB 内存
real:
	YAIHUB_E2E_MODEL="$(MODEL_DIR)" go test -tags e2e -count=1 -timeout 30m -run 'TestReal$$' -v ./test/e2e
## 控制面高可用：两个控制面加数据库主备，演练切换
ha:
	YAIHUB_E2E_HA=1 go test -tags e2e -count=1 -timeout 20m -run 'TestHA' -v ./test/e2e

## 离线安装：没有外网的机器里，用安装包装好、部署、调用、卸载（先 make images）
offline:
	./test/e2e/offline.sh

## 长稳测试用的镜像和测试程序（先 make images）。程序会报告自己的内存、句柄和协程数，正式镜像没有这个功能
soak-images:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) go build -tags soak -trimpath -ldflags "$(LDFLAGS)" -o bin/linux-$(ARCH)/soak/ ./cmd/yaihub ./cmd/yaihub-node
	CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) go test -c -tags e2e -trimpath -o bin/linux-$(ARCH)/soak/soak.test ./test/e2e
	docker build -q -f deploy/images/soak.Dockerfile --build-arg BASE=$(REGISTRY)-server:$(IMAGE_TAG) --build-arg PROGRAM=yaihub --build-arg TO=/yaihub -t $(REGISTRY)-server:soak bin
	docker build -q -f deploy/images/soak.Dockerfile --build-arg BASE=$(REGISTRY)-node-dev:$(IMAGE_TAG) --build-arg PROGRAM=yaihub-node -t $(REGISTRY)-node-dev:soak bin

## 长稳测试，例如 make soak SOAK=72h。做法和怎么放到别的机器上跑，见 docs/dev/soak.md
SOAK ?= 72h
soak:
	COMPOSE_FILE=compose.yaml:compose.soak.yaml SERVER_IMAGE=$(REGISTRY)-server:soak GATEWAY_IMAGE=$(REGISTRY)-server:soak NODE_IMAGE=$(REGISTRY)-node-dev:soak \
	YAIHUB_E2E_CARDS=16 YAIHUB_SOAK=$(SOAK) go test -tags e2e -count=1 -timeout 0 -run TestSoak -v ./test/e2e
