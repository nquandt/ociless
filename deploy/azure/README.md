# Deploying ociless to Azure Container Apps

Reference for the template and script. For a walkthrough start with
[docs/setup.md](../../docs/setup.md#2-deploy-to-azure); for the reasoning,
[docs/why.md](../../docs/why.md).

```bash
RESOURCE_GROUP=rg-ociless LOCATION=eastus ./deploy/azure/deploy.sh
```

`main.bicep` creates, in one resource group:

| Resource | Notes |
| --- | --- |
| Storage account + `ociless` container | not created when `existingStorageAccountId` is set (a replica); shared-key access **disabled**, no public blobs, TLS 1.2; blob soft delete (`softDeleteDays`); lifecycle rule deleting `_uploads/` older than a day |
| User-assigned identity `id-<name>` | Storage Blob Data Contributor on the account (read, write, and user delegation keys for the signed redirects); Reader on an existing account when `readOnly` |
| Log Analytics workspace `log-<name>` + Container Apps environment `cae-<name>` | not created when `environmentId` is set |
| Container App `ca-<name>` | `ociless serve`, external HTTPS ingress on port 5000, `minReplicas`..`maxReplicas`, tokens as secrets |
| Container Apps Job `job-<name>-prune` | `ociless prune` on `pruneSchedule` (when `prune` and not `readOnly`) |

The Entra app registration is not part of the template (Bicep can't create
it in a resource group deployment); `deploy.sh` with `AUTH=entra` creates and
configures it. See [docs/entra.md](../../docs/entra.md).

## Template parameters

| Parameter | Default | |
| --- | --- | --- |
| `pushToken` | `''` | CI token: push, pull, delete in `pushRepos`; 16+ characters |
| `pullToken` | `''` | pull-only token for `pullRepos` |
| `pushRepos` / `pullRepos` | `*` | comma-separated patterns: `*`, `acme/*`, `acme/api` |
| `publicRepos` | `''` | anonymous pulls |
| `accessConfig` | `''` | more principals as JSON (`OCILESS_ACCESS`), stored as a secret |
| `entraClientId` / `entraTenantId` | `''` / this tenant | Entra ID sign-in ([docs/entra.md](../../docs/entra.md)) |
| `signingKey` | `''` | key for minted tokens (32+ characters), needed for scoped grants with Entra only |
| `immutableTags` | `''` | tag patterns that can't be moved or deleted (`v*`) |
| `cacheConfig` / `cacheTtl` | `''` / `1h` | pull-through cache rules (secret) ([docs/cache.md](../../docs/cache.md)) |
| `webhooks` | `''` | webhooks as JSON (secret) ([docs/webhooks.md](../../docs/webhooks.md)) |
| `ui` | `true` | the web UI at `/ui/` |
| `readOnly` | `false` | refuse every write: a replica ([docs/replicas.md](../../docs/replicas.md)) |
| `existingStorageAccountId` | `''` | serve this account instead of creating one (any resource group) |
| `blobEndpoint` | the account's primary | e.g. the `-secondary` endpoint of an RA-GRS account |
| `image` | `ghcr.io/nquandt/ociless:latest` | pin a tag for repeatable deploys |
| `name` | `ociless` | resource name prefix |
| `blobReads` | `redirect` | `proxy` streams layers through the app |
| `minReplicas` / `maxReplicas` | `0` / `3` | |
| `size` | `xsmall` | `xsmall` 0.25 vCPU / 0.5 GiB, `small` 0.5 / 1, `medium` 1 / 2 |
| `storageSku` | `Standard_LRS` | ZRS / GRS variants |
| `storageAccountName` | generated | globally unique |
| `softDeleteDays` | `2` | `0` turns soft delete off |
| `prune` | `true` | deploy the prune job |
| `pruneSchedule` | `17 3 * * *` | cron, UTC |
| `keepTags` | `10` | per repository; `0` keeps all |
| `pinTags` | `latest` | patterns never pruned |
| `graceDays` | `14` | |
| `keepUntagged` | `false` | |
| `environmentId` | `''` | an existing Container Apps environment |
| `logRetentionDays` | `30` | |

Outputs: `loginServer` (the registry host), `url`, `uiUrl`, `storageAccount`,
`containerApp`, `pruneJob`, `environmentId`, `tokenScope` (Entra).

`replica.bicepparam` is a read-only replica of another deployment.

Deploy the template directly:

```bash
OCILESS_PUSH_TOKEN=$(openssl rand -hex 32) OCILESS_PULL_TOKEN=$(openssl rand -hex 32) \
  az deployment group create -g rg-ociless -f deploy/azure/main.bicep -p deploy/azure/main.bicepparam
```

(Keep the tokens: they are only stored as Container App secrets.)

## deploy.sh

Creates the resource group if needed, reuses the deployed tokens on re-runs
(reading the Container App's secrets), generates missing ones, deploys, and
prints the registry host and any new tokens. With `AUTH=entra` (or `both`)
it also creates or updates the app registration, its roles and the web UI's
redirect URI, and assigns roles. Variables (documented at the top of the
script): `NAME`, `IMAGE`, `AUTH`, `PUSH_TOKEN`, `PULL_TOKEN`, `NO_PULL_TOKEN`,
`PUSH_REPOS`, `PULL_REPOS`, `PUBLIC_REPOS`, `ACCESS_FILE`, `ENTRA_CLIENT_ID`,
`PUSHERS`, `PULLERS`, `DELETERS`, `ASSIGN_ME`, `IMMUTABLE_TAGS`, `CACHE`,
`CACHE_FILE`, `CACHE_TTL`, `WEBHOOKS_FILE`, `UI`, `BLOB_READS`, `SIZE`,
`MIN_REPLICAS`, `MAX_REPLICAS`, `PRUNE`, `KEEP_TAGS`, `PIN_TAGS`,
`GRACE_DAYS`, `ENVIRONMENT_ID`, `READ_ONLY`, `EXISTING_STORAGE_ACCOUNT_ID`,
`BLOB_ENDPOINT`. The signing key, cache rules and webhooks are kept on
re-runs like the tokens.

**First deploy:** the identity's role assignment can take a minute or two
to apply. Pushes in that window fail with a 500 (the log shows a 403 from
storage); retry after a minute.

## How it behaves

- **Scale to zero.** With `minReplicas = 0` the app stops after the
  Container Apps cool-down (5 minutes without requests). The next request
  starts a replica in a few seconds.
- **Scale out.** Up to `maxReplicas` on 50 concurrent requests per replica.
  Any replica can serve any request (state is in Blob).
- **Rollouts.** Single-revision mode. Requests in flight on the old revision
  finish within the 60 s grace period; an upload interrupted by the swap is
  retried by the client.
- **Health.** Liveness and readiness on `/healthz`. `/readyz` also checks
  storage, for your own monitoring.
- **Layer downloads.** With `blobReads = redirect`, `GET` of a layer answers
  `307` to a user delegation SAS (read, one blob, 10 minutes) on
  `<account>.blob.core.windows.net`. Clients must be able to reach it. With
  a private endpoint on the account, clients in the virtual network resolve
  that name to the private address and redirects keep working; for clients
  outside it, use `proxy`.

## Putting it next to your apps

Pass `environmentId` (or `ENVIRONMENT_ID=...` to `deploy.sh`) to run the
registry in the Container Apps environment your apps already use: no second
environment or Log Analytics workspace. Apps still pull over the registry's
public HTTPS name, which is what Container Apps expects.

## Cost

See [docs/cost-estimate.md](../../docs/cost-estimate.md). In short: Blob
storage for what you keep (cents per GB), a few cents of transactions, and
compute that usually fits in the Container Apps free grant.
