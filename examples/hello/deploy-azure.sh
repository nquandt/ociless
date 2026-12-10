#!/usr/bin/env bash
# Build the example locally, push it to your ociless registry in Azure, and
# run it as a Container App that pulls from the registry.
#
#   RESOURCE_GROUP=rg-ociless PUSH_TOKEN=... PULL_TOKEN=... ./examples/hello/deploy-azure.sh
#
# Deploy the registry first (deploy/azure/deploy.sh); this uses its resource
# group, environment and tokens. NAME is the registry's name prefix (default ociless).
set -euo pipefail
cd "$(dirname "$0")"
: "${RESOURCE_GROUP:?set RESOURCE_GROUP (the registry's)}"
: "${PUSH_TOKEN:?set PUSH_TOKEN}" "${PULL_TOKEN:?set PULL_TOKEN}"
NAME=${NAME:-ociless}

REG=$(az containerapp show -n "ca-$NAME" -g "$RESOURCE_GROUP" --query properties.configuration.ingress.fqdn -o tsv)
ENV_ID=$(az containerapp show -n "ca-$NAME" -g "$RESOURCE_GROUP" --query properties.managedEnvironmentId -o tsv)
TAG=$(git rev-parse --short HEAD 2>/dev/null || date +%s)
IMG="$REG/demo/hello:$TAG"

echo "building and pushing $IMG"
echo "$PUSH_TOKEN" | docker login "$REG" -u ci --password-stdin
docker build -q --platform linux/amd64 -t "$IMG" --build-arg APP_VERSION="$TAG" .
docker push -q "$IMG"

echo "deploying the app"
URL=$(az deployment group create -g "$RESOURCE_GROUP" -n "hello-$TAG" -f app.bicep \
  -p environmentId="$ENV_ID" registry="$REG" image="demo/hello:$TAG" registryToken="$PULL_TOKEN" \
  --query properties.outputs.url.value -o tsv)
echo "app: $URL"
curl -s --retry 5 --retry-all-errors --max-time 60 "$URL"
