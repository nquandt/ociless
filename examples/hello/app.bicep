// The example app as a Container App that pulls its image from ociless.
//
// Container Apps pulls with a username and password: the pull token is the
// password (any username). The registry may be scaled to zero; the pull
// wakes it, which adds a few seconds to the first start.

param name string = 'hello'
param location string = resourceGroup().location

@description('Container Apps environment to run in (the registry deployment outputs one: environmentId).')
param environmentId string

@description('Registry host, e.g. ca-ociless.<id>.<region>.azurecontainerapps.io (output loginServer).')
param registry string

@description('Image in that registry, e.g. demo/hello:<git sha>.')
param image string

@description('A token that can pull the image (the pull token, or a narrower one).')
@secure()
param registryToken string

resource app 'Microsoft.App/containerApps@2024-03-01' = {
  name: 'ca-${name}'
  location: location
  properties: {
    managedEnvironmentId: environmentId
    configuration: {
      ingress: { external: true, targetPort: 8080 }
      secrets: [{ name: 'registry-token', value: registryToken }]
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
