import { useState, type ReactNode } from "react";
import type { Descriptor, ImageConfig, ManifestInfo } from "./api";
import {
  ActionDialog, ago, Badge, bytes, Copy, Digest, ErrorMsg, href, isIndex, kindOf, Loading, shortDigest, useLoad, when,
  type Ctx, type DialogSpec,
} from "./components";

export function ManifestPage({ ctx, name, digest }: { ctx: Ctx; name: string; digest: string }) {
  const { session } = ctx;
  const { data: m, error, reload } = useLoad(() => session.manifest(name, digest), [session, name, digest]);
  const [dialog, setDialog] = useState<DialogSpec>();
  const [raw, setRaw] = useState(false);
  const canDelete = ctx.can("delete", name);
  const pullRef = `${location.host}/${name}@${digest}`;

  const lock = () =>
    setDialog({
      title: "Lock this manifest?",
      body: <p>A locked manifest can't be deleted (its tags can still move unless they are locked too).</p>,
      confirm: "Lock manifest",
      reason: true,
      run: (reason) => session.lock(name, "manifest", digest, reason),
    });
  const unlock = () => setDialog({ title: "Unlock this manifest?", confirm: "Unlock", run: () => session.unlock(name, "manifest", digest) });
  const remove = () =>
    setDialog({
      title: "Delete this manifest?",
      body: (
        <p>
          This deletes <code>{name}@{shortDigest(digest)}…</code>
          {m?.tags.length ? <> and its tag{m.tags.length > 1 ? "s" : ""} <strong>{m.tags.join(", ")}</strong></> : null}. Anyone pulling it will
          get an error.
        </p>
      ),
      confirm: "Delete manifest",
      danger: true,
      run: () => session.deleteManifest(name, digest),
    });

  return (
    <div className="page">
      <nav className="crumbs" aria-label="Breadcrumb">
        <a href={href.repos()}>Repositories</a> / <a href={href.repo(name)}>{name}</a> / <span aria-current="page">{shortDigest(digest)}</span>
      </nav>
      <div className="page-head">
        <h1 className="break">{name}<span className="muted">@{shortDigest(digest)}</span></h1>
        {m && <Badge kind="info">{kindOf(m.mediaType, m.manifest.artifactType)}</Badge>}
        {m?.locked && <Badge kind="lock">locked</Badge>}
        <span className="spacer" />
        {m && canDelete && (m.locked ? <button onClick={unlock}>Unlock manifest</button> : <button onClick={lock}>Lock manifest</button>)}
        {m && canDelete && <button className="danger-outline" onClick={remove} disabled={m.locked} title={m.locked ? "Can't delete: the manifest is locked" : undefined}>Delete</button>}
      </div>
      <ErrorMsg error={error} />
      {!m && !error && <Loading />}
      {m && (
        <>
          <dl className="facts">
            <Fact label="Digest"><code className="break">{m.digest}</code> <Copy text={m.digest} label="⧉" title="Copy digest" /></Fact>
            <Fact label="Pull">
              <code className="break">docker pull {pullRef}</code> <Copy text={`docker pull ${pullRef}`} label="⧉" title="Copy pull command" />
            </Fact>
            <Fact label="Media type"><code className="break">{m.mediaType || m.manifest.mediaType}</code></Fact>
            {m.manifest.artifactType && <Fact label="Artifact type"><code className="break">{m.manifest.artifactType}</code></Fact>}
            <Fact label="Size">
              {isIndex(m.mediaType) ? bytes(m.size) : <>{bytes(totalSize(m))} <span className="muted">(manifest {bytes(m.size)})</span></>}
            </Fact>
            <Fact label="Pushed"><span title={when(m.pushed)}>{ago(m.pushed)}</span></Fact>
            <Fact label="Tags">
              {m.tags.length ? m.tags.map((t) => <span key={t} className="chip">{t}</span>) : <span className="muted">untagged</span>}
            </Fact>
            {m.manifest.subject && (
              <Fact label="Refers to"><Digest digest={m.manifest.subject.digest} to={href.manifest(name, m.manifest.subject.digest)} /></Fact>
            )}
          </dl>

          {isIndex(m.mediaType) && <Platforms name={name} items={m.manifest.manifests ?? []} />}
          {m.config && <ConfigSummary config={m.config} />}
          {m.manifest.layers && m.manifest.layers.length > 0 && <Layers layers={m.manifest.layers} />}
          <Referrers name={name} items={m.referrers} />
          <Annotations values={m.manifest.annotations} />

          <section className="raw">
            <button aria-expanded={raw} onClick={() => setRaw((r) => !r)}>{raw ? "Hide" : "Show"} raw manifest JSON</button>
            {raw && <pre className="json">{JSON.stringify(m.manifest, null, 2)}</pre>}
          </section>
        </>
      )}
      <ActionDialog
        spec={dialog}
        onClose={(done) => {
          const deleted = dialog?.danger;
          setDialog(undefined);
          if (done && deleted) location.hash = href.repo(name);
          else if (done) reload();
        }}
      />
    </div>
  );
}

function totalSize(m: ManifestInfo): number {
  const layers = (m.manifest.layers ?? []).reduce((n, d) => n + d.size, 0);
  return m.size + (m.manifest.config?.size ?? 0) + layers;
}

function Fact({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div>
      <dt>{label}</dt>
      <dd>{children}</dd>
    </div>
  );
}

const platform = (d: Descriptor) =>
  d.platform ? [d.platform.os, d.platform.architecture, d.platform.variant].filter(Boolean).join("/") : "";

function Platforms({ name, items }: { name: string; items: Descriptor[] }) {
  return (
    <section>
      <h2>Platforms</h2>
      <div className="table-wrap">
        <table>
          <thead><tr><th>Platform</th><th>Digest</th><th>Type</th><th className="num">Size</th></tr></thead>
          <tbody>
            {items.map((d) => {
              // buildx stores provenance and SBOMs as "unknown/unknown" entries
              const p = platform(d);
              const attestation = d.annotations?.["vnd.docker.reference.type"];
              return (
                <tr key={d.digest}>
                  <td data-label="Platform">
                    <a href={href.manifest(name, d.digest)}>{attestation ? attestation : p || "(none)"}</a>
                    {d.platform?.["os.version"] && <span className="muted small"> {d.platform["os.version"]}</span>}
                  </td>
                  <td data-label="Digest"><Digest digest={d.digest} to={href.manifest(name, d.digest)} /></td>
                  <td data-label="Type">{kindOf(d.mediaType, d.artifactType)}</td>
                  <td data-label="Size" className="num">{bytes(d.size)}</td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
    </section>
  );
}

function ConfigSummary({ config }: { config: ImageConfig }) {
  const c = config.config ?? {};
  const cmd = (v?: string[] | null) => (v && v.length ? <code className="break">{JSON.stringify(v)}</code> : <span className="muted">–</span>);
  const labels = Object.entries(c.Labels ?? {});
  if (!config.os && !config.architecture && !config.created && !c.Cmd && !c.Entrypoint && !labels.length) return null;
  return (
    <section>
      <h2>Image config</h2>
      <dl className="facts">
        {(config.os || config.architecture) && (
          <Fact label="Platform">{[config.os, config.architecture, config.variant].filter(Boolean).join("/")}</Fact>
        )}
        {config.created && <Fact label="Created"><span title={when(config.created)}>{ago(config.created)}</span></Fact>}
        <Fact label="Entrypoint">{cmd(c.Entrypoint)}</Fact>
        <Fact label="Cmd">{cmd(c.Cmd)}</Fact>
        {c.WorkingDir && <Fact label="Working dir"><code>{c.WorkingDir}</code></Fact>}
        {c.User && <Fact label="User"><code>{c.User}</code></Fact>}
        {c.ExposedPorts && <Fact label="Ports">{Object.keys(c.ExposedPorts).join(", ")}</Fact>}
      </dl>
      {labels.length > 0 && (
        <>
          <h3>Labels</h3>
          <KeyValues entries={labels} />
        </>
      )}
    </section>
  );
}

function Layers({ layers }: { layers: Descriptor[] }) {
  return (
    <section>
      <h2>Layers <span className="muted small">{layers.length} · {bytes(layers.reduce((n, l) => n + l.size, 0))}</span></h2>
      <div className="table-wrap">
        <table>
          <thead><tr><th>#</th><th>Digest</th><th className="num">Size</th><th>Media type</th></tr></thead>
          <tbody>
            {layers.map((l, i) => (
              <tr key={`${i}-${l.digest}`}>
                <td data-label="#" className="num muted">{i + 1}</td>
                <td data-label="Digest"><Digest digest={l.digest} /></td>
                <td data-label="Size" className="num">{bytes(l.size)}</td>
                <td data-label="Media type" className="mono small break">{l.mediaType}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </section>
  );
}

function Referrers({ name, items }: { name: string; items: Descriptor[] }) {
  return (
    <section>
      <h2>Referrers <span className="muted small">signatures, SBOMs and attestations</span></h2>
      {items.length === 0 ? (
        <p className="muted small">None.</p>
      ) : (
        <div className="table-wrap">
          <table>
            <thead><tr><th>Kind</th><th>Digest</th><th className="num">Size</th><th>Created</th></tr></thead>
            <tbody>
              {items.map((d) => {
                const created = d.annotations?.["org.opencontainers.image.created"];
                return (
                  <tr key={d.digest}>
                    <td data-label="Kind" title={d.artifactType}>{kindOf(d.mediaType, d.artifactType)}</td>
                    <td data-label="Digest"><Digest digest={d.digest} to={href.manifest(name, d.digest)} /></td>
                    <td data-label="Size" className="num">{bytes(d.size)}</td>
                    <td data-label="Created" title={when(created)}>{created ? ago(created) : <span className="muted">–</span>}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}

function Annotations({ values }: { values?: Record<string, string> }) {
  const entries = Object.entries(values ?? {});
  if (!entries.length) return null;
  return (
    <section>
      <h2>Annotations</h2>
      <KeyValues entries={entries} />
    </section>
  );
}

function KeyValues({ entries }: { entries: [string, string][] }) {
  return (
    <div className="table-wrap">
      <table className="kv">
        <tbody>
          {entries.map(([k, v]) => (
            <tr key={k}><th scope="row" className="mono small">{k}</th><td className="break">{v}</td></tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
