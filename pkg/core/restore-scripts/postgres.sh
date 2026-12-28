# Loads a dump of ghcr.io/obmondo/postgres-logical-backup into an empty Postgres, in that image.
# It uses the backup job's settings. RESTORE_KEY is the dump's place in the bucket.
set -euo pipefail

bin=/usr/lib/postgresql/$PG_VERSION/bin
work=$(mktemp -d /tmp/restore.XXXXXX)
export PGDATABASE=${PGDATABASE:-postgres}

stop() {
  echo "$2" | tee /dev/termination-log >&2
  exit "$1"
}

# The last error of a command's output, which has no passwords in it.
last_error() {
  grep -iE 'error|fatal|denied|refused|no such' "$1" | tail -n 1 | cut -c1-300 || true
}

query() { "$bin/psql" -X -qtA -v ON_ERROR_STOP=1 "$@"; }

for try in $(seq 30); do
  if query -c 'select 1' >"$work/log" 2>&1; then break; fi
  [ "$try" = 30 ] && stop 1 "couldn't reach the database: $(last_error "$work/log")"
  sleep 10
done

# What an extension brings along isn't the app's.
tables="select count(*) from pg_class c join pg_namespace n on n.oid = c.relnamespace
  where c.relkind in ('r','p','m','v','S','f') and n.nspname <> 'information_schema' and n.nspname !~ '^pg_'
  and not exists (select from pg_depend d where d.objid = c.oid and d.classid = 'pg_class'::regclass and d.deptype = 'e')"
databases=$(query -c "select datname from pg_database where datallowconn and not datistemplate and datname <> 'postgres'")
if [ "${USE_PG_DUMP:-}" = true ]; then databases=$PGDATABASE; fi
while IFS= read -r database; do
  [ -n "$database" ] || continue
  if ! found=$(PGDATABASE=$database query -c "$tables" 2>"$work/log"); then
    stop 1 "couldn't look into the database $database: $(last_error "$work/log")"
  fi
  [ "$found" = 0 ] || stop 3 "the database $database already has tables, so nothing was loaded"
done <<<"$databases"

s3=()
[ -z "${LOGICAL_BACKUP_S3_ENDPOINT:-}" ] || s3+=("--endpoint-url=${LOGICAL_BACKUP_S3_ENDPOINT//\'/}")
[ -z "${LOGICAL_BACKUP_S3_REGION:-}" ] || s3+=("--region=${LOGICAL_BACKUP_S3_REGION//\'/}")
for try in 1 2 3 4 5; do
  if aws s3 cp --only-show-errors "s3://$LOGICAL_BACKUP_S3_BUCKET/$RESTORE_KEY" "$work/dump.gz" "${s3[@]}" >"$work/log" 2>&1; then break; fi
  [ "$try" = 5 ] && stop 1 "couldn't download the dump: $(last_error "$work/log")"
  sleep 10
done
gunzip -c "$work/dump.gz" >"$work/dump" || stop 1 "the dump can't be unpacked, nothing was loaded"
rm "$work/dump.gz"

version=$(query -c 'show server_version_num')

if [ "${USE_PG_DUMP:-}" = true ]; then
  # Postgres 17's tools write a setting that older servers don't know.
  old_server=
  if [ "$version" -lt 170000 ]; then old_server='1,/^-- Name: /{/^SET transaction_timeout = 0;$/d}'; fi
  # Only a superuser may comment on an extension, and the comments are always the same.
  "$bin/pg_restore" -l "$work/dump" 2>"$work/log" | grep -v ' COMMENT - EXTENSION ' >"$work/list" ||
    stop 1 "the dump can't be read, nothing was loaded: $(last_error "$work/log")"
  # Without the COMMIT at the end, Postgres takes everything back.
  {
    echo 'BEGIN;'
    "$bin/pg_restore" -L "$work/list" -f - "$work/dump" | sed "$old_server" && echo 'COMMIT;'
  } 2>"$work/unpacking" | "$bin/psql" -X -q -v ON_ERROR_STOP=1 >"$work/log" 2>&1 ||
    stop 1 "loading the dump failed, and the database is still empty: $(cat "$work/log" "$work/unpacking" >"$work/all"; last_error "$work/all")"
  echo "Loaded $RESTORE_KEY"
  exit 0
fi

# pg_dumpall ends with this line. Without it, taking the dump failed halfway.
tail -n 20 "$work/dump" | grep -q '^-- PostgreSQL database cluster dump complete$' ||
  stop 1 "the dump isn't complete, because taking it failed: nothing was loaded"

query -c 'select quote_ident(rolname) from pg_roles' >"$work/roles"
query -c 'select quote_ident(datname) from pg_database' >"$work/databases"

# The new cluster's own roles keep their new passwords, and databases that are there aren't made
# again. Each database loads completely or not at all.
awk -v version="$version" '
  FILENAME == ARGV[1] { roles[$0]; next }
  FILENAME == ARGV[2] { databases[$0]; next }
  FNR == 1 { header = 1; settings = 1 }
  copying { print; if ($0 == "\\.") copying = 0; next }
  /^COPY .* FROM stdin;$/ { copying = 1; print; next }
  /^-- Database ".*" dump$/ { header = 1; settings = 1 }
  /^-- Name: / && !header { settings = 0 }
  settings && version < 170000 && $0 == "SET transaction_timeout = 0;" { next }
  header && /^(CREATE|ALTER) ROLE / {
    for (role in roles) if ($0 == "CREATE ROLE " role ";" || index($0, "ALTER ROLE " role " WITH ") == 1) next
  }
  header && /^CREATE DATABASE / {
    for (database in databases) if (index($0, "CREATE DATABASE " database " WITH ") == 1) next
  }
  /^\\connect / { header = 0; settings = 1; loading = 1; print; print "BEGIN;"; next }
  loading && $0 == "-- PostgreSQL database dump complete" { print "COMMIT;"; loading = 0 }
  { print }
' "$work/roles" "$work/databases" "$work/dump" >"$work/sql"
rm "$work/dump"

"$bin/psql" -X -q -v ON_ERROR_STOP=1 -f "$work/sql" >"$work/log" 2>&1 ||
  stop 1 "loading the dump failed: $(last_error "$work/log")"
echo "Loaded $RESTORE_KEY"
