# Example: build in CI, push to ociless, run on Container Apps

A one-file Node web app (`server.mjs`) and everything around it:

| File | What it shows |
| --- | --- |
| `Dockerfile` | the image (node:22-alpine) |
| `run-local.sh` | the loop on a laptop: ociless + Azurite in Docker, build, push, delete, pull back, run |
| `github-workflow.yml` | GitHub Actions: build, push to ociless (commit tag + `latest`), roll the Container App |
| `app.bicep` | a Container App that pulls its image from ociless with the pull token |
| `deploy-azure.sh` | build locally, push to your Azure registry, deploy `app.bicep` |

## Locally

```bash
./examples/hello/run-local.sh
```

```text
1. registry
2. build and push localhost:5000/demo/hello:20261210223848
3. pull it back from the registry
4. run
{"hello":"from an image served by ociless","version":"20261210223848","path":"/"}
```

## In Azure

1. Deploy the registry and keep the two tokens it prints:

   ```bash
   RESOURCE_GROUP=rg-ociless LOCATION=eastus ./deploy/azure/deploy.sh
   ```

2. Push the app and run it as a Container App in the registry's environment:

   ```bash
   RESOURCE_GROUP=rg-ociless PUSH_TOKEN=<push token> PULL_TOKEN=<pull token> \
     ./examples/hello/deploy-azure.sh
   ```

   It prints the app's URL and calls it. The app's registry password is the
   pull token; when the app scales from zero it pulls from ociless again,
   waking it if needed.

3. From GitHub Actions: copy `github-workflow.yml` to
   `.github/workflows/` in your repository, set the variables and the secret
   listed at the top of the file, and push. Each build pushes
   `<registry>/demo/hello:<sha>` and moves `latest`; the deploy job points the
   Container App at the new image.

## Clean up

```bash
az containerapp delete -n ca-hello -g rg-ociless --yes
```

The images stay in the registry until the prune removes old ones (or delete
the repository: `crane delete` per digest, or remove its
`repositories/demo/hello/` keys and `catalog/demo/hello`).
