# Pulling from ociless

Credentials: the registry host, any username (use `pull`), the pull token as
the password. A project-specific pull token (from `access.json`) works the
same way. Image references look like
`<host>/<project>/<image>:<tag>`.

If the registry has scaled to zero, the first pull wakes it; that adds a few
seconds. Layer downloads go straight to Azure Blob Storage by a short signed
URL (`<account>.blob.core.windows.net`), so the pulling side must be able to
reach it. Locked-down networks: deploy the registry with `BLOB_READS=proxy`.

## Azure Container Apps

Bicep:

```bicep
@secure()
param registryToken string     // the pull token

resource app 'Microsoft.App/containerApps@2024-03-01' = {
  // ...
  properties: {
    configuration: {
      secrets: [{ name: 'registry-token', value: registryToken }]
      registries: [{ server: '<host>', username: 'pull', passwordSecretRef: 'registry-token' }]
    }
    template: {
      containers: [{ name: 'app', image: '<host>/<project>/<image>:<tag>' /* ... */ }]
    }
  }
}
```

Pass the token as a deployment parameter from a secret store or CI secret,
never a literal in the repository. If the app used ACR with a managed
identity (`registries: [{ server: '<acr>.azurecr.io', identity: ... }]`),
replace that entry; the identity's AcrPull role can stay until ACR is gone.

CLI, for an existing app:

```bash
az containerapp registry set -n <app> -g <rg> --server <host> --username pull --password "$PULL_TOKEN"
az containerapp update -n <app> -g <rg> --image <host>/<project>/<image>:<tag>
```

Terraform (`azurerm_container_app`):

```hcl
secret { name = "registry-token"  value = var.registry_token }
registry {
  server               = "<host>"
  username             = "pull"
  password_secret_name = "registry-token"
}
```

## AKS / Kubernetes

```bash
kubectl create secret docker-registry ociless -n <namespace> \
  --docker-server=<host> --docker-username=pull --docker-password="$PULL_TOKEN"
```

```yaml
spec:
  imagePullSecrets: [{ name: ociless }]
  containers:
    - name: app
      image: <host>/<project>/<image>:<tag>
```

Or attach the secret to the namespace's `default` service account
(`kubectl patch serviceaccount default -p '{"imagePullSecrets":[{"name":"ociless"}]}'`).
`az aks update --attach-acr` doesn't apply: that's ACR-only.

With Entra on the registry and workload identity on the cluster, skip the
static token: `deploy/aks/pull-secret.yaml` runs `ociless pull-secret`, which
keeps an `ociless-pull` Secret filled with a short-lived Entra token in the
namespaces you list (setup in `deploy/aks/README.md`).

## App Service (custom container)

```bash
az webapp config container set -n <app> -g <rg> \
  --container-image-name <host>/<project>/<image>:<tag> \
  --container-registry-url https://<host> \
  --container-registry-user pull --container-registry-password "$PULL_TOKEN"
```

## docker, podman, nerdctl

```bash
echo "$PULL_TOKEN" | docker login <host> -u pull --password-stdin
docker pull <host>/<project>/<image>:<tag>
```

## Helm charts and other artifacts

```bash
helm registry login <host> -u ci -p "$PUSH_TOKEN"
helm push chart-0.1.0.tgz oci://<host>/<project>/charts
helm install x oci://<host>/<project>/charts/chart --version 0.1.0
```

`oras push <host>/<project>/files:v1 ./file` stores any file.

## Keep what production runs

The registry's prune deletes tags beyond the newest 10 per repository unless
pinned, and their content after 14 days. A Container App that scales from
zero pulls again, so its image must still exist: pin the deployed tag
(`PIN_TAGS=latest,prod` on the registry deploy) or keep `KEEP_TAGS` above
the number of builds between deploys.
