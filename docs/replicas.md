# Replicas and other regions

A registry instance is only an HTTP front for a storage account. Any number
of instances can serve the same account, in the same region or others. What
changes between the options below is where the bytes are, and what an outage
takes down.

| Option | Survives | Pulls in region 2 | Writes | Cost |
| --- | --- | --- | --- | --- |
| One instance, ZRS storage | a zone | cross-region: layers come from region 1 ($0.02/GB in North America and Europe) | region 1 | ZRS ≈ 1.25× LRS |
| **Read replica on the primary endpoint** | a region-2 app outage | the replica answers locally, layers come from region 1 | region 1 only | an instance (scales to zero) |
| **Read replica on the RA-GRS / RA-GZRS secondary** | a region-1 outage, for reads | from the secondary copy in the paired region: no inter-region transfer per pull | region 1 only | RA-GRS ≈ 2.5× LRS storage, plus geo-replication transfer per GB written |
| **Object replication to a second account** | a region-1 outage, for reads | from the region-2 account | region 1 only | 2× storage, transfer per GB written, versioning and change feed |
| ACR Premium geo-replication (for comparison) | a region, reads and writes | local | every region | about $50 a month per region |

## Deploy a read-only replica

```bash
READ_ONLY=true \
EXISTING_STORAGE_ACCOUNT_ID=$(az storage account show -n <primary account> --query id -o tsv) \
BLOB_ENDPOINT=https://<primary account>-secondary.blob.core.windows.net/ \
PULL_TOKEN=<the primary's pull token> NO_PULL_TOKEN=false AUTH=token \
RESOURCE_GROUP=rg-ociless-west LOCATION=westus3 ./deploy/azure/deploy.sh
```

or `deploy/azure/replica.bicepparam`. The template then creates no storage,
gives the replica's identity *Storage Blob Data Reader* on the primary's
account, skips the prune job, and starts the app with `OCILESS_READ_ONLY=true`:
pulls work, pushes, deletes, locks and imports get `405`, and cache rules
are ignored (a replica never writes). Use the same tokens (or the same Entra
app) as the primary so the same logins work in both places. Leave out
`BLOB_ENDPOINT` to read the primary endpoint.

Point clients in region 2 at the replica's host (or put Azure Front Door or
Traffic Manager in front of both, with the primary preferred for pushes).

## Notes on geo-redundant storage

- The secondary copy is asynchronous: usually under 15 minutes behind, with
  no SLA unless you turn on geo priority replication. Objects don't arrive in
  order, so for a short time a new tag can point to a manifest the secondary
  doesn't have yet; pulls of that tag fail with 404 until it arrives. Pin
  deployments by digest, or deploy region 2 a little later.
- Layer redirects need a signed URL. Account-key SAS works on the secondary;
  user delegation SAS (what the managed identity uses) is not documented for
  the secondary endpoint. If signing fails there, the replica streams layers
  through itself instead (it logs `signing blob URL failed; streaming
  instead`, or starts in proxy mode). That works because Entra reads are
  allowed on RA-GRS secondaries, at the cost of the bytes passing through the
  app. Set `BLOB_READS=proxy` to choose that from the start. **Not yet tested
  against a real RA-GRS account.**
- After a failover, the old secondary becomes a normal (LRS) primary and the
  replica can be redeployed as the writer (`READ_ONLY=false`, no
  `BLOB_ENDPOINT`).

## Object replication

Object replication copies blobs, with their metadata, from one account to
another (block blobs; needs versioning on both and change feed on the
source). Replicate the `ociless` container, then deploy the replica on the
destination account (`EXISTING_STORAGE_ACCOUNT_ID` = the destination). The
same ordering caveat applies, and deletes made by the prune replicate too.
