# Scanning, signing and faster starts

## Vulnerability scanning

ACR has no scanner of its own either: its scanning is Microsoft Defender for
Containers, billed per image, and Defender's registry scanning covers ACR,
ECR, GCR/GAR, Docker Hub and JFrog, not other registries. With ociless, scan
where the image is built, before it is pushed, and keep the results with the
image:

```yaml
- uses: docker/build-push-action@v6
  with:
    load: true
    tags: app:scan
- name: Scan (fail on critical and high)
  run: |
    docker run --rm -v /var/run/docker.sock:/var/run/docker.sock -v "$PWD:/out" aquasec/trivy:latest \
      image --severity CRITICAL,HIGH --exit-code 1 --format sarif -o /out/trivy.sarif app:scan
- uses: github/codeql-action/upload-sarif@v3   # results in the repository's Security tab
  if: always()
  with:
    sarif_file: trivy.sarif
- uses: docker/build-push-action@v6            # push only what passed
  with:
    push: true
    tags: ${{ vars.REGISTRY }}/acme/api:${{ github.sha }}
```

Grype, Docker Scout and the Defender for Cloud CLI (`defender scan image`,
which reports into Defender for Cloud) work the same way.

**Keep the results with the image.** ociless implements the OCI referrers
API, so SBOMs, scan reports and signatures attach to the image and travel
with it:

```bash
IMG=$REGISTRY/acme/api@$DIGEST
trivy image --format cyclonedx -o sbom.json "$IMG"
oras attach --artifact-type application/vnd.cyclonedx+json "$IMG" sbom.json
cosign sign --yes "$IMG"                                  # keyless, GitHub OIDC
cosign attest --yes --type cyclonedx --predicate sbom.json "$IMG"
oras discover "$IMG"                                       # list what is attached
```

The web UI lists an image's referrers. The prune keeps referrers as long as
the image they describe.

**Rescanning on a schedule** finds vulnerabilities published after the push.
A scheduled GitHub workflow or Container Apps job can scan the newest tag
of each repository (`ociless` API `GET /ociless/api/repositories`, then
`.../tags`) with Trivy and open issues or post to a channel; that is the part
Defender's continuous scanning does for ACR. A push webhook (or Event Grid)
can trigger a scan right after each push.

## Admission: only signed images

On AKS, Ratify with Gatekeeper (or Azure Policy) checks signatures through
the referrers API before a pod starts, and works with any OCI registry
(configure its auth provider with a pull token). The managed AKS *Image
Integrity* add-on is written around ACR. Kyverno's `verifyImages` with
cosign does the same.

## Faster container starts

ACR Premium's *artifact streaming* converts images to the OverlayBD format
and lets AKS nodes start containers before the image is fully downloaded.
It needs ACR Premium and AKS, and works only for Linux amd64.

The open alternatives (eStargz with the stargz snapshotter, SOCI, Nydus) work
with any registry that serves HTTP Range requests on layers, which ociless
does: through the signed Blob URL (Azure Blob serves ranges natively), or
through the app for suffix ranges. SOCI index v2 needs no special registry
support; Nydus can use the referrers API. They do need a snapshotter on the
nodes, which AKS does not offer as a supported feature, so on AKS they mean
running your own node configuration. Not tested with ociless yet.

What usually matters more for start time, and works today:

- smaller images (distroless or chiseled bases, multi-stage builds)
- a warm registry (`MIN_REPLICAS=1`) where the first pull after idle matters
- redirect mode, which ociless uses by default: nodes download layers
  straight from Blob Storage, in parallel, at storage speed
- pre-pulling common base images on nodes (a DaemonSet), or base images
  that change rarely so nodes have them cached
