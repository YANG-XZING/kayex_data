#!/usr/bin/env bash
# 一次性：清掉旧规则算出来的晶编号和台账，换新版重新编号。在目标机上以 root 执行：
#   sudo ./deploy/reset-upgrade.sh                                        # 从启动时刻开始，之前的数据不处理
#   sudo START_FROM="2026-10-29 15:00:00" ./deploy/reset-upgrade.sh       # 从指定时间开始补数据，补完自动转实时
# 做的事（按顺序）：
#   1. 停旧版服务
#   2. 安装新版程序（install.sh，保留现有 config.yaml）
#   3. config.yaml 的 start_from 改为 START_FROM（默认 now；原文件备份为 config.yaml.bak-<时间>）
#   4. 删除进度文件 state.json
#   5. 删掉炉次台账、晶棒台账两张表，删掉 opc_data 上的 inner_furnace_no / inner_crystal_no / is_first 三列
#      （删列是元数据操作，一下就完成，不用逐行写 NULL；客户端写入时带列名，不受影响）
#   6. 启动新版：启动时自动重建两张台账表、把三列加回来，从 START_FROM 开始编号
# 注意：config.yaml 是保留现场的，新版新增的配置项（如 ledger.values）不在里面时按程序默认值生效；
# 现场 config.yaml 里旧的 neck_values 仍兼容（和默认 values 同名的列以 values 为准）。
# 连 TDengine 用本机 REST（127.0.0.1:6041），账号默认 root:taosdata，可用环境变量 TD_AUTH=用户:密码 覆盖。
set -euo pipefail

SRC="$(cd "$(dirname "$0")/.." && pwd)"
APP_DIR=/opt/kx-inner-processor
SERVICE=kx-inner-processor
TD_AUTH="${TD_AUTH:-root:taosdata}"
DB=kx_opc
STABLE=opc_data

sql() {
  local out
  out=$(curl -s --noproxy '*' -u "$TD_AUTH" -d "$1" http://127.0.0.1:6041/rest/sql)
  echo "  $1"
  echo "    -> $out"
}

echo "== 1. 停旧版"
systemctl stop "$SERVICE" 2>/dev/null || true

echo "== 2. 安装新版"
"$SRC/deploy/install.sh" >/dev/null
"$APP_DIR/kx-inner-processor" -version

START_FROM="${START_FROM:-now}"
echo "== 3. start_from 改为 $START_FROM"
CFG="$APP_DIR/config.yaml"
cp -p "$CFG" "$CFG.bak-$(date +%Y%m%d%H%M%S)"
if [[ "$START_FROM" == now ]]; then
  sed -i -E 's/^([[:space:]]*start_from:).*/\1 now/' "$CFG"
else
  sed -i -E "s/^([[:space:]]*start_from:).*/\1 \"$START_FROM\"/" "$CFG"
fi
grep -nE '^[[:space:]]*start_from:' "$CFG"

echo "== 4. 删除进度文件"
rm -fv "$APP_DIR/state.json"

echo "== 5. 清理台账表和主表三列"
sql "DROP TABLE IF EXISTS $DB.inner_furnace_info"
sql "DROP TABLE IF EXISTS $DB.inner_crystal_info"
for c in inner_furnace_no inner_crystal_no is_first; do
  sql "ALTER STABLE $DB.$STABLE DROP COLUMN \`$c\`"
done

echo "== 6. 启动新版"
systemctl start "$SERVICE"
sleep 5
systemctl --no-pager status "$SERVICE" | head -5
journalctl -u "$SERVICE" --no-pager -n 20
