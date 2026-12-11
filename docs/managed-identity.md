# Pulling from Azure services without long-lived secrets

People and pipelines sign in to ociless with Entra ID ([entra.md](entra.md)).
Azure *runtimes* pulling images are a different story: the managed-identity
pull options of Container Apps, Container Instances and AKS are written for
Azure Container Registry. Each of them works with ociless through a
username and password instead; this page shows how to do that without
pasting a long-lived token into templates.

| Runtime | Pulls from ociless with | Keeping the credential out of templates |
|---|---|---|
| Container Apps (apps, jobs) | `registries[]` server + username + `passwordSecretRef` | [Key Vault reference](#container-apps-key-vault-reference) read by the app's managed identity |
| Container Apps dynamic sessions (custom container pools) | registry server + username + password secret | Same as Container Apps |
| AKS | `imagePullSecrets` | [`ociless pull-secret`](#aks-short-lived-pull-secrets) refreshes the Secret with a short-lived Entra token (workload identity) |
| Container Instances | `imageRegistryCredentials` server + username + password | [Key Vault reference in the parameter file](#container-instances) |

Any OCI client that takes a username and password works the same way; the
username is ignored (`00000000-0000-0000-0000-000000000000` by convention),
the password is a token: a static ociless token, or an Entra access token
for the registry's app ([entra.md](entra.md)).

## Why not the managed-identity pull option itself?

ACR's managed-identity pull is a token exchange: the platform gets an Entra
token for its identity, POSTs it to `https://<registry>/oauth2/exchange`, and
uses what comes back. ociless could answer that exchange the way ACR does.
Whether the platforms would *send* it to a host that isn't `*.azurecr.io` is
the open question:

- **AKS kubelet identity**: almost certainly not. The kubelet's Azure
  credential provider only matches ACR host names, and its configuration is
  not customer-editable on AKS node pools.
- **Container Apps / Container Instances `identity` registry setting**:
  unknown; documented for ACR only. It may be rejected at deploy time or it
  may run the exchange against any host.

[research/managed-identity-test-prompt.md](research/managed-identity-test-prompt.md)
is a ready-made brief for an agent with Azure access to find out. If a
platform does call `/oauth2/exchange`, ociless can add an ACR-compatible
exchange for it (opt-in: it means accepting tokens addressed to ACR).

## Container Apps: Key Vault reference

Store the pull token as a Key Vault secret and let the app's user-assigned
identity read it. The registry password then lives only in Key Vault; rotate
it there and revisions pick it up (reference the secret without a version).

```bicep
identity: { type: 'UserAssigned', userAssignedIdentities: { '${identityId}': {} } }
properties: {
  configuration: {
    secrets: [{
      name: 'registry-token'
      keyVaultUrl: 'https://kv-x.vault.azure.net/secrets/ociless-pull'
      identity: identityId
    }]
    registries: [{ server: registry, username: 'pull', passwordSecretRef: 'registry-token' }]
  }
}
```

Use a **user-assigned** identity and grant it *Key Vault Secrets User* before
the app is created: a system-assigned identity doesn't exist until the app
does, and the first revision needs the secret to pull. The example app
supports this: `examples/hello/app.bicep` with `registryTokenSecretUri` and
`identityId`.

```bash
az keyvault secret set --vault-name kv-x --name ociless-pull --value "$PULL_TOKEN" -o none
```

A narrower token than the registry-wide pull token is better: one per app or
team, made with `ociless grant` and limited to that team's repositories.

## AKS: short-lived pull Secrets

`ociless pull-secret` runs in the cluster with
[workload identity](https://learn.microsoft.com/azure/aks/workload-identity-overview),
gets an Entra token for the registry every 20 minutes and writes it into a
`kubernetes.io/dockerconfigjson` Secret in each namespace you name. Pods use
it as an ordinary `imagePullSecret`; nothing in the cluster outlives an hour.
Manifests and setup: [deploy/aks](../deploy/aks/README.md).

The same command distributes a static token (`-token`) to many namespaces,
or writes a Docker `config.json` (`-out FILE`) for anything else that reads
one.

## Container Instances

`imageRegistryCredentials` takes a server, username and password. Keep the
password out of the template with a Key Vault reference in the parameter
file, so the deployment reads it at deploy time:

```bicep
// main.bicepparam
param registryToken = az.getSecret('<sub id>', '<kv rg>', 'kv-x', 'ociless-pull')
```

```bicep
// main.bicep
@secure()
param registryToken string

resource group 'Microsoft.ContainerInstance/containerGroups@2023-05-01' = {
  // ...
  properties: {
    imageRegistryCredentials: [{ server: registry, username: 'pull', password: registryToken }]
    // ...
  }
}
```

Container Instances stores the password with the container group and uses
it when it pulls (on create and restart), so rotate the token by redeploying.
Container Instances runs `linux/amd64` (and Windows) only: push a multi-arch
index or an amd64 image.
