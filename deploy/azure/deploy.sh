#!/usr/bin/env bash
# Deploy ociless: a registry on a scale-to-zero Container App, images in Blob.
# Nothing is built: the registry runs the published image.
#
#   RESOURCE_GROUP=rg-ociless LOCATION=eastus ./deploy/azure/deploy.sh
#
# Environment:
#   RESOURCE_GROUP   required
#   LOCATION         required when the resource group does not exist yet
#   NAME             resource name prefix (default: ociless)
#   IMAGE            ociless image (default: ghcr.io/nquandt/ociless:latest; pin
#                    sha-<7> or a version for repeatable deploys)
#   PUSH_TOKEN       CI token (push, pull, delete). Default: the deployed one on
#                    re-runs, else generated and printed once
#   PULL_TOKEN       pull-only token, same default. NO_PULL_TOKEN=true: none
#   PUSH_REPOS       repositories the push token may write (default: *)
#   PULL_REPOS       repositories the pull token may read (default: *)
#   PUBLIC_REPOS     repositories anyone may pull, e.g. public/* (default: none)
#   ACCESS_FILE      JSON file with more principals (see docs/setup.md#tokens)
#   BLOB_READS       redirect (default) | proxy
#   SIZE             xsmall (default) | small | medium
#   MIN_REPLICAS     0 (scale to zero, default) | 1
#   MAX_REPLICAS     default 3
#   PRUNE            true (default) | false: the scheduled prune job
#   KEEP_TAGS        tags kept per repository (default 10; 0 keeps all)
#   PIN_TAGS         tags never pruned (default: latest)
#   GRACE_DAYS       default 14
#   ENVIRONMENT_ID   put the registry in this existing Container Apps environment
#
# Needs: az (logged in), openssl.
set -euo pipefail
cd "$(dirname "$0")/../.."

: "${RESOURCE_GROUP:?set RESOURCE_GROUP}"
NAME=${NAME:-ociless}
IMAGE=${IMAGE:-ghcr.io/nquandt/ociless:latest}
APP="ca-$NAME"

if ! az group show -n "$RESOURCE_GROUP" >/dev/null 2>&1; then
  : "${LOCATION:?set LOCATION to create resource group $RESOURCE_GROUP}"
  az group create -n "$RESOURCE_GROUP" -l "$LOCATION" -o none
fi

# Keep the tokens of an existing deployment unless new ones are given.
existing_secret() {
  az containerapp secret show -n "$APP" -g "$RESOURCE_GROUP" --secret-name "$1" --query value -o tsv 2>/dev/null || true
}
GENERATED=()
if [ -z "${PUSH_TOKEN:-}" ]; then
  PUSH_TOKEN=$(existing_secret push-token)
  if [ -z "$PUSH_TOKEN" ]; then PUSH_TOKEN=$(openssl rand -hex 32); GENERATED+=(push); fi
fi
if [ "${NO_PULL_TOKEN:-false}" = true ]; then
  PULL_TOKEN=
elif [ -z "${PULL_TOKEN:-}" ]; then
  PULL_TOKEN=$(existing_secret pull-token)
  if [ -z "$PULL_TOKEN" ]; then PULL_TOKEN=$(openssl rand -hex 32); GENERATED+=(pull); fi
fi
ACCESS=
if [ -n "${ACCESS_FILE:-}" ]; then ACCESS=$(cat "$ACCESS_FILE"); fi

PARAMS=(
  name="$NAME" image="$IMAGE"
  pushToken="$PUSH_TOKEN" pullToken="$PULL_TOKEN" accessConfig="$ACCESS"
  pushRepos="${PUSH_REPOS:-*}" pullRepos="${PULL_REPOS:-*}" publicRepos="${PUBLIC_REPOS:-}"
  blobReads="${BLOB_READS:-redirect}" size="${SIZE:-xsmall}"
  minReplicas="${MIN_REPLICAS:-0}" maxReplicas="${MAX_REPLICAS:-3}"
  prune="${PRUNE:-true}" keepTags="${KEEP_TAGS:-10}" pinTags="${PIN_TAGS:-latest}" graceDays="${GRACE_DAYS:-14}"
)
[ -n "${ENVIRONMENT_ID:-}" ] && PARAMS+=(environmentId="$ENVIRONMENT_ID")

echo "deploying $IMAGE to $RESOURCE_GROUP"
HOST=$(az deployment group create -g "$RESOURCE_GROUP" -n "ociless-$(date +%Y%m%d%H%M%S)" \
  -f deploy/azure/main.bicep -p "${PARAMS[@]}" \
  --query properties.outputs.loginServer.value -o tsv)

echo
echo "registry:   $HOST"
for t in "${GENERATED[@]}"; do
  case $t in
    push) echo "push token: $PUSH_TOKEN" ;;
    pull) echo "pull token: $PULL_TOKEN" ;;
  esac
done
if [ ${#GENERATED[@]} -gt 0 ]; then
  echo "            (generated: store them now, e.g. as CI secrets; re-runs keep them)"
fi
cat <<MSG

try it (the first request after idle takes a few seconds):
  echo "\$PUSH_TOKEN" | docker login $HOST -u ci --password-stdin
  docker tag <image> $HOST/<project>/<app>:<tag> && docker push $HOST/<project>/<app>:<tag>

GitHub Actions secrets for examples/hello/github-workflow.yml:
  REGISTRY=$HOST  REGISTRY_PUSH_TOKEN=<push token>  REGISTRY_PULL_TOKEN=<pull token>
MSG
