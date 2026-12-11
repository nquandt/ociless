# Microsoft Entra ID sign-in

With Entra ID, people and pipelines sign in to the registry with their own
identity instead of a shared token. The registry checks Entra access tokens
itself (signature, issuer, tenant, audience, expiry), so there is no Easy Auth
in front of it and nothing to keep in sync. Static tokens can stay on next to
it (`AUTH=both`).

| | Static tokens | Entra ID |
| --- | --- | --- |
| Credential | a long random string you store and hand out | the caller's own identity: `az login`, GitHub OIDC, a managed identity |
| Granting and revoking | add a principal, redeploy, update the callers | assign or remove an app role or a group membership |
| Who did it | the principal's name (`acme-ci`) | the user or app (`ana@contoso.com`, the pipeline's identity) in logs, webhooks and locks |
| Lifetime | until rotated | about an hour per token; renewed automatically by the credential helper and CI logins |
| Container Apps / AKS image pulls | yes | **no**: see [Runtime pulls](#runtime-pulls) |

## Turn it on

```bash
AUTH=entra RESOURCE_GROUP=rg-ociless LOCATION=eastus ./deploy/azure/deploy.sh
```

`deploy.sh` creates (or reuses) the app registration `ociless-<name>` and
configures it:

- application ID URI `api://<client id>` and v2 access tokens
- app roles `Registry.Pull`, `Registry.Push` (includes pull) and
  `Registry.Delete` (delete, lock, unlock)
- a delegated scope `access_as_user` for the web UI, pre-authorized for the
  UI, and the UI's redirect URI `https://<host>/ui/`
- *assignment required*, so Entra only issues registry tokens to principals
  that hold a role

and assigns the roles from `PUSHERS`, `PULLERS` and `DELETERS` (users, groups,
managed identities or app client IDs, comma-separated). You get push and
delete yourself unless `ASSIGN_ME=false`. Re-run with more names to grant
more. It needs permission to create app registrations; with an existing one,
pass `ENTRA_CLIENT_ID`.

The registry reads two settings: `OCILESS_ENTRA_TENANT_ID` and
`OCILESS_ENTRA_CLIENT_ID` (Bicep: `entraTenantId`, `entraClientId`).

`AUTH=entra` still creates a pull token for runtimes that only take a
password (below); `NO_PULL_TOKEN=true` skips it.

## Access: roles and per-repository entries

The roles apply to every repository. To give a team only its own
repositories, leave the roles out for them and add access entries that name
an Entra object ID (user, group, managed identity) or an app (client) ID:

```json
[
  {"name": "team-a",    "entra": "<group object id>",          "push": ["team-a/*"]},
  {"name": "team-a-ci", "entra": "<pipeline identity client id>", "push": ["team-a/*"]},
  {"name": "readers",   "entra": "<group object id>",          "pull": ["shared/*"]}
]
```

(`ACCESS_FILE` in `deploy.sh`, `OCILESS_ACCESS` in the app.) A caller gets the
union of its roles and every entry whose `entra` matches its object ID, its
app ID, or one of its groups. Group matching needs the `groups` claim in the
token: in the app registration's *Token configuration*, add the groups claim
(security groups). Principals still need some role assignment to get a token
at all while assignment is required; give them `Registry.Pull` only, or turn
assignment off and rely on the entries.

## Sign in

The token is the password; the username is ignored.

**People** (`az login` first):

```bash
az account get-access-token --scope api://<client id>/.default --query accessToken -o tsv |
  docker login <host> -u 00000000-0000-0000-0000-000000000000 --password-stdin
```

That login lasts as long as the token (about an hour). For logins that renew
themselves, use the credential helper: the `ociless` binary doubles as
`docker-credential-ociless`.

```bash
go install github.com/nquandt/ociless/cmd/ociless@latest
ln -s "$(go env GOPATH)/bin/ociless" "$(go env GOPATH)/bin/docker-credential-ociless"
```

```json
{ "credHelpers": { "<host>": "ociless" } }
```

(in `~/.docker/config.json`). On each pull or push Docker asks the helper,
which reads the registry's sign-in settings from `/ociless/api/config` and gets
a token with whatever Azure identity is at hand: `az login`, environment
credentials, workload identity, a managed identity.

**GitHub Actions** with OIDC (no secret in the repository):

```yaml
permissions:
  id-token: write
  contents: read
steps:
  - uses: azure/login@v2
    with:
      client-id: ${{ vars.AZURE_CLIENT_ID }}      # an identity with Registry.Push
      tenant-id: ${{ vars.AZURE_TENANT_ID }}
      allow-no-subscriptions: true
  - name: Log in to the registry
    run: |
      az account get-access-token --scope api://${{ vars.REGISTRY_CLIENT_ID }}/.default --query accessToken -o tsv |
        docker login ${{ vars.REGISTRY }} -u 00000000-0000-0000-0000-000000000000 --password-stdin
  - uses: docker/build-push-action@v6
    with:
      push: true
      tags: ${{ vars.REGISTRY }}/acme/api:${{ github.sha }}
```

The identity is a user-assigned managed identity or an app registration with
a federated credential for the repository, holding `Registry.Push` (or an
access entry). Azure DevOps works the same way with a workload identity
service connection and `AzureCLI@2`.

**Anything with an Azure identity** (a VM, a Container Apps job, a Function)
gets a token for `api://<client id>/.default` with its managed identity and
uses it as the password.

**The ociless CLI** (`import`, `lock`, `grant`) uses your Azure sign-in when
you pass no `-token`.

**Scoped grants.** `ociless grant` without `-token` turns your Entra sign-in
into a short-lived token for one repository, which you can hand to a job
that has no Azure identity. The registry signs these with
`OCILESS_SIGNING_KEY` (`deploy.sh` generates it); a grant never outlives the
Entra token it came from.

## Runtime pulls

Container Apps (`registries[].identity`) and AKS (the kubelet identity) are
documented to pull with a managed identity only from Azure Container
Registry: they use ACR's own token exchange (see
[the research notes](research/acr-parity-notes.md#2-managed-identity-image-pull-from-a-non-acr-registry)).
For AKS this is certain (the kubelet only matches ACR host names); for
Container Apps and Container Instances it is untested, and
[research/managed-identity-test-prompt.md](research/managed-identity-test-prompt.md)
is a brief for finding out.

Until then, platforms pull with a username and password, without a
long-lived secret in your templates:

- **AKS**: `ociless pull-secret` keeps an `imagePullSecret` filled with a
  short-lived Entra token from workload identity ([deploy/aks](../deploy/aks/README.md)).
- **Container Apps**: the pull token in Key Vault, read by the app's
  managed identity.
- **Container Instances**: the pull token from Key Vault at deploy time.

Details: [managed-identity.md](managed-identity.md).

## Notes

- Tokens must come from the configured tenant and be issued for the
  registry's app (`aud` is the client ID, or `api://<client id>` for v1
  tokens). Tokens for other APIs are refused.
- The token endpoint returns the Entra token itself as the registry token
  unless a signing key is set; then it mints a scoped one. Either way access
  ends when the Entra token expires.
- Revoking a role takes effect when the caller's current token expires (an
  hour at most; minted tokens 15 minutes by default).
