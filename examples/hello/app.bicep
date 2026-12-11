// The example app as a Container App that pulls its image from ociless.
//
// Container Apps pulls with a username and password: the pull token is the
// password (any username). The registry may be scaled to zero; the pull
// wakes it, which adds a few seconds to the first start.
//
// Give the token either directly (registryToken) or, better, as a Key Vault
// secret (registryTokenSecretUri + identityId): the app's user-assigned
// identity reads it, so the token is in no template or pipeline variable and
// rotates in one place. See docs/managed-identity.md.

param name string = 'hello'
param location string = resourceGroup().location

@description('Container Apps environment to run in (the registry deployment outputs one: environmentId).')
param environmentId string

@description('Registry host, e.g. ca-ociless.<id>.<region>.azurecontainerapps.io (output loginServer).')
param registry string

@description('Image in that registry, e.g. demo/hello:<git sha>.')
param image string

@description('A token that can pull the image (the pull token, or a narrower one). Leave empty with registryTokenSecretUri.')
@secure()
param registryToken string = ''

@description('Key Vault secret holding the pull token, e.g. https://kv-x.vault.azure.net/secrets/ociless-pull (no version: the app follows rotation).')
param registryTokenSecretUri string = ''

@description('User-assigned managed identity with "Key Vault Secrets User" on that secret (resource ID). Required with registryTokenSecretUri.')
param identityId string = ''

var fromKeyVault = !empty(registryTokenSecretUri)

resource app 'Microsoft.App/containerApps@2024-03-01' = {
  name: 'ca-${name}'
  location: location
  identity: empty(identityId) ? null : {
    type: 'UserAssigned'
    userAssignedIdentities: { '${identityId}': {} }
  }
  properties: {
    managedEnvironmentId: environmentId
    configuration: {
      ingress: { external: true, targetPort: 8080 }
      secrets: [
        fromKeyVault
          ? { name: 'registry-token', keyVaultUrl: registryTokenSecretUri, identity: identityId }
          : { name: 'registry-token', value: registryToken }
      ]
      registries: [{ server: registry, username: 'pull', passwordSecretRef: 'registry-token' }]
    }
    template: {
      containers: [
        {
          name: name
          image: '${registry}/${image}'
          resources: { cpu: json('0.25'), memory: '0.5Gi' }
        }
      ]
      scale: { minReplicas: 0, maxReplicas: 1 }
    }
  }
}

output url string = 'https://${app.properties.configuration.ingress.fqdn}'
