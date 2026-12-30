#!/usr/bin/env bash
# llmgw 每日备份：配置、密钥环境文件、覆盖配置与历史、用 SQLite 在线备份 API 导出 usage.db。
# 用法：sudo scripts/backup.sh
# 可用环境变量覆盖：LLMGW_BACKUP_DIR / LLMGW_CONFIG_DIR / LLMGW_DATA_DIR / LLMGW_BACKUP_KEEP_DAYS
set -euo pipefail

BACKUP_DIR="${LLMGW_BACKUP_DIR:-/var/backups/llmgw}"
CONFIG_DIR="${LLMGW_CONFIG_DIR:-/etc/llmgw}"
DATA_DIR="${LLMGW_DATA_DIR:-/var/lib/llmgw}"
KEEP_DAYS="${LLMGW_BACKUP_KEEP_DAYS:-14}"
STAMP="$(date +%Y%m%d-%H%M%S)"

umask 077
mkdir -p "$BACKUP_DIR"
chmod 700 "$BACKUP_DIR"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$WORK/config" "$WORK/data"

# 配置与密钥环境文件（备份包内含密钥，整包权限 0600，请妥善保存）
for f in config.yaml upstream.yaml llmgw.env overrides.yaml; do
  if [ -f "$CONFIG_DIR/$f" ]; then
    cp -p "$CONFIG_DIR/$f" "$WORK/config/"
  fi
done
if [ -f "$DATA_DIR/overrides.yaml" ]; then
  cp -p "$DATA_DIR/overrides.yaml" "$WORK/data/overrides.yaml"
fi
if [ -d "$DATA_DIR/config-history" ]; then
  cp -rp "$DATA_DIR/config-history" "$WORK/data/config-history"
fi

# SQLite 在线备份：服务运行中也能得到一致快照
if [ -f "$DATA_DIR/usage.db" ]; then
  python3 - "$DATA_DIR/usage.db" "$WORK/data/usage.db" <<'PY'
import sqlite3, sys
src = sqlite3.connect(sys.argv[1])
dst = sqlite3.connect(sys.argv[2])
src.backup(dst)
dst.close()
src.close()
PY
fi

OUT="$BACKUP_DIR/llmgw-$STAMP.tar.gz"
tar -C "$WORK" -czf "$OUT" .
chmod 600 "$OUT"

# 清理超过保留天数的旧备份
find "$BACKUP_DIR" -maxdepth 1 -type f -name 'llmgw-*.tar.gz' -mtime +"$KEEP_DAYS" -delete

echo "$OUT"
