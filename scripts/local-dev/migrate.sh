#!/usr/bin/env bash
# migrate.sh - apply SQL migrations sequentially to the unified TimescaleDB database.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
DATABASE_DSN="${DATABASE_DSN:-postgres://postgres:postgres@localhost:5432/lob_bench?sslmode=disable}"

echo "== Applying migrations to ${DATABASE_DSN%%\?*} =="
for f in $(ls "$ROOT"/migrations/*.sql | sort); do
  echo "==> applying $(basename "$f")"
  psql "$DATABASE_DSN" -v ON_ERROR_STOP=1 -f "$f"
done

echo "migrations complete"
