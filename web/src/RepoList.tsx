import { useState } from "react";
import { Badge, Copy, ErrorMsg, href, Loading, useLoad, type Ctx } from "./components";

export function RepoList({ ctx }: { ctx: Ctx }) {
  const { session } = ctx;
  const { data: repos, error, reload } = useLoad(() => session.repositories(), [session]);
  const [filter, setFilter] = useState("");
  const cache = session.config.cache;
  const shown = (repos ?? []).filter((r) => r.name.includes(filter.trim().toLowerCase()));

  return (
    <div className="page">
      <div className="page-head">
        <h1>Repositories</h1>
        <span className="spacer" />
        <label className="sr-only" htmlFor="repo-filter">Filter repositories</label>
        <input id="repo-filter" type="search" placeholder="Filter repositories" value={filter} onChange={(e) => setFilter(e.target.value)} />
        <button onClick={reload} title="Reload" aria-label="Reload">↻</button>
      </div>
      <ErrorMsg error={error} />
      {!repos && !error && <Loading />}
      {repos && (
        <>
          <p className="muted small">
            {filter ? `${shown.length} of ${repos.length}` : repos.length} repositor{repos.length === 1 ? "y" : "ies"}
            {ctx.me.anonymous && " you can pull without signing in"}
          </p>
          {shown.length > 0 ? (
            <ul className="repo-list">
              {shown.map((r) => (
                <li key={r.name}>
                  <a href={href.repo(r.name)}>{r.name}</a>
                  {r.cached && <Badge kind="info" title="Filled on demand from an upstream registry (pull-through cache)">cache</Badge>}
                </li>
              ))}
            </ul>
          ) : (
            <p className="empty muted">
              {repos.length ? "No repository matches the filter." : `No repositories yet. Push one with docker push ${location.host}/<name>:<tag>.`}
            </p>
          )}
        </>
      )}
      {cache.length > 0 && (
        <section className="note" aria-labelledby="cache-rules">
          <h2 id="cache-rules">Cache rules</h2>
          <p className="muted small">Pulls under these prefixes are fetched from the upstream registry on first use and kept here.</p>
          <table className="rules">
            <thead><tr><th>Prefix</th><th>Upstream</th><th>Refresh tags after</th></tr></thead>
            <tbody>
              {cache.map((c) => (
                <tr key={c.prefix}><td className="mono">{c.prefix}/</td><td className="mono">{c.upstream}</td><td>{c.ttl}</td></tr>
              ))}
            </tbody>
          </table>
          <p className="small">
            Example: <code>{`docker pull ${location.host}/${cache[0].prefix}/library/nginx:latest`}</code>{" "}
            <Copy text={`docker pull ${location.host}/${cache[0].prefix}/library/nginx:latest`} title="Copy example pull command" />
          </p>
        </section>
      )}
    </div>
  );
}
