# 1bookmark 镜像：多阶段构建，纯静态编译，产物只含程序二进制。
# 代理凭证绝不写进本文件，需要时用 --build-arg 传入。

FROM golang:1.27-alpine AS build

# 版本号由 CI 在构建时传入（打 v* 标签时就是标签名）。
# 不传就是 dev，本地 docker build 出来的镜像页脚会显示 dev。
ARG VERSION=dev

WORKDIR /src

# 先只拷依赖清单，让依赖层能被缓存复用
COPY go.mod go.sum ./

# Go 依赖走国内代理。默认的 proxy.golang.org 在国内连不上，
# 不设这个构建会卡在 go mod download 直到超时。
# 只在这里用 goproxy.cn，不需要经过 HTTP 代理。
ENV GOPROXY=https://goproxy.cn,direct
RUN go mod download

COPY . .

# CGO_ENABLED=0 配合 modernc.org/sqlite，得到不依赖 glibc 的静态二进制
# -X 把版本号注入 internal/version.Version，页脚与启动日志都会显示它
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X github.com/tesssar/1bookmark/internal/version.Version=${VERSION}" \
    -o /out/1bookmark ./cmd/1bookmark

FROM alpine:3.20

# ca-certificates 供后续 favicon 代理抓取 HTTPS 图标使用；tzdata 让日志时间是本地时间
RUN apk add --no-cache ca-certificates tzdata

WORKDIR /app
COPY --from=build /out/1bookmark /app/1bookmark

VOLUME ["/data"]
EXPOSE 18081

ENV 1BOOKMARK_ADDR=:18081 \
    1BOOKMARK_DATA=/data

ENTRYPOINT ["/app/1bookmark"]
