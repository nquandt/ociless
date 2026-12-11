# Setting up ociless

1. [Run it locally](#1-run-it-locally)
2. [Deploy to Azure](#2-deploy-to-azure)
3. [Tokens and access](#3-tokens-and-access)
4. [Push from CI](#4-push-from-ci)
5. [Pull images](#5-pull-images)
6. [Retention](#6-retention)
7. [Operations](#7-operations)
8. [Limits](#8-limits)
9. [Troubleshooting](#9-troubleshooting)

More: [Entra ID sign-in](entra.md) · [pull-through cache and import](cache.md) ·
[locks and immutable tags](locks.md) · [webhooks and Event Grid](webhooks.md) ·
[replicas](replicas.md) · [scanning and signing](scanning.md)

## 1. Run it locally

```bash
docker compose up -d                 # ociless + Azurite, registry on localhost:5000
```

```bash
docker tag alpine localhost:5000/demo/alpine:1
docker push localhost:5000/demo/alpine:1
docker pull localhost:5000/demo/alpine:1
```

The local stack is the same image and the same storage code as in Azure;
Azurite stands in for Blob Storage. Differences on purpose:

- **No auth** (`OCILESS_OPEN=true`). To try tokens locally:
  `OCILESS_OPEN=false OCILESS_PUSH_TOKEN=$(openssl rand -hex 24) docker compose up -d`.
- **Layers stream through the registry** (`OCILESS_BLOB_READS=proxy`),
  because the Docker daemon can't reach `azurite:10000`. To try the Azure
  behaviour (a 307 to a signed Blob URL), publish Azurite's port
  (`ports: ["10000:10000"]`) and set `OCILESS_BLOB_READS=redirect` and
  `OCILESS_REDIRECT_ENDPOINT=http://localhost:10000/devstoreaccount1`.

Port 5000 is taken by AirPlay Receiver on macOS: `OCILESS_PORT=5050 docker compose up -d`
and use `localhost:5050/...`.

`docker compose run --rm registry prune --dry-run` runs the prune locally.

**Without Docker Compose.** `go run ./cmd/ociless serve` with
`OCILESS_OPEN=true` serves from `./data`. A single machine with a disk can
run it this way for real; Blob Storage is what makes scale to zero possible.

**From other machines.** Docker only allows plain HTTP for `localhost`. To
push from another machine, put ociless behind TLS (Azure does that for you),
or add the host to the daemon's `insecure-registries`.

## 2. Deploy to Azure

Needs `az` (logged in: `az login`) and `openssl`.

```bash
RESOURCE_GROUP=rg-ociless LOCATION=eastus ./deploy/azure/deploy.sh
```

It creates the resource group if needed, deploys
[`deploy/azure/main.bicep`](../deploy/azure/main.bicep), and prints:

```text
registry:   ca-ociless.<id>.eastus.azurecontainerapps.io
push token: <64 hex characters>
pull token: <64 hex characters>
```

Store both tokens now (CI secrets, a password manager). Re-running the script
keeps them; set `PUSH_TOKEN` / `PULL_TOKEN` to rotate.

What gets created:

| Resource | |
| --- | --- |
| Storage account + `ociless` container | shared keys disabled, no public blobs, TLS 1.2, soft delete 2 days, a lifecycle rule that removes unfinished uploads after a day |
| Managed identity `id-<name>` | Storage Blob Data Contributor on the account |
| Log Analytics workspace + Container Apps environment | skipped with `ENVIRONMENT_ID=<existing environment>` |
| Container App `ca-<name>` | the registry: external HTTPS, 0 to 3 replicas, 0.25 vCPU / 0.5 GiB |
| Container Apps Job `job-<name>-prune` | `ociless prune` daily at 03:17 UTC |

Options (environment variables of `deploy.sh`):

| | Default | |
| --- | --- | --- |
| `NAME` | `ociless` | resource name prefix |
| `IMAGE` | `ghcr.io/nquandt/ociless:latest` | pin `sha-<7>` or a version for repeatable deploys |
| `PUSH_REPOS` / `PULL_REPOS` | `*` | what the two tokens cover |
| `PUBLIC_REPOS` | | anonymous pulls, e.g. `public/*` |
| `ACCESS_FILE` | | more tokens, see [Tokens](#3-tokens-and-access) |
| `BLOB_READS` | `redirect` | `proxy` if clients must not reach the storage account |
| `SIZE` | `xsmall` | `small`, `medium` |
| `MIN_REPLICAS` / `MAX_REPLICAS` | `0` / `3` | `1` removes the cold start (and the scale to zero) |
| `PRUNE`, `KEEP_TAGS`, `PIN_TAGS`, `GRACE_DAYS` | `true`, `10`, `latest`, `14` | retention |
| `ENVIRONMENT_ID` | | put the registry in the Container Apps environment your apps use |

Check it (the first request after deploy or idle takes a few seconds):

```bash
curl -s -u ci:$PUSH_TOKEN https://$REGISTRY/v2/       # {}
echo "$PUSH_TOKEN" | docker login $REGISTRY -u ci --password-stdin
```

**The image ociless itself runs.** Container Apps pulls
`ghcr.io/nquandt/ociless`, a public image built by this repository's CI.
To run your own build, push it to any registry Container Apps can pull from
and pass `IMAGE=...`. (ociless can't host its own image: it has to be running
to serve it.)

**Custom domain.** Add one to the Container App
(`az containerapp hostname add` and `bind`) and use it as the registry name.
Nothing in ociless needs to change: the token endpoint is derived from the
request's host.

## 3. Tokens and access

Every request is one of:

- **Basic auth with a static token.** Any username; the token is the
  password. `docker login`, Container Apps, Kubernetes pull secrets.
- **A bearer token minted by `GET /token`.** docker, containerd, podman,
  crane, oras and helm do this on their own after `docker login`: they ask
  for a token scoped to one repository (`repository:acme/api:pull,push`), and
  ociless grants the part of the scope the static token allows. Minted tokens
  last 15 minutes by default.
- **An Entra ID access token** for the registry's app registration, as the
  password or as a bearer token, when Entra is configured: see
  [entra.md](entra.md).
- **Anonymous.** Only repositories in `OCILESS_PUBLIC_REPOS`.

### Patterns

| Pattern | Covers |
| --- | --- |
| `*` | every repository |
| `acme/*` | `acme/api`, `acme/web`, `acme/tools/cli` |
| `acme/api` | exactly that one |

Push includes pull. Delete is separate (the push token from the environment
variables has it).

### One registry, several projects

Give each project its own tokens with `OCILESS_ACCESS` (a JSON list; in Azure,
`ACCESS_FILE=access.json ./deploy/azure/deploy.sh` stores it as a secret):

```json
[
  { "name": "acme-ci",   "tokenSha256": "9f2c…", "push": ["acme/*"], "delete": ["acme/*"] },
  { "name": "acme-run",  "tokenSha256": "1b7e…", "pull": ["acme/*"] },
  { "name": "beta-ci",   "token": "<secret, 16+ characters>", "push": ["beta/*"] }
]
```

`tokenSha256` keeps the secret out of the config: generate a token with
`openssl rand -hex 32`, hash it with `ociless hash <token>` (or
`printf %s <token> | sha256sum`), and give the token itself only to the
project. The `name` shows up in the request log (`sub=acme-ci`).

### Short-lived tokens for jobs

A job or a deploy can get a token that works for a short time and one
repository, minted from a static token:

```bash
ociless grant -registry $REGISTRY -token $PUSH_TOKEN -scope acme/api:pull -ttl 30m
# or: curl -s -u ci:$PUSH_TOKEN "https://$REGISTRY/token?scope=repository:acme/api:pull&expires_in=1800" | jq -r .token
```

It works as a password (`docker login -u grant -p <token>`) and as a bearer
token. It never outlives itself (tokens minted from it expire with it), never
covers more than the static token it came from, and stops working when that
static token is removed or rotated. Longest lifetime: `OCILESS_MAX_TOKEN_TTL`
(24 hours).

### Rotating

Deploy with a new `PUSH_TOKEN` / `PULL_TOKEN` (or a changed `ACCESS_FILE`).
The old token stops working when the new revision is live, and so do tokens
minted from the old ones. Update CI secrets and the `registries` password of
apps that pull, in that order, then redeploy.

## 4. Push from CI

Any CI that can run `docker login` works. The registry may be asleep: the
first request wakes it in a few seconds, well inside client timeouts.

**GitHub Actions** (full workflow: [examples/hello/github-workflow.yml](../examples/hello/github-workflow.yml)):

```yaml
- uses: docker/setup-buildx-action@v3
- uses: docker/login-action@v3
  with:
    registry: ${{ vars.REGISTRY }}
    username: ci
    password: ${{ secrets.REGISTRY_PUSH_TOKEN }}
- uses: docker/build-push-action@v6
  with:
    push: true
    tags: |
      ${{ vars.REGISTRY }}/acme/api:${{ github.sha }}
      ${{ vars.REGISTRY }}/acme/api:latest
```

**Azure DevOps**: a Docker registry service connection of type "Others" with
the registry URL, any username and the push token; then `Docker@2` with
`buildAndPush`.

**GitLab**: `docker login -u ci -p "$REGISTRY_PUSH_TOKEN" "$REGISTRY"` in
`before_script`.

**Tagging.** Tag every build with the commit (deploys use it) and move one
stable tag (`latest`, or `prod` when you deploy). The prune keeps the newest
tags and every pinned tag, so pin the one production runs on.

Multi-arch images (`platforms: linux/amd64,linux/arm64`), build caches stored
as images (`cache-to: type=registry,ref=$REGISTRY/acme/api:cache`), SBOMs and
provenance attestations all work: they are ordinary OCI manifests and blobs.

## 5. Pull images

Use the pull token (or a project's own pull token) with any username.

**Container Apps.**

```bicep
configuration: {
  secrets: [{ name: 'registry-token', value: pullToken }]
  registries: [{ server: 'ca-ociless.<id>.<region>.azurecontainerapps.io', username: 'pull', passwordSecretRef: 'registry-token' }]
}
template: { containers: [{ image: 'ca-ociless.<id>.<region>.azurecontainerapps.io/acme/api:<sha>', … }] }
```

or `az containerapp registry set -n <app> -g <rg> --server <registry> --username pull --password <token>`.
The app pulls when a replica starts, so an app that scales from zero may wake
the registry too; that adds a few seconds to its cold start. A complete
example: [examples/hello/app.bicep](../examples/hello/app.bicep).

**AKS / Kubernetes.**

```bash
kubectl create secret docker-registry ociless --docker-server=$REGISTRY \
  --docker-username=pull --docker-password=$PULL_TOKEN
```

and `imagePullSecrets: [{ name: ociless }]` in the pod spec (or on the
service account).

**docker, podman, nerdctl.** `docker login $REGISTRY -u pull`, then pull.

**Helm charts and other artifacts.** Helm 3.8+ stores charts as OCI
artifacts:

```bash
helm registry login $REGISTRY -u ci -p $PUSH_TOKEN
helm push mychart-0.1.0.tgz oci://$REGISTRY/acme/charts
helm install demo oci://$REGISTRY/acme/charts/mychart --version 0.1.0
```

[oras](https://oras.land) stores any file the same way (`oras push
$REGISTRY/acme/files:v1 ./report.pdf`), and cosign and notation attach
signatures through the referrers API.

**Pull by digest** (`acme/api@sha256:…`) where you can: it can't change when
a tag moves. Keep the digest reachable from a kept tag, though, or the prune
will remove it after the grace age (see [Retention](#6-retention)).

## 6. Retention

Every push of a moving tag (`latest`) leaves the previous image behind,
untagged. Without cleanup a registry grows without limit. `ociless prune`
does three things, in order:

1. **Unfinished uploads** older than `OCILESS_UPLOAD_TTL` (24 h) are removed.
2. **Tag retention**, per repository: the newest `OCILESS_KEEP_TAGS` tags by
   push time are kept, plus every tag matching `OCILESS_PIN_TAGS` (pins
   don't count against the number). Other tags are deleted.
3. **Mark and sweep.** From the kept tags (and every manifest younger than
   the grace age), the prune walks index children, configs and layers, and
   referrers (signatures, SBOMs, attestations). Manifests it doesn't reach are
   removed from the repository, and content no repository links to any more
   is deleted once it is older than `OCILESS_GRACE` (14 days).

The grace age protects pushes in progress (their layers exist before their
manifest) and images that were untagged recently. `OCILESS_KEEP_UNTAGGED=true`
keeps untagged images for good.

```bash
ociless prune --dry-run         # prints a JSON report; deletes nothing
```

In Azure the job runs daily (`pruneSchedule`, `keepTags`, `pinTags`,
`graceDays` in the template). Start it now, or read its last report:

```bash
az containerapp job start -n job-ociless-prune -g rg-ociless
az containerapp job execution list -n job-ociless-prune -g rg-ociless -o table
```

**Undo.** Blob soft delete (2 days by default, `softDeleteDays`) keeps
deleted blobs restorable: `az storage blob undelete` per blob, or the
portal's "Show deleted blobs". After that window it is gone.

**What production runs on must be kept.** A Container App that scales from
zero pulls its image again. If that image is neither among the newest tags
nor pinned, and older than the grace age, it is gone. Pin the production tag
(`PIN_TAGS=latest,prod`), or deploy by commit tag and keep `KEEP_TAGS` larger
than the number of builds between deploys.

## 7. Operations

**Logs.** Every request is one line: method, path, status, bytes, time and
the token name (`sub`). In Azure (JSON):

```bash
az containerapp logs show -n ca-ociless -g rg-ociless --follow
```

**Upgrades.** Deploy a newer `IMAGE` (pin `sha-<7>`). The registry is
stateless, so revisions swap without a hand-over; uploads in progress on the
old revision fail and clients retry them.

**Health.** `/healthz` (process up, no storage call) and `/readyz` (storage
reachable).

**Storage layout** (also in [architecture.md](architecture.md#storage-layout)):
`blobs/sha256/<hex>` content, `repositories/<name>/_tags|_manifests|_layers|_referrers/…`
per repository, `catalog/<name>`, `_uploads/<id>`. Deleting
`repositories/<name>/` and `catalog/<name>` removes a repository; the next
prune deletes its content.

**Backups.** Blob soft delete covers mistakes. For a copy elsewhere,
`az storage copy` (or `azcopy`) the container, or mirror the images you care
about with `crane copy` / `oras copy`.

**Moving from ACR.** `crane copy <acr>.azurecr.io/acme/api:1.4 $REGISTRY/acme/api:1.4`
per image (or `oras cp -r` to bring signatures along), then point CI and the
apps at the new registry.

## 8. Limits

- **Cold start.** The first request after the registry scaled to zero waits
  for a replica: a few seconds, nearly all of it Container Apps placing the
  replica. ociless keeps its own part small: the image is two layers and
  about 6 MB compressed, the process listens within ~20 ms, and the storage
  setup (managed-identity token, container check, the key that signs
  redirect URLs) runs in the background while the client's first requests
  (`/v2/`, the token), which don't touch storage, are answered. Clients
  don't time out on this. `MIN_REPLICAS=1` removes it.
- **One request per layer push, up to about 4 minutes.** Container Apps ends
  requests after 240 seconds. Docker and buildkit push each layer in one
  request: a layer of a few GB from a CI runner fits easily; a very large
  layer over a slow link may not. Clients that upload in chunks are not
  affected.
- **Signed URLs.** With `redirect`, clients download layers from
  `<account>.blob.core.windows.net` with a URL that works for 10 minutes for
  that one blob. Clients that can't reach the storage account (strict egress
  rules) need `BLOB_READS=proxy`.
- **Content is shared.** Two repositories with the same layer store it once.
  Access is still per repository: a client can only read a layer through a
  repository it may pull from and that has the layer.
- **Not built in:** vulnerability scanning (scan in CI: [scanning.md](scanning.md)),
  writes in several regions (read-only [replicas](replicas.md) only), and
  managed-identity pulls by Container Apps or AKS (they only do that for
  ACR; use a pull token).

## 9. Troubleshooting

| Symptom | Cause and fix |
| --- | --- |
| `http: server gave HTTP response to HTTPS client` | a non-localhost HTTP registry: use the Azure URL (HTTPS), `localhost`, or `insecure-registries` |
| `unauthorized: authentication required` | no or wrong token, or a private repository pulled anonymously: `docker login` again |
| `denied: … may not push acme/x` | the token's patterns don't cover the repository |
| `MANIFEST_BLOB_UNKNOWN` on push | a layer the manifest names isn't in this repository: re-push (the client uploads it), or the prune removed it mid-push (rare; retry) |
| Container App can't pull (`ImagePullBackOff`, "unauthorized") | the `registries` password is not a token with pull on that repository, or was rotated |
| `blob unknown` for an image that used to work | the prune removed it: pin the tag, raise `KEEP_TAGS`; restore within the soft delete window |
| First push after deploy fails with 500, and the log shows 403 from storage | the identity's role assignment takes a minute or two to apply: wait and push again |
| `docker login` hangs ~10 s once | the registry was scaled to zero; that's the cold start |
| `docker compose up` fails on port 5000 | macOS AirPlay: `OCILESS_PORT=5050` |
| `denied: tag … is locked` / `is immutable` | a lock or `OCILESS_IMMUTABLE_TAGS` protects the tag: push a new tag, or unlock it ([locks.md](locks.md)) |
| `405 … read-only` | a replica (`OCILESS_READ_ONLY`): push to the primary |
| Entra login: `unauthorized` | the token is for another app or tenant, or expired (about an hour): get a new one, or use the credential helper ([entra.md](entra.md)) |
| Cache pull: `429` / `TOOMANYREQUESTS` | the upstream rate-limits this registry (Docker Hub anonymous: 100 pulls per 6 hours per IP): add upstream credentials ([cache.md](cache.md)) |
