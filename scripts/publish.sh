#!/usr/bin/env bash
# GitHub runner only. The server never has to reach a public registry.
set -euo pipefail
: "${SERVER_HOST:?}" "${SERVER_USERNAME:?}" "${SERVER_PRIVATE_KEY:?}" "${SERVER_PORT:?}" "${DEPLOY_PATH:?}" "${IMAGE_ARCH:?}"
[[ $DEPLOY_PATH =~ ^/[a-zA-Z0-9_./-]+$ && $SERVER_PORT =~ ^[0-9]+$ ]] || exit 2
key=$(mktemp)
trap 'rm -f "$key"' EXIT
printf '%s\n' "$SERVER_PRIVATE_KEY" > "$key"
unset SERVER_PRIVATE_KEY
remote="$SERVER_USERNAME@$SERVER_HOST"
opts=(-i "$key" -p "$SERVER_PORT" -o BatchMode=yes -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20)
run_remote() { ssh "${opts[@]}" "$remote" "$@" </dev/null; }
upload() { rsync -rt --checksum -e "ssh ${opts[*]}" "$@" "$remote:$DEPLOY_PATH/"; }

arch=$(run_remote "cd '$DEPLOY_PATH' && { test -f .env || { echo 'Missing server .env' >&2; exit 1; }; } && docker version --format '{{.Server.Arch}}'")
if [[ "$arch" != "$IMAGE_ARCH" ]]; then
  echo "Image is $IMAGE_ARCH, server is $arch. Set SERVER_ARCH=$arch and run again." >&2
  exit 1
fi
upload release/compose.production.yaml release/deploy.sh release/check-api.sh
status=$(run_remote "cd '$DEPLOY_PATH' && bash deploy.sh probe")
case "$status" in
  reuse|cached|bootstrap) echo "PostgreSQL: $status" ;;
  *) echo "Unexpected PostgreSQL probe result" >&2; exit 1 ;;
esac
mode=deploy
if [[ ${UPDATE_POSTGRES:-false} == true ]]; then mode=upgrade-postgres; fi
files=(release/grammar-backend.tar.gz)
if [[ "$status" == bootstrap || "$mode" == upgrade-postgres ]]; then
  # Save by tag because the registry digest is not retained by all offline image stores.
  tag=${PG_IMAGE%@*}
  ref="${tag%:*}@${PG_IMAGE#*@}"
  docker pull --platform "linux/$arch" "$ref"
  docker tag "$ref" "$tag"
  docker image save --platform "linux/$arch" "$tag" | gzip -1 > release/postgres.tar.gz
  files+=(release/postgres.tar.gz)
fi
upload "${files[@]}"
run_remote "cd '$DEPLOY_PATH' && bash deploy.sh $mode"
