# Pull-through cache and import

## Pull-through cache

A cache rule makes the repositories under a prefix a mirror of another
registry. The first pull of an image fetches it from the upstream and keeps
it; later pulls are served from Blob Storage like any other image, also when
the upstream is down or rate-limits you.

```bash
OCILESS_CACHE="docker.io=docker.io,mcr=mcr.microsoft.com,ghcr.io=ghcr.io"
```

```bash
docker pull <host>/docker.io/library/nginx:1.27      # Docker Hub's library/nginx
docker pull <host>/docker.io/nginx:1.27              # same: single names get library/
docker pull <host>/mcr/dotnet/aspnet:8.0             # mcr.microsoft.com/dotnet/aspnet
```

In Kubernetes or Container Apps, use the mirrored name in the image
reference. In a Dockerfile, `FROM <host>/docker.io/library/node:22` keeps CI
builds off Docker Hub's limits.

| | |
| --- | --- |
| Tags | served from the cache for `OCILESS_CACHE_TTL` (default `1h`, per rule `ttl`), then checked against the upstream with a HEAD request (Docker Hub does not count HEAD requests against its pull limit). Unchanged: the TTL restarts; moved: the new manifest is fetched. Upstream unreachable: the cached tag is served (logged as a warning). |
| Digests | content addressed: fetched once, never checked again |
| Layers | fetched on first request and stored once (shared with every repository that has the same layer) |
| Multi-platform images | the index is cached; each platform's manifest and layers when a client of that platform pulls it |
| Concurrent pulls | one upstream fetch per manifest or layer; the other requests wait for it (a rollout of 50 pods fetches each layer once) |
| Access | the same as other repositories: callers need pull access on `<prefix>/...` (`OCILESS_PUBLIC_REPOS=docker.io/*` makes the mirror public) |
| Pushes | refused under a cache prefix; deleting a tag forces a fresh fetch |
| Retention | cached repositories are pruned like any other (keep N tags, grace) |
| Upstream errors | 404 → not found, 429 → 429 (with the upstream's message), others → 502 |

Upstream credentials (Docker Hub's limits are per IP when anonymous: 100
pulls per 6 hours; a free account gets 200) go in the JSON form, which is
kept as a Container Apps secret:

```json
[
  {"prefix": "docker.io", "upstream": "docker.io", "username": "myuser", "password": "<access token>", "ttl": "6h"},
  {"prefix": "mcr", "upstream": "mcr.microsoft.com"},
  {"prefix": "corp", "upstream": "corp.azurecr.io", "username": "<token name>", "passwordEnv": "CORP_ACR_TOKEN"}
]
```

`passwordEnv` reads the password from another environment variable. With
`deploy.sh`: `CACHE=docker.io=docker.io,mcr=mcr.microsoft.com` or
`CACHE_FILE=cache.json` (Bicep: `cacheConfig`, `cacheTtl`).

The upstream can be any registry that speaks the distribution API with
anonymous, Basic or Docker-token auth: Docker Hub, GHCR, MCR, Quay, ECR
public, ACR (with a token), another ociless.

## Import

`import` copies an image, every platform of it, from another registry into
this one, server side: the bytes go from the source to Blob Storage without
passing through your machine.

```bash
ociless import -registry https://<host> -token $PUSH_TOKEN docker.io/library/redis:7.4 base/redis:7.4
ociless import -registry https://<host> ghcr.io/org/app@sha256:… team-a/app:v1   # Entra sign-in, no -token
ociless import -registry https://<host> -username me -password $SRC_TOKEN private.example.com/x:1 x:1
```

or `POST /ociless/api/import` with `{"source": "...", "target": "repo[:tag]",
"username": "...", "password": "..."}` (push access on the target). Without a
target it keeps the source's repository and tag. Source credentials default
to a cache rule's credentials for the same host. Immutable and locked tags
are respected, and the import sends an `import` webhook event.

Imports only reach public addresses: the registry refuses to connect to
loopback, private and link-local (metadata service) addresses, so a caller
with push access cannot make it fetch from your network. Set
`OCILESS_IMPORT_PRIVATE=true` to allow them (local setups).

`crane copy`, `oras cp`, `skopeo copy` and `docker buildx imagetools create`
do the same from a client, if you prefer.
