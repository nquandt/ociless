import {
  InteractionRequiredAuthError,
  PublicClientApplication,
  type AccountInfo,
} from "@azure/msal-browser";

// GET /ociless/api/config: what the registry tells anyone before sign-in.
export type ServerConfig = {
  service: string;
  version: string;
  readOnly: boolean;
  open: boolean;
  tokens: boolean;
  public: boolean;
  immutableTags: string[];
  cache: CacheRule[];
  entra?: { tenantId: string; clientId: string; authority: string; scope: string; appScope: string };
};

export type CacheRule = { prefix: string; upstream: string; ttl: string };

export type Access = { pull?: string[]; push?: string[]; delete?: string[] };
export type WhoAmI = { subject: string; name: string; anonymous: boolean; entra: boolean; access: Access };

export type Repository = { name: string; cached?: boolean };

export type Tag = {
  tag: string;
  digest: string;
  mediaType?: string;
  artifactType?: string;
  size: number;
  platforms?: string[];
  pushed: string;
  locked?: boolean;
  immutable?: boolean;
};
export type TagList = { name: string; locked: boolean; tags: Tag[] };

export type Descriptor = {
  mediaType: string;
  digest: string;
  size: number;
  artifactType?: string;
  annotations?: Record<string, string>;
  platform?: { os: string; architecture: string; variant?: string; "os.version"?: string };
};

export type OciManifest = {
  schemaVersion?: number;
  mediaType?: string;
  artifactType?: string;
  config?: Descriptor;
  layers?: Descriptor[];
  manifests?: Descriptor[];
  subject?: Descriptor;
  annotations?: Record<string, string>;
};

export type ImageConfig = {
  os?: string;
  architecture?: string;
  variant?: string;
  created?: string;
  author?: string;
  config?: {
    Entrypoint?: string[] | null;
    Cmd?: string[] | null;
    WorkingDir?: string;
    User?: string;
    Env?: string[];
    ExposedPorts?: Record<string, unknown>;
    Labels?: Record<string, string> | null;
  };
};

export type ManifestInfo = {
  name: string;
  digest: string;
  mediaType: string;
  size: number;
  pushed: string;
  manifest: OciManifest;
  config: ImageConfig | null;
  tags: string[];
  referrers: Descriptor[];
  locked: boolean;
};

export type LockScope = "repository" | "tag" | "manifest";
export type Lock = { scope: LockScope; target?: string; by?: string; at: string; reason?: string };

export type ImportRequest = { source: string; target?: string; username?: string; password?: string };
export type ImportResult = {
  source: string;
  target: string;
  digest: string;
  mediaType: string;
  manifests: number;
  blobs: number;
  bytes: number;
};

export class ApiError extends Error {
  constructor(message: string, public status: number) {
    super(message);
  }
}

const TOKEN_KEY = "ociless.token";
const ANON_KEY = "ociless.anonymous";
const REJECTED_KEY = "ociless.rejected";
const UI = `${location.origin}/ui/`;

/** True once after the server rejected the stored token. */
export function tokenWasRejected(): boolean {
  const r = sessionStorage.getItem(REJECTED_KEY) === "1";
  sessionStorage.removeItem(REJECTED_KEY);
  return r;
}

// Repository names are [a-z0-9._/-]; tags and digests have no slashes.
const repoPath = (name: string) => name.split("/").map(encodeURIComponent).join("/");
const seg = (s: string) => encodeURIComponent(s).replaceAll("%3A", ":");

function basic(user: string, pass: string): string {
  const bytes = new TextEncoder().encode(`${user}:${pass}`);
  return btoa(String.fromCharCode(...bytes));
}

/** Session: how this tab authenticates to the registry. */
export class Session {
  private msal?: PublicClientApplication;
  account?: AccountInfo;

  constructor(public config: ServerConfig) {}

  static async load(): Promise<Session> {
    const r = await fetch("/ociless/api/config");
    if (!r.ok) throw new Error(`config: HTTP ${r.status}`);
    const s = new Session((await r.json()) as ServerConfig);
    if (s.config.entra) await s.initEntra();
    return s;
  }

  private async initEntra() {
    const e = this.config.entra!;
    this.msal = new PublicClientApplication({
      auth: { clientId: e.clientId, authority: e.authority, redirectUri: UI, postLogoutRedirectUri: UI },
      cache: { cacheLocation: "sessionStorage" },
    });
    await this.msal.initialize();
    const res = await this.msal.handleRedirectPromise();
    this.account = res?.account ?? this.msal.getAllAccounts()[0];
    if (this.account) this.msal.setActiveAccount(this.account);
  }

  get mode(): "entra" | "token" | "anonymous" | "none" {
    if (this.account) return "entra";
    if (sessionStorage.getItem(TOKEN_KEY)) return "token";
    if (this.config.open || sessionStorage.getItem(ANON_KEY)) return "anonymous";
    return "none";
  }

  /** True when the user still has to choose how to sign in. */
  needsLogin(): boolean {
    return this.mode === "none";
  }

  loginEntra() {
    void this.msal!.loginRedirect({ scopes: [this.config.entra!.scope] });
  }

  loginToken(token: string) {
    sessionStorage.removeItem(ANON_KEY);
    sessionStorage.setItem(TOKEN_KEY, token);
    location.reload();
  }

  browseAnonymously() {
    sessionStorage.setItem(ANON_KEY, "1");
    location.reload();
  }

  /** Back to the sign-in screen (or out of Entra). */
  logout() {
    sessionStorage.removeItem(TOKEN_KEY);
    sessionStorage.removeItem(ANON_KEY);
    if (this.account && this.msal) void this.msal.logoutRedirect({ account: this.account });
    else location.reload();
  }

  private async authorization(): Promise<string | undefined> {
    const token = sessionStorage.getItem(TOKEN_KEY);
    if (token) return `Basic ${basic("ociless", token)}`;
    if (!this.account || !this.msal) return undefined;
    const req = { scopes: [this.config.entra!.scope], account: this.account };
    try {
      return `Bearer ${(await this.msal.acquireTokenSilent(req)).accessToken}`;
    } catch (e) {
      if (e instanceof InteractionRequiredAuthError) await this.msal.acquireTokenRedirect(req);
      throw e;
    }
  }

  private async call<T>(method: string, path: string, body?: unknown): Promise<T> {
    const headers: Record<string, string> = { accept: "application/json" };
    if (body !== undefined) headers["content-type"] = "application/json";
    const auth = await this.authorization();
    if (auth) headers.authorization = auth;
    const r = await fetch(path, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
    let data: any = null;
    try {
      data = await r.json();
    } catch {
      /* empty or not JSON */
    }
    if (r.status === 401 && this.mode === "token") {
      // back to the token form, with a note
      sessionStorage.removeItem(TOKEN_KEY);
      sessionStorage.setItem(REJECTED_KEY, "1");
      location.reload();
    }
    if (!r.ok) {
      let msg = data?.errors?.[0]?.message ?? data?.error ?? `HTTP ${r.status}`;
      if (r.status === 401 && this.mode === "entra") msg += " (sign out and sign in again)";
      throw new ApiError(msg, r.status);
    }
    return data as T;
  }

  whoami = () => this.call<WhoAmI>("GET", "/ociless/api/whoami");
  repositories = () => this.call<{ repositories: Repository[] }>("GET", "/ociless/api/repositories").then((r) => r.repositories);
  tags = (name: string) => this.call<TagList>("GET", `/ociless/api/repositories/${repoPath(name)}/tags`);
  manifest = (name: string, ref: string) =>
    this.call<ManifestInfo>("GET", `/ociless/api/repositories/${repoPath(name)}/manifests/${seg(ref)}`);
  locks = (name: string) => this.call<{ locks: Lock[]; immutableTags: string[] }>("GET", `/ociless/api/repositories/${repoPath(name)}/locks`);

  private lockPath(name: string, scope: LockScope, target?: string) {
    const base = `/ociless/api/repositories/${repoPath(name)}/locks/`;
    if (scope === "repository") return base + "repository";
    return base + (scope === "tag" ? "tags/" : "manifests/") + seg(target!);
  }
  lock = (name: string, scope: LockScope, target?: string, reason = "") =>
    this.call<Lock>("PUT", this.lockPath(name, scope, target), { reason });
  unlock = (name: string, scope: LockScope, target?: string) => this.call<null>("DELETE", this.lockPath(name, scope, target));

  /** Deletes a tag (ref is a tag) or a manifest with all its tags (ref is a digest). */
  deleteManifest = (name: string, ref: string) => this.call<null>("DELETE", `/v2/${repoPath(name)}/manifests/${seg(ref)}`);

  importImage = (req: ImportRequest) => this.call<ImportResult>("POST", "/ociless/api/import", req);
}

// Access patterns: "*" is everything, "acme/*" is acme/<anything>, else exact.
export function matches(pattern: string, repo: string): boolean {
  if (pattern === "*") return true;
  if (pattern.endsWith("/*")) return repo.startsWith(pattern.slice(0, -1));
  return pattern === repo;
}

export type Action = "pull" | "push" | "delete";

export function allowed(access: Access | undefined, action: Action, repo: string): boolean {
  if (!access) return false;
  const any = (ps?: string[]) => (ps ?? []).some((p) => matches(p, repo));
  if (action === "pull") return any(access.pull) || any(access.push);
  return any(access[action]);
}

/** Whether the access allows action on at least one repository. */
export function allowedAnywhere(access: Access | undefined, action: Action): boolean {
  return !!access?.[action]?.length;
}
