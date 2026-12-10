// ociless on Azure: an OCI registry (push from CI, pull from Container Apps,
// AKS, docker...) served by a scale-to-zero Container App, with every image
// stored in Azure Blob Storage.
//
//   app       = `ociless serve`: checks tokens, writes uploads and manifests to
//               Blob, and answers layer downloads with a short-lived signed
//               URL so the bytes go straight from Blob to the client
//   prune job = `ociless prune` on a schedule: tag retention, then delete
//               content no tag reaches (Container Apps Job, billed per run)
//
// The registry keeps no state of its own, so it scales out and back to zero
// freely. Storage access uses a user-assigned managed identity; shared key
// access is disabled on the account.

targetScope = 'resourceGroup'

@description('Prefix for resource names.')
@minLength(3)
@maxLength(20)
param name string = 'ociless'

param location string = resourceGroup().location

@description('The ociless image. Pin a tag (sha-<7> or a version) for repeatable deploys.')
param image string = 'ghcr.io/nquandt/ociless:latest'

@description('Static token for CI: push, pull and delete in pushRepos. At least 16 characters. Use it as the password with any username: docker login <registry> -u ci -p <token>.')
@secure()
param pushToken string

@description('Optional static token for pulls only (Container Apps, AKS, people): pull in pullRepos.')
@secure()
param pullToken string = ''

@description('Repositories the push token may write, comma-separated: * (all), acme/* (a project), acme/api (one).')
param pushRepos string = '*'

@description('Repositories the pull token may read, same forms.')
param pullRepos string = '*'

@description('Repositories anyone may pull without a token, e.g. public/* or *. Empty: none.')
param publicRepos string = ''

@description('''More principals, as JSON: [{"name":"acme-ci","tokenSha256":"<hex>","push":["acme/*"]},
{"name":"acme-pull","token":"<secret>","pull":["acme/*"]}]. Kept as a secret. See docs/setup.md#tokens.''')
@secure()
param accessConfig string = ''

@description('redirect: layer downloads go straight from Blob by a signed URL (cheap, fast). proxy: they stream through the app (use when the storage account must not be reachable by clients).')
@allowed(['redirect', 'proxy'])
param blobReads string = 'redirect'

@description('0 scales to zero when idle (the first request after idle waits a few seconds). 1 keeps one replica warm.')
@minValue(0)
@maxValue(1)
param minReplicas int = 0

@description('The registry is stateless: more replicas take more concurrent pushes and pulls.')
@minValue(1)
@maxValue(10)
param maxReplicas int = 3

@description('xsmall 0.25 vCPU / 0.5 GiB (plenty with redirect), small 0.5 / 1, medium 1 / 2.')
@allowed(['xsmall', 'small', 'medium'])
param size string = 'xsmall'

@allowed(['Standard_LRS', 'Standard_ZRS', 'Standard_GRS', 'Standard_RAGRS', 'Standard_GZRS', 'Standard_RAGZRS'])
param storageSku string = 'Standard_LRS'

@description('Storage account name (globally unique, 3-24 lowercase letters and digits).')
@minLength(3)
@maxLength(24)
param storageAccountName string = 'st${uniqueString(resourceGroup().id, name)}'

@description('Blob soft delete: days a deleted image can be restored (an undo window for the prune). 0 turns it off.')
@minValue(0)
@maxValue(365)
param softDeleteDays int = 2

@description('Run the prune job on a schedule.')
param prune bool = true

@description('Prune schedule, cron in UTC.')
param pruneSchedule string = '17 3 * * *'

@description('Tags kept per repository by the prune (newest by push time). 0 keeps every tag.')
@minValue(0)
param keepTags int = 10

@description('Tags the prune never deletes, comma-separated patterns: latest,prod,v*.')
param pinTags string = 'latest'

@description('Content and untagged images younger than this many days are never pruned.')
@minValue(1)
param graceDays int = 14

@description('Keep images that no kept tag reaches (pushed by digest only, or left behind when a tag moved).')
param keepUntagged bool = false

@description('Use this existing Container Apps environment (resource ID) instead of creating one, e.g. the one your apps run in.')
param environmentId string = ''

param logRetentionDays int = 30

var sizes = {
  xsmall: { cpu: json('0.25'), memory: '0.5Gi' }
  small: { cpu: json('0.5'), memory: '1Gi' }
  medium: { cpu: json('1.0'), memory: '2Gi' }
}
var blobContainer = 'ociless'
var storageBlobDataContributor = 'ba92f5b4-2d11-453d-a403-e96b0029c9fe'

resource identity 'Microsoft.ManagedIdentity/userAssignedIdentities@2023-01-31' = {
  name: 'id-${name}'
  location: location
}

resource storage 'Microsoft.Storage/storageAccounts@2023-05-01' = {
  name: storageAccountName
  location: location
  kind: 'StorageV2'
  sku: { name: storageSku }
  properties: {
    accessTier: 'Hot'
    allowBlobPublicAccess: false
    allowSharedKeyAccess: false
    minimumTlsVersion: 'TLS1_2'
    supportsHttpsTrafficOnly: true
  }
}

resource blobService 'Microsoft.Storage/storageAccounts/blobServices@2023-05-01' = {
  parent: storage
  name: 'default'
  properties: {
    deleteRetentionPolicy: softDeleteDays > 0 ? { enabled: true, days: max(softDeleteDays, 1) } : { enabled: false }
  }
}

resource container 'Microsoft.Storage/storageAccounts/blobServices/containers@2023-05-01' = {
  parent: blobService
  name: blobContainer
  properties: { publicAccess: 'None' }
}

// Uploads that were started and never finished: gone after a day, even
// without the prune job.
resource lifecycle 'Microsoft.Storage/storageAccounts/managementPolicies@2023-05-01' = {
  parent: storage
  name: 'default'
  properties: {
    policy: {
      rules: [
        {
          name: 'stale-uploads'
          enabled: true
          type: 'Lifecycle'
          definition: {
            filters: { blobTypes: ['blockBlob'], prefixMatch: ['${blobContainer}/_uploads/'] }
            actions: { baseBlob: { delete: { daysAfterModificationGreaterThan: 1 } } }
          }
        }
      ]
    }
  }
}

// Read and write blobs, and sign user delegation SAS for the redirects.
resource blobRole 'Microsoft.Authorization/roleAssignments@2022-04-01' = {
  scope: storage
  name: guid(storage.id, identity.id, storageBlobDataContributor)
  properties: {
    principalId: identity.properties.principalId
    principalType: 'ServicePrincipal'
    roleDefinitionId: subscriptionResourceId('Microsoft.Authorization/roleDefinitions', storageBlobDataContributor)
  }
}

resource logs 'Microsoft.OperationalInsights/workspaces@2023-09-01' = if (empty(environmentId)) {
  name: 'log-${name}'
  location: location
  properties: {
    sku: { name: 'PerGB2018' }
    retentionInDays: logRetentionDays
  }
}

resource newEnvironment 'Microsoft.App/managedEnvironments@2024-03-01' = if (empty(environmentId)) {
  name: 'cae-${name}'
  location: location
  properties: {
    appLogsConfiguration: {
      destination: 'log-analytics'
      logAnalyticsConfiguration: {
        customerId: logs!.properties.customerId
        sharedKey: logs!.listKeys().primarySharedKey
      }
    }
  }
}

var envId = empty(environmentId) ? newEnvironment.id : environmentId

var storageEnv = [
  { name: 'AZURE_STORAGE_ACCOUNT', value: storage.name }
  { name: 'AZURE_BLOB_ENDPOINT', value: storage.properties.primaryEndpoints.blob }
  { name: 'AZURE_CLIENT_ID', value: identity.properties.clientId }
  { name: 'OCILESS_CONTAINER', value: blobContainer }
  { name: 'OCILESS_LOG_FORMAT', value: 'json' }
]

var secrets = concat(
  [{ name: 'push-token', value: pushToken }],
  empty(pullToken) ? [] : [{ name: 'pull-token', value: pullToken }],
  empty(accessConfig) ? [] : [{ name: 'access-config', value: accessConfig }]
)

var authEnv = concat(
  [
    { name: 'OCILESS_PUSH_TOKEN', secretRef: 'push-token' }
    { name: 'OCILESS_PUSH_REPOS', value: pushRepos }
    { name: 'OCILESS_PULL_REPOS', value: pullRepos }
    { name: 'OCILESS_PUBLIC_REPOS', value: publicRepos }
  ],
  empty(pullToken) ? [] : [{ name: 'OCILESS_PULL_TOKEN', secretRef: 'pull-token' }],
  empty(accessConfig) ? [] : [{ name: 'OCILESS_ACCESS', secretRef: 'access-config' }]
)

resource app 'Microsoft.App/containerApps@2024-03-01' = {
  name: 'ca-${name}'
  location: location
  identity: {
    type: 'UserAssigned'
    userAssignedIdentities: { '${identity.id}': {} }
  }
  dependsOn: [blobRole, container]
  properties: {
    managedEnvironmentId: envId
    configuration: {
      activeRevisionsMode: 'Single'
      ingress: {
        external: true
        targetPort: 5000
        transport: 'http'
        allowInsecure: false
        traffic: [{ latestRevision: true, weight: 100 }]
      }
      secrets: secrets
    }
    template: {
      terminationGracePeriodSeconds: 60
      containers: [
        {
          name: 'registry'
          image: image
          args: ['serve']
          env: concat(storageEnv, authEnv, [{ name: 'OCILESS_BLOB_READS', value: blobReads }])
          resources: sizes[size]
          probes: [
            {
              type: 'Liveness'
              httpGet: { path: '/healthz', port: 5000 }
              periodSeconds: 10
              failureThreshold: 3
            }
            {
              type: 'Readiness'
              httpGet: { path: '/healthz', port: 5000 }
              periodSeconds: 5
              failureThreshold: 3
            }
          ]
        }
      ]
      scale: {
        minReplicas: minReplicas
        maxReplicas: maxReplicas
        rules: [
          {
            name: 'http'
            http: { metadata: { concurrentRequests: '50' } }
          }
        ]
      }
    }
  }
}

resource pruneJob 'Microsoft.App/jobs@2024-03-01' = if (prune) {
  name: 'job-${name}-prune'
  location: location
  identity: {
    type: 'UserAssigned'
    userAssignedIdentities: { '${identity.id}': {} }
  }
  dependsOn: [blobRole, container]
  properties: {
    environmentId: envId
    configuration: {
      triggerType: 'Schedule'
      replicaTimeout: 3600
      replicaRetryLimit: 1
      scheduleTriggerConfig: {
        cronExpression: pruneSchedule
        parallelism: 1
        replicaCompletionCount: 1
      }
    }
    template: {
      containers: [
        {
          name: 'prune'
          image: image
          args: ['prune']
          env: concat(storageEnv, [
            { name: 'OCILESS_KEEP_TAGS', value: string(keepTags) }
            { name: 'OCILESS_PIN_TAGS', value: pinTags }
            { name: 'OCILESS_GRACE', value: '${graceDays}d' }
            { name: 'OCILESS_KEEP_UNTAGGED', value: string(keepUntagged) }
          ])
          resources: sizes.xsmall
        }
      ]
    }
  }
}

@description('Registry host for docker login / push / pull, and for registries[].server in Container Apps.')
output loginServer string = app.properties.configuration.ingress.fqdn
output url string = 'https://${app.properties.configuration.ingress.fqdn}'
output storageAccount string = storage.name
output containerApp string = app.name
output pruneJob string = prune ? pruneJob.name : ''
output environmentId string = envId
