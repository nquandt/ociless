#!/usr/bin/env bash
# The whole loop on your laptop: start ociless (with Azurite) from the
# repository's compose.yaml, build this app, push it, delete the local copy,
# pull it back from the registry and run it.
#
#   ./examples/hello/run-local.sh
#
# OCILESS_PORT=5050 if port 5000 is taken (macOS AirPlay Receiver).
set -euo pipefail
cd "$(dirname "$0")"
PORT=${OCILESS_PORT:-5000}
REG=localhost:$PORT
IMG=$REG/demo/hello:$(date +%Y%m%d%H%M%S)

echo "1. registry"
(cd ../.. && OCILESS_PORT=$PORT docker compose up -d --wait registry 2>/dev/null || OCILESS_PORT=$PORT docker compose up -d registry)
for _ in $(seq 30); do curl -fs "http://$REG/v2/" >/dev/null && break; sleep 1; done

echo "2. build and push $IMG"
docker build -q -t "$IMG" --build-arg APP_VERSION="${IMG##*:}" .
docker push -q "$IMG"

echo "3. pull it back from the registry"
docker rmi -f "$IMG" >/dev/null
docker pull -q "$IMG"

echo "4. run"
docker rm -f hello-ociless >/dev/null 2>&1 || true
docker run -d --rm --name hello-ociless -p 8080:8080 "$IMG" >/dev/null
for _ in $(seq 20); do curl -fs localhost:8080 && break; sleep 0.5; done
docker rm -f hello-ociless >/dev/null

echo
echo "tags in demo/hello: $(curl -s "http://$REG/v2/demo/hello/tags/list")"
echo "stop the registry: (cd ../.. && docker compose down)   delete its images too: docker compose down -v"
