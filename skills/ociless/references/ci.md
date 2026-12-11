# Pushing to ociless from CI

Every CI that can run `docker login` works. Credentials: the registry host,
any username (use `ci`), and the push token as the password. Store the token
as a secret; the host can be a plain variable.

Tag each build with the commit (what deploys use) and move one stable tag
(`latest`). The registry's prune keeps the newest tags and the pinned ones.

## GitHub Actions

Secrets and variables (with the user's go-ahead):

```bash
gh secret set REGISTRY_PUSH_TOKEN          # paste the push token when asked
gh variable set REGISTRY --body ca-ociless.<id>.<region>.azurecontainerapps.io
```

Steps:

```yaml
permissions:
  contents: read

jobs:
  image:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: docker/setup-buildx-action@v3
      - uses: docker/login-action@v3
        with:
          registry: ${{ vars.REGISTRY }}
          username: ci
          password: ${{ secrets.REGISTRY_PUSH_TOKEN }}
      - uses: docker/build-push-action@v6
        with:
          context: .
          push: true
          tags: |
            ${{ vars.REGISTRY }}/<project>/<image>:${{ github.sha }}
            ${{ vars.REGISTRY }}/<project>/<image>:latest
          cache-from: type=gha
          cache-to: type=gha,mode=max
```

Rolling a Container App to the new image afterwards (OIDC login, no stored
Azure secret):

```yaml
      - uses: azure/login@v2
        with:
          client-id: ${{ vars.AZURE_CLIENT_ID }}
          tenant-id: ${{ vars.AZURE_TENANT_ID }}
          subscription-id: ${{ vars.AZURE_SUBSCRIPTION_ID }}
      - run: az containerapp update -n <app> -g <rg> --image ${{ vars.REGISTRY }}/<project>/<image>:${{ github.sha }}
```

(needs `id-token: write` in `permissions`). The app must already have the
registry configured with the pull token (pull.md). A complete workflow:
https://github.com/nquandt/ociless/blob/main/examples/hello/github-workflow.yml

## Moving a workflow off ACR

| ACR step | ociless |
| --- | --- |
| `azure/docker-login` or `docker/login-action` with `<acr>.azurecr.io` and a service principal | `docker/login-action` with the ociless host, `ci`, the push token |
| `az acr login -n <acr>` | the same `docker/login-action` (or `docker login <host> -u ci --password-stdin`) |
| `az acr build -r <acr> -t app:tag .` | `docker/build-push-action` (the build moves into the runner) |
| image `<acr>.azurecr.io/app:tag` | `<host>/<project>/app:tag` |

Leave the ACR itself alone unless the user asks to remove it; existing
deployments may still pull from it. To copy existing images over:
`crane copy <acr>.azurecr.io/app:tag <host>/<project>/app:tag` (log in to both).

## Azure DevOps

Create a Docker registry service connection: type "Others", Docker Registry
`https://<host>`, Docker ID `ci`, password the push token. Then:

```yaml
- task: Docker@2
  inputs:
    containerRegistry: ociless          # the service connection
    repository: <project>/<image>
    command: buildAndPush
    tags: |
      $(Build.SourceVersion)
      latest
```

## GitLab CI

Set `REGISTRY` and a masked `REGISTRY_PUSH_TOKEN` CI/CD variable, then:

```yaml
build:
  image: docker:27
  services: [docker:27-dind]
  script:
    - echo "$REGISTRY_PUSH_TOKEN" | docker login "$REGISTRY" -u ci --password-stdin
    - docker build -t "$REGISTRY/<project>/<image>:$CI_COMMIT_SHORT_SHA" .
    - docker push "$REGISTRY/<project>/<image>:$CI_COMMIT_SHORT_SHA"
```

## Anything else

`docker login`, `docker build`, `docker push`. Or without a Docker daemon:
`crane auth login`, `crane push` / `ko` / `jib` / `buildah` all speak the
same API.

## GitHub Actions with Entra ID (no push token)

When the registry was deployed with `AUTH=entra`, use OIDC: create a
user-assigned managed identity (or app registration) with a federated
credential for the repository (`repo:<owner>/<repo>:ref:refs/heads/main`),
give it `Registry.Push` (re-run the deploy with `PUSHERS=<its client id>`),
and set the variables `AZURE_CLIENT_ID`, `AZURE_TENANT_ID`,
`REGISTRY_CLIENT_ID` (the registry's app) and `REGISTRY`.

```yaml
permissions:
  id-token: write
  contents: read
steps:
  - uses: actions/checkout@v4
  - uses: azure/login@v2
    with:
      client-id: ${{ vars.AZURE_CLIENT_ID }}
      tenant-id: ${{ vars.AZURE_TENANT_ID }}
      allow-no-subscriptions: true
  - name: Log in to the registry
    run: |
      az account get-access-token --scope api://${{ vars.REGISTRY_CLIENT_ID }}/.default --query accessToken -o tsv |
        docker login ${{ vars.REGISTRY }} -u 00000000-0000-0000-0000-000000000000 --password-stdin
  - uses: docker/setup-buildx-action@v3
  - uses: docker/build-push-action@v6
    with:
      push: true
      tags: ${{ vars.REGISTRY }}/acme/api:${{ github.sha }}
```

The token lasts about an hour, enough for a build; log in again in long jobs.
