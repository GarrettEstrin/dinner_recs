#!/bin/sh
# Creates a login role and a database it owns for one app, with a random
# password, and prints the connection URLs. Run on the host, next to compose.yml:
#   ./new-app-db.sh dinnerrecs
set -eu
cd "$(dirname "$0")"

name=${1:-}
if ! echo "$name" | grep -Eq '^[a-z][a-z0-9_]{0,40}$'; then
	echo "usage: $0 <name>   (lowercase letters, digits and _)" >&2
	exit 1
fi
pw=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')

docker compose exec -T postgres psql -q -v ON_ERROR_STOP=1 -U postgres -d postgres \
	-v name="$name" -v pw="$pw" <<'SQL'
SELECT format('CREATE ROLE %I LOGIN PASSWORD %L', :'name', :'pw') \gexec
SELECT format('CREATE DATABASE %I OWNER %I', :'name', :'name') \gexec
SELECT format('REVOKE ALL ON DATABASE %I FROM PUBLIC', :'name') \gexec
SQL

host=$(hostname)
host=${host%%.*} # "myserver", "myserver.local" and "myserver.lan" all become "myserver"
cat <<OUT
Created role and database "$name". Save these now; the password is not stored anywhere else.

  From containers on the pg network:
    DATABASE_URL=postgres://$name:$pw@postgres:5432/$name?sslmode=disable
  From the LAN (SQL clients):
    postgres://$name:$pw@$host.local:5432/$name?sslmode=disable
OUT
