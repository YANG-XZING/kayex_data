#!/usr/bin/env bash
# 交叉编译 Linux 版并打包，产物可直接拷到 CentOS 7 安装
# 用法：./scripts/build.sh [版本号]，Windows 上用 Git Bash 执行
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="${1:-$(date +%Y%m%d%H%M)}"
NAME="kx-inner-processor-${VERSION}-linux-amd64"
OUT="$ROOT/dist/$NAME"

rm -rf "$OUT" && mkdir -p "$OUT"

# CGO_ENABLED=0：纯静态二进制，不依赖 glibc 版本，CentOS 7 可直接运行
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
  -o "$OUT/kx-inner-processor" "$ROOT/cmd/kx-inner-processor"

cp "$ROOT/configs/config.yaml" "$OUT/"
cp -r "$ROOT/deploy" "$OUT/"

tar -C "$ROOT/dist" -czf "$ROOT/dist/$NAME.tar.gz" "$NAME"
echo "已生成 dist/$NAME.tar.gz"
echo "目标机上：tar xzf $NAME.tar.gz && cd $NAME && sudo ./deploy/install.sh"
