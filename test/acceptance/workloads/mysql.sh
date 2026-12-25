# MySQL workload, with the MariaDB client. DB_HOST, DB_PORT, DATABASE,
# USERNAME and MYSQL_PWD (which the client reads, so that the password
# is in no command line) come from the access Secret.

sql() {
  mariadb --host="$DB_HOST" --port="$DB_PORT" --user="$USERNAME" --connect-timeout=5 \
    --batch --skip-column-names "$DATABASE" -e "$1" 2>/tmp/err
}

table=acceptance

# round inserts and reads back row $1, over new connections.
round() {
  sql "INSERT INTO $table (id) VALUES ('$1')" || return 1
  got="$(sql "SELECT id FROM $table WHERE id = '$1'")" || return 1
  [ "$got" = "$1" ] || { echo "row $1 came back as '$got'" >/tmp/err; return 1; }
}

case "$MODE" in
use)
  sql "CREATE TABLE IF NOT EXISTS $table (id VARCHAR(80) PRIMARY KEY)" || { cat /tmp/err; fail "create table in $DATABASE"; }
  round "use-$POD" || { cat /tmp/err; fail "insert and select in $DATABASE"; }
  ok "created a table, inserted and selected in $DATABASE"
  ;;
reader)
  n="$(sql "SELECT COUNT(*) FROM $table")" || { cat /tmp/err; fail "Reader could not select in $DATABASE"; }
  [ "$n" -ge 1 ] || fail "Reader sees $n rows, want at least 1"
  for write in "INSERT INTO $table (id) VALUES ('by-reader')" "CREATE TABLE by_reader (id INT)"; do
    if sql "$write"; then fail "Reader could write: $write"; fi
    # 1142: command denied. Any other error proves nothing.
    grep -q "ERROR 1142 " /tmp/err || { cat /tmp/err; fail "Reader's write failed, but not as denied"; }
  done
  ok "Reader selected; its INSERT and CREATE TABLE were refused: ERROR 1142"
  ;;
loop)
  i=0
  while :; do
    i=$((i + 1))
    if round "loop-$POD-$i"; then step_ok "$i"; else step_fail "$i: $(tail -n 1 /tmp/err)"; fi
    sleep 1
  done
  ;;
until-revoked)
  login() { sql "SELECT 1" >/tmp/out && return 0; cp /tmp/err /tmp/out; return 1; }
  denied() { grep -q "ERROR 1045 " /tmp/out; }
  until_revoked
  ;;
esac
