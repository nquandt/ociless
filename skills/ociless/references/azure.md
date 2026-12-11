# Deploying the ociless registry to Azure

What gets created, in one resource group: a storage account (the images), a
Container Apps environment and app (the registry, scales to zero), a daily
Container Apps Job (the prune), a managed identity, and a Log Analytics
workspace. Idle it costs cents a month; see docs/cost-estimate.md in the
repository. Nothing is built: the registry runs the published image
`ghcr.io/nquandt/ociless`.

## Before running anything

1. `az account show` works. If not, ask the user to run `az login`.
2. Confirm with the user, showing the values you'll use:
   - the subscription (`az account show --query name -o tsv`);
   - the resource group (default `rg-<project>-registry`, new or existing);
   - the region (the one their apps run in, e.g. `eastus`);
   - `NAME`, the resource prefix (3-20 lowercase letters, digits, `-`;
     default `ociless`);
   - whether the registry should go into the Container Apps environment
     their apps already use (`ENVIRONMENT_ID=<resource id>`; saves a second
     environment and workspace).
3. The script needs bash and openssl. On Windows use WSL or Git Bash.

## Deploy

```bash
git clone --depth 1 https://github.com/nquandt/ociless "${TMPDIR:-/tmp}/ociless"
cd "${TMPDIR:-/tmp}/ociless"
RESOURCE_GROUP=rg-acme-registry LOCATION=eastus NAME=ociless \
  ./deploy/azure/deploy.sh
```

Useful options (environment variables):

| Variable | Use |
| --- | --- |
| `PUSH_REPOS=acme/*` | limit the push token to the project (default `*`) |
| `PULL_REPOS=acme/*` | same for the pull token |
| `PUBLIC_REPOS=public/*` | anonymous pulls for some repositories |
| `PIN_TAGS=latest,prod` | tags the prune never deletes (default `latest`) |
| `KEEP_TAGS=20` | newest tags kept per repository (default 10) |
| `MIN_REPLICAS=1` | no cold start; an always-on replica (about $6+/month) |
| `ENVIRONMENT_ID=…` | an existing Container Apps environment |
| `AUTH=entra` / `both` | Entra ID sign-in (below) |
| `IMMUTABLE_TAGS=v*` | release tags can't be overwritten or deleted |
| `CACHE=docker.io=docker.io,mcr=mcr.microsoft.com` | pull-through cache of other registries |
| `WEBHOOKS_FILE=hooks.json` | webhooks (JSON list; outside the repository if it holds a secret) |

It takes a few minutes and ends with:

```text
registry:   ca-ociless.<id>.<region>.azurecontainerapps.io
push token: <64 hex>
pull token: <64 hex>
```

The tokens are printed once (re-runs reuse them). Don't paste them into
tracked files. Put them where they are used:

- push token: the CI secret `REGISTRY_PUSH_TOKEN` (see ci.md);
- pull token: the `registries` password of the apps that pull (see pull.md);
- the user's password manager.

Check it (the first request takes a few seconds):

```bash
echo "$PUSH_TOKEN" | docker login <registry host> -u ci --password-stdin
docker tag localhost:5000/<project>/<image>:dev <registry host>/<project>/<image>:dev
docker push <registry host>/<project>/<image>:dev
```

If the first push fails with a 500 and the registry's log
(`az containerapp logs show -n ca-<NAME> -g <rg>`) shows a 403 from storage,
the identity's role is still being applied: wait a minute and push again.

## Entra ID (AUTH=entra)

```bash
AUTH=entra PUSHERS=<CI identity client id> PULLERS=<group or UPN> \
RESOURCE_GROUP=rg-acme-registry LOCATION=eastus ./deploy/azure/deploy.sh
```

It creates the app registration `ociless-<NAME>` (roles `Registry.Pull`,
`Registry.Push`, `Registry.Delete`; assignment required), gives the signed-in
user push and delete, assigns `PUSHERS`/`PULLERS`/`DELETERS`, and prints the
scope `api://<client id>/.default`. It needs rights to create app
registrations; if the user lacks them, ask for an existing app registration
(`ENTRA_CLIENT_ID`) or use tokens. With `AUTH=entra` there is no push token,
but there still is a pull token for the apps that pull (Container Apps and
AKS only use managed identities with ACR).

People log in with

```bash
az account get-access-token --scope api://<client id>/.default --query accessToken -o tsv |
  docker login <host> -u 00000000-0000-0000-0000-000000000000 --password-stdin
```

or the credential helper (docs/entra.md in the repository).

## Several projects on one registry

Give each its own tokens instead of sharing the push token: write
`access.json` (outside the repository, it holds secrets or their hashes)

```json
[
  { "name": "acme-ci",  "token": "<openssl rand -hex 32>", "push": ["acme/*"], "delete": ["acme/*"] },
  { "name": "acme-run", "token": "<openssl rand -hex 32>", "pull": ["acme/*"] }
]
```

and re-run the deploy with `ACCESS_FILE=access.json` (and the same other
variables). `tokenSha256` can replace `token` to store only a hash.

## Updating

Re-run the script with a pinned image (`IMAGE=ghcr.io/nquandt/ociless:sha-<7>`)
to update; re-running with the same `latest` string doesn't pull a newer
image. Tokens are kept.

## Remove it (only when the user asks)

```bash
az group delete -n rg-acme-registry
```

This deletes every image in it. Apps that pull from it will fail to start
new replicas afterwards; move them to another registry first.
