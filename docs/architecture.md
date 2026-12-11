# How ociless works

- [What a deployment creates](#what-a-deployment-creates)
- [Push](#push)
- [Pull](#pull)
- [Auth](#auth)
- [Storage layout](#storage-layout)
- [Prune](#prune)
- [Code](#code)

## What a deployment creates

```mermaid
flowchart LR
  subgraph clients[Clients]
    ci[CI: docker push]
    apps[Container Apps / AKS / docker: pull]
  end
  subgraph rg[Resource group]
    subgraph cae[Container Apps environment]
      reg["ca-ociless<br/>ociless serve<br/>0..3 replicas"]
      job["job-ociless-prune<br/>ociless prune<br/>daily"]
    end
    id[(managed identity<br/>Blob Data Contributor)]
    subgraph st[Storage account, shared keys off]
      c[(container ociless)]
    end
  end
  ci -- HTTPS, token --> reg
  apps -- HTTPS, token --> reg
  apps -. layer bytes by signed URL .-> c
  reg -- read/write as identity --> c
  job -- read/delete as identity --> c
  reg --- id
  job --- id
```

The registry keeps nothing in memory between requests. Tags, links and
upload progress are all objects in the container, so a request can land on
any replica, and there can be no replica at all between requests.

## Push

A push uploads each blob (layers and the config), then the manifest, which
names them by digest and is stored under the tag.

```mermaid
sequenceDiagram
  participant C as client (docker / buildkit)
  participant R as ociless
  participant B as Blob Storage
  C->>R: HEAD /v2/acme/api/blobs/sha256:L
  R->>B: repositories/acme/api/_layers/sha256/L exists?
  R-->>C: 404 (not in this repository)
  C->>R: POST /v2/acme/api/blobs/uploads/
  R->>B: create _uploads/<id> (empty, sha256 state in metadata)
  R-->>C: 202 Location: …/uploads/<id>
  C->>R: PUT …/uploads/<id>?digest=sha256:L  (the whole layer)
  R->>B: stage blocks on blobs/sha256/L while hashing
  R->>R: hash == L ?
  R->>B: commit the block list (the blob appears only now)
  R->>B: put repositories/acme/api/_layers/sha256/L
  R-->>C: 201
  C->>R: PUT /v2/acme/api/manifests/v1 (JSON)
  R->>B: config and every layer linked in acme/api? sizes match?
  R->>B: put blobs/sha256/M, _manifests/sha256/M, _tags/v1 = sha256:M
  R-->>C: 201 Docker-Content-Digest: sha256:M
```

- **Digests are checked before content is visible.** Blocks are staged on
  the final name and committed only if the SHA-256 matches. A bad upload
  leaves nothing behind (Azure discards uncommitted blocks after a week).
- **Chunked uploads** (`PATCH` per chunk, used by some clients) append
  blocks to `_uploads/<id>`. The running SHA-256 state is saved in the
  upload's metadata with each chunk, in the same call that commits it, so a
  chunk can arrive at any replica. The final `PUT` checks the digest and
  copies the upload to `blobs/…` inside the storage account.
- **Deduplication.** If `blobs/sha256/L` already exists (another repository
  pushed the same base layer), the upload is hashed and dropped; only the
  repository link is written. A client can also mount a blob from another
  repository it may pull (`POST …?mount=<digest>&from=<repo>`).
- **A manifest is accepted only if everything it names is in the
  repository**, so a tag never points to missing content. An index is
  accepted only if its child manifests are.

## Pull

```mermaid
sequenceDiagram
  participant C as client
  participant R as ociless
  participant B as Blob Storage
  C->>R: GET /v2/acme/api/manifests/v1
  R->>B: read _tags/v1, check _manifests link, read blobs/sha256/M
  R-->>C: 200 manifest JSON
  C->>R: GET /v2/acme/api/blobs/sha256:L
  R->>B: _layers link exists? blob exists?
  R->>B: user delegation key (cached for a day)
  R-->>C: 307 Location: https://<account>.blob.core.windows.net/ociless/blobs/sha256/L?sig=… (10 minutes, read, this blob only)
  C->>B: GET (with Range when resuming)
  B-->>C: layer bytes
```

The registry only checks access and signs a URL; the layer bytes go from
Blob Storage to the client. The replica stays small (0.25 vCPU is plenty)
and is busy for milliseconds per layer, and a slow download doesn't keep it
awake. With `BLOB_READS=proxy` the registry streams the bytes itself instead
(for clients that can't reach the storage account).

## Auth

ociless speaks the Docker token flow, which every OCI client implements:

```mermaid
sequenceDiagram
  participant C as client
  participant R as ociless
  C->>R: GET /v2/acme/api/manifests/v1
  R-->>C: 401 WWW-Authenticate: Bearer realm="https://<host>/token",service="ociless",scope="repository:acme/api:pull"
  C->>R: GET /token?scope=repository:acme/api:pull  (Basic: any user, static token)
  R->>R: token valid? its patterns cover acme/api for pull?
  R-->>C: {"token": "olt1.<claims>.<hmac>", "expires_in": 900}
  C->>R: GET /v2/acme/api/manifests/v1  (Bearer olt1…)
  R->>R: signature, expiry, scope, and the static token still allows it
  R-->>C: 200
```

- Minted tokens are HMAC-signed claims: subject (which static token), scope
  and expiry. The signing key is derived from the static tokens' hashes, so
  every replica agrees on it without shared state, and changing a static
  token invalidates everything minted from it.
- Each request re-checks the subject's current access, so narrowing a
  token's patterns takes effect at once.
- Anonymous clients get the same flow without credentials and receive only
  `OCILESS_PUBLIC_REPOS`.
- Static tokens also work directly as Basic auth on every endpoint (handy for
  `curl`), and a minted token works as a password.
- **Entra ID** ([entra.md](entra.md)): an Entra access token for the
  registry's app registration works as the password or as a bearer token.
  ociless validates it against the tenant's published signing keys (cached),
  checks issuer, tenant, audience and expiry, and maps the app roles
  (`Registry.Pull`/`Push`/`Delete`) plus every access entry naming the
  caller's object ID, app ID or groups. The token endpoint hands the Entra
  token back, or, with a shared signing key, mints a scoped token carrying
  that access, which never outlives the Entra token.

## Storage layout

One container, flat keys. Only tags change; everything else is written once.

```
blobs/sha256/<hex>                                    content: layers, configs, manifests (shared by all repositories)
repositories/<name>/_layers/sha256/<hex>              empty: <hex> was pushed to or mounted into <name>
repositories/<name>/_manifests/sha256/<hex>           empty, metadata mediatype: <hex> is a manifest of <name>
repositories/<name>/_tags/<tag>                       "sha256:<hex>" (also in metadata)
repositories/<name>/_referrers/sha256/<subject>/sha256/<hex>
                                                      descriptor of a manifest whose subject is <subject>
repositories/<name>/_locks/repository                lock: no pushes or deletes in <name>
repositories/<name>/_locks/tags/<tag>                 lock: the tag can't move or be deleted
repositories/<name>/_locks/manifests/sha256/<hex>     lock: the manifest can't be deleted
catalog/<name>                                        empty: <name> has manifests (for /v2/_catalog)
_uploads/<id>                                         uploads in progress (block blob, hash state in metadata)
```

Repository path components can't start with `_`, so `_tags` and the other
reserved names never collide with a repository called `acme/tags`. sha512
digests use `sha512/` in place of `sha256/`.

The links are what make content per repository: a client that can pull
`acme/api` can read `blobs/sha256/L` only if `acme/api` links it. They are
also the roots of the prune.

## Prune

```mermaid
flowchart TD
  u[delete _uploads older than 24h] --> t
  t["per repository: sort tags by push time;<br/>keep newest N and pinned; delete the rest"] --> m
  m["mark: from kept tags and young manifests,<br/>walk index → manifests → config + layers,<br/>and referrers of every kept manifest"] --> s
  s["delete unmarked manifest links and referrer entries;<br/>delete layer links not marked and older than grace"] --> g
  g["sweep blobs/: delete content no remaining link names<br/>and older than grace"]
```

Locked tags, locked manifests, locked repositories and the immutable tag
patterns count as pinned. The order matters: tags first, then links, then content. Content is deleted
only when no repository links it and it is older than the grace age, so a
push in progress (blobs uploaded, manifest not yet) is safe.

## Beyond the distribution API

```mermaid
flowchart LR
  ui[web UI /ui/] --> api[/ociless/api/: repositories, tags, manifests, locks, import, whoami, config/]
  cli[ociless import · lock · grant] --> api
  pull[docker pull host/docker.io/library/x] --> cache{cache rule for docker.io?}
  cache -- miss or TTL over --> up[(upstream registry)]
  cache --> blob[(Blob Storage)]
  api --> blob
  api -- import --> up
  ev[push · delete · pull · import · lock] --> hooks[webhook queue] --> ep[your endpoints]
```

- **Management API** (`registry/api.go`): what the web UI and the CLI use,
  with the same credentials and access rules as `/v2/`. `/ociless/api/config`
  is public: the UI and the credential helper read the Entra settings there.
- **Pull-through cache** (`registry/cache.go`): a repository under a cache
  prefix is filled from the upstream on a miss (one fetch per object, other
  requests wait), stored like a pushed image, and served from Blob after
  that. Tags are re-checked with a HEAD after their TTL.
- **Import**: the same copy code, for every manifest and layer of an image,
  on request. It only connects to public addresses.
- **Webhooks** (`webhook/`): handlers emit events; a bounded queue and four
  workers deliver them with retries, signed with HMAC.
- **Web UI** (`web/`, React): built into `ui/dist` and embedded in the
  binary; served at `/ui/` with a strict Content Security Policy.

## Code

| Package | |
| --- | --- |
| `cmd/ociless` | configuration from the environment; `serve`, `prune`, `grant`, `import`, `lock`, `health`, `hash`, the Docker credential helper |
| `registry` | routes `/v2/…`, uploads, manifests, tags, catalog, referrers, the token endpoint; the storage layout (`layout.go`); the management API, locks, cache and import, events |
| `auth` | static tokens, Entra ID tokens, patterns, scopes, minted tokens |
| `upstream` | a client for other registries (token flow, Basic) |
| `webhook` | webhook delivery |
| `ui`, `web` | the embedded web UI and its source |
| `storage` | the store interface: objects, uploads, signed URLs |
| `storage/azstore` | Azure Blob: block staging, ETag-guarded appends, server-side copy, user delegation SAS |
| `storage/fsstore` | a local directory |
| `storage/storetest` | the behaviour suite every store passes |
| `prune` | retention and mark-and-sweep |

A new backend (S3, R2, GCS) is one more `storage.Store`: whole-object
reads and writes, prefix listing, an atomic append with a version check for
uploads, and presigned GETs. `storetest.Run` tells you when it's right.
