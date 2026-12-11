#!/usr/bin/env bash
# Deploy ociless: a registry on a scale-to-zero Container App, images in Blob.
# Nothing is built: the registry runs the published image.
#
#   RESOURCE_GROUP=rg-ociless LOCATION=eastus ./deploy/azure/deploy.sh
#   AUTH=entra RESOURCE_GROUP=rg-ociless LOCATION=eastus ./deploy/azure/deploy.sh
#
# Environment:
#   RESOURCE_GROUP   required
#   LOCATION         required when the resource group does not exist yet
#   NAME             resource name prefix (default: ociless)
#   IMAGE            ociless image (default: ghcr.io/nquandt/ociless:latest; pin
#                    sha-<7> or a version for repeatable deploys)
#
#   AUTH             token (default) | entra | both
#                    token: static tokens. entra: Microsoft Entra ID sign-in
#                    (people, pipelines with OIDC, managed identities) plus a
#                    pull token for runtimes that only take a password. both: all.
#   PUSH_TOKEN       CI token (push, pull, delete; AUTH=token|both). Default: the
#                    deployed one on re-runs, else generated and printed once
#   PULL_TOKEN       pull-only token, same default. NO_PULL_TOKEN=true: none
#   PUSH_REPOS       repositories the push token may write (default: *)
#   PULL_REPOS       repositories the pull token may read (default: *)
#   PUBLIC_REPOS     repositories anyone may pull, e.g. public/* (default: none)
#   ACCESS_FILE      JSON file with more principals (see docs/setup.md#access)
#   ENTRA_CLIENT_ID  AUTH=entra|both: the registry's app registration; created if unset
#   PUSHERS          AUTH=entra|both: who gets Registry.Push, comma-separated: user
#                    UPNs, group names or IDs, managed identity / app client IDs
#   PULLERS          same, Registry.Pull
#   DELETERS         same, Registry.Delete (lock, unlock, delete images)
#   ASSIGN_ME        AUTH=entra|both: give the signed-in user push and delete (default true)
#
#   IMMUTABLE_TAGS   tag patterns that can never move or be deleted, e.g. v*
#   CACHE            pull-through cache rules, e.g. docker.io=docker.io,mcr=mcr.microsoft.com
#                    (or CACHE_FILE with the JSON form). Kept on re-runs; CACHE=none removes
#   WEBHOOKS_FILE    JSON list of webhooks (see docs/webhooks.md). Kept on re-runs;
#                    WEBHOOKS_FILE=none removes
#   UI               true (default) | false: the web UI at /ui/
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
#   Read-only replica of another deployment (see docs/replicas.md):
#   READ_ONLY=true EXISTING_STORAGE_ACCOUNT_ID=<primary's account resource ID>
#   [BLOB_ENDPOINT=https://<account>-secondary.blob.core.windows.net/]
#
# Needs: az (logged in), openssl. AUTH=entra without ENTRA_CLIENT_ID also needs
# permission to create app registrations in Entra ID.
set -euo pipefail
cd "$(dirname "$0")/../.."

: "${RESOURCE_GROUP:?set RESOURCE_GROUP}"
NAME=${NAME:-ociless}
IMAGE=${IMAGE:-ghcr.io/nquandt/ociless:latest}
APP="ca-$NAME"
AUTH=${AUTH:-token}
ASSIGN_ME=${ASSIGN_ME:-true}
case $AUTH in token|entra|both) ;; *) echo "AUTH must be token, entra or both" >&2; exit 2 ;; esac

GRAPH=https://graph.microsoft.com/v1.0
# Fixed IDs so re-runs update instead of duplicating (unique within the app).
SCOPE_ID=6d1c9e4f-3b5e-4d72-8c8f-2e3f4a5b6c01
ROLE_PULL_ID=6d1c9e4f-3b5e-4d72-8c8f-2e3f4a5b6c02
ROLE_PUSH_ID=6d1c9e4f-3b5e-4d72-8c8f-2e3f4a5b6c03
ROLE_DELETE_ID=6d1c9e4f-3b5e-4d72-8c8f-2e3f4a5b6c04

# The app registration stands for the registry: v2 tokens for api://<id>, a
# delegated scope the web UI signs in with, and the three app roles.
configure_app_registration() {
  APP_OBJECT_ID=$(az ad app show --id "$ENTRA_CLIENT_ID" --query id -o tsv)
  az rest --method PATCH --uri "$GRAPH/applications/$APP_OBJECT_ID" --headers Content-Type=application/json --body "{
    \"identifierUris\": [\"api://$ENTRA_CLIENT_ID\"],
    \"api\": {\"requestedAccessTokenVersion\": 2, \"oauth2PermissionScopes\": [{
      \"id\": \"$SCOPE_ID\", \"value\": \"access_as_user\", \"type\": \"User\", \"isEnabled\": true,
      \"adminConsentDisplayName\": \"Use the registry as the signed-in user\",
      \"adminConsentDescription\": \"Lets the ociless web UI browse and manage images with the signed-in user's roles.\",
      \"userConsentDisplayName\": \"Use the registry as you\",
      \"userConsentDescription\": \"Lets the ociless web UI browse and manage images with your roles.\"}]},
    \"appRoles\": [
      {\"id\": \"$ROLE_PULL_ID\", \"value\": \"Registry.Pull\", \"displayName\": \"Registry puller\",
       \"description\": \"Pull images from every repository.\", \"allowedMemberTypes\": [\"User\", \"Application\"], \"isEnabled\": true},
      {\"id\": \"$ROLE_PUSH_ID\", \"value\": \"Registry.Push\", \"displayName\": \"Registry pusher\",
       \"description\": \"Push and pull images in every repository.\", \"allowedMemberTypes\": [\"User\", \"Application\"], \"isEnabled\": true},
      {\"id\": \"$ROLE_DELETE_ID\", \"value\": \"Registry.Delete\", \"displayName\": \"Registry admin\",
       \"description\": \"Delete, lock and unlock images in every repository.\", \"allowedMemberTypes\": [\"User\", \"Application\"], \"isEnabled\": true}]
  }" -o none
  # The web UI is part of this app: let it use the scope without a consent prompt.
  az rest --method PATCH --uri "$GRAPH/applications/$APP_OBJECT_ID" --headers Content-Type=application/json --body "{
    \"api\": {\"preAuthorizedApplications\": [{\"appId\": \"$ENTRA_CLIENT_ID\", \"delegatedPermissionIds\": [\"$SCOPE_ID\"]}]}
  }" -o none 2>/dev/null || echo "note: could not pre-authorize the web UI; users may see a one-time consent prompt" >&2
  SP_ID=$(az ad sp show --id "$ENTRA_CLIENT_ID" --query id -o tsv 2>/dev/null || az ad sp create --id "$ENTRA_CLIENT_ID" --query id -o tsv)
  # Only principals with a role assignment can get a token for the registry.
  az ad sp update --id "$ENTRA_CLIENT_ID" --set appRoleAssignmentRequired=true -o none
}

# resolve <client id | UPN | object id | group> -> directory object id
resolve_principal() {
  az ad sp show --id "$1" --query id -o tsv 2>/dev/null ||
    az ad user show --id "$1" --query id -o tsv 2>/dev/null ||
    az ad group show -g "$1" --query id -o tsv 2>/dev/null
}

# assign_role <comma-separated principals> <role id> <role name>
assign_role() {
  local p id out
  for p in ${1//,/ }; do
    if ! id=$(resolve_principal "$p") || [ -z "$id" ]; then
      echo "warning: $p not found in Entra ID; skipped" >&2
      continue
    fi
    if out=$(az rest --method POST --uri "$GRAPH/servicePrincipals/$SP_ID/appRoleAssignedTo" \
      --headers Content-Type=application/json \
      --body "{\"principalId\": \"$id\", \"resourceId\": \"$SP_ID\", \"appRoleId\": \"$2\"}" -o none 2>&1); then
      echo "granted $3 to $p"
    elif grep -qi "already exists" <<<"$out"; then
      echo "$p already has $3"
    else
      echo "warning: could not grant $3 to $p: $out" >&2
    fi
  done
}

if ! az group show -n "$RESOURCE_GROUP" >/dev/null 2>&1; then
  : "${LOCATION:?set LOCATION to create resource group $RESOURCE_GROUP}"
  az group create -n "$RESOURCE_GROUP" -l "$LOCATION" -o none
fi

# Keep the secrets of an existing deployment unless new ones are given.
existing_secret() {
  az containerapp secret show -n "$APP" -g "$RESOURCE_GROUP" --secret-name "$1" --query value -o tsv 2>/dev/null || true
}
GENERATED=()
PUSH_TOKEN=${PUSH_TOKEN:-}
if [ "$AUTH" != entra ] && [ -z "$PUSH_TOKEN" ]; then
  PUSH_TOKEN=$(existing_secret push-token)
  if [ -z "$PUSH_TOKEN" ]; then PUSH_TOKEN=$(openssl rand -hex 32); GENERATED+=(push); fi
fi
[ "$AUTH" = entra ] && PUSH_TOKEN=
if [ "${NO_PULL_TOKEN:-false}" = true ]; then
  PULL_TOKEN=
elif [ -z "${PULL_TOKEN:-}" ]; then
  PULL_TOKEN=$(existing_secret pull-token)
  if [ -z "$PULL_TOKEN" ]; then PULL_TOKEN=$(openssl rand -hex 32); GENERATED+=(pull); fi
fi
SIGNING_KEY=${SIGNING_KEY:-$(existing_secret signing-key)}
[ -n "$SIGNING_KEY" ] || SIGNING_KEY=$(openssl rand -hex 32)
ACCESS=
if [ -n "${ACCESS_FILE:-}" ]; then ACCESS=$(cat "$ACCESS_FILE"); fi

if [ -n "${CACHE_FILE:-}" ]; then CACHE=$(cat "$CACHE_FILE"); fi
CACHE=${CACHE:-$(existing_secret cache-config)}
[ "$CACHE" = none ] && CACHE=
if [ "${WEBHOOKS_FILE:-}" = none ]; then
  WEBHOOKS=
elif [ -n "${WEBHOOKS_FILE:-}" ]; then
  WEBHOOKS=$(cat "$WEBHOOKS_FILE")
else
  WEBHOOKS=$(existing_secret webhooks)
fi

ENTRA_PARAMS=()
if [ "$AUTH" != token ]; then
  if [ -z "${ENTRA_CLIENT_ID:-}" ]; then
    APP_REG="ociless-$NAME"
    ENTRA_CLIENT_ID=$(az ad app list --display-name "$APP_REG" --query "[0].appId" -o tsv)
    if [ -z "$ENTRA_CLIENT_ID" ]; then
      echo "creating app registration $APP_REG"
      ENTRA_CLIENT_ID=$(az ad app create --display-name "$APP_REG" \
        --sign-in-audience AzureADMyOrg --query appId -o tsv)
    fi
  fi
  configure_app_registration
  ENTRA_PARAMS=(entraClientId="$ENTRA_CLIENT_ID")
fi

PARAMS=(
  name="$NAME" image="$IMAGE"
  pushToken="$PUSH_TOKEN" pullToken="$PULL_TOKEN" accessConfig="$ACCESS" signingKey="$SIGNING_KEY"
  pushRepos="${PUSH_REPOS:-*}" pullRepos="${PULL_REPOS:-*}" publicRepos="${PUBLIC_REPOS:-}"
  immutableTags="${IMMUTABLE_TAGS:-}" cacheConfig="$CACHE" cacheTtl="${CACHE_TTL:-1h}" webhooks="$WEBHOOKS"
  ui="${UI:-true}" blobReads="${BLOB_READS:-redirect}" size="${SIZE:-xsmall}"
  minReplicas="${MIN_REPLICAS:-0}" maxReplicas="${MAX_REPLICAS:-3}"
  prune="${PRUNE:-true}" keepTags="${KEEP_TAGS:-10}" pinTags="${PIN_TAGS:-latest}" graceDays="${GRACE_DAYS:-14}"
  readOnly="${READ_ONLY:-false}"
)
PARAMS+=("${ENTRA_PARAMS[@]}")
[ -n "${ENVIRONMENT_ID:-}" ] && PARAMS+=(environmentId="$ENVIRONMENT_ID")
[ -n "${EXISTING_STORAGE_ACCOUNT_ID:-}" ] && PARAMS+=(existingStorageAccountId="$EXISTING_STORAGE_ACCOUNT_ID")
[ -n "${BLOB_ENDPOINT:-}" ] && PARAMS+=(blobEndpoint="$BLOB_ENDPOINT")

DEPLOYMENT="ociless-$(date +%Y%m%d%H%M%S)"
echo "deploying $IMAGE to $RESOURCE_GROUP"
HOST=$(az deployment group create -g "$RESOURCE_GROUP" -n "$DEPLOYMENT" \
  -f deploy/azure/main.bicep -p "${PARAMS[@]}" \
  --query properties.outputs.loginServer.value -o tsv)

if [ "$AUTH" != token ]; then
  if [ "${UI:-true}" = true ]; then
    az rest --method PATCH --uri "$GRAPH/applications/$APP_OBJECT_ID" --headers Content-Type=application/json \
      --body "{\"spa\": {\"redirectUris\": [\"https://$HOST/ui/\"]}}" -o none
  fi
  PUSHERS=${PUSHERS:-}
  DELETERS=${DELETERS:-}
  if [ "$ASSIGN_ME" = true ]; then
    ME=$(az ad signed-in-user show --query id -o tsv 2>/dev/null || true)
    if [ -n "$ME" ]; then
      PUSHERS="${PUSHERS:+$PUSHERS,}$ME"
      DELETERS="${DELETERS:+$DELETERS,}$ME"
    fi
  fi
  [ -n "$PUSHERS" ] && assign_role "$PUSHERS" "$ROLE_PUSH_ID" Registry.Push
  [ -n "${PULLERS:-}" ] && assign_role "$PULLERS" "$ROLE_PULL_ID" Registry.Pull
  [ -n "$DELETERS" ] && assign_role "$DELETERS" "$ROLE_DELETE_ID" Registry.Delete
  [ -n "$PUSHERS${PULLERS:-}$DELETERS" ] || echo "warning: nobody has a role yet; set PUSHERS/PULLERS/DELETERS and re-run" >&2
fi

echo
echo "registry:   $HOST"
[ "${UI:-true}" = true ] && echo "web UI:     https://$HOST/ui/"
for t in "${GENERATED[@]}"; do
  case $t in
    push) echo "push token: $PUSH_TOKEN" ;;
    pull) echo "pull token: $PULL_TOKEN" ;;
  esac
done
if [ ${#GENERATED[@]} -gt 0 ]; then
  echo "            (generated: store them now, e.g. as CI secrets; re-runs keep them)"
fi
if [ "$AUTH" != token ]; then
  cat <<MSG
entra:      scope api://$ENTRA_CLIENT_ID/.default (app roles Registry.Pull, Registry.Push, Registry.Delete)

sign in with your Entra ID (the token lasts about an hour):
  az account get-access-token --scope api://$ENTRA_CLIENT_ID/.default --query accessToken -o tsv |
    docker login $HOST -u 00000000-0000-0000-0000-000000000000 --password-stdin
or, without expiring logins, the credential helper (see docs/entra.md):
  {"credHelpers": {"$HOST": "ociless"}} in ~/.docker/config.json
MSG
fi
if [ "$AUTH" != entra ]; then
  cat <<MSG

try it (the first request after idle takes a few seconds):
  echo "\$PUSH_TOKEN" | docker login $HOST -u ci --password-stdin
  docker tag <image> $HOST/<project>/<app>:<tag> && docker push $HOST/<project>/<app>:<tag>
MSG
fi
