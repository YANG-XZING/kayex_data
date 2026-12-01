#!/usr/bin/env bash
# 在目标机上以 root 执行，安装或升级服务。升级时保留现场的 config.yaml 和进度文件 state.json
# 用法：在解压后的目录中执行 sudo ./deploy/install.sh
set -euo pipefail

SRC="$(cd "$(dirname "$0")/.." && pwd)"
APP_DIR=/opt/kx-inner-processor
SERVICE=kx-inner-processor

id kxopc >/dev/null 2>&1 || useradd --system --no-create-home --shell /sbin/nologin kxopc
mkdir -p "$APP_DIR/logs"
systemctl stop "$SERVICE" 2>/dev/null || true

install -m 0755 "$SRC/kx-inner-processor" "$APP_DIR/kx-inner-processor"
if [[ -f "$APP_DIR/config.yaml" ]]; then
  echo "保留现有 $APP_DIR/config.yaml（新版示例另存为 config.yaml.new）"
  install -m 0600 "$SRC/config.yaml" "$APP_DIR/config.yaml.new"
else
  install -m 0600 "$SRC/config.yaml" "$APP_DIR/config.yaml"
fi
chown -R kxopc:kxopc "$APP_DIR"

install -m 0644 "$SRC/deploy/$SERVICE.service" "/etc/systemd/system/$SERVICE.service"
systemctl daemon-reload
systemctl enable "$SERVICE"

echo
echo "安装完成。下一步："
echo "  1. 检查配置：$APP_DIR/config.yaml（start_from 决定从哪天的数据开始补）"
echo "  2. 启动服务：systemctl start $SERVICE"
echo "  3. 查看日志：journalctl -u $SERVICE -f"
