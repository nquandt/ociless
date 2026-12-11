// Command ociless is a scale-to-zero OCI registry on object storage.
//
//	ociless serve      serve the registry (default)
//	ociless prune      apply tag retention and delete unreferenced content
//	ociless grant      mint a short-lived token from a static one (or an Entra token)
//	ociless import     copy an image from another registry into this one
//	ociless lock       lock a repository, tag or manifest (unlock to undo)
//	ociless health     check a running registry (for container health checks)
//	ociless docker-credential  Docker credential helper that signs in with Entra ID
//	                   (also runs when the binary is named docker-credential-ociless)
//	ociless hash       print the SHA-256 of a token (for tokenSha256 in OCILESS_ACCESS)
//	ociless version
//
// Configuration is read from the environment; see README.md.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nquandt/ociless/auth"
	"github.com/nquandt/ociless/prune"
	"github.com/nquandt/ociless/registry"
	"github.com/nquandt/ociless/storage"
	"github.com/nquandt/ociless/storage/azstore"
	"github.com/nquandt/ociless/storage/fsstore"
	"github.com/nquandt/ociless/ui"
	"github.com/nquandt/ociless/webhook"
)

var version = "dev"

func main() {
	cmd := "serve"
	args := os.Args[1:]
	if strings.HasPrefix(filepath.Base(os.Args[0]), "docker-credential-") {
		cmd = "docker-credential"
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve()
	case "prune":
		err = runPrune(args)
	case "grant":
		err = grant(args)
	case "import":
		err = importImage(args)
	case "lock":
		err = lock(args, true)
	case "unlock":
		err = lock(args, false)
	case "docker-credential":
		err = credentialHelper(args)
	case "pull-secret":
		err = pullSecret(args)
	case "health":
		err = health(args)
	case "hash":
		err = hashToken(args)
	case "version":
		fmt.Println(version)
	default:
		err = fmt.Errorf("unknown command %q (serve, prune, grant, import, lock, unlock, pull-secret, health, hash, docker-credential, version)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ociless:", err)
		os.Exit(1)
	}
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envBool(k string) bool {
	b, _ := strconv.ParseBool(env(k, "false"))
	return b
}

func envDuration(k string, def time.Duration) (time.Duration, error) {
	v := env(k, "")
	if v == "" {
		return def, nil
	}
	d, err := parseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", k, err)
	}
	return d, nil
}

// parseDuration is time.ParseDuration plus whole days ("14d").
func parseDuration(v string) (time.Duration, error) {
	if strings.HasSuffix(v, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(v, "d"))
		if err != nil {
			return 0, err
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	return time.ParseDuration(v)
}

func list(v string) []string {
	var out []string
	for _, s := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		out = append(out, s)
	}
	return out
}

func logger() *slog.Logger {
	lvl := slog.LevelInfo
	_ = lvl.UnmarshalText([]byte(env("OCILESS_LOG_LEVEL", "info")))
	opts := &slog.HandlerOptions{Level: lvl}
	if env("OCILESS_LOG_FORMAT", "text") == "json" {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}

// warmStore does the Azure store's startup I/O while the server already
// listens: a client's first requests (/v2/, the token) don't touch storage,
// so this overlaps with them instead of delaying a cold start. It retries
// for a while because the first start after a deploy can race the
// identity's role assignment.
func warmStore(ctx context.Context, st storage.Store, redirect bool, log *slog.Logger) {
	az, ok := st.(*azstore.Store)
	if !ok {
		return
	}
	start := time.Now()
	for i := 0; ; i++ {
		err := az.Init(ctx)
		if err == nil {
			break
		}
		if i >= 8 || ctx.Err() != nil {
			log.Error("storage is not reachable; requests that need it will fail", "err", err)
			return
		}
		log.Warn("storage not ready yet; retrying", "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(i+1) * 2 * time.Second):
		}
	}
	if redirect {
		if err := az.Warm(ctx); err != nil {
			log.Warn("could not fetch the user delegation key yet", "err", err)
		}
	}
	log.Info("storage ready", "ms", time.Since(start).Milliseconds())
}

// openStore picks Azure Blob when an account or connection string is set,
// otherwise a local directory. With background set, the Azure store's
// network setup (token, container check) runs after the call returns, so
// the server can listen at once; see warmStore.
func openStore(ctx context.Context, background bool) (storage.Store, string, error) {
	kind := env("OCILESS_STORAGE", "")
	if kind == "" {
		kind = "fs"
		if env("AZURE_STORAGE_ACCOUNT", "") != "" || env("AZURE_STORAGE_CONNECTION_STRING", "") != "" {
			kind = "azure"
		}
	}
	switch kind {
	case "azure":
		cfg := azstore.Config{
			Account:          env("AZURE_STORAGE_ACCOUNT", ""),
			Key:              env("AZURE_STORAGE_KEY", ""),
			Endpoint:         env("AZURE_BLOB_ENDPOINT", ""),
			ConnectionString: env("AZURE_STORAGE_CONNECTION_STRING", ""),
			Container:        env("OCILESS_CONTAINER", "ociless"),
			Prefix:           env("OCILESS_PREFIX", ""),
			PublicEndpoint:   env("OCILESS_REDIRECT_ENDPOINT", ""),
			ReadOnly:         envBool("OCILESS_READ_ONLY"),
			DeferInit:        background,
		}
		var st *azstore.Store
		var err error
		// The first start after a deploy can race the identity's role
		// assignment; retry for a while instead of crash-looping.
		for i := 0; ; i++ {
			st, err = azstore.New(ctx, cfg)
			if err == nil || i >= 5 {
				break
			}
			time.Sleep(time.Duration(i+1) * 2 * time.Second)
		}
		return st, "azure:" + cfg.Container, err
	case "fs":
		dir := env("OCILESS_DATA_DIR", "./data")
		st, err := fsstore.New(dir)
		return st, "fs:" + dir, err
	}
	return nil, "", fmt.Errorf("OCILESS_STORAGE must be azure or fs, not %q", kind)
}

// authConfig reads the access settings:
//
//	OCILESS_OPEN=true            no auth (local only)
//	OCILESS_PUSH_TOKEN           push, pull and delete on OCILESS_PUSH_REPOS (default *)
//	OCILESS_PULL_TOKEN           pull on OCILESS_PULL_REPOS (default *)
//	OCILESS_PUBLIC_REPOS         patterns anyone may pull without a token
//	OCILESS_ACCESS               JSON list of more principals (or OCILESS_ACCESS_FILE)
//	OCILESS_SIGNING_KEY          key for minted tokens (default: derived from the tokens)
//	OCILESS_TOKEN_TTL            lifetime of tokens minted for clients (default 15m)
//	OCILESS_MAX_TOKEN_TTL        longest lifetime `ociless grant` may ask for (default 24h)
//	OCILESS_ENTRA_TENANT_ID      with OCILESS_ENTRA_CLIENT_ID: accept Microsoft Entra ID tokens
//	OCILESS_ENTRA_CLIENT_ID      the registry's app registration (roles Registry.Pull/Push/Delete)
func authConfig() (auth.Config, error) {
	cfg := auth.Config{Open: envBool("OCILESS_OPEN"), Public: list(env("OCILESS_PUBLIC_REPOS", ""))}
	if t := env("OCILESS_PUSH_TOKEN", ""); t != "" {
		repos := list(env("OCILESS_PUSH_REPOS", "*"))
		cfg.Principals = append(cfg.Principals, auth.Principal{Name: "push", Token: t,
			Access: auth.Access{Pull: repos, Push: repos, Delete: repos}})
	}
	if t := env("OCILESS_PULL_TOKEN", ""); t != "" {
		cfg.Principals = append(cfg.Principals, auth.Principal{Name: "pull", Token: t,
			Access: auth.Access{Pull: list(env("OCILESS_PULL_REPOS", "*"))}})
	}
	raw := env("OCILESS_ACCESS", "")
	if f := env("OCILESS_ACCESS_FILE", ""); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return cfg, err
		}
		raw = string(b)
	}
	if raw != "" {
		var more []auth.Principal
		if err := json.Unmarshal([]byte(raw), &more); err != nil {
			return cfg, fmt.Errorf("OCILESS_ACCESS: %w", err)
		}
		cfg.Principals = append(cfg.Principals, more...)
	}
	if k := env("OCILESS_SIGNING_KEY", ""); k != "" {
		if len(k) < 32 {
			return cfg, errors.New("OCILESS_SIGNING_KEY must be at least 32 characters")
		}
		cfg.SigningKey = []byte(k)
	}
	var err error
	if cfg.TokenTTL, err = envDuration("OCILESS_TOKEN_TTL", 15*time.Minute); err != nil {
		return cfg, err
	}
	if cfg.MaxTokenTTL, err = envDuration("OCILESS_MAX_TOKEN_TTL", 24*time.Hour); err != nil {
		return cfg, err
	}
	if id := env("OCILESS_ENTRA_CLIENT_ID", ""); id != "" {
		cfg.Entra = &auth.Entra{TenantID: env("OCILESS_ENTRA_TENANT_ID", ""), ClientID: id,
			Issuer: env("OCILESS_ENTRA_ISSUER", ""), KeysURL: env("OCILESS_ENTRA_KEYS_URL", "")}
	}
	if !cfg.Open && len(cfg.Principals) == 0 && len(cfg.Public) == 0 && cfg.Entra == nil {
		return cfg, errors.New("no access configured: set OCILESS_PUSH_TOKEN (and OCILESS_PULL_TOKEN), OCILESS_ENTRA_CLIENT_ID, OCILESS_ACCESS, OCILESS_PUBLIC_REPOS, or OCILESS_OPEN=true for a local registry without auth")
	}
	return cfg, nil
}

func serve() error {
	log := logger()
	slog.SetDefault(log)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	acfg, err := authConfig()
	if err != nil {
		return err
	}
	az, err := auth.New(acfg)
	if err != nil {
		return err
	}
	st, where, err := openStore(ctx, true)
	if err != nil {
		return err
	}
	reads := env("OCILESS_BLOB_READS", "")
	if reads == "" {
		reads = registry.ReadsProxy
		if u, err := st.SignedURL(ctx, "probe", time.Minute); err == nil && u != "" {
			reads = registry.ReadsRedirect
		}
	}
	if reads != registry.ReadsRedirect && reads != registry.ReadsProxy {
		return fmt.Errorf("OCILESS_BLOB_READS must be redirect or proxy")
	}
	ttl, err := envDuration("OCILESS_REDIRECT_TTL", 10*time.Minute)
	if err != nil {
		return err
	}
	cache, err := cacheRules()
	if err != nil {
		return err
	}
	hooks, err := webhooks()
	if err != nil {
		return err
	}
	rcfg := registry.Config{
		Store: st, Auth: az, BlobReads: reads, RedirectTTL: ttl,
		PublicURL: env("OCILESS_PUBLIC_URL", ""), Logger: log, Version: version,
		ReadOnly: envBool("OCILESS_READ_ONLY"), ImmutableTags: list(env("OCILESS_IMMUTABLE_TAGS", "")),
		Cache: cache, ImportPrivate: envBool("OCILESS_IMPORT_PRIVATE"),
	}
	var disp *webhook.Dispatcher
	if len(hooks) > 0 {
		if disp, err = webhook.New(hooks, log); err != nil {
			return err
		}
		rcfg.Notify = disp.Notify
	}
	if env("OCILESS_UI", "true") != "false" {
		rcfg.UI = ui.Handler(ui.Files(), "/ui/")
	}
	srv, err := registry.New(rcfg)
	if err != nil {
		return err
	}
	addr := env("OCILESS_LISTEN", ":5000")
	hs := &http.Server{Addr: addr, Handler: srv, ReadHeaderTimeout: 30 * time.Second}
	authMode := "tokens"
	switch {
	case acfg.Open:
		authMode = "open (no auth)"
	case acfg.Entra != nil && len(acfg.Principals) == 0:
		authMode = "entra"
	case acfg.Entra != nil:
		authMode = "entra+tokens"
	case len(acfg.Principals) == 0:
		authMode = "public pulls only"
	}
	log.Info("ociless listening", "addr", addr, "version", version, "storage", where, "blobReads", reads,
		"auth", authMode, "principals", len(acfg.Principals), "public", acfg.Public, "readOnly", rcfg.ReadOnly,
		"immutableTags", rcfg.ImmutableTags, "cacheRules", len(cache), "webhooks", len(hooks), "ui", rcfg.UI != nil)
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	go warmStore(ctx, st, reads == registry.ReadsRedirect, log)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = hs.Shutdown(sctx)
	if disp != nil {
		if derr := disp.Close(sctx); derr != nil {
			log.Warn("webhooks not all delivered before shutdown", "err", derr)
		}
	}
	return err
}

func runPrune(args []string) error {
	fs := flag.NewFlagSet("prune", flag.ExitOnError)
	dry := fs.Bool("dry-run", envBool("OCILESS_PRUNE_DRY_RUN"), "report what would be deleted, delete nothing")
	_ = fs.Parse(args)
	log := logger()
	slog.SetDefault(log)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	keep, err := strconv.Atoi(env("OCILESS_KEEP_TAGS", "0"))
	if err != nil {
		return fmt.Errorf("OCILESS_KEEP_TAGS: %w", err)
	}
	grace, err := envDuration("OCILESS_GRACE", 14*24*time.Hour)
	if err != nil {
		return err
	}
	uploadTTL, err := envDuration("OCILESS_UPLOAD_TTL", 24*time.Hour)
	if err != nil {
		return err
	}
	st, where, err := openStore(ctx, false)
	if err != nil {
		return err
	}
	if envBool("OCILESS_READ_ONLY") {
		return errors.New("this registry is read-only (OCILESS_READ_ONLY); prune the primary instead")
	}
	pins := append(list(env("OCILESS_PIN_TAGS", "latest")), list(env("OCILESS_IMMUTABLE_TAGS", ""))...)
	opts := prune.Options{
		KeepTags: keep, Pins: pins, KeepUntagged: envBool("OCILESS_KEEP_UNTAGGED"),
		Grace: grace, UploadTTL: uploadTTL, DryRun: *dry, Logger: log,
	}
	log.Info("prune starting", "storage", where, "keepTags", keep, "pins", opts.Pins, "grace", grace,
		"keepUntagged", opts.KeepUntagged, "dryRun", *dry)
	rep, err := prune.Run(ctx, st, opts)
	b, _ := json.Marshal(rep)
	log.Info("prune done", "report", string(b))
	fmt.Println(string(b))
	return err
}

// grant mints a short-lived token from a static one, for a job or a deploy:
//
//	ociless grant -registry https://reg.example.com -token $PUSH -scope acme/api:pull -ttl 30m
func grant(args []string) error {
	fs := flag.NewFlagSet("grant", flag.ExitOnError)
	reg := fs.String("registry", env("OCILESS_URL", ""), "registry URL (or OCILESS_URL)")
	tok := fs.String("token", env("OCILESS_TOKEN", ""), "static token to mint from (or OCILESS_TOKEN); empty: your Entra ID sign-in")
	ttl := fs.Duration("ttl", 30*time.Minute, "lifetime")
	var scopes multi
	fs.Var(&scopes, "scope", "repository:action[,action], e.g. acme/api:pull (repeatable)")
	_ = fs.Parse(args)
	if *reg == "" || len(scopes) == 0 {
		return errors.New("usage: ociless grant -registry URL [-token TOKEN] -scope repo:pull [-scope ...] [-ttl 30m]")
	}
	base := *reg
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	if *tok == "" {
		c := &client{base: strings.TrimSuffix(base, "/"), http: &http.Client{Timeout: 60 * time.Second}}
		t, err := c.entraToken(context.Background())
		if err != nil {
			return err
		}
		*tok = t
	}
	v := url.Values{"service": {"ociless"}, "expires_in": {strconv.Itoa(int(ttl.Seconds()))}}
	for _, s := range scopes {
		v.Add("scope", "repository:"+s)
	}
	req, _ := http.NewRequest(http.MethodGet, strings.TrimSuffix(base, "/")+"/token?"+v.Encode(), nil)
	req.SetBasicAuth("ociless", *tok)
	resp, err := (&http.Client{Timeout: 90 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("token endpoint: %s: %s", resp.Status, body)
	}
	var out struct {
		Token     string `json:"token"`
		ExpiresIn int    `json:"expires_in"`
		Scope     string `json:"scope"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return err
	}
	if out.Scope == "" {
		return errors.New("the token was granted no access: check the scope and the static token's repositories")
	}
	fmt.Fprintf(os.Stderr, "granted %q for %ds\n", out.Scope, out.ExpiresIn)
	fmt.Println(out.Token)
	return nil
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func health(args []string) error {
	listen := env("OCILESS_LISTEN", ":5000")
	u := "http://127.0.0.1:" + listen[strings.LastIndex(listen, ":")+1:] + "/healthz"
	if len(args) > 0 {
		u = args[0]
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(u)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", u, resp.Status)
	}
	return nil
}

func hashToken(args []string) error {
	var t string
	if len(args) > 0 {
		t = args[0]
	} else {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		t = strings.TrimSpace(string(b))
	}
	sum := sha256.Sum256([]byte(t))
	fmt.Println(hex.EncodeToString(sum[:]))
	return nil
}
