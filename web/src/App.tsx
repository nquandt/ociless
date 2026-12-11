import { useEffect, useMemo, useState } from "react";
import { allowedAnywhere, Session, tokenWasRejected, type WhoAmI } from "./api";
import { Badge, Centered, href, Loading, Logo, makeCtx, useRoute, type Ctx } from "./components";
import { ImportDialog } from "./ImportDialog";
import { ManifestPage } from "./ManifestPage";
import { RepoList } from "./RepoList";
import { RepoPage } from "./RepoPage";

export default function App() {
  const [session, setSession] = useState<Session>();
  const [fatal, setFatal] = useState<string>();

  useEffect(() => {
    Session.load().then(setSession, (e) => setFatal(String(e.message ?? e)));
  }, []);

  if (fatal) return <Centered><Logo size={40} /><h2>Can't reach the registry</h2><p className="err">{fatal}</p></Centered>;
  if (!session) return <Centered><Loading /></Centered>;
  if (session.needsLogin()) return <Login session={session} />;
  return <Signedin session={session} />;
}

function Login({ session }: { session: Session }) {
  const [token, setToken] = useState("");
  const [rejected] = useState(tokenWasRejected);
  const c = session.config;
  // Without any known sign-in method, a token is the best guess.
  const tokens = c.tokens || (!c.entra && !c.public);
  return (
    <Centered>
      <Logo size={40} />
      <h2>{location.host}</h2>
      <p className="muted">ociless container registry{c.readOnly ? " (read-only)" : ""}</p>
      {c.entra && (
        <section className="signin">
          <button className="primary wide" onClick={() => session.loginEntra()}>Sign in with Microsoft</button>
        </section>
      )}
      {tokens && (
        <form className="signin" onSubmit={(e) => { e.preventDefault(); session.loginToken(token.trim()); }}>
          <label className="field">
            {c.entra ? "Or use a token" : "Use a token"}
            <input type="password" autoComplete="off" autoFocus={!c.entra} placeholder="Token" value={token} onChange={(e) => setToken(e.target.value)} />
          </label>
          <p className="muted small">The token stays in this browser tab only.</p>
          {rejected && <p className="err" role="alert">That token was rejected.</p>}
          <button className={c.entra ? "wide" : "primary wide"} disabled={token.trim().length < 8}>Connect</button>
        </form>
      )}
      {c.public && (
        <section className="signin">
          <button className="link-button" onClick={() => session.browseAnonymously()}>Browse public repositories without signing in</button>
        </section>
      )}
    </Centered>
  );
}

function Signedin({ session }: { session: Session }) {
  const [me, setMe] = useState<WhoAmI>();
  const [error, setError] = useState<string>();
  useEffect(() => {
    session.whoami().then(setMe, (e) => setError(String(e.message ?? e)));
  }, [session]);
  const ctx = useMemo(() => (me ? makeCtx(session, me) : undefined), [session, me]);

  if (error)
    return (
      <Centered>
        <Logo size={40} />
        <h2>Couldn't sign in</h2>
        <p className="err">{error}</p>
        <button onClick={() => session.logout()}>Sign out</button>
      </Centered>
    );
  if (!ctx) return <Centered><Loading /></Centered>;
  return <Shell ctx={ctx} />;
}

function Shell({ ctx }: { ctx: Ctx }) {
  const { session, me } = ctx;
  const c = session.config;
  const route = useRoute();
  const [importing, setImporting] = useState(false);
  const [version, setVersion] = useState(0); // bumped after an import to reload the page
  const canImport = !c.readOnly && allowedAnywhere(me.access, "push");
  const who = me.anonymous ? "anonymous" : me.name || me.subject;

  return (
    <div className="app">
      <header>
        <a href={href.repos()} className="brand"><Logo /><strong>ociless</strong></a>
        <span className="muted host">{location.host}</span>
        {c.readOnly && <Badge kind="warn" title="This registry rejects pushes, deletes and locks">read-only</Badge>}
        {c.open && <Badge kind="warn" title="Authentication is turned off">no auth</Badge>}
        <span className="spacer" />
        {canImport && <button onClick={() => setImporting(true)}>Import image</button>}
        <span className="who" title={me.subject}>
          {who}
          {me.entra && <Badge>Entra ID</Badge>}
        </span>
        {session.mode !== "anonymous" ? (
          <button onClick={() => session.logout()}>Sign out</button>
        ) : (
          !c.open && <button onClick={() => session.logout()}>Sign in</button>
        )}
      </header>
      <main key={version}>
        {route.page === "repos" && <RepoList ctx={ctx} />}
        {route.page === "repo" && <RepoPage ctx={ctx} name={route.name} />}
        {route.page === "manifest" && <ManifestPage ctx={ctx} name={route.name} digest={route.digest} />}
      </main>
      <footer className="muted small">
        ociless {c.version || "dev"} · <a href="https://github.com/nquandt/ociless" rel="noreferrer">source</a>
      </footer>
      {canImport && (
        <ImportDialog
          ctx={ctx}
          open={importing}
          onClose={(imported) => {
            setImporting(false);
            if (imported) setVersion((v) => v + 1);
          }}
        />
      )}
    </div>
  );
}
