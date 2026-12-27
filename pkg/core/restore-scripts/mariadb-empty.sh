# Checks that a MariaDB has no tables yet, in the image it runs. RESTORE_DATABASES are the databases
# to be restored one by one, which must be there. Without any, no database may have a table.
set -euo pipefail

stop() {
  echo "$2" >&2
  echo "$2" | head -c 500 >/dev/termination-log || true
  exit "$1"
}

sql() { mariadb -h "$RESTORE_HOST" -P "$RESTORE_PORT" -u root --skip-ssl-verify-server-cert -Nse "$1"; }

for _ in $(seq 30); do
  if sql 'SELECT 1' >/dev/null 2>/tmp/error; then ready=yes; break; fi
  sleep "${RESTORE_WAIT:-10}"
done
[ "${ready:-}" = yes ] || stop 1 "couldn't sign in to MariaDB: $(tail -n 1 /tmp/error)"

where="table_schema NOT IN ('mysql', 'information_schema', 'performance_schema', 'sys')"
if [ -n "$RESTORE_DATABASES" ]; then
  names="'${RESTORE_DATABASES//,/\',\'}'"
  where="table_schema IN ($names)"
  wanted=$(tr ',' '\n' <<<"$RESTORE_DATABASES" | sort -u | wc -l)
  for _ in $(seq 30); do
    there=$(sql "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name IN ($names)")
    [ "$there" != "$wanted" ] || break
    sleep "${RESTORE_WAIT:-10}"
  done
  [ "$there" = "$wanted" ] || stop 1 "only $there of its $wanted databases are there: $RESTORE_DATABASES"
fi

tables=$(sql "SELECT COUNT(*) FROM information_schema.tables WHERE $where")
[ "$tables" = 0 ] || stop 3 "MariaDB already has $tables tables, so nothing was restored"
echo "MariaDB is empty"
