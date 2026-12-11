# ACR parity research notes

Compiled 2026-12-11 for the ociless design docs.

**How this was gathered.** The research session could not fetch learn.microsoft.com, azure.microsoft.com or docs.docker.com directly because its network allowlist blocked them. Every fact below comes from web-search result snippets of those pages, plus some project and community pages. Links point to the primary page wherever one exists. Markers:

- **[unverified]**: the snippets were thin, the sources conflicted, or the claim comes from a third party or from background knowledge. Check it on the live page or test it before relying on it.
- **[inference]**: our own reasoning, not stated by any source.

Pricing figures are USD, US regions, pay-as-you-go.

---

## 1. Azure Container Registry tiers

**Price and storage**

- Daily price: Basic about $0.1667/day (~$5/mo), Standard about $0.6667/day (~$20/mo), Premium about $1.667/day (~$50/mo). **[unverified]**: these come from third-party pages that cite the retail prices API; the official page snippets showed placeholders. Sources: [ACR pricing](https://azure.microsoft.com/en-us/pricing/details/container-registry/), [cloudcostkit](https://cloudcostkit.com/guides/azure-container-registry-pricing/).
- Included storage: Basic 10 GiB, Standard 100 GiB, Premium 500 GiB. Storage above that is billed per GiB per day, which works out to about $0.10/GB-month **[unverified]**. Source: [SKU page](https://learn.microsoft.com/en-us/azure/container-registry/container-registry-skus).
- Maximum registry storage: copies of the docs disagree (40 TiB for all tiers vs 100 TiB for Premium) **[unverified]**.
- Premium geo-replication costs about the Premium daily price per replica, plus storage in each replica **[unverified]**.
- Network egress from the registry is billed at standard Azure bandwidth rates. Source: [ACR pricing](https://azure.microsoft.com/en-us/pricing/details/container-registry/).

**Request limits**

- The older SKU table gave ReadOps/min of 1,000 / 3,000 / 10,000, WriteOps/min of 100 / 500 / 2,000, download of 30 / 60 / 100 Mbps and upload of 10 / 20 / 50 Mbps (Basic / Standard / Premium). Microsoft described these as minimum estimates. They appear superseded.
- The current SKU page instead lists per-registry and per-identity-per-registry request rates (requests/min) for DataplaneRead, DataplaneWrite, DataplaneDelete and ListReferrers. Snippets show:
  - DataplaneRead per identity: 5,000 for Basic and Standard, 10,000 for Premium.
  - DataplaneRead per registry: 10,000 for Basic and Standard, 20,000 for Premium.
  - A third-party page lists writes at about 2,000 (Basic and Standard) and 4,000 (Premium) per registry **[unverified]**.
  - A third-party PR cites a docs update dated 2026-10-15 **[unverified]**.
  - Throttled requests get HTTP 429 with Retry-After. Microsoft does not guarantee the rates, and they can be raised through a support request. All clients that share admin credentials draw on one per-identity bucket.
  - Sources: [SKU page](https://learn.microsoft.com/en-us/azure/container-registry/container-registry-skus), [docs source on GitHub](https://github.com/MicrosoftDocs/azure-management-docs/blob/main/articles/container-registry/container-registry-skus.md), [ocync PR #263](https://github.com/clowdhaus/ocync/pull/263).
- Webhooks: Basic 2, Standard 10, Premium 500. Source: [SKU page](https://learn.microsoft.com/en-us/azure/container-registry/container-registry-skus).
- Non-Entra tokens (scope maps): Basic 100, Standard 500, Premium 50,000 **[unverified]**: the numbers come from a docs mirror snippet. Source: [SKU page (azure.cn mirror)](https://docs.azure.cn/en-us/container-registry/container-registry-skus).

**Feature availability by tier**

| Feature | Tiers | Notes / source |
|---|---|---|
| Geo-replication | Premium | [SKU page](https://learn.microsoft.com/en-us/azure/container-registry/container-registry-skus) |
| Private endpoints (Private Link) | Premium (up to 200 endpoints) | same |
| Customer-managed keys | Premium | same |
| Dedicated data endpoints | Premium | same |
| Connected registry | Premium (extra daily charge, about $0.33/day **[unverified]**) | pricing page and third-party |
| Artifact streaming | Premium | [artifact streaming doc](https://learn.microsoft.com/en-us/azure/container-registry/container-registry-artifact-streaming) |
| Retention policy for untagged manifests | Premium, still **preview** | [retention doc](https://learn.microsoft.com/azure/container-registry/container-registry-retention-policy). Range 0–365 days, default 7. Does not apply to OCI index manifests (per a mirror page). |
| Zone redundancy | **All tiers**, on by default and free in regions with availability zones, since 2025-09-08. It cannot be turned off, and the `zoneRedundancy` property may still read false. | [zone redundancy doc](https://learn.microsoft.com/azure/container-registry/zone-redundancy), [blog 2025-09-08](https://techcommunity.microsoft.com/blog/azuredevcommunityblog/-/4450618) |
| Repository-scoped tokens / scope maps | All tiers (only the token count differs) | [SKU page](https://learn.microsoft.com/en-us/azure/container-registry/container-registry-skus) |
| ABAC repository permissions ("RBAC Registry + ABAC Repository Permissions") | All tiers, GA (Azure Update AZ526644, 2025-11-18) | [ABAC doc](https://learn.microsoft.com/en-us/azure/container-registry/container-registry-rbac-abac-repository-permissions), [AKS blog 2026-01-23](https://blog.aks.azure.com/2026/01/23/acr-abac-repository-permissions) |
| Anonymous pull | Standard and Premium (not Basic). All anonymous requests share one throttling identity. | [SKU page](https://learn.microsoft.com/en-us/azure/container-registry/container-registry-skus) |
| Artifact cache (pull-through cache) | Standard and Premium | same |
| Content trust (DCT) | Premium; being deprecated in favour of Notation **[unverified]** | same |

**Daily pull limits**

- ACR has no per-day pull cap. The only limits are the per-minute request rates above. No source states outright that pulls are unlimited, but none mentions a daily quota either, unlike Docker Hub. Source: [SKU page](https://learn.microsoft.com/en-us/azure/container-registry/container-registry-skus).

---

## 2. Managed-identity image pull from a non-ACR registry

### Azure Container Apps

- Microsoft documents `registries[].identity` (a user-assigned identity's resource ID, or `system`) **only for Azure Container Registry**:
  - The identity needs AcrPull on the registry.
  - The registry must allow ARM-audience tokens (`azureADAuthenticationAsArmPolicy`). That setting is ACR-specific, which shows the platform requests an ARM-audience Entra token and exchanges it with ACR.
  - Do not set a username or password when you use identity.
  - Sources: [Image pull with managed identity](https://learn.microsoft.com/en-us/azure/container-apps/managed-identity-image-pull), [Managed identities in Container Apps](https://learn.microsoft.com/en-us/azure/container-apps/managed-identity), [Containers](https://learn.microsoft.com/en-us/azure/container-apps/containers).
- Non-ACR registries such as GHCR and Docker Hub are documented with username plus password secret (`passwordSecretRef`) only. Source: [GitHub Actions doc](https://learn.microsoft.com/en-us/azure/container-apps/github-actions).
- **[unverified, likely]** No documented or supported way exists to use `identity` with a registry outside `*.azurecr.io`. One known issue shows how narrow the identity path is: managed-identity pulls fail even against ACR's own regional endpoints (`<reg>.<region>.geo.azurecr.io`). Source: [microsoft/azure-container-apps#1919](https://github.com/microsoft/azure-container-apps/issues/1919).
- Protocol: ACR's flow is two steps, and Microsoft Learn does not document it in full:
  1. POST `/oauth2/exchange` with `grant_type=access_token` (or `access_token_refresh_token`), `service=<registry>`, `tenant` and `access_token=<Entra token>`. ACR returns an ACR refresh token.
  2. POST `/oauth2/token` with `grant_type=refresh_token`, `service`, `scope=repository:<name>:pull` and the refresh token. ACR returns an access token.

  When the refresh token is used as a docker login password, the username is `00000000-0000-0000-0000-000000000000`. Sources: [ACR AAD-OAuth design doc](https://azure.github.io/acr/AAD-OAuth.html), [ACR auth overview](https://learn.microsoft.com/azure/container-registry/container-registry-authentication).
- **[inference]** ociless could implement `/oauth2/exchange` and `/oauth2/token` to match this protocol. That would let ACR-aware clients such as `az acr login`-style tooling, msi-acrpull and some CI tools work. It does not make the Container Apps platform pull with identity, because nothing documents that the platform will send identity tokens to a host outside azurecr.io. **Test this before claiming it.**

### AKS kubelet

- AKS pulls through kubelet identity, using the out-of-tree `acr-credential-provider` from cloud-provider-azure. AKS manages its `matchImages` setting, which covers only ACR hosts: `*.azurecr.io`, `*.azurecr.cn`, `*.azurecr.de`, `*.azurecr.us`. Wildcards match a single DNS label.
  - AKS does not let users edit the kubelet credential-provider config or add their own provider plugins **[unverified]**: no AKS doc offers it, and node changes made through a privileged DaemonSet are unsupported.
  - Sources: [AKS–ACR integration](https://learn.microsoft.com/azure/aks/cluster-container-registry-integration), [KEP-2133 credential providers](https://www.kubernetes.dev/resources/keps/2133/), [cloud-provider-azure#6845 (mirror-mapping request)](https://github.com/kubernetes-sigs/cloud-provider-azure/issues/6845).
- KEP-4412 (service-account tokens for kubelet credential providers):
  - Alpha in Kubernetes 1.33, beta and on by default in 1.34 (gate `KubeletServiceAccountTokenForCredentialProviders`).
  - The kubelet passes a pod-scoped, audience-bound service-account token to a provider that opts in with `tokenAttributes`.
  - Sources: [K8s blog 1.34 beta (2025-09-03)](https://kubernetes.io/blog/2025/09/03/kubernetes-v1-34-sa-tokens-image-pulls-beta/), [KEP-4412](https://github.com/kubernetes/enhancements/issues/4412).
  - cloud-provider-azure merged service-account-token support into its ACR provider ([PR #8836](https://github.com/kubernetes-sigs/cloud-provider-azure/pull/8836)), but that is still ACR-only.
  - **[unverified]** No AKS documentation found that exposes KEP-4412 for third-party registries. JFrog only lists AKS support as a roadmap item ([JFrog blog](https://jfrog.com/blog/level-up-your-container-security-introducing-the-jfrog-kubelet-credential-provider/)).
- KEP-2535 (Ensure Secret Pulled Images): alpha in 1.33, beta targeted for 1.35 (`KubeletEnsureSecretPulledImages`). It re-checks credentials for images that are already cached, which matters for multi-tenant private images. It does not supply credentials. Sources: [K8s blog 1.33 alpha](https://kubernetes.io/blog/2025/05/12/kubernetes-v1-33-ensure-secret-pulled-images-alpha/), [KEP-2535](https://www.kubernetes.dev/resources/keps/2535/). The final 1.35 status and the AKS default were **[unverified]**.
- **Practical options today for Entra-authenticated pulls from ociless on AKS** **[inference]**:
  1. `imagePullSecrets`, refreshed by a controller that uses workload identity to get an Entra token, exchanges it at ociless and writes a short-lived docker-config secret. This is the msi-acrpull pattern ([msi-acrpull](https://github.com/aaqib-m/msi-acrpull)).
  2. Accept anonymous pulls on a private network.
  3. Put ACR in front, using ACR artifact cache with ociless as upstream, which loses the point of ociless.

---

## 3. Geo redundancy and disaster recovery with Blob Storage

**RA-GRS / RA-GZRS secondary reads**

- The secondary endpoint is `https://<account>-secondary.blob.core.windows.net`. It is read-only and served from the paired region. Source: [Shared Key auth doc](https://learn.microsoft.com/en-us/rest/api/storageservices/authorize-with-shared-key).
- RPO is typically under 15 minutes, with **no SLA** on standard GRS/GZRS.
  - **Geo priority replication** (GA, announced about Nov 2025) adds an SLA: block-blob Last Sync Time stays within 15 minutes for 99% of the billing month, for an extra per-GB charge. Accounts that used page or append blob APIs in the last 30 days are excluded.
  - Sources: [Last Sync Time](https://learn.microsoft.com/azure/storage/common/last-sync-time-get), [Geo priority replication](https://learn.microsoft.com/azure/storage/common/storage-redundancy-priority-replication), [GA blog](https://techcommunity.microsoft.com/blog/azurestorageblog/priority-replication-for-geo-redundant-storage-and-object-replication-is-general/4468607).
- Last Sync Time is read from the account's geo-replication stats (`az storage account show --expand geoReplicationStats`) or from the Blob service's Get Service Stats operation, which is called on the secondary endpoint. Writes before LST are guaranteed to be on the secondary. Source: [Last Sync Time](https://learn.microsoft.com/azure/storage/common/last-sync-time-get).
- Replication is asynchronous with no cross-blob ordering guarantee. A tag object can show up on the secondary before the blob it points to. **[inference]** ociless reads from the secondary should tolerate a missing blob and fall back.

**SAS against the secondary**

- Shared Key signing always uses the *primary* account name, without `-secondary`, in the canonicalized resource. Microsoft's own example takes a SAS URL and edits only the host to `-secondary`. **Account-key service SAS and account SAS therefore work on the secondary.** Sources: [Shared Key doc](https://learn.microsoft.com/en-us/rest/api/storageservices/authorize-with-shared-key), [Tech Community example](https://techcommunity.microsoft.com/blog/azurepaasblog/download-the-blob-using-secondary-endpoint-in-ragrs-storage-account/2403750).
- **User delegation SAS on `-secondary`**: **[unverified]**. The string-to-sign uses the same canonicalized resource, so it should work, but no official statement was found. Test it.
- **Get User Delegation Key against `-secondary`**: **[unverified]**. The REST reference snippets show only the primary endpoint. **[inference]**:
  - Fetch the key from the primary and cache it. A key can be valid for up to 7 days ([create user delegation SAS](https://learn.microsoft.com/en-us/rest/api/storageservices/create-user-delegation-sas)).
  - The cached key lets ociless keep minting SAS URLs for the secondary during a primary-region outage. Note that Entra ID is a global service, separate from the primary-region dependency.
  - Alternatively, fall back to proxying the read through the app using Entra auth against the secondary (RBAC reads on the secondary are supported for RA-* accounts).

**Object replication (block blobs)**

- Requirements: blob versioning on both source and destination, and change feed on the source. Supported account types are GPv2 and premium block blob. Source: [OR overview](https://learn.microsoft.com/en-us/azure/storage/blobs/object-replication-overview).
- What is copied: blob contents, versions, **metadata and properties**. Writes and deletes are replicated asynchronously by reading the change feed.
  - Per-blob replication status shows on the source (`x-ms-or-*` headers) and becomes `complete` once the blob is in the destination.
  - The destination container is read-only while the policy is in place **[unverified]**: background knowledge, not in the snippets.
  - Archive-tier blobs are not replicated.
- Ordering: no ordering guarantee is documented **[unverified]**. Treat it as unordered, like the RA-GRS case above.
- Typical latency: no guarantee without priority replication. **OR priority replication** (GA, same announcement as above) gives 99% of objects replicated within 15 minutes when source and destination are on the same continent. Source: [OR priority replication](https://learn.microsoft.com/en-us/azure/storage/blobs/object-replication-priority-replication).
- Cost: setting up the policy is free. You pay for:
  - versioning (extra stored versions) and change feed
  - reads and writes on both sides
  - inter-region transfer
  - a per-GB ingress fee if priority replication is on (rate **[unverified]**).

**Inter-region bandwidth**

- Between regions within North America or within Europe: **$0.02/GB**. Within Asia, Oceania and Middle East/Africa: $0.08/GB. South America: $0.16/GB. Inter-continental from North America: $0.05/GB.
- Internet egress: the first 100 GB/month is free; after that about $0.087/GB for the first 10 TB from NA/EU **[unverified]**.
- Source: [Bandwidth pricing](https://azure.microsoft.com/en-us/pricing/details/bandwidth/).

---

## 4. Lazy pulling and artifact streaming

**ACR artifact streaming**

- What it needs:
  - Premium ACR attached to AKS.
  - AKS node pools with streaming enabled. Ubuntu 20.04+ is documented. Azure Linux support is **[unverified]**, and Azure Linux with OS Guard and Flatcar are not supported.
  - Linux amd64 images only (no Windows, no ARM64).
- How it works:
  - ACR converts an image into an **OverlayBD** (block-device) streaming artifact and stores it next to the original as a referrer.
  - Nodes run the overlaybd snapshotter and stream blocks on demand.
  - Images must be pulled by tag.
  - Conversion uses extra registry storage.
- It is an ACR + AKS-only feature; there is no path for third-party registries.
- Status: AKS GA in July 2026 (AKS release 2026-07-17, Azure Update AZ570095). Some ACR docs pages may still say preview.
- Sources: [AKS artifact streaming](https://learn.microsoft.com/en-us/azure/aks/artifact-streaming), [ACR artifact streaming](https://learn.microsoft.com/en-us/azure/container-registry/container-registry-artifact-streaming), [AKS#3928](https://github.com/Azure/AKS/issues/3928), [AKS release 2026-07-17](https://newreleases.io/project/github/Azure/AKS/release/2026-07-17).

**Alternatives that work with any OCI registry**

- **eStargz / stargz-snapshotter** (containerd project):
  - Registry requirement: only **HTTP Range GET on blobs**. eStargz layers remain valid gzip tar files.
  - Node requirement: a `containerd-stargz-grpc` proxy-plugin daemon on every node, containerd config changes, and since v0.19 a kubelet `--image-service-endpoint` flag.
  - Integration docs cover GKE and EKS; none were found for AKS.
  - Sources: [overview](https://github.com/containerd/stargz-snapshotter/blob/main/docs/overview.md), [integration](https://github.com/containerd/stargz-snapshotter/blob/main/docs/integration.md), [eStargz](https://github.com/containerd/stargz-snapshotter/blob/main/docs/estargz.md).
- **SOCI snapshotter** (AWS):
  - Leaves layers unconverted; builds a zTOC index and fetches with **Range GET**.
  - **SOCI index manifest v2**, the default since v0.10.0, needs **no referrers API**. The SOCI index is bundled with the image into a new OCI image index and linked by annotations (`com.amazon.soci.index-digest` / image-manifest-digest), with no `subject`. v1 used the referrers API, falling back to a digest-tagged index, and is no longer used by default.
  - Sources: [SOCI registry doc](https://github.com/awslabs/soci-snapshotter/blob/main/docs/registry.md), [nerdctl SOCI doc](https://github.com/containerd/nerdctl/blob/main/docs/soci.md).
- **Nydus** (Dragonfly / CNCF):
  - Uses the RAFS format (v6 runs on in-kernel EROFS, Linux 5.16+), fetches chunks on demand, and can lazy-load plain OCI images through zran.
  - nydus-snapshotter has an opt-in "referrer detect" mode that finds a Nydus image through the **referrers API** from the original image's digest.
  - Registry needs: Range GET (byte-range chunk fetch per Nydus docs **[unverified]**) and optionally referrers.
  - Sources: [Nydus](https://github.com/dragonflyoss/nydus), [referrer pkg](https://pkg.go.dev/github.com/containerd/nydus-snapshotter/pkg/referrer), [nydusd doc](https://github.com/dragonflyoss/nydus/blob/master/docs/nydusd.md).
- **AKS support**:
  - None of these snapshotters is offered as an AKS node feature; AKS only ships its own overlaybd-based artifact streaming.
  - Installing one means changing node containerd and kubelet config through a privileged DaemonSet or a custom node image. That is unsupported by AKS and can be reverted by node-image upgrades **[inference/unverified]**.
- **[inference]** for ociless: being correct on Range (206, `Content-Range`, `Accept-Ranges`) is what matters. Blob GET 307s to a SAS URL, and Azure Blob supports `Range` natively, so clients that re-send Range to the redirect target work. Check that containerd's remotes and the snapshotters follow 307 while keeping the Range header (stargz and SOCI have historically handled redirect-to-CDN registries) **[unverified]**.

---

## 5. Image scanning and admission

**Microsoft Defender for Containers**

- Registry scanning covers ACR, ECR, GCR/GAR, and through connectors **Docker Hub and JFrog Artifactory (Cloud)**. Docker Hub and JFrog went GA on 2025-11-03, with billing from 2025-12-02.
- Arbitrary or self-hosted registries, including ociless, are **not** supported for registry scanning.
- Sources: [support matrix](https://learn.microsoft.com/en-us/azure/defender-for-cloud/support-matrix-defender-for-containers), [vulnerability assessment](https://learn.microsoft.com/en-us/azure/defender-for-cloud/agentless-vulnerability-assessment-azure).
- Runtime images on AKS nodes are assessed by the agentless runtime scanning wherever they came from **[unverified]**.
- **Defender for Cloud CLI** (`defender scan image`) scans images in CI/CD with the MDVM engine before push, independent of registry, and reports to Defender for Cloud. It uses token auth and was in preview at launch; current status is **[unverified]**. Source: [supply chain security](https://learn.microsoft.com/en-us/azure/defender-for-cloud/containers-software-supply-chain-security-introduction).

**Free scanners and attaching results as referrers**

- Trivy and Grype both scan images from any OCI registry and generate SBOMs.
- Attaching results:
  - **Trivy**: `trivy image --format cosign-vuln -o vuln.json`, then `cosign attest --type vuln --predicate vuln.json <img>`. SBOMs use `--format cyclonedx`/`spdx-json` with `cosign attest --type cyclonedx`.
  - **Cosign v3**: stores attestations as **OCI 1.1 referrers** holding a Sigstore bundle by default. Older versions used the `sha256-<digest>.att` tag scheme.
  - **ORAS**: `oras attach --artifact-type <type> <img> file` pushes a manifest with `subject`, which shows up through the referrers API.
  - Sources: [Trivy vuln attestation](https://trivy.dev/docs/dev/supply-chain/attestation/vuln/), [Trivy SBOM attestation](https://trivy.dev/docs/dev/supply-chain/attestation/sbom/), [Trivy VEX/OCI](https://trivy.dev/docs/dev/supply-chain/vex/oci/).

**Admission policy on AKS**

- **Notation + Ratify + Gatekeeper/Azure Policy**:
  - Ratify uses the referrers API to find signatures.
  - Ratify itself works with any OCI registry; its trust policy is scoped by registry/repository URI.
  - The Microsoft tutorial and the AKS **Image Integrity** add-on (preview, Notation only, Audit effect only, not for production) are written around ACR. Non-ACR support in the managed add-on is **[unverified]**. Self-managed Ratify with an anonymous or docker-config auth provider should work with ociless **[inference]**.
  - Sources: [AKS Image Integrity](https://learn.microsoft.com/en-us/azure/aks/image-integrity), [Ratify + Azure Policy tutorial](https://learn.microsoft.com/en-us/azure/container-registry/container-registry-tutorial-verify-with-ratify-aks), [Ratify on Azure](https://ratify.dev/docs/quickstarts/ratify-on-azure/).

---

## 6. Azure Event Grid (Blob Storage system topic)

- Event types are `Microsoft.Storage.BlobCreated` and `Microsoft.Storage.BlobDeleted`, selected with `includedEventTypes`.
- The subject format is `/blobServices/default/containers/<container>/blobs/<path>`.
- Filters:
  - `subjectBeginsWith`: for example `/blobServices/default/containers/registry/blobs/repositories/` limits events to one prefix.
  - `subjectEndsWith`: a suffix match on the blob path, for example `.json`. The default (empty) matches everything. Both are plain case-insensitive string matches.
  - Advanced filters such as `StringContains` on `data.url` are also available.
- Sources: [Blob events overview](https://learn.microsoft.com/azure/storage/blobs/storage-blob-event-overview), [Event filtering](https://learn.microsoft.com/azure/event-grid/event-filtering).
- BlobCreated fires when a block blob commit finishes (Put Blob / Put Block List / Copy Blob). For HNS accounts there are extra API variants **[unverified]**.
- Pricing (Basic tier, which covers system topics):
  - **First 100,000 operations/month free**, then **$0.60 per million operations**. Operations include ingress and each delivery attempt; advanced filter matching is included.
  - The free tier is confirmed on the official page. The $0.60 figure comes from third-party pages, because the official snippet rendered a placeholder **[unverified]**.
  - Source: [Event Grid pricing](https://azure.microsoft.com/en-us/pricing/details/event-grid/).

---

## 7. Docker Hub pull rate limits

- **Current limits**: unauthenticated 100 pulls per 6 hours per IPv4 address or IPv6 /64; authenticated Personal (free) 200 per 6 hours; Pro, Team and Business unlimited under fair use.
- **The April 2025 change was not enforced**: Docker had announced 10/hour unauthenticated and 100/hour Personal from 2025-04-01, then dropped it ([Docker blog](https://www.docker.com/blog/revisiting-docker-hub-policies-prioritizing-developer-experience/)). Third-party posts still repeat the 10/hour and 100/hour numbers.
- **What counts as a pull**: a GET of a manifest. A multi-arch pull counts once per platform manifest. **HEAD requests do not count**, and version checks do not count either. Source: [Docker Hub pull usage and limits](https://docs.docker.com/docker-hub/usage/pulls/).
- Microsoft's agreement that gave Azure IPs unlimited anonymous Docker Hub pulls ended on 2024-06-30. Source: [ACI troubleshooting](https://learn.microsoft.com/en-us/troubleshoot/azure/azure-container-instances/configuration-setup/docker-hub-rate-limit-registryerrorresponse).

---

## 8. Container Apps Easy Auth and pricing

**Easy Auth**

- `globalValidation.excludedPaths` is supported in the `authConfigs` resource; those paths skip the redirect-to-login flow. Source: [authConfigs ARM reference](https://learn.microsoft.com/en-us/azure/templates/microsoft.app/containerapps/authconfigs).
- Header spoofing:
  - App Service docs (Easy Auth is the same middleware) say clients cannot set `X-MS-CLIENT-PRINCIPAL*` headers; the platform strips and replaces them. This is quoted second-hand through Tech Community and GitHub.
  - For **Container Apps, and especially excluded paths, this is [unverified]**. A third-party README flags it as untested.
  - **[inference]** ociless should not trust these headers on excluded paths. Test with a forged header, or validate the bearer token itself.
  - Sources: [App Service user identities](https://learn.microsoft.com/en-us/azure/app-service/configure-authentication-user-identities), [Netbox-docker note](https://github.com/NetboxTools/Netbox-docker).

**Consumption plan pricing**

- Billing is per second.
- **Monthly free grant per subscription**: 180,000 vCPU-s, 360,000 GiB-s and 2 million requests.
- Rates **[unverified]**: the snippets showed placeholders; the figures are from background knowledge and match the 8:1 active-to-idle ratio on the China price page.
  - Active: about $0.000024 per vCPU-s and $0.000003 per GiB-s.
  - Idle: vCPU about $0.000003 per vCPU-s; memory is billed at the same rate as active.
  - Requests: about $0.40 per million.
- **Idle** means a replica is running, at or above min replicas, with vCPU at or below 0.01 cores and received data at or below 1,000 bytes/s.
- When scaled to zero, there is no charge.
- Source: [Container Apps pricing](https://azure.microsoft.com/en-us/pricing/details/container-apps/), [billing doc](https://learn.microsoft.com/azure/container-apps/billing).

---

## 9. Azure Storage scalability targets (standard GPv2)

**Per account**

- Request rate: **20,000 requests/s** by default.
- Bandwidth in the higher-tier regions, which most large US regions are in **[unverified per region]**: **60 Gbps ingress, 200 Gbps egress** by default. Egress was raised from 120 to 200 Gbps in 2024 for some regions.
- Bandwidth in other regions: 25 Gbps ingress, 50 Gbps egress.
- Higher ingress, egress and capacity can be requested through support.
- Sources: [Standard account targets](https://learn.microsoft.com/en-us/azure/storage/common/scalability-targets-standard-account), [egress increase update](https://mc.merill.net/message/AZ-storage-account-default-egress-limit-increase-to-200-gbps).

**Per blob**

- A single **block blob**: up to **3,000 requests/s** (previously documented as 500).
- A single page blob: 500 requests/s.
- Single block blob throughput: up to the account ingress/egress limits.
- Source: [Blob scalability targets](https://learn.microsoft.com/en-us/azure/storage/blobs/scalability-targets).

**[inference]** for ociless: hot base-layer blobs pulled through SAS redirects hit storage directly, so one popular layer is capped at about 3,000 GET/s. Range requests count individually. The 20k/s account limit is shared with link, tag and manifest reads.
