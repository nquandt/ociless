// A tiny web app to show the round trip: built in CI, pushed to ociless,
// pulled by Container Apps (or docker run) from ociless.
import http from "node:http";

const port = Number(process.env.PORT ?? 8080);
const version = process.env.APP_VERSION ?? "dev";

http
  .createServer((req, res) => {
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify({ hello: "from an image served by ociless", version, path: req.url }) + "\n");
  })
  .listen(port, () => console.log(`hello ${version} listening on :${port}`));
