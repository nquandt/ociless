# Webhooks and events

## Webhooks

The registry POSTs a JSON event to your endpoints when something happens:

| Event | When |
| --- | --- |
| `push` | a manifest was pushed (with or without a tag) |
| `delete` | a tag or a manifest was deleted |
| `pull` | a manifest was downloaded (GET; not HEAD) |
| `import` | an image was imported |
| `lock` / `unlock` | a lock was set or removed |

```json
[
  {"url": "https://example.com/hooks/registry", "secret": "<random string>",
   "events": ["push", "delete"], "repos": ["acme/*"],
   "headers": {"X-Api-Key": "..."}}
]
```

`OCILESS_WEBHOOKS` takes that list (`secretEnv` may name an environment
variable instead of `secret`); for a single hook,
`OCILESS_WEBHOOK_URL`, `OCILESS_WEBHOOK_SECRET`, `OCILESS_WEBHOOK_EVENTS`
(default `push,delete`) and `OCILESS_WEBHOOK_REPOS` (default `*`). Azure:
`WEBHOOKS_FILE=hooks.json ./deploy/azure/deploy.sh` (Bicep `webhooks`, kept as
a secret).

The payload follows Azure Container Registry's webhook format, so receivers
written for ACR (deploy-on-push functions, Logic Apps) work unchanged:

```json
{
  "id": "1b4e28ba-2fa1-11d2-883f-0016d3cca427",
  "timestamp": "2026-12-11T10:00:00Z",
  "action": "push",
  "target": {
    "mediaType": "application/vnd.oci.image.index.v1+json",
    "size": 1609, "length": 1609,
    "digest": "sha256:…",
    "repository": "acme/api",
    "tag": "1.4.0"
  },
  "actor": {"name": "ci"},
  "request": {"host": "registry.example.com", "method": "PUT", "useragent": "docker/27…", "addr": "203.0.113.7"}
}
```

Headers: `X-Ociless-Event` (the action), `X-Ociless-Delivery` (the id) and,
with a secret, `X-Ociless-Signature-256: sha256=<hex HMAC-SHA256 of the body>`,
computed like GitHub's. Check it before trusting the body (Go:
`webhook.Verify`; elsewhere compare an HMAC of the raw body in constant time).

Delivery is asynchronous and best effort: three attempts (now, after 1 s,
after 5 s), a 15-second timeout each, a queue of 1,000 events, and a drain
when the replica shuts down. A scale-to-zero replica stays up for several
minutes after the request that caused the event, so deliveries are not cut
short by scaling in. There is no durable outbox: if an endpoint is down for
longer than the retries, the event is logged and dropped. Use Event Grid
(below) when every event must arrive.

## Event Grid, without code

Every push writes small objects to Blob Storage, so the storage account's
own events describe the registry too. A Blob Storage system topic with a
subject filter gets you durable, retried delivery to Functions, Logic Apps,
Service Bus, Storage queues or any webhook, with dead-lettering:

| You want | Filter on `Microsoft.Storage.BlobCreated` / `BlobDeleted` |
| --- | --- |
| tag pushed or moved | subject begins with `/blobServices/default/containers/ociless/blobs/repositories/` and contains `/_tags/` (advanced filter `subject StringContains /_tags/`) |
| tag deleted | the same with `BlobDeleted` |
| one project | subject begins with `/blobServices/default/containers/ociless/blobs/repositories/acme/` |

The blob path is the [storage layout](architecture.md#storage-layout):
`repositories/<name>/_tags/<tag>`, its content the manifest digest.

```bash
STORAGE_ID=$(az storage account show -n <account> --query id -o tsv)
az eventgrid system-topic create -g <rg> -n ociless-events --location <region> \
  --topic-type Microsoft.Storage.StorageAccounts --source "$STORAGE_ID"
az eventgrid system-topic event-subscription create -g <rg> --system-topic-name ociless-events \
  -n tag-pushed --endpoint <https url or resource id> --endpoint-type webhook \
  --included-event-types Microsoft.Storage.BlobCreated \
  --subject-begins-with /blobServices/default/containers/ociless/blobs/repositories/ \
  --advanced-filter subject StringContains /_tags/
```

Event Grid's first 100,000 operations a month are free; after that it costs
about $0.60 per million. A registry with a few hundred pushes a day stays in
the free tier. Unlike webhooks it can't tell you who pushed or that something
was pulled.
