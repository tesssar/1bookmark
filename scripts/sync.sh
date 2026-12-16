#!/bin/sh
# 1bookmark 代码同步到飞牛 NAS（Windows VM 适配版）
#
# 原 Makefile 用 rsync（iMac/macOS 才有）。本机是 Windows，没有 rsync，
# 改用 tar over SSH：本地 tar 打包 → ssh 远端解包。效果等价且不依赖 rsync。
#
# 用法：
#   sh scripts/sync.sh          # 同步到 nas:src
#   NAS_DIR=/path sh scripts/sync.sh
#
# 排除项沿用 Makefile 语义：.git / data / backups / dist / *.db / icons

set -e

NAS="${NAS:-nas}"
NAS_DIR="${NAS_DIR:-/vol1/1000/configs/1bookmark/src}"

# 仓库根目录（本脚本所在位置的上一级）。
# 用绝对路径而不是 "." —— 这样无论从哪里调用脚本，同步的都是同一个仓库。
ROOT="$(cd "$(dirname "$0")/.." && pwd)"

# 校验确实是仓库根。少了这一步，从错误目录调用会同步一堆无关文件，
# 或者（更糟）脚本不存在时报错被重定向吞掉，代码却没更新上去。
if [ ! -f "$ROOT/go.mod" ]; then
  echo "错误：$ROOT 不是仓库根目录（找不到 go.mod），已中止同步。" >&2
  exit 1
fi

cd "$ROOT"

# 只同步源码与部署文件，不含本地数据、缓存与构建产物
tar czf - \
  --exclude='.git' \
  --exclude='data' \
  --exclude='backups' \
  --exclude='dist' \
  --exclude='dist-prev*' \
  --exclude='icons' \
  --exclude='*.db' \
  --exclude='*.db-wal' \
  --exclude='*.db-shm' \
  --exclude='.DS_Store' \
  . | ssh "$NAS" "mkdir -p '$NAS_DIR' && tar xzf - -C '$NAS_DIR'"

echo "synced -> $NAS:$NAS_DIR"
