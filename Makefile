# 1bookmark — 本地开发命令
#
# 编译验证统一在飞牛容器里做（见简报第五节），本机不装 Go。
# 代理凭证只通过环境变量传入，绝不写进本文件或 Dockerfile。

GO_IMAGE   ?= golang:1.27-alpine
BINARY     ?= 1bookmark
PKG        ?= ./cmd/1bookmark
NAS        ?= nas
NAS_DIR    ?= /vol1/1000/configs/1bookmark/src

.PHONY: help
help:
	@echo "make check     在飞牛容器里跑 go vet + go build + go test（阶段末统一验证用）"
	@echo "               可覆盖：make check NAS=nas NAS_DIR=/vol1/1000/configs/1bookmark/src"
	@echo "make tidy      在容器里跑 go mod tidy，并把 go.mod/go.sum 同步回本机"
	@echo "make image     在容器里本地构建镜像（仅验证用，正式镜像由 GitHub Actions 出）"
	@echo "make sync      把当前代码 rsync 到飞牛（不含数据与 git）"

# 在飞牛上用容器工具链跑全部检查
check:
	ssh $(NAS) 'docker run --rm -v $(NAS_DIR):/src -w /src -e GOPROXY=https://goproxy.cn,direct $(GO_IMAGE) \
		sh -c "go vet ./... && CGO_ENABLED=0 go build -o /tmp/$(BINARY) $(PKG) && go test ./..."'

# 依赖解析（首次需要，之后只在增删依赖时用）
# 注意：rsync 2.6.9 不接受一条命令里两个远端源，必须分两条
tidy:
	ssh $(NAS) 'docker run --rm -v $(NAS_DIR):/src -w /src -e GOPROXY=https://goproxy.cn,direct $(GO_IMAGE) go mod tidy'
	rsync -av $(NAS):$(NAS_DIR)/go.mod ./
	rsync -av $(NAS):$(NAS_DIR)/go.sum ./

# 同步代码到飞牛。排除 .git、data、备份与本地样本
# dist 是飞牛上的编译产物目录，--delete 会把它删掉，必须排除
sync:
	rsync -av --delete \
		--exclude '.git' --exclude 'data' --exclude 'backups' --exclude 'dist' \
		--exclude '*.db' --exclude '*.db-wal' --exclude '*.db-shm' \
		--exclude '.DS_Store' \
		./ $(NAS):$(NAS_DIR)/

# 本地验证镜像（不打标签推送）
image:
	ssh $(NAS) 'docker build -t $(BINARY):dev $(NAS_DIR)'
