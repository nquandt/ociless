#!/usr/bin/env bash
# Runs the OCI distribution-spec conformance suite against a registry.
#
#   ./scripts/conformance.sh                      # starts ociless (local directory storage) on :5099
#   REGISTRY=localhost:5000 ./scripts/conformance.sh   # an already running registry
#
# Environment: REGISTRY, TOKEN (push token; default the one this script
# starts ociless with), SPEC_REF (distribution-spec git ref, default main).
# Needs go and git. Results: ./conformance-results/ (report.html, junit.xml).
set -euo pipefail
cd "$(dirname "$0")/.."
WORK=$(mktemp -d)
trap 'if [ -n "${PID:-}" ]; then kill "$PID" 2>/dev/null || true; fi; rm -rf "$WORK"' EXIT

TOKEN=${TOKEN:-conformance-token-0123456789}
if [ -z "${REGISTRY:-}" ]; then
  REGISTRY=localhost:5099
  go build -o "$WORK/ociless" ./cmd/ociless
  OCILESS_LISTEN=:5099 OCILESS_DATA_DIR="$WORK/data" OCILESS_PUSH_TOKEN=$TOKEN \
    "$WORK/ociless" serve >"$WORK/ociless.log" 2>&1 &
  PID=$!
  for _ in $(seq 50); do curl -fs "http://$REGISTRY/healthz" >/dev/null && break; sleep 0.1; done
fi

git clone -q --depth 1 --branch "${SPEC_REF:-main}" https://github.com/opencontainers/distribution-spec "$WORK/spec"
(cd "$WORK/spec/conformance" && go test -c -o "$WORK/conformance.test")

mkdir -p conformance-results
export OCI_REGISTRY=$REGISTRY OCI_TLS=${OCI_TLS:-disabled} OCI_USERNAME=ociless OCI_PASSWORD=$TOKEN \
  OCI_VERSION=1.1 OCI_LOG=warn OCI_RESULTS_DIR=$PWD/conformance-results
"$WORK/conformance.test"
