# ociless and Azure Container Registry

What ACR's tiers offer, what ociless has, and what one registry per team
costs each way. ACR facts are from Microsoft's docs as of December 2026
(details and sources: [research notes](research/acr-parity-notes.md)); prices
are approximate US list prices, so check your region.

## One registry per team (landing zones)

Many organizations give every product its own landing zone, with its own
resources. That means one registry per team, and ACR's fixed daily fee is
paid per registry whether it is used or not. ociless has no fixed fee: an
idle instance costs its storage.

**Per team, per month**, for a team that pushes a few times a day and keeps
about 20 GB after retention:

| | ACR Basic | ACR Standard | ACR Premium | ociless |
| --- | --- | --- | --- | --- |
| Fixed | $5 | $20 | $50 | $0 |
| Storage | 10 GB included, then ~$0.10/GB | 100 GB included | 500 GB included | ~$0.02/GB: ~$0.40 |
| Requests | included | included | included | ~$0.05–0.20 (blob transactions) |
| Compute | included | included | included | $0 inside the Container Apps free grant; ~$0.50–2 outside it |
| **Total** | **~$6** | **~$20** | **~$50** | **~$0.50–3** |

**200 teams**: about $1,200 (Basic), $4,000 (Standard) or $10,000 (Premium) a
month, against roughly $100–600 for 200 ociless instances.

Notes on the ociless column:

- The Container Apps free grant (180,000 vCPU-seconds, 360,000 GiB-seconds,
  2 million requests a month) is **per subscription**. When each landing zone
  is a subscription, each team's registry fits in its own grant. A scale-to-zero
  replica wakes on a request and stays up for its cool-down (about 5 minutes):
  a few hundred wakes a month at 0.25 vCPU is well under the grant.
- Put the registry in the team's existing Container Apps environment
  (`ENVIRONMENT_ID`): no new environment or Log Analytics workspace. A
  Consumption environment has no fixed fee anyway; dedicated workload profiles
  do.
- A private endpoint for the storage account (if the landing zone requires
  one) adds about $7.30 a month plus $0.01/GB, the same as it would for ACR
  Premium's private link.
- Layers aren't shared between teams' storage accounts: a base image used by
  every team is stored 200 times. At $0.02/GB that is cents per team.
- Pulls inside the region don't pay for data transfer, for either.

At this scale, the other option is one shared registry instead of 200. One
shared Premium ACR with repository permissions (ABAC, all tiers) costs about
$50 plus storage. That's cheaper than 200 of anything, but it doesn't fit a
model where each team owns its resources.

## Features

✅ built in · 📄 documented recipe with other Azure services · ❌ not available

| Feature | ACR Basic | ACR Standard | ACR Premium | ociless |
| --- | --- | --- | --- | --- |
| OCI distribution (docker, containerd, helm, oras, cosign) | ✅ | ✅ | ✅ | ✅ (passes the OCI conformance suite) |
| OCI artifacts and referrers (signatures, SBOMs) | ✅ | ✅ | ✅ | ✅ |
| Request limits | ~10k reads/min per registry | ~10k reads/min | ~20k reads/min | no registry limit: Blob Storage serves layers (about 3,000 requests/s per blob, 20,000/s per account) |
| Daily pull limit | none | none | none | none |
| Entra ID sign-in, roles | ✅ | ✅ | ✅ | ✅ app roles + per-repository entries by user, group or identity ([entra.md](entra.md)) |
| Repository-scoped tokens | ✅ | ✅ | ✅ | ✅ per-repository tokens, short-lived grants |
| Anonymous pull | ❌ | ✅ | ✅ | ✅ per repository pattern |
| Managed-identity image pulls by Container Apps / AKS | ✅ | ✅ | ✅ | ❌: those platforms only do it for ACR; a pull token instead |
| Web portal browsing | ✅ Azure portal | ✅ | ✅ | ✅ built-in web UI at `/ui/` |
| Webhooks | 2 | 10 | 500 | ✅ any number, ACR-compatible payload ([webhooks.md](webhooks.md)) |
| Event Grid events | ✅ | ✅ | ✅ | 📄 from the storage account ([webhooks.md](webhooks.md#event-grid-without-code)) |
| Locks (write-protected tags / images / repositories) | ✅ | ✅ | ✅ | ✅ plus immutable tag patterns ([locks.md](locks.md)) |
| Retention | ❌ (purge tasks you schedule) | ❌ | untagged only, preview | ✅ keep N tags, pins, grace, mark and sweep |
| Soft delete | preview | preview | preview | ✅ Blob soft delete (2 days by default) |
| Pull-through cache | ❌ | ✅ | ✅ | ✅ ([cache.md](cache.md)) |
| Import from another registry | ✅ `az acr import` | ✅ | ✅ | ✅ `ociless import` ([cache.md](cache.md#import)) |
| Zone redundancy | ✅ | ✅ | ✅ | ✅ with ZRS storage and a zone-redundant environment |
| Geo-replication | ❌ | ❌ | ✅ read/write in each region | 📄 read-only replicas ([replicas.md](replicas.md)) |
| Private endpoints | ❌ | ❌ | ✅ | 📄 a private endpoint on the storage account and an internal Container Apps environment |
| Customer-managed keys | ❌ | ❌ | ✅ | 📄 storage account encryption with your key |
| Vulnerability scanning | Defender (paid) | Defender | Defender | 📄 in the pipeline, results attached as referrers ([scanning.md](scanning.md)) |
| Signing and admission | Notation, Ratify | same | same | same (referrers API) |
| Artifact streaming (lazy pull on AKS) | ❌ | ❌ | ✅ | ❌; open formats need Range only, untested ([scanning.md](scanning.md#faster-container-starts)) |
| Builds (`az acr build`, tasks) | ✅ | ✅ | ✅ | ❌ build in CI |
| Connected registry (on-premises) | ❌ | ❌ | ✅ | ❌; the binary runs anywhere with a directory store |
| SLA | 99.9% | 99.9% | 99.95% | yours (Container Apps and Storage have their own SLAs) |
| Cold start | none | none | none | a few seconds after idle; none with `MIN_REPLICAS=1` (about $6 a month at idle rates) |

## What you give up

- **Platform pulls with managed identity.** Container Apps, Container
  Instances and AKS pull from ociless with a username and password. On AKS,
  `ociless pull-secret` makes that a short-lived Entra token from workload
  identity; on Container Apps the token can sit in Key Vault and be read by
  the app's identity ([managed-identity.md](managed-identity.md)). Keep one
  token per team, limited to its repositories.
- **Someone to call.** You run it: updates (new image tags), the occasional
  look at logs. It's one stateless container and a storage account, but it's
  yours.
- **Cold starts** on the first pull after idle, unless one replica stays warm.
- **Write geo-replication.** Replicas are read-only; pushes go to one region.
