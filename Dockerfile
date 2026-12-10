# ociless: one static binary on distroless, about 25 MB.
#
#   docker build -t ociless .
#   docker run -p 5000:5000 -e OCILESS_OPEN=true ociless          # local directory storage in /data
#
# Multi-arch (what CI publishes to ghcr.io/nquandt/ociless). The build stage
# runs on the build machine and cross-compiles, so arm64 needs no emulation:
#   docker buildx build --platform linux/amd64,linux/arm64 .
# Docker Hub rate limits:  --build-arg GO_IMAGE=mirror.gcr.io/library/golang:1.26
# Behind a TLS-intercepting proxy, pass its CA:  --secret id=extra_ca,src=<ca.pem>
ARG GO_IMAGE=golang:1.26
ARG BASE=gcr.io/distroless/static-debian12:nonroot

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
ARG TARGETOS=linux TARGETARCH VERSION=dev
ENV CGO_ENABLED=0 GOFLAGS=-trimpath
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=secret,id=extra_ca,required=false \
    if [ -f /run/secrets/extra_ca ]; then cat /run/secrets/extra_ca >> /etc/ssl/certs/ca-certificates.crt; fi && \
    go mod download
COPY . .
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH go build -ldflags="-s -w -X main.version=${VERSION}" -o /out/ociless ./cmd/ociless && \
    mkdir -p /out/data

FROM ${BASE}
LABEL org.opencontainers.image.source=https://github.com/nquandt/ociless \
      org.opencontainers.image.description="Scale-to-zero OCI registry on object storage (Azure Blob)"
COPY --from=build /out/ociless /usr/local/bin/ociless
COPY --from=build --chown=65532:65532 /out/data /data
ENV OCILESS_DATA_DIR=/data
EXPOSE 5000
HEALTHCHECK --interval=30s --timeout=5s CMD ["/usr/local/bin/ociless", "health"]
ENTRYPOINT ["/usr/local/bin/ociless"]
CMD ["serve"]
