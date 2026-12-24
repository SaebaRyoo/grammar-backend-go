#!/usr/bin/env bash
# Run from the production directory. Only an explicit upgrade may replace an existing database.
set -euo pipefail
compose() { docker compose -f compose.production.yaml "$@"; }
mode=${1:-deploy}
case "$mode" in
  probe|deploy|upgrade-postgres) ;;
  *) echo 'Expected probe, deploy or upgrade-postgres' >&2; exit 2 ;;
esac

test -f .env || { echo "Missing $PWD/.env" >&2; exit 1; }
compose config --quiet
pg_id=$(compose ps --all --quiet postgres)
if [[ "$pg_id" == *$'\n'* ]]; then
  echo 'Multiple PostgreSQL containers found. Check the Compose project.' >&2
  exit 1
fi
if [[ "$mode" == probe ]]; then
  if [[ -n "$pg_id" ]]; then
    echo reuse
  else
    image=$(compose config --images postgres)
    if docker image inspect "$image" >/dev/null 2>&1; then echo cached; else echo bootstrap; fi
  fi
  exit 0
fi

docker image load --input grammar-backend.tar.gz
rm -f grammar-backend.tar.gz
docker network inspect grammar-production >/dev/null 2>&1 ||
  docker network create grammar-production ||
  docker network inspect grammar-production >/dev/null

if [[ -z "$pg_id" || "$mode" == upgrade-postgres ]]; then
  if [[ -f postgres.tar.gz ]]; then
    docker image load --input postgres.tar.gz
    rm -f postgres.tar.gz
  fi
  recreate=()
  if [[ "$mode" != upgrade-postgres ]]; then recreate+=(--no-recreate); fi
  compose up -d --no-build --pull never --wait --wait-timeout 120 "${recreate[@]}" postgres
else
  # start works even if the existing container has an older image tag.
  running=$(docker inspect -f '{{.State.Running}}' "$pg_id")
  if [[ "$running" != true ]]; then compose start postgres; fi
  deadline=$((SECONDS + 120))
  while true; do
    health=$(docker inspect -f '{{.State.Health.Status}}' "$pg_id")
    if [[ "$health" == healthy ]]; then break; fi
    if (( SECONDS >= deadline )); then
      echo 'PostgreSQL did not become healthy in 120 seconds' >&2
      exit 1
    fi
    sleep 2
  done
  echo "Reusing healthy PostgreSQL container $pg_id"
fi

compose run --rm --no-deps -T migrate </dev/null
# Do not let Compose reconcile the postgres dependency a second time.
for service in api cleanup; do
  compose up -d --no-deps --no-build --pull never --wait --wait-timeout 120 "$service"
done
