#!/usr/bin/env bash
set -euo pipefail

environment=$1
manifest=$2
: "${DEPLOY_HOST:?}" "${DEPLOY_USER:?}" "${DEPLOY_DIR:?}" "${SSH_PRIVATE_KEY:?}" "${SSH_KNOWN_HOSTS:?}"
if [[ ! "$DEPLOY_DIR" =~ ^/[A-Za-z0-9._/-]+$ || ! "$DEPLOY_USER" =~ ^[A-Za-z0-9_-]+$ ]]; then
  echo "Invalid SSH deployment directory or user." >&2
  exit 1
fi
[[ "$environment" == dev || "$environment" == production ]]

umask 077
ssh_config=$(mktemp -d)
trap 'rm -f -- "$ssh_config/key" "$ssh_config/known_hosts"; rmdir -- "$ssh_config"' EXIT
printf '%s\n' "$SSH_PRIVATE_KEY" > "$ssh_config/key"
printf '%s\n' "$SSH_KNOWN_HOSTS" > "$ssh_config/known_hosts"
ssh -T -o BatchMode=yes -o ConnectTimeout=15 -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes \
  -o "UserKnownHostsFile=$ssh_config/known_hosts" -i "$ssh_config/key" \
  -p "${DEPLOY_PORT:-22}" -l "$DEPLOY_USER" -- "$DEPLOY_HOST" \
  "cd '$DEPLOY_DIR' && bash release.sh deploy '$environment'" < "$manifest"
