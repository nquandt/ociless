import { allowed, type Action, type Session, type WhoAmI } from "./api";
import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";

// ---- formatting --------------------------------------------------------

export function bytes(n: number | undefined): string {
  if (n === undefined || n === null) return "";
  if (n < 1024) return `${n} B`;
  const units = ["KiB", "MiB", "GiB", "TiB"];
  let v = n / 1024;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v < 10 ? v.toFixed(1) : Math.round(v)} ${units[i]}`;
}

const rtf = new Intl.RelativeTimeFormat(undefined, { numeric: "auto" });
const steps: [Intl.RelativeTimeFormatUnit, number][] = [
  ["second", 60], ["minute", 60], ["hour", 24], ["day", 30], ["month", 12], ["year", Infinity],
];

export function ago(iso: string | undefined): string {
  if (!iso) return "";
  let v = (new Date(iso).getTime() - Date.now()) / 1000;
  if (!Number.isFinite(v)) return "";
  for (const [unit, size] of steps) {
    if (Math.abs(v) < size) return rtf.format(Math.round(v), unit);
    v /= size;
  }
  return "";
}

export const when = (iso: string | undefined) => (iso ? new Date(iso).toLocaleString() : "");

/** sha256:0123456789ab… → 0123456789ab */
export const shortDigest = (d: string) => d.slice(d.indexOf(":") + 1, d.indexOf(":") + 13);

/** Friendly name of a manifest or artifact media type. */
export function kindOf(mediaType?: string, artifactType?: string): string {
  const t = artifactType || mediaType || "";
  const known: Record<string, string> = {
    "application/vnd.oci.image.index.v1+json": "index",
    "application/vnd.docker.distribution.manifest.list.v2+json": "manifest list",
    "application/vnd.oci.image.manifest.v1+json": "image",
    "application/vnd.docker.distribution.manifest.v2+json": "image (docker)",
    "application/vnd.dev.cosign.artifact.sig.v1+json": "cosign signature",
    "application/vnd.dev.sigstore.bundle.v0.3+json": "sigstore bundle",
    "application/vnd.cncf.notary.signature": "notation signature",
    "application/spdx+json": "SPDX SBOM",
    "application/vnd.cyclonedx+json": "CycloneDX SBOM",
    "application/vnd.in-toto+json": "in-toto attestation",
    "application/vnd.cncf.helm.config.v1+json": "Helm chart",
  };
  return known[t] ?? (t.split("/").pop() || t);
}

export const isIndex = (mt?: string) =>
  mt === "application/vnd.oci.image.index.v1+json" || mt === "application/vnd.docker.distribution.manifest.list.v2+json";

// ---- routing -----------------------------------------------------------

export type Route = { page: "repos" } | { page: "repo"; name: string } | { page: "manifest"; name: string; digest: string };

export const href = {
  repos: () => "#/",
  repo: (name: string) => `#/r/${name}`,
  manifest: (name: string, digest: string) => `#/r/${name}/m/${digest}`,
};

// Repository names never contain ":", digests always do, so "/m/<digest>"
// at the end is unambiguous even for names with an "m" segment.
export function parseRoute(hash: string): Route {
  const path = decodeURIComponent(hash.replace(/^#\/?/, ""));
  const m = /^r\/(.+)\/m\/([a-z0-9+._-]+:[a-zA-Z0-9=_-]+)$/.exec(path);
  if (m) return { page: "manifest", name: m[1], digest: m[2] };
  if (path.startsWith("r/") && path.length > 2) return { page: "repo", name: path.slice(2).replace(/\/$/, "") };
  return { page: "repos" };
}

export function useRoute(): Route {
  const [route, setRoute] = useState(() => parseRoute(location.hash));
  useEffect(() => {
    const on = () => {
      setRoute(parseRoute(location.hash));
      window.scrollTo(0, 0);
    };
    addEventListener("hashchange", on);
    return () => removeEventListener("hashchange", on);
  }, []);
  return route;
}

// ---- data loading ------------------------------------------------------

/** Runs load on mount and whenever deps change; reload() runs it again. */
export function useLoad<T>(load: () => Promise<T>, deps: unknown[]) {
  const [data, setData] = useState<T>();
  const [error, setError] = useState<string>();
  const [n, setN] = useState(0);
  useEffect(() => {
    let live = true;
    setError(undefined);
    load().then(
      (d) => live && setData(d),
      (e) => live && setError(String((e as Error).message ?? e)),
    );
    return () => {
      live = false;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [...deps, n]);
  const reload = useCallback(() => setN((x) => x + 1), []);
  return { data, error, reload };
}

// ---- small components --------------------------------------------------

export function Logo({ size = 24 }: { size?: number }) {
  return <img src="/ui/icon.svg" width={size} height={size} alt="" />;
}

export function Centered({ children }: { children: ReactNode }) {
  return <div className="centered"><div className="card">{children}</div></div>;
}

export function Badge({ kind, children, title }: { kind?: string; children: ReactNode; title?: string }) {
  return <span className={`badge ${kind ?? ""}`} title={title}>{children}</span>;
}

export function Copy({ text, label = "Copy", title }: { text: string; label?: string; title?: string }) {
  const [done, setDone] = useState(false);
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(text);
    } catch {
      // clipboard needs a secure context; fall back to a hidden textarea
      const ta = Object.assign(document.createElement("textarea"), { value: text });
      document.body.append(ta);
      ta.select();
      document.execCommand("copy");
      ta.remove();
    }
    setDone(true);
    setTimeout(() => setDone(false), 1200);
  };
  return (
    <button type="button" className="copy" onClick={copy} title={title ?? `Copy ${text}`} aria-label={title ?? `Copy ${text}`}>
      {done ? "Copied" : label}
    </button>
  );
}

export function Digest({ digest, to }: { digest: string; to?: string }) {
  return (
    <span className="digest">
      {to ? <a href={to} className="mono" title={digest}>{shortDigest(digest)}</a> : <code title={digest}>{shortDigest(digest)}</code>}
      <Copy text={digest} label="⧉" title="Copy digest" />
    </span>
  );
}

export function ErrorMsg({ error }: { error?: string }) {
  return error ? <p className="err" role="alert">{error}</p> : null;
}

export function Loading() {
  return <p className="muted">Loading…</p>;
}

// ---- confirm / reason dialog -------------------------------------------

export type DialogSpec = {
  title: string;
  body?: ReactNode;
  confirm: string;
  danger?: boolean;
  /** Ask for an optional reason (locks). */
  reason?: boolean;
  run: (reason: string) => Promise<unknown>;
};

/** A modal <dialog> that runs spec.run and shows its error, if any. */
export function ActionDialog({ spec, onClose }: { spec: DialogSpec | undefined; onClose: (done: boolean) => void }) {
  const ref = useRef<HTMLDialogElement>(null);
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();

  useEffect(() => {
    const d = ref.current!;
    if (spec) {
      setReason("");
      setError(undefined);
      setBusy(false);
      if (!d.open) d.showModal();
    } else if (d.open) d.close();
  }, [spec]);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!spec) return;
    setBusy(true);
    setError(undefined);
    try {
      await spec.run(reason.trim());
      setBusy(false);
      onClose(true);
    } catch (err) {
      setError(String((err as Error).message ?? err));
      setBusy(false);
    }
  };

  return (
    <dialog ref={ref} onClose={() => spec && onClose(false)} aria-labelledby="dlg-title">
      {spec && (
        <form onSubmit={submit}>
          <h3 id="dlg-title">{spec.title}</h3>
          {spec.body}
          {spec.reason && (
            <label className="field">
              <span>Reason <span className="muted">(optional)</span></span>
              <input autoFocus value={reason} maxLength={500} onChange={(e) => setReason(e.target.value)} />
            </label>
          )}
          <ErrorMsg error={error} />
          <div className="actions">
            <button type="button" onClick={() => onClose(false)}>Cancel</button>
            <button className={spec.danger ? "danger" : "primary"} disabled={busy} autoFocus={!spec.reason}>
              {busy ? "Working…" : spec.confirm}
            </button>
          </div>
        </form>
      )}
    </dialog>
  );
}

// ---- what pages get from the app ---------------------------------------


export type Ctx = {
  session: Session;
  me: WhoAmI;
  /** Whether the caller may do action on repo (always false for writes on a read-only registry). */
  can: (action: Action, repo: string) => boolean;
};

export function makeCtx(session: Session, me: WhoAmI): Ctx {
  const ro = session.config.readOnly;
  return { session, me, can: (action, repo) => (action === "pull" || !ro) && allowed(me.access, action, repo) };
}
