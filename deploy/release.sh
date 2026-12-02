#!/usr/bin/env bash
set -euo pipefail

usage() {
  echo "Usage: bash release.sh {deploy|record-current|restore|rollback} {dev|production}" >&2
  exit 2
}

[[ $# == 2 ]] || usage
operation=$1
environment=$2
compose=(docker compose --env-file .env -f docker-compose.yml.server)
case "$environment" in
  dev)
    site=https://dev.lolicon.llc
    compose+=(-f docker-compose.yml.dev)
    ;;
  production)
    site=https://vps.lolicon.llc
    ;;
  *) usage ;;
esac

case "$operation" in
  deploy|record-current|restore|rollback) ;;
  *) usage ;;
esac

umask 077
exec 9>.deploy.lock
flock -n 9 || { echo "A deployment is already running." >&2; exit 1; }
current=.deploy-current.env
previous=.deploy-previous.env
candidate=$(mktemp .deploy-candidate.XXXXXX)
trap 'rm -f -- "$candidate" "$candidate.previous"' EXIT
services=(backend frontend llm souin)
keys=(SERVER_IMAGE FRONTEND_IMAGE LLM_IMAGE SOUIN_IMAGE)
# Shell variables take precedence over Compose env files.
unset "${keys[@]}"

validate_manifest() {
  local line key seen=' '
  local pattern='^(SERVER|FRONTEND|LLM|SOUIN|AGENT|EXPORTER)_IMAGE=[a-z0-9./:_-]+@sha256:[a-f0-9]{64}$'
  while IFS= read -r line || [[ -n "$line" ]]; do
    [[ "$line" =~ $pattern ]] || return 1
    key=${line%%=*}
    [[ "$seen" != *" $key "* ]] || return 1
    seen+="$key "
  done < "$1"
  for key in "${keys[@]}"; do
    [[ "$seen" == *" $key "* ]] || return 1
  done
}

record_current_images() {
  local index container image_id image_ref repo digest
  for index in "${!services[@]}"; do
    container=$("${compose[@]}" ps --status running -q "${services[$index]}")
    [[ -n "$container" ]] || { echo "${services[$index]} is not running." >&2; return 1; }
    image_id=$(docker inspect --format '{{.Image}}' "$container")
    image_ref=$(docker inspect --format '{{.Config.Image}}' "$container")
    repo=${image_ref%%@*}
    if [[ "${repo##*/}" == *:* ]]; then
      repo=${repo%:*}
    fi
    digest=$(docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$image_id" |
      awk -v prefix="$repo@sha256:" 'index($0, prefix) == 1 && !found++ {print}')
    [[ -n "$digest" ]] || { echo "No registry digest for $image_ref." >&2; return 1; }
    printf '%s=%s\n' "${keys[$index]}" "$digest"
  done
}

smoke_test() {
  local attempt
  for ((attempt = 1; attempt <= 12; attempt++)); do
    if curl -fsS --max-time 10 -H 'Cache-Control: no-cache' "$site/" -o /dev/null &&
      curl -fsS --max-time 10 "$site/api/report/data/list?page=1&page_size=1" |
        jq -e '.code == 0' > /dev/null; then
      return 0
    fi
    sleep 5
  done
  echo "Smoke checks failed for $site." >&2
  return 1
}

apply_images() {
  local images=$1
  "${compose[@]}" --env-file "$images" pull "${services[@]}" &&
    "${compose[@]}" --env-file "$images" up -d --wait --wait-timeout 120 &&
    smoke_test
}

running_services=$("${compose[@]}" --profile watchtower ps --status running --status restarting --services)
if grep -Fxq watchtower <<< "$running_services"; then
  echo "Stop this Compose project's Watchtower before using pinned releases." >&2
  exit 1
fi

case "$operation" in
  record-current)
    [[ ! -e "$current" ]] || { echo "$current already exists." >&2; exit 1; }
    record_current_images > "$candidate"
    ;;
  deploy)
    if [[ "$environment" == production && ! -s "$current" ]]; then
      echo "Record the running production images before the first release." >&2
      exit 1
    fi
    cat > "$candidate"
    ;;
  restore) cp -- "$current" "$candidate" ;;
  rollback) cp -- "$previous" "$candidate" ;;
esac

validate_manifest "$candidate" || { echo "Invalid image manifest." >&2; exit 1; }
if [[ -e "$current" ]]; then
  validate_manifest "$current" || { echo "Invalid current image manifest." >&2; exit 1; }
fi

if [[ "$operation" != record-current ]] && ! apply_images "$candidate"; then
  if [[ "$environment" == dev && "$operation" == deploy && -s "$current" ]]; then
    echo "Restoring the last successful dev deployment." >&2
    apply_images "$current" || echo "Dev restore failed." >&2
  fi
  exit 1
fi

if [[ -f "$current" ]] && ! cmp -s "$candidate" "$current"; then
  cp -- "$current" "$candidate.previous"
  mv -- "$candidate.previous" "$previous"
fi
mv -- "$candidate" "$current"
