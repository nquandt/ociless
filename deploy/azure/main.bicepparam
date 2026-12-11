// Example parameters. With OCILESS_PUSH_TOKEN (and OCILESS_PULL_TOKEN) set in the environment:
//   az deployment group create -g <rg> -f deploy/azure/main.bicep -p deploy/azure/main.bicepparam
// or use deploy/azure/deploy.sh, which generates the tokens and keeps them across re-runs.
using './main.bicep'

param name = 'ociless'
param image = 'ghcr.io/nquandt/ociless:latest'
param pushToken = readEnvironmentVariable('OCILESS_PUSH_TOKEN', '')
param entraClientId = readEnvironmentVariable('OCILESS_ENTRA_CLIENT_ID', '')
param immutableTags = ''
param pullToken = readEnvironmentVariable('OCILESS_PULL_TOKEN', '')
param pushRepos = '*'
param pullRepos = '*'
param publicRepos = ''
param blobReads = 'redirect'
param minReplicas = 0
param maxReplicas = 3
param size = 'xsmall'
param keepTags = 10
param pinTags = 'latest'
param graceDays = 14
