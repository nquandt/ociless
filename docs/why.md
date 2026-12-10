# Why ociless is built this way

The goal: the cheapest registry that a proof of concept can push to from CI
and pull from on Azure, with nothing that bills while nobody uses it. Each
section says what we chose, why, and what we gave up.

## The idea: a registry is files named by their hash

The OCI distribution spec has three kinds of objects:

| Object | What it is | Changes? |
| --- | --- | --- |
| Blob | a layer or an image config, named by the SHA-256 of its bytes | never |
| Manifest | small JSON naming a config and layers by digest (also a blob) | never |
| Tag | a name, `acme/api:1.4`, pointing at one manifest digest | yes: a push moves it |

Object storage holds this shape well and costs cents per GB. What a registry
adds on top is code: check that bytes match their name, keep tags, decide
who may do what, and clean up. That code only has to run while a request is
in flight. So: state in Blob Storage, code in a container that exists only
while requests arrive.

Four properties fall out of naming content by its hash:

1. **Deduplication for free.** Two images that share a base layer store it
   once.
2. **Safe writes.** Content is committed only after its hash matches its
   name; a bad upload can't replace good content.
3. **Cache forever.** Content never changes, so any cache can keep it.
4. **Only tags need care.** They are the only mutable objects, so access
   control and retention focus on them.

## Why not Azure Container Registry

ACR is the simplest choice and the right one for production. For a POC, a
measured month of a small project's ACR was $7.70 with no builds: $5.10 for
the Basic unit and $2.60 for 46.8 GB of old image versions (Basic includes
10 GB). The unit price is fixed: it is billed whether anything pulls or not,
and every forgotten demo keeps one. Old versions pile up because nothing
deletes them unless you schedule purge tasks.

ociless removes the fixed price and makes retention part of the product.

## Why not an existing open-source registry

| Option | Store | Scales to zero | Per-project access | Retention |
| --- | --- | --- | --- | --- |
| [CNCF Distribution](https://distribution.github.io/distribution/) (`registry:2`) | filesystem, S3, Azure, GCS | no, a long-running server | needs an external token service | garbage collect needs read-only mode |
| [Zot](https://github.com/project-zot/zot) | filesystem, S3, GCS, Azure (newer releases) | no, a long-running server | per-repository policies | retention policies |
| [Harbor](https://goharbor.io) | via Distribution | no: several services and a database | projects, robots, OIDC | yes |
| [cloudflare/serverless-registry](https://github.com/cloudflare/serverless-registry) | R2 | yes (Workers) | username/password or JWT; prefixes are your work | not built in |

Distribution and Zot could run in a Container App with Blob behind them,
but their garbage collection expects a single long-lived process (and
Distribution's wants the registry read-only while it runs), and per-project
tokens need a separate token service. Harbor is a platform. The Cloudflare
registry is the closest match in spirit, but it runs on Workers and R2, and
the goal here is Azure. ociless is small enough (under 4,000 lines of Go) to
own: the parts that matter for this use (scoped tokens, stateless uploads,
retention) are built in rather than bolted on.

## Why Container Apps (Consumption)

| Need | Container Apps Consumption |
| --- | --- |
| Scale to zero on HTTP, wake on request | yes |
| Free monthly grant | 180,000 vCPU-s, 360,000 GiB-s, 2 million requests |
| Any container | yes |
| TLS, a host name, ingress | built in |
| Scheduled jobs (the prune) | Container Apps Jobs, billed per run |

Azure Functions caps HTTP request bodies (100 MB by default), which large
layers exceed. App Service and
Container Instances don't scale to zero on HTTP.

## Why stateless, and how uploads survive that

A push is several requests (start an upload, send data, finish, put the
manifest), and with scale-out they can land on different replicas. So no
request may depend on memory from another:

- **Upload progress lives in the upload blob.** Each chunk is staged as
  blocks and committed together with the SHA-256 state (Go's `sha256` can
  marshal its state) in the blob's metadata, guarded by the blob's ETag.
  Two requests can't both append at the same position.
- **The common case writes once.** Docker (buildkit, containerd) sends each
  layer whole in the request that names its digest. ociless then stages
  blocks directly on the final `blobs/sha256/<hex>` name while hashing and
  commits only on a match: no temporary copy.
- **Tokens need no session.** Minted tokens are signed claims checked by any
  replica.

The payoff: `maxReplicas` can be anything, revisions swap with no hand-over,
and a crashed replica loses nothing but its in-flight requests.

## Why redirect layer downloads to Blob

Layers are most of the bytes. Streaming them through the registry would keep
a replica busy (and billed) for the whole download, bound throughput to its
0.25 vCPU, and run into the ingress request timeout for big layers. Instead
the registry checks access and answers `307` with a user delegation SAS: read
only, one blob, 10 minutes. Every OCI client follows the redirect (Docker
Hub, GHCR and ACR all redirect layer downloads to storage too).

The cost is that clients must reach `<account>.blob.core.windows.net`. When
they can't, `BLOB_READS=proxy` streams through the registry instead.

The SAS is a user delegation SAS, signed with a key the managed identity
obtains, so the storage account keeps shared keys disabled.

## Why tokens, and why this token design

- **Static tokens** because every client and platform supports a username
  and password: `docker login`, Container Apps `registries`, Kubernetes pull
  secrets, Azure DevOps service connections. Entra ID would be nicer, but
  only ACR can take a managed identity for image pulls in Container Apps.
- **Per-project patterns** (`acme/*`) because one registry serving several
  POCs is the point, and each project's CI should only reach its own images.
- **The Docker token flow** because it is what makes anonymous pulls of
  public repositories work alongside private ones: clients discover the
  token endpoint from the `401` and ask for a scope. With Basic auth alone a
  client either always sends credentials or never does.
- **HMAC tokens derived from the static tokens**: no key to manage and no
  shared state, and rotation revokes everything at once.

## Why retention is mark and sweep with a grace age

Retention has to answer "what can be deleted without breaking a pull?".
Tags are the roots; manifests, configs and layers are reachable from them;
shared layers are reachable from several. So: delete old tags, mark what the
rest reach, delete the unmarked. The grace age covers what the mark can't
see: blobs of a push in progress (no manifest yet) and images untagged a
moment ago that something may still be pulling. Blob soft delete adds an
undo window. The prune runs as a Container Apps Job so it costs seconds a
day and never competes with requests.

## Beyond OCI

The store underneath is a content-addressed blob store with named
references, which is what most package registries are. Within OCI, it
already holds more than container images: Helm charts, WebAssembly modules,
SBOMs, signatures, and any file through [ORAS](https://oras.land). That covers
a lot of "I need somewhere to put build output" without another service.

Other formats (npm, PyPI, NuGet, Maven, a generic file store) would be
another front on the same storage layer: the `storage` package, the digest
check, the tokens and the prune's mark-and-sweep carry over; what changes is
the HTTP API and the metadata (package indexes instead of manifests). The
layout reserves `_`-prefixed names so such additions don't collide.

## What we gave up

- A cold start of a few seconds after idle.
- No vulnerability scanning, UI, webhooks or replication.
- Content shared across repositories means deleting a project's
  repositories frees space only after the next prune, and only for content
  no other project uses.
- One storage account: geo-redundancy is the account's SKU (`storageSku`),
  not multi-region serving.
