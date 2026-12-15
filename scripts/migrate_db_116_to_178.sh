#!/usr/bin/env bash
# 从 54.95.66.116 迁 MySQL 到本机（52.17.235.178），不迁 market / market_outcome / market_order_book_ws 的数据
# 在本机执行: sudo bash migrate_db_116_to_178.sh
set -euo pipefail

SOURCE_HOST="${SOURCE_HOST:-54.95.66.116}"
SOURCE_USER="${SOURCE_USER:-ubuntu}"
SSH_KEY="${SSH_KEY:-/home/ubuntu/.ssh/id_rsa}"
[[ -f "$SSH_KEY" ]] || SSH_KEY="/root/.ssh/id_rsa"

DB_USER="mm"
DB_PASS="2kHjniEMBGh7rRWz"
DB_NAME="fgmm_strategy_less_one"
DUMP_DIR="/tmp/arbopp-migrate-$$"
mkdir -p "$DUMP_DIR"
trap 'rm -rf "$DUMP_DIR"' EXIT

SSH=(ssh -o StrictHostKeyChecking=accept-new -i "$SSH_KEY" "${SOURCE_USER}@${SOURCE_HOST}")

echo ">>> dump schema on ${SOURCE_HOST}"
"${SSH[@]}" bash -s <<REMOTE | gzip -1 >"$DUMP_DIR/schema.sql.gz"
set -euo pipefail
mysqldump -u"${DB_USER}" -p"${DB_PASS}" --single-transaction --no-tablespaces --no-data "${DB_NAME}"
REMOTE

echo ">>> dump data (excluding big market tables) on ${SOURCE_HOST}"
"${SSH[@]}" bash -s <<REMOTE | gzip -1 >"$DUMP_DIR/data.sql.gz"
set -euo pipefail
mysqldump -u"${DB_USER}" -p"${DB_PASS}" --single-transaction --no-tablespaces --no-create-info \
  --ignore-table=${DB_NAME}.market \
  --ignore-table=${DB_NAME}.market_outcome \
  --ignore-table=${DB_NAME}.market_order_book_ws \
  "${DB_NAME}"
REMOTE

echo ">>> import schema"
gunzip -c "$DUMP_DIR/schema.sql.gz" | mysql -u"$DB_USER" -p"$DB_PASS" "$DB_NAME"

echo ">>> import data"
gunzip -c "$DUMP_DIR/data.sql.gz" | mysql -u"$DB_USER" -p"$DB_PASS" "$DB_NAME"

echo ">>> row counts (skipped tables should be 0 rows)"
mysql -u"$DB_USER" -p"$DB_PASS" -N -e "
SELECT 'market', COUNT(*) FROM ${DB_NAME}.market
UNION ALL SELECT 'market_outcome', COUNT(*) FROM ${DB_NAME}.market_outcome
UNION ALL SELECT 'market_order_book_ws', COUNT(*) FROM ${DB_NAME}.market_order_book_ws
UNION ALL SELECT 'orders', COUNT(*) FROM ${DB_NAME}.orders
UNION ALL SELECT 'config_strategy_threshold', COUNT(*) FROM ${DB_NAME}.config_strategy_threshold;
"
echo ">>> DONE"