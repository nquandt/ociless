// A blob data role for the registry's identity on a storage account that
// may live in another resource group (a replica reading the primary's
// account, or an object-replication destination).
param storageAccountName string
param principalId string
@description('Role definition ID: Storage Blob Data Reader or Contributor.')
param roleId string

resource storage 'Microsoft.Storage/storageAccounts@2023-05-01' existing = {
  name: storageAccountName
}

resource role 'Microsoft.Authorization/roleAssignments@2022-04-01' = {
  scope: storage
  name: guid(storage.id, principalId, roleId)
  properties: {
    principalId: principalId
    principalType: 'ServicePrincipal'
    roleDefinitionId: subscriptionResourceId('Microsoft.Authorization/roleDefinitions', roleId)
  }
}

output blobEndpoint string = storage.properties.primaryEndpoints.blob
output secondaryBlobEndpoint string = storage.properties.?secondaryEndpoints.?blob ?? ''
