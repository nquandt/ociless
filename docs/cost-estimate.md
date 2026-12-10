# Cost estimate

What a month of ociless costs for a small team's proofs of concept, compared
with Azure Container Registry. **Prices are approximate list prices for a US
region, from memory; check the Azure pricing pages for your region before you
rely on them.** The shape of the result (a few cents to a dollar against a
fixed $5+) holds across regions.

## The workload

- 5 POC projects, 10 repositories, images of about 250 MB that share a
  150 MB base layer.
- 10 CI pushes a day (300 a month), each adding about 100 MB of new layers.
- 50 pulls a day (Container Apps replicas starting, people), in the same
  region as the registry.
- Retention: the newest 10 tags per repository, `latest` pinned, 14-day grace.

## Prices used

| Item | Price |
| --- | --- |
| Blob Storage, Hot, LRS | about $0.02 per GB-month |
| Blob write operations (put, stage, commit, list) | about $0.05–0.07 per 10,000 |
| Blob read operations | about $0.005 per 10,000 |
| Data transfer within a region | free |
| Internet egress | first 100 GB a month free, then about $0.09 per GB |
| Container Apps Consumption, active | about $0.000024 per vCPU-second, $0.000003 per GiB-second |
| Container Apps free grant (per subscription, monthly) | 180,000 vCPU-s, 360,000 GiB-s, 2 million requests |
| Log Analytics ingestion | about $2.30 per GB after the first 5 GB a month |
| ACR Basic | about $0.167 a day (≈ $5 a month), 10 GB included, about $0.10 per GB-month above |
| ACR Tasks (`az acr build`) | about $0.0001 per second |

## ociless

| Item | Estimate | Month |
| --- | --- | --- |
| Storage | the kept tags (~10 GB) plus up to 14 days of newer pushes not yet pruned: 15–20 GB | $0.30–0.40 |
| Write operations | ~40 per push (blocks of new layers, commit, links, tag) × 300, plus the daily prune's listings | about $0.10 |
| Read operations | ~10 per pull × 1,500, plus the prune reading manifests | under $0.02 |
| Registry compute | each wake keeps a 0.25 vCPU / 0.5 GiB replica for the ~5-minute cool-down: 600 wakes ≈ 45,000 vCPU-s and 90,000 GiB-s | $0 inside the free grant (about $1 without it) |
| Prune job | ~20 s a day at 0.25 vCPU | $0 |
| Layer downloads | same region: free; with `redirect` they don't touch the registry | $0 |
| Logs | one short line per request, a few MB | $0 |
| **Total** | | **about $0.40–0.60** |

Idle (no pushes, no pulls) it is the storage alone: cents per GB.

## Azure Container Registry Basic, same workload

| Item | Month |
| --- | --- |
| Basic unit | about $5.00 |
| Storage above 10 GB: with no retention it grows ~30 GB a month (a measured registry reached 46.8 GB) | $0.40 after one month, $3+ after a few |
| Builds in ACR (if you use `az acr build`, ~90 s × 300) | about $2.70 |
| **Total** | **about $5.50 to $10+, growing** |

## Where the estimate breaks

- **The free grant is per subscription.** If other Container Apps already
  use it, the registry's compute costs about $1 a month at this workload
  (cool-down time is billed at a lower idle rate when the replica isn't
  processing requests, so in practice less).
- **`MIN_REPLICAS=1`** removes the cold start and adds an always-on
  replica: at 0.25 vCPU / 0.5 GiB about $6 a month while it mostly sits idle
  (idle rate), up to about $19 if it were busy all the time. At that point
  ACR Basic costs about the same and has no cold start.
- **Internet pulls.** Pulling from outside Azure (laptops, other clouds) is
  internet egress from the storage account: free up to 100 GB a month, then
  about $0.09 per GB. Heavy public pull traffic is where a CDN-backed
  registry (GHCR, Docker Hub) or Cloudflare R2 (free egress) wins.
- **Soft delete** keeps deleted blobs for 2 days; they are billed as stored
  data during that window.
