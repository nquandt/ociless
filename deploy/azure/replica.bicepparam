// A read-only replica of another ociless deployment, e.g. in a second region.
// It serves the primary's images and refuses pushes; see docs/replicas.md.
//   OCILESS_PRIMARY_STORAGE_ID=$(az storage account show -n <primary account> --query id -o tsv) \
//   OCILESS_PULL_TOKEN=<the primary's pull token> \
//   az deployment group create -g <replica rg> -l westus3 -f deploy/azure/main.bicep -p deploy/azure/replica.bicepparam
using './main.bicep'

param name = 'ociless-replica'
param readOnly = true
param existingStorageAccountId = readEnvironmentVariable('OCILESS_PRIMARY_STORAGE_ID', '/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/Microsoft.Storage/storageAccounts/account')
// Read the geo-secondary copy (RA-GRS / RA-GZRS accounts). Empty: the primary endpoint.
param blobEndpoint = readEnvironmentVariable('OCILESS_REPLICA_BLOB_ENDPOINT', '')
// The same tokens / Entra app as the primary, so the same logins work.
param pullToken = readEnvironmentVariable('OCILESS_PULL_TOKEN', '')
param entraClientId = readEnvironmentVariable('OCILESS_ENTRA_CLIENT_ID', '')
