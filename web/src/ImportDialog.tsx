import { useEffect, useRef, useState } from "react";
import type { ImportResult } from "./api";
import { bytes, Digest, ErrorMsg, href, type Ctx } from "./components";

/** Copies an image from another registry (POST /ociless/api/import). */
export function ImportDialog({ ctx, open, onClose }: { ctx: Ctx; open: boolean; onClose: (imported: boolean) => void }) {
  const ref = useRef<HTMLDialogElement>(null);
  const [source, setSource] = useState("");
  const [target, setTarget] = useState("");
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const [result, setResult] = useState<ImportResult>();

  useEffect(() => {
    const d = ref.current!;
    if (open && !d.open) {
      setError(undefined);
      setResult(undefined);
      d.showModal();
    } else if (!open && d.open) d.close();
  }, [open]);

  const close = () => {
    if (!busy) onClose(!!result);
  };

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(undefined);
    setResult(undefined);
    try {
      const r = await ctx.session.importImage({
        source: source.trim(),
        target: target.trim() || undefined,
        username: username.trim() || undefined,
        password: password || undefined,
      });
      setResult(r);
      setPassword("");
    } catch (err) {
      setError(String((err as Error).message ?? err));
    } finally {
      setBusy(false);
    }
  };

  const targetRepo = result ? result.target.replace(/:[^/:]*$/, "").replace(/@.*$/, "") : "";

  return (
    <dialog ref={ref} onCancel={(e) => { e.preventDefault(); close(); }} aria-labelledby="import-title" className="wide">
      <form onSubmit={submit}>
        <h3 id="import-title">Import an image</h3>
        <p className="muted small">Copies an image (all platforms, signatures not included) from another registry into this one.</p>
        <label className="field">
          Source
          <input required value={source} onChange={(e) => setSource(e.target.value)} placeholder="docker.io/library/nginx:1.27" autoComplete="off" spellCheck={false} />
        </label>
        <label className="field">
          <span>Target <span className="muted">(optional, repository[:tag]; defaults to the source's)</span></span>
          <input value={target} onChange={(e) => setTarget(e.target.value)} placeholder="mirror/nginx:1.27" autoComplete="off" spellCheck={false} />
        </label>
        <fieldset>
          <legend className="muted small">Credentials for the source registry, if it needs them</legend>
          <div className="row">
            <label className="field">
              Username
              <input value={username} onChange={(e) => setUsername(e.target.value)} autoComplete="off" />
            </label>
            <label className="field">
              Password or token
              <input type="password" value={password} onChange={(e) => setPassword(e.target.value)} autoComplete="new-password" />
            </label>
          </div>
        </fieldset>
        <ErrorMsg error={error} />
        {busy && <p className="muted" role="status">Importing… large images can take a few minutes.</p>}
        {result && (
          <div className="banner ok" role="status">
            <p>
              Imported <code>{result.source}</code> as{" "}
              <a href={href.manifest(targetRepo, result.digest)} onClick={() => onClose(true)}>{result.target}</a>
            </p>
            <p className="small">
              <Digest digest={result.digest} /> · {result.manifests} manifest{result.manifests === 1 ? "" : "s"} · {result.blobs} new blob
              {result.blobs === 1 ? "" : "s"} · {bytes(result.bytes)} copied
            </p>
          </div>
        )}
        <div className="actions">
          <button type="button" onClick={close} disabled={busy}>{result ? "Close" : "Cancel"}</button>
          <button className="primary" disabled={busy || !source.trim()}>{busy ? "Importing…" : "Import"}</button>
        </div>
      </form>
    </dialog>
  );
}
