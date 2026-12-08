# 1bookmark 镜像：多阶段构建，纯静态编译，产物只含程序二进制。
# 代理凭证绝不写进本文件，需要时用 --build-arg 传入。

FROM golang:1.27-alpine AS build

WORKDIR /src

# 先只拷依赖清单，让依赖层能被缓存复用
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# CGO_ENABLED=0 配合 modernc.org/sqlite，得到不依赖 glibc 的静态二进制
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/1bookmark ./cmd/1bookmark

FROM alpine:3.20

# ca-certificates 供后续 favicon 代理抓取 HTTPS 图标使用；tzdata 让日志时间是本地时间
RUN apk add --no-cache ca-certificates tzdata

WORKDIR /app
COPY --from=build /out/1bookmark /app/1bookmark

VOLUME ["/data"]
EXPOSE 8080

ENV 1BOOKMARK_ADDR=:8080 \
    1BOOKMARK_DATA=/data

ENTRYPOINT ["/app/1bookmark"]
