# AKS: pull from ociless with workload identity

AKS's kubelet identity can only pull from ACR. For ociless, a small
Deployment keeps an image pull Secret filled with a short-lived Entra token:

```
workload identity ──► Entra token for ociless (≈1 h) ──► Secret ociless-pull (each namespace)
                                                              │
                                     pods: imagePullSecrets ──┘
```

`ociless pull-secret` refreshes the Secret every 20 minutes (sooner if the
token would expire first) and retries every 30 seconds on failure. It needs
`create` and `update` on that one Secret, nothing else.

## Setup

Assumes the registry uses Entra ID (`AUTH=entra` or `both`, see
[docs/entra.md](../../docs/entra.md)) and the cluster has the OIDC issuer and
workload identity enabled (`az aks update --enable-oidc-issuer --enable-workload-identity`).

```bash
RG=rg-apps CLUSTER=aks-apps REGISTRY_RG=rg-ociless

# 1. An identity for the refresher, trusted for its service account
az identity create -g $RG -n id-ociless-pull
CLIENT_ID=$(az identity show -g $RG -n id-ociless-pull --query clientId -o tsv)
ISSUER=$(az aks show -g $RG -n $CLUSTER --query oidcIssuerProfile.issuerUrl -o tsv)
az identity federated-credential create -g $RG --identity-name id-ociless-pull -n aks \
  --issuer "$ISSUER" --subject system:serviceaccount:ociless-system:ociless-pull-secret \
  --audiences api://AzureADTokenExchange

# 2. Let it pull: the Registry.Pull app role (re-run the registry's deploy.sh)
PULLERS=$CLIENT_ID RESOURCE_GROUP=$REGISTRY_RG AUTH=entra ./deploy/azure/deploy.sh
#   or add an access entry for just some repositories:
#   {"entra": "<identity principal id>", "access": {"pull": ["team-a/*"]}}

# 3. The refresher
REGISTRY=https://$(az containerapp show -g $REGISTRY_RG -n ca-ociless --query properties.configuration.ingress.fqdn -o tsv)
sed -e "s#<REGISTRY>#$REGISTRY#" -e "s#<CLIENT_ID>#$CLIENT_ID#" -e "s#<NAMESPACES>#apps#" \
  deploy/aks/pull-secret.yaml | kubectl apply -f -
kubectl -n ociless-system logs deploy/ociless-pull-secret
#   level=INFO msg="pull secret refreshed" registry=ca-ociless... name=ociless-pull expires=...
```

For more namespaces, list them in `OCILESS_PULL_NAMESPACES` and copy the
Role and RoleBinding into each one.

## Using it

```yaml
spec:
  imagePullSecrets: [{ name: ociless-pull }]
  containers:
    - name: api
      image: ca-ociless.<id>.<region>.azurecontainerapps.io/team-a/api:1.4.2
```

Or attach it to a namespace's default service account once:

```bash
kubectl -n apps patch serviceaccount default -p '{"imagePullSecrets":[{"name":"ociless-pull"}]}'
```

## Notes

- **Already-running pods are unaffected by expiry**: the Secret is only read
  when the kubelet pulls (new pods, restarts with `imagePullPolicy: Always`,
  nodes without the image cached).
- **If the refresher is down** for more than the token lifetime, new pulls
  fail with `401` until it's back. Run it with `replicas: 1` (two replicas
  would only write the same Secret twice) and alert on its error logs.
- **The refresher's own image** comes from GHCR, not ociless, so it never
  depends on the Secret it maintains. Pin a `sha-<7>` tag in production.
- **Without workload identity**, `-token` distributes a static pull token
  to the same namespaces instead (put it in a Secret and reference it with
  `valueFrom.secretKeyRef` for `OCILESS_TOKEN`).
- Checked against a real kube-apiserver with RBAC: the Secret is created,
  then updated, and a namespace without the Role fails with a clear `403`.
  The Entra half (workload identity token) is the same code as `ociless
  import`/`lock` and has not run in a real AKS cluster yet.
