import { useState } from "react";
import type { Lock, Tag } from "./api";
import {
  ActionDialog, ago, Badge, bytes, Copy, Digest, ErrorMsg, href, kindOf, Loading, useLoad, when,
  type Ctx, type DialogSpec,
} from "./components";

export function RepoPage({ ctx, name }: { ctx: Ctx; name: string }) {
  const { session } = ctx;
  const { data, error, reload } = useLoad(
    () => Promise.all([session.tags(name), session.locks(name).catch(() => undefined)]),
    [session, name],
  );
  const [dialog, setDialog] = useState<DialogSpec>();
  const [filter, setFilter] = useState("");
  const canDelete = ctx.can("delete", name);
  const [list, locks] = data ?? [];
  const repoLock = locks?.locks.find((l) => l.scope === "repository");
  const tagLock = (tag: string) => locks?.locks.find((l) => l.scope === "tag" && l.target === tag);
  const repoLocked = list?.locked ?? !!repoLock;

  const lockRepo = () =>
    setDialog({
      title: `Lock ${name}?`,
      body: <p>Nothing can be pushed to, deleted from or retagged in a locked repository until it is unlocked.</p>,
      confirm: "Lock repository",
      reason: true,
      run: (reason) => session.lock(name, "repository", undefined, reason),
    });
  const unlockRepo = () =>
    setDialog({ title: `Unlock ${name}?`, body: <p>Pushes and deletes will be allowed again.</p>, confirm: "Unlock", run: () => session.unlock(name, "repository") });
  const lockTag = (t: Tag) =>
    setDialog({
      title: `Lock ${name}:${t.tag}?`,
      body: <p>A locked tag can't be moved to another image or deleted.</p>,
      confirm: "Lock tag",
      reason: true,
      run: (reason) => session.lock(name, "tag", t.tag, reason),
    });
  const unlockTag = (t: Tag) =>
    setDialog({ title: `Unlock ${name}:${t.tag}?`, confirm: "Unlock", run: () => session.unlock(name, "tag", t.tag) });
  const deleteTag = (t: Tag) =>
    setDialog({
      title: `Delete tag ${t.tag}?`,
      body: (
        <p>
          This removes the tag <code>{name}:{t.tag}</code>. The image it points to (<code>{t.digest.slice(0, 19)}…</code>) stays
          pullable by digest until it is deleted or pruned.
        </p>
      ),
      confirm: "Delete tag",
      danger: true,
      run: () => session.deleteManifest(name, t.tag),
    });

  const tags = (list?.tags ?? []).filter((t) => t.tag.toLowerCase().includes(filter.trim().toLowerCase()));

  return (
    <div className="page">
      <nav className="crumbs" aria-label="Breadcrumb">
        <a href={href.repos()}>Repositories</a> / <span aria-current="page">{name}</span>
      </nav>
      <div className="page-head">
        <h1 className="break">{name}</h1>
        {repoLocked && <Badge kind="lock">locked</Badge>}
        <span className="spacer" />
        {canDelete && list && (repoLocked ? <button onClick={unlockRepo}>Unlock repository</button> : <button onClick={lockRepo}>Lock repository</button>)}
        <button onClick={reload} title="Reload" aria-label="Reload">↻</button>
      </div>
      {repoLocked && (
        <p className="banner lock" role="status">
          This repository is locked{repoLock && <LockedBy lock={repoLock} />}. Pushes and deletes are rejected.
        </p>
      )}
      <ErrorMsg error={error} />
      {!data && !error && <Loading />}
      {list && (
        <>
          <div className="toolbar">
            <span className="muted small">{list.tags.length} tag{list.tags.length === 1 ? "" : "s"}</span>
            {list.tags.length > 8 && (
              <>
                <label className="sr-only" htmlFor="tag-filter">Filter tags</label>
                <input id="tag-filter" type="search" placeholder="Filter tags" value={filter} onChange={(e) => setFilter(e.target.value)} />
              </>
            )}
          </div>
          {list.tags.length === 0 ? (
            <p className="empty muted">No tags. Push one with <code>docker push {location.host}/{name}:latest</code>.</p>
          ) : (
            <div className="table-wrap">
              <table className="tags">
                <thead>
                  <tr>
                    <th>Tag</th><th>Digest</th><th>Type</th><th className="num">Size</th><th>Platforms</th><th>Pushed</th>
                    <th><span className="sr-only">Actions</span></th>
                  </tr>
                </thead>
                <tbody>
                  {tags.map((t) => {
                    const lock = tagLock(t.tag);
                    const blocked = repoLocked ? "the repository is locked" : t.locked ? "the tag is locked" : t.immutable ? "the tag is immutable" : "";
                    return (
                      <tr key={t.tag}>
                        <td data-label="Tag">
                          <a href={href.manifest(name, t.digest)} className="tag-name">{t.tag}</a>
                          {t.locked && <Badge kind="lock" title={lock ? lockTitle(lock) : "locked"}>locked</Badge>}
                          {t.immutable && <Badge kind="info" title="Matches an immutable tag pattern: it can't be moved or deleted">immutable</Badge>}
                        </td>
                        <td data-label="Digest">{t.digest ? <Digest digest={t.digest} to={href.manifest(name, t.digest)} /> : "?"}</td>
                        <td data-label="Type">{kindOf(t.mediaType, t.artifactType)}</td>
                        <td data-label="Size" className="num">{bytes(t.size)}</td>
                        <td data-label="Platforms" className="platforms">{t.platforms?.join(", ") || <span className="muted">–</span>}</td>
                        <td data-label="Pushed" title={when(t.pushed)}>{ago(t.pushed)}</td>
                        <td className="row-actions">
                          <Copy text={`docker pull ${location.host}/${name}:${t.tag}`} label="Copy pull" title={`Copy docker pull ${location.host}/${name}:${t.tag}`} />
                          {canDelete && (t.locked
                            ? <button onClick={() => unlockTag(t)}>Unlock</button>
                            : <button onClick={() => lockTag(t)}>Lock</button>)}
                          {canDelete && (
                            <button className="danger-outline" onClick={() => deleteTag(t)} disabled={!!blocked} title={blocked ? `Can't delete: ${blocked}` : `Delete ${t.tag}`}>
                              Delete
                            </button>
                          )}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
              {tags.length === 0 && <p className="empty muted">No tag matches the filter.</p>}
            </div>
          )}
          {session.config.immutableTags.length > 0 && (
            <p className="muted small">Immutable tag patterns: {session.config.immutableTags.map((p) => <code key={p}>{p} </code>)}</p>
          )}
        </>
      )}
      <ActionDialog spec={dialog} onClose={(done) => { setDialog(undefined); if (done) reload(); }} />
    </div>
  );
}

const lockTitle = (l: Lock) => `Locked${l.by ? ` by ${l.by}` : ""} ${when(l.at)}${l.reason ? `: ${l.reason}` : ""}`;

export function LockedBy({ lock }: { lock: Lock }) {
  return (
    <>
      {lock.by && <> by <strong>{lock.by}</strong></>} <span title={when(lock.at)}>{ago(lock.at)}</span>
      {lock.reason && <> ({lock.reason})</>}
    </>
  );
}
