#!/bin/sh
# Dumps roles (globals.sql) and every non-template database (<db>.dump, custom
# format for pg_restore) into /backups/YYYY-MM-DD/, daily at BACKUP_HOUR, and
# deletes dumps older than KEEP_DAYS. `backup.sh now` takes one dump and exits.
set -eu

backup() {
	day=$(date +%Y-%m-%d)
	dir="/backups/$day"
	tmp="$dir.partial"
	rm -rf "$tmp"
	mkdir -p "$tmp"
	pg_dumpall --globals-only >"$tmp/globals.sql"
	for db in $(psql -d postgres -tAc "SELECT datname FROM pg_database WHERE NOT datistemplate AND datname <> 'postgres'"); do
		pg_dump -Fc -d "$db" -f "$tmp/$db.dump"
	done
	rm -rf "$dir"
	mv "$tmp" "$dir"
	find /backups -mindepth 1 -maxdepth 1 -type d -mtime +"${KEEP_DAYS:-14}" -exec rm -rf {} +
	echo "$(date -Iseconds) backup ok: $dir ($(ls "$dir" | tr '\n' ' '))"
}

if [ "${1:-}" = now ]; then
	backup
	exit 0
fi

# Catch up if today's dump is missing (first start, or the host was off).
[ -d "/backups/$(date +%Y-%m-%d)" ] || backup || echo "backup failed; will retry at the next run" >&2

while :; do
	now=$(date +%s)
	next=$(date -d "$(date +%Y-%m-%d) ${BACKUP_HOUR:-2}:00:00" +%s)
	[ "$next" -gt "$now" ] || next=$((next + 86400))
	sleep $((next - now))
	backup || echo "backup failed; will retry at the next run" >&2
done
