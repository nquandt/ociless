# ociless

A container registry for proofs of concept, without the registry bill.
Images live in Azure Blob Storage; a small Container App serves the OCI
registry API only while someone pushes or pulls, and scales to zero the
rest of the time. You build images somewhere else (GitHub Actions, your
laptop) and push them here, like any registry. ociless doesn't build images.

- **[Setup guide](docs/setup.md)**: local, Azure, tokens, pushing from CI, pulling from Container Apps / AKS / docker, retention, troubleshooting
- **[How it works](docs/architecture.md)**: diagrams of push, pull, storage layout, auth and prune
- **[Why it is built this way](docs/why.md)**: the design decisions, the alternatives, and beyond OCI
- **[Cost estimate](docs/cost-estimate.md)**: a month of a small team vs Azure Container Registry
- **[ociless and ACR](docs/acr-comparison.md)**: feature by feature against Basic, Standard and Premium, and one registry per team (landing zones)
- Features: [Entra ID sign-in](docs/entra.md) · [web UI](#web-ui) · [pull-through cache and import](docs/cache.md) · [locks and immutable tags](docs/locks.md) · [webhooks and Event Grid](docs/webhooks.md) · [read-only replicas in other regions](docs/replicas.md) · [scanning and signing](docs/scanning.md) · [pulls from Container Apps, AKS and ACI](docs/managed-identity.md)
- [Azure template reference](deploy/azure/README.md)
- **[Example](examples/hello)**: build in GitHub Actions, push to ociless, run on Container Apps

```
 CI / laptop                      Container App (0..3 replicas)            Blob Storage
 docker push ──── HTTPS ───────▶  ociless serve                ── writes ─▶ blobs/sha256/…   (content)
                                  · checks tokens and scopes               repositories/…    (tags, links)
 docker pull ──── HTTPS ───────▶  · verifies digests on upload
      ▲                           · 307 to a signed Blob URL ─┐
      └────── layer bytes, straight from Blob ◀──────────────┘
                                  Container Apps Job, daily:  ociless prune  (retention)
```

A registry is files named by their SHA-256 plus small JSON manifests and
tags, so object storage holds it well. ociless adds the part that needs
code: the OCI distribution API, digest checks, per-project tokens, and
cleanup.

| | Azure Container Registry Basic | ociless |
| --- | --- | --- |
| Fixed price | about $5 a month, always | none: the app scales to zero |
| Storage | 10 GB included, then about $0.10 per GB-month | Blob Hot LRS, about $0.02 per GB-month |
| Builds (`az acr build`, tasks) | yes, billed per second | no: build in CI |
| Retention | purge tasks you schedule (billed per run); untagged-manifest retention is Premium only | built in: keep N tags, pins, mark and sweep |
| Push / pull | docker, containerd, podman, crane, oras, helm | the same (OCI distribution 1.1, passes the conformance suite) |
| Auth | Entra ID, admin user, scoped tokens | Entra ID (app roles, per-repository by user, group or identity), static tokens per project, short-lived scoped tokens, anonymous public pulls |
| Extras | webhooks, locks, import, cache (Standard+), geo-replication (Premium) | webhooks, locks and immutable tags, import, pull-through cache, read-only replicas, web UI |
| Cold start | none | a few seconds on the first request after idle |

Prices are approximate; see [docs/cost-estimate.md](docs/cost-estimate.md).

## Good fit / not a fit

- **Good:** POCs, demos, side projects, internal tools, and anything whose
  images are pushed a few times a day and pulled when a container starts.
  One registry for several projects, each with its own push and pull tokens.
- **Also good:** one registry per team where every team owns its resources
  (landing zones): no fixed fee per registry. See
  [docs/acr-comparison.md](docs/acr-comparison.md).
- **Not a fit:** heavy public pull traffic, registry-side vulnerability
  scanning (scan in CI instead: [docs/scanning.md](docs/scanning.md)),
  writes in several regions, Container Apps / AKS pulling with a managed
  identity (that only works with ACR; use a pull token), or zero cold start
  on every pull (set `MIN_REPLICAS=1` to remove it, at the cost of an
  always-on replica). A managed registry or Harbor is better there.

## Start here: let your agent set it up

In your own project, paste this into Claude Code (or another coding agent):

```text
Add a container registry to this project with ociless: follow https://raw.githubusercontent.com/nquandt/ociless/main/skills/ociless/SKILL.md
```

It looks at your project, runs ociless locally next to your app, pushes and
pulls your image through it, and wires your CI to push there. Ask for Azure
when you want it ("now deploy the registry to Azure"). You need Docker; Azure
needs the `az` CLI.

To keep the skill installed in Claude Code instead:

```bash
claude plugin install ociless --marketplace nquandt/ociless
```

Then ask for it ("add ociless to this project") or run `/ociless:ociless`.
The skill is in [skills/ociless](skills/ociless/SKILL.md).

## Run it locally

```bash
docker compose up -d
```

Docker trusts `localhost` registries, so plain HTTP works with no daemon
settings:

```bash
docker tag alpine localhost:5000/demo/alpine:1
docker push localhost:5000/demo/alpine:1
docker pull localhost:5000/demo/alpine:1
curl -s localhost:5000/v2/demo/alpine/tags/list
```

Images are stored in Azurite (a local Blob Storage), so they survive
`docker compose down`; `docker compose down -v` deletes them. Local runs have
no auth by default. `examples/hello/run-local.sh` does the whole loop
(build, push, delete, pull, run).

Without Docker Compose, the binary also runs on a local directory:

```bash
go run ./cmd/ociless serve        # OCILESS_OPEN=true OCILESS_DATA_DIR=./data, on :5000
```

## Deploy to Azure

```bash
RESOURCE_GROUP=rg-ociless LOCATION=eastus ./deploy/azure/deploy.sh
```

It deploys `deploy/azure/main.bicep` (storage account, managed identity,
Container Apps environment, the registry app, the prune job) with the
published image, generates a push token and a pull token, and prints them
with the registry's host name. Nothing is built and no registry is needed to
run it. See [docs/setup.md](docs/setup.md#2-deploy-to-azure).

## Push from CI

```yaml
- uses: docker/login-action@v3
  with:
    registry: ${{ vars.REGISTRY }}            # ca-ociless.<id>.<region>.azurecontainerapps.io
    username: ci                              # any username
    password: ${{ secrets.REGISTRY_PUSH_TOKEN }}
- uses: docker/build-push-action@v6
  with:
    push: true
    tags: ${{ vars.REGISTRY }}/acme/api:${{ github.sha }}
```

A full workflow, with a deploy step: [examples/hello/github-workflow.yml](examples/hello/github-workflow.yml).

## Pull from Container Apps

```bicep
configuration: {
  secrets: [{ name: 'registry-token', value: pullToken }]
  registries: [{ server: registryHost, username: 'pull', passwordSecretRef: 'registry-token' }]
}
```

AKS, plain Kubernetes, docker and podman use the same username and token:
[docs/setup.md](docs/setup.md#5-pull-images).

## Tokens and access

Each token gets repository patterns for pull, push and delete: `*` (all),
`acme/*` (a project), `acme/api` (one repository). The username is ignored;
the token is the password.

| Setting | Gives |
| --- | --- |
| `OCILESS_PUSH_TOKEN` | push, pull and delete in `OCILESS_PUSH_REPOS` (default `*`) |
| `OCILESS_PULL_TOKEN` | pull in `OCILESS_PULL_REPOS` (default `*`) |
| `OCILESS_PUBLIC_REPOS` | anonymous pulls, e.g. `public/*` |
| `OCILESS_ACCESS` | more tokens as JSON, one per project: `[{"name":"acme-ci","tokenSha256":"…","push":["acme/*"]}]` |

Clients log in with a static token and get short-lived tokens scoped to one
repository (the Docker token flow). `ociless grant` mints one for a job,
for example 30 minutes of pull on one repository:

```bash
ociless grant -registry $REGISTRY -token $PUSH_TOKEN -scope acme/api:pull -ttl 30m
```

Details, and rotation: [docs/setup.md](docs/setup.md#3-tokens-and-access).

**Entra ID.** With `AUTH=entra ./deploy/azure/deploy.sh`, people and
pipelines sign in with their own identity: an app registration with the roles
`Registry.Pull`, `Registry.Push` and `Registry.Delete`, plus per-repository
access by user, group or managed identity. The registry validates the tokens
itself. GitHub Actions logs in with OIDC, people with `az login` or the
bundled Docker credential helper. See [docs/entra.md](docs/entra.md).

## Web UI

`https://<host>/ui/` lists repositories, tags (size, platforms, push time),
image details (layers, config, signatures and SBOMs), and lets you lock,
unlock, delete and import, depending on your access. It signs in with Entra
ID or a token. `OCILESS_UI=false` turns it off.

## Cache, import, locks, webhooks

```bash
OCILESS_CACHE="docker.io=docker.io,mcr=mcr.microsoft.com"   # docker pull <host>/docker.io/library/nginx
ociless import -registry https://<host> docker.io/library/redis:7.4 base/redis:7.4
OCILESS_IMMUTABLE_TAGS="v*"                                   # v1.2.3 can be pushed once, never moved
ociless lock -registry https://<host> acme/api:prod
OCILESS_WEBHOOK_URL=https://example.com/hook                  # push and delete events, ACR's payload format
```

See [docs/cache.md](docs/cache.md), [docs/locks.md](docs/locks.md) and
[docs/webhooks.md](docs/webhooks.md).

## Pulls from Container Apps, AKS and Container Instances

Azure runtimes pull from ociless with a username and password (managed
identity pulls are ACR-only). Keep that credential short-lived or out of
your templates:

```bash
# AKS: an in-cluster refresher keeps imagePullSecrets filled with ~1 h Entra tokens (workload identity)
ociless pull-secret -registry https://<host> -namespace apps,jobs -interval 20m
```

Container Apps can read the pull token from Key Vault with the app's
identity. See [docs/managed-identity.md](docs/managed-identity.md) and
[deploy/aks](deploy/aks/README.md).

## Retention

Without cleanup a registry only grows. The prune job (daily in Azure; `ociless
prune` anywhere) keeps the newest `OCILESS_KEEP_TAGS` tags of each repository
plus pinned tags (`OCILESS_PIN_TAGS`, default `latest`), then deletes content
that no kept tag reaches and that is older than the grace age (14 days). Blob
soft delete keeps an undo window of 2 days. `ociless prune --dry-run` shows
what it would delete. See [docs/setup.md](docs/setup.md#6-retention).

## Configuration

`ociless serve`:

| Variable | Default | Meaning |
| --- | --- | --- |
| `OCILESS_LISTEN` | `:5000` | listen address |
| `AZURE_STORAGE_ACCOUNT` | | storage account; set: Azure Blob, unset: a local directory |
| `AZURE_STORAGE_KEY` | | account key; without it the managed identity (or `az login`) is used, `AZURE_CLIENT_ID` picks a user-assigned identity |
| `AZURE_BLOB_ENDPOINT` | `https://<account>.blob.core.windows.net/` | blob endpoint (Azurite: `http://azurite:10000/devstoreaccount1`) |
| `AZURE_STORAGE_CONNECTION_STRING` | | instead of the three above |
| `OCILESS_CONTAINER` | `ociless` | blob container (created if missing) |
| `OCILESS_PREFIX` | | key prefix, to share one container between registries |
| `OCILESS_DATA_DIR` | `./data` (`/data` in the image) | local directory storage |
| `OCILESS_BLOB_READS` | `redirect` when the store can sign URLs | `redirect`: layer GETs answer 307 to a signed Blob URL; `proxy`: stream through the registry |
| `OCILESS_REDIRECT_TTL` | `10m` | lifetime of the signed URLs |
| `OCILESS_REDIRECT_ENDPOINT` | | replace the blob endpoint in signed URLs (local setups where clients see storage under another name) |
| `OCILESS_OPEN` | | `true`: no auth (local only) |
| `OCILESS_PUSH_TOKEN` / `OCILESS_PUSH_REPOS` | / `*` | CI token and its repositories |
| `OCILESS_PULL_TOKEN` / `OCILESS_PULL_REPOS` | / `*` | pull-only token and its repositories |
| `OCILESS_PUBLIC_REPOS` | | repositories anyone may pull |
| `OCILESS_ACCESS` / `OCILESS_ACCESS_FILE` | | more principals (JSON) |
| `OCILESS_SIGNING_KEY` | derived from the tokens | key for minted tokens (32+ characters) |
| `OCILESS_TOKEN_TTL` / `OCILESS_MAX_TOKEN_TTL` | `15m` / `24h` | minted token lifetime / the longest a caller may ask for |
| `OCILESS_PUBLIC_URL` | from the request | external URL, for the token realm behind unusual proxies |
| `OCILESS_ENTRA_TENANT_ID` / `OCILESS_ENTRA_CLIENT_ID` | | accept Entra ID tokens for this app registration ([docs/entra.md](docs/entra.md)) |
| `OCILESS_IMMUTABLE_TAGS` | | tag patterns that can never be moved or deleted (`v*`) |
| `OCILESS_READ_ONLY` | `false` | refuse every write: a replica ([docs/replicas.md](docs/replicas.md)) |
| `OCILESS_CACHE` / `OCILESS_CACHE_TTL` | / `1h` | pull-through cache rules ([docs/cache.md](docs/cache.md)) |
| `OCILESS_IMPORT_PRIVATE` | `false` | let imports reach private and loopback addresses |
| `OCILESS_WEBHOOKS` | | webhooks as JSON; or `OCILESS_WEBHOOK_URL`, `_SECRET`, `_EVENTS`, `_REPOS` ([docs/webhooks.md](docs/webhooks.md)) |
| `OCILESS_UI` | `true` | serve the web UI at `/ui/` |
| `OCILESS_LOG_LEVEL` / `OCILESS_LOG_FORMAT` | `info` / `text` | `debug`…`error` / `text`, `json` |

`ociless prune` uses the same storage settings and:

| Variable | Default | Meaning |
| --- | --- | --- |
| `OCILESS_KEEP_TAGS` | `0` (keep all) | newest tags kept per repository |
| `OCILESS_PIN_TAGS` | `latest` | tag patterns never deleted (`prod,v*`); `OCILESS_IMMUTABLE_TAGS` and locked tags are kept too |
| `OCILESS_KEEP_UNTAGGED` | `false` | keep images no kept tag reaches |
| `OCILESS_GRACE` | `14d` | content and manifests younger than this are kept |
| `OCILESS_UPLOAD_TTL` | `24h` | unfinished uploads older than this are removed |
| `OCILESS_PRUNE_DRY_RUN` | `false` | same as `--dry-run` |

## Repository

- `cmd/ociless`: the binary (`serve`, `prune`, `grant`, `import`, `lock`, `unlock`, `health`, `hash`, and the Docker credential helper)
- `registry/`: the OCI distribution API on a store (routing, uploads, manifests, tags, referrers, token endpoint), the management API for the UI, locks, the pull-through cache and import
- `auth/`: tokens, Entra ID tokens, repository scopes, minted tokens
- `upstream/`: a client for pulling from other registries
- `webhook/`: webhook delivery
- `web/`: the web UI (React), built into `ui/dist` and embedded by `ui/`
- `storage/`: the store interface; `azstore` (Azure Blob), `fsstore` (a directory), `storetest` (the suite both pass)
- `prune/`: tag retention and mark-and-sweep
- `Dockerfile`, `compose.yaml`: the image and the local stack
- `deploy/azure/`: Bicep and the deploy script
- `deploy/aks/`: the pull Secret refresher for AKS (workload identity)
- `examples/hello/`: an app built in CI, pushed here, run on Container Apps
- `skills/ociless/`: the agent skill
- `scripts/conformance.sh`: runs the OCI distribution-spec conformance suite

Tests: `go test ./...`; the Azure store against Azurite with
`OCILESS_TEST_AZURITE=http://localhost:10000/devstoreaccount1 go test ./storage/azstore/`;
the conformance suite with `./scripts/conformance.sh`. CI runs all three.
