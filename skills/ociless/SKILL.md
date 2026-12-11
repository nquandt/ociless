---
name: ociless
description: Add an ociless container registry (a scale-to-zero OCI registry on Azure Blob Storage, a cheap replacement for Azure Container Registry in POCs) to the user's project. Runs it locally with Docker, pushes and pulls the project's image through it, wires CI (GitHub Actions and others) to push there, and optionally deploys the registry to Azure and points Container Apps or AKS at it. Use when the user wants a container registry with ociless, wants to replace or avoid ACR for a POC, mentions github.com/nquandt/ociless, or asks to bootstrap, add or deploy ociless.
---

# Add ociless to a project

ociless is a container registry (`ghcr.io/nquandt/ociless`): docker, buildkit,
podman, crane, oras and helm push and pull to it like any registry. Images
are stored in Azure Blob Storage; in Azure a Container App serves the
registry API and scales to zero when idle, so an idle registry costs only
its storage. It does not build images: CI (or the user's machine) builds
them and pushes.

Reference files (next to this file when installed; otherwise fetch them):

- `references/compose.yaml`: the local registry
  (https://raw.githubusercontent.com/nquandt/ociless/main/skills/ociless/references/compose.yaml)
- `references/ci.md`: pushing from GitHub Actions, Azure DevOps, GitLab; moving off ACR
  (https://raw.githubusercontent.com/nquandt/ociless/main/skills/ociless/references/ci.md)
- `references/azure.md`: deploying the registry to Azure and storing its tokens
  (https://raw.githubusercontent.com/nquandt/ociless/main/skills/ociless/references/azure.md)
- `references/pull.md`: pulling from Container Apps, AKS/Kubernetes, docker, helm
  (https://raw.githubusercontent.com/nquandt/ociless/main/skills/ociless/references/pull.md)

Work in this order and finish each step before the next. The first pass is
local and takes a few minutes; Azure and CI changes come after, when the user
wants them.

## 1. Look at the project

Find out from the files, without asking where you can tell:

- the Dockerfile(s) and how images are built today (`docker build`, a
  compose `build:`, a CI workflow, `az acr build`);
- the CI system and its workflows (`.github/workflows/`, `azure-pipelines.yml`,
  `.gitlab-ci.yml`), and where images are pushed now (search for `azurecr.io`,
  `ghcr.io`, `docker.io`, `login-action`, `acr`);
- where images run: Container Apps (Bicep/Terraform with `registries`), AKS
  or Kubernetes manifests (`imagePullSecrets`), App Service, plain docker;
- a short project name for the repository prefix: lowercase letters, digits,
  `-` (default: the repository name, e.g. `acme`). Images go to
  `<project>/<image>`, e.g. `acme/api`.

Check Docker: `docker version`. ociless's local run needs it; without it,
skip to the Azure step only if the user wants that.

Tell the user in two or three lines what you're about to do, then go ahead.

## 2. Run a registry locally and push the project's image

1. Save `references/compose.yaml` as `compose.registry.yaml` in the project
   (or, if the project's own compose file is the natural home and the user
   agrees, add the two services there). If port 5000 is taken (`lsof -i
   :5000`; macOS AirPlay Receiver uses it), map `"5050:5000"` and use
   `localhost:5050` below.
2. `docker compose -f compose.registry.yaml up -d`, then check
   `curl -s localhost:5000/v2/` prints `{}`.
   - If pulling `ghcr.io/nquandt/ociless` fails, switch the `registry`
     service to the commented `build:` line and run `up -d --build`.
3. Build and push the project's image:

   ```bash
   docker build -t localhost:5000/<project>/<image>:dev .
   docker push localhost:5000/<project>/<image>:dev
   ```

4. Prove the round trip: `docker rmi localhost:5000/<project>/<image>:dev`,
   `docker pull` it back, run it briefly the way the project runs it, and
   show `curl -s localhost:5000/v2/<project>/<image>/tags/list`.

Tell the user what you added, how to start and stop the registry
(`docker compose -f compose.registry.yaml up -d` / `down`; `down -v` deletes
the images), and that Azure is the next step when they want it.

## 3. Azure (only when the user asks)

Follow `references/azure.md`. It needs `az` logged in and creates billable
resources (cents a month idle), so confirm the subscription, resource group,
region and name prefix with the user before running anything. It ends with a
registry host name, a push token and a pull token.

Ask whether the team uses Microsoft Entra ID for access. If yes (and the user
may create app registrations), deploy with `AUTH=entra` (or `both` to keep a
push token for CI that has no Azure identity): people and pipelines then sign
in with their own identity and nobody stores a push token. A pull token is
still created: Container Apps and AKS can only pull from ACR with a managed
identity. Details in `references/azure.md` and the repository's
docs/entra.md.

## 4. CI pushes to the registry

Follow `references/ci.md` for the project's CI. In short: log in to the
registry host with any username and the push token (stored as a CI secret,
never in the repository), tag images `<host>/<project>/<image>:<commit sha>`
plus one moving tag (`latest`), and push. Replace an ACR login and push if
the project had one; keep `az acr build` steps only if the user wants ACR to
stay.

With Entra (`AUTH=entra`), CI logs in with OIDC instead of a secret: an
identity with a federated credential for the repository and the
`Registry.Push` role (or an access entry for its repositories), then
`az account get-access-token --scope api://<client id>/.default` piped to
`docker login`. `references/ci.md` has the workflow.

Setting CI secrets is an outward action: show the user the commands
(`gh secret set REGISTRY_PUSH_TOKEN`, `gh variable set REGISTRY --body <host>`)
and run them only with their go-ahead.

## 5. Where the images run

Follow `references/pull.md`: Container Apps `registries` with the pull token
as the password secret, or an `imagePullSecret` for AKS/Kubernetes. Change
image references from the old registry to `<host>/<project>/<image>:<tag>`.
Managed-identity pulls (`registries[].identity`, kubelet identity) are
ACR-only; when the registry uses Entra, prefer a Key Vault-referenced token
for Container Apps and the `ociless pull-secret` refresher for AKS
(`docs/managed-identity.md`, `deploy/aks/`).

## 6. Retention

The registry's daily prune keeps the newest tags of each repository (10 by
default) and pinned tags (`latest` by default), and deletes everything else
after 14 days. Make sure what production runs on is kept: pin the tag it
deploys (`PIN_TAGS=latest,prod` when deploying the registry) or deploy by
commit tag with `KEEP_TAGS` larger than the builds between deploys. Mention
this to the user when you wire deployments.

## 7. Extras, when they fit the project

- **Base images from Docker Hub** in Dockerfiles or manifests: suggest a
  pull-through cache (`CACHE=docker.io=docker.io` when deploying) and
  `FROM <host>/docker.io/library/node:22`: builds stop hitting Docker Hub's
  limits.
- **Release tags** (`v1.2.3`): `IMMUTABLE_TAGS=v*` so a release can't be
  overwritten; `ociless lock <repo>:<tag>` for what production runs.
- **Deploy on push** or notifications: a webhook (`WEBHOOKS_FILE`), with the
  same payload format as ACR's.
- **Scanning**: scan in CI before the push (Trivy) and attach the SBOM with
  `oras attach`; the registry doesn't scan.
- The web UI is at `https://<host>/ui/`.

## Rules

- Never commit tokens. Locally there is no auth (`OCILESS_OPEN=true`);
  Azurite's key in the compose file is its public development key, not a
  secret. Azure tokens go in CI secrets and Container App secrets.
- Don't delete an existing ACR, its images, the registry's storage, or run
  `docker compose ... down -v` unless the user asks: they hold images.
- Don't push to a remote registry or set CI secrets without the user's
  go-ahead.
- Plain HTTP is only for `localhost`; the Azure registry is HTTPS.
- The first request after the Azure registry has been idle takes a few
  seconds (cold start). That's expected; clients wait.
- More detail: https://github.com/nquandt/ociless (README, docs/setup.md).
