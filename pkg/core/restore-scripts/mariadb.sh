# Loads a dump of ghcr.io/obmondo/mariadb-logical-backup into an empty MariaDB, in that image.
# It uses the backup job's settings. RESTORE_KEY is the dump's place in the bucket.
set -euo pipefail

stop() {
  echo "$2" >&2
  echo "$2" | head -c 500 >/dev/termination-log || true
  exit "$1"
}

export MYSQL_PWD="$MARIADB_PASSWORD"
sql() { mariadb -h "$MARIADB_HOST" -P "$MARIADB_PORT" -u "$MARIADB_USER" --skip-ssl "$@"; }

for _ in $(seq 30); do
  if sql -e 'SELECT 1' >/dev/null 2>/tmp/error; then ready=yes; break; fi
  sleep 10
done
[ "${ready:-}" = yes ] || stop 1 "couldn't sign in to MariaDB: $(tail -n 1 /tmp/error)"

tables=$(sql -Nse "SELECT COUNT(*) FROM information_schema.tables
  WHERE table_schema NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')")
[ "$tables" = 0 ] || stop 3 "MariaDB already has $tables tables, so nothing was restored"

mc alias set dumps "${LOGICAL_BACKUP_S3_ENDPOINT:-https://s3.amazonaws.com}" \
  "$AWS_ACCESS_KEY_ID" "$AWS_SECRET_ACCESS_KEY" >/dev/null 2>/tmp/error ||
  stop 1 "couldn't reach the bucket: $(tail -n 1 /tmp/error)"
mc cp --quiet "dumps/$LOGICAL_BACKUP_S3_BUCKET/$RESTORE_KEY" /tmp/dump.sql.gz >/dev/null 2>/tmp/error ||
  stop 1 "couldn't download the dump: $(tail -n 1 /tmp/error)"

gunzip -t /tmp/dump.sql.gz 2>/dev/null || stop 1 "the dump is damaged"
gunzip -c /tmp/dump.sql.gz | tail -n 1 | grep -q '^-- Dump completed' ||
  stop 1 "the dump isn't complete: its end is missing"

if ! gunzip -c /tmp/dump.sql.gz | sql "$MARIADB_DATABASE" 2>/tmp/error; then
  stop 1 "loading the dump failed partway: $(tail -n 1 /tmp/error)"
fi
echo "Restored $MARIADB_DATABASE from $RESTORE_KEY"
