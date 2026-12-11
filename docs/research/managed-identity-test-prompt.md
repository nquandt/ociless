# Brief: test Azure managed-identity pulls against ociless

Paste everything below the line into a Claude Code session on a machine with
the Azure CLI signed in and a clone of this repository. Results go to
`docs/research/managed-identity-results.md`.

---

You're testing how Azure runtimes pull container images from **ociless**, an
OCI registry that runs as a Container App (this repository). Read
`docs/managed-identity.md`, `docs/entra.md` and `deploy/aks/README.md` first.
The question to answer: **can Container Apps, Container Instances, Container
Apps dynamic sessions and AKS pull from ociless with a managed identity, or
only with a username and password?** For managed identity, ACR uses a token
exchange (`POST /oauth2/exchange`, then `/oauth2/token`); we need to know
whether each platform even attempts it against a host that isn't
`*.azurecr.io`, and if so what it sends.

## Ground rules

- Before creating anything, show me the subscription (`az account show`) and
  the region you plan to use, and wait for my OK. Put everything you create
  in one new resource group, `rg-ociless-mitest`, and delete it at the end
  (ask before deleting anything else).
- Never print, save or commit a token, secret or password. When you need to
  look at a JWT, decode only its claims (`aud`, `iss`, `appid`/`azp`, `oid`,
  `roles`, `exp`) and record those.
- Use Bicep or `az rest`/ARM templates for the managed-identity cases, not
  `az containerapp create --registry-identity`: the CLI tries to find an ACR
  and grant it `AcrPull` before calling ARM, so its error says nothing about
  the platform. For each case record the exact ARM error, if any.
- Stop and tell me if something needs permissions you don't have (Entra app
  role assignments, Key Vault RBAC, AKS creation).

## Setup

1. A registry: reuse an existing ociless deployment if I name one; otherwise
   deploy one into `rg-ociless-mitest` with
   `AUTH=both RESOURCE_GROUP=rg-ociless-mitest LOCATION=<region> ./deploy/azure/deploy.sh`
   (it needs `go`, `az`, `bicep`; see `deploy/azure/README.md`). Note the
   host, the pull token and the Container Apps environment ID it prints.
2. Push a small test image to it, e.g.
   `ociless import -registry https://<host> -token <push token> mcr.microsoft.com/azuredocs/aci-helloworld:latest test/hello:1`
   (`go run ./cmd/ociless import ...`).
3. A **request capture** endpoint, so you can see exactly what a platform
   sends: a tiny HTTP server (write one, ~30 lines of Node or Go) that logs
   method, path, headers (redact `Authorization` to its scheme and the JWT
   claims) and form fields (redact `access_token`/`refresh_token`/`password`
   to their JWT claims), answers `401` with
   `WWW-Authenticate: Bearer realm="https://<itself>/oauth2/token",service="<itself>"`
   on `/v2/`, and `404` elsewhere. Build it, push it to ociless, run it as an
   external Container App in the same environment. Its FQDN is the "fake
   registry" for step 2b below.
4. A user-assigned identity `id-mitest` in the resource group. Give it the
   registry's `Registry.Pull` app role
   (`PULLERS=<its client id> RESOURCE_GROUP=... AUTH=both ./deploy/azure/deploy.sh`,
   or the Graph `appRoleAssignedTo` call deploy.sh makes).

Watch ociless's requests with
`az containerapp logs show -g <rg> -n ca-ociless --follow --format text`
(each request logs method, path, status and subject).

## Tests

For each, record: accepted by ARM (yes / exact error), requests seen at the
registry or capture server (method, path, status, auth scheme, decoded
claims), whether the image ran, and how long it took.

1. **Container Apps, password (baseline)**: deploy
   `examples/hello/app.bicep`-style app with `registryToken` = pull token,
   image `test/hello:1`. Expect it to work.
2. **Container Apps, managed identity**: same app, but
   `identity: UserAssigned id-mitest` and
   `registries: [{ server: <host>, identity: <id-mitest resource id> }]`.
   - a. against ociless;
   - b. against the capture server (image `<capture fqdn>/test/hello:1`).
     If it calls `/oauth2/exchange`, record the form fields' names, the
     token's `aud`, `iss`, `oid` and which identity it belongs to.
3. **Container Apps, Key Vault reference**: create a Key Vault (RBAC mode),
   store the pull token as `ociless-pull`, grant `id-mitest`
   *Key Vault Secrets User*, deploy with `registryTokenSecretUri` and
   `identityId` (see `examples/hello/app.bicep`). Then rotate: issue a new
   token, update the secret, restart a revision, confirm it pulls with the
   new one.
4. **Container Instances, password (baseline)**: a container group with
   `imageRegistryCredentials: [{ server, username: 'pull', password }]`.
5. **Container Instances, managed identity**: same with
   `identity: UserAssigned id-mitest` and
   `imageRegistryCredentials: [{ server, identity: <id-mitest resource id> }]`,
   against ociless and against the capture server.
6. **Container Apps dynamic sessions** (custom container session pool):
   registry credentials with a password, then with `identity`, the same way.
   Skip if the region doesn't offer custom container pools.
7. **AKS** (only if I give you a cluster, or after asking me before you
   create one: Standard_B2s, one node, workload identity and OIDC issuer on):
   - a. follow `deploy/aks/README.md` end to end; run a pod with
     `imagePullSecrets: [ociless-pull]` and `image: <host>/test/hello:1`;
     confirm the refresher logs `pull secret refreshed` with an expiry about
     an hour out, and the pod runs;
   - b. a pod without `imagePullSecrets` on a cluster whose kubelet identity
     has every role we can give it: does the kubelet send any credential to
     the registry (check the capture server as the image host)?

## Report

Write `docs/research/managed-identity-results.md`: the date, region and CLI
version; a results table (platform, method, ARM accepted, requests seen,
pulled); the exact errors; for any `/oauth2/exchange` call, the request shape
and token claims; and a short conclusion per platform: works with password /
works with managed identity / ociless could support it by adding X. Don't
include secrets. Then delete `rg-ociless-mitest` (ask me first if you deployed
anything I might want to keep) and revert any app role assignments you added
to a registry I own.
