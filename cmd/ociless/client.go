package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"github.com/nquandt/ociless/registry"
	"github.com/nquandt/ociless/webhook"
)

// cacheRules reads OCILESS_CACHE: either a JSON list
//
//	[{"prefix": "docker.io", "upstream": "docker.io", "username": "me",
//	  "passwordEnv": "DOCKERHUB_TOKEN", "ttl": "1h"}]
//
// or the short form "docker.io=docker.io,ghcr.io=ghcr.io,mcr=mcr.microsoft.com"
// (prefix=upstream, anonymous). OCILESS_CACHE_TTL sets the default TTL.
func cacheRules() ([]registry.CacheRule, error) {
	raw := strings.TrimSpace(env("OCILESS_CACHE", ""))
	if raw == "" {
		return nil, nil
	}
	ttl, err := envDuration("OCILESS_CACHE_TTL", time.Hour)
	if err != nil {
		return nil, err
	}
	var out []registry.CacheRule
	if !strings.HasPrefix(raw, "[") {
		for _, part := range list(raw) {
			prefix, up, ok := strings.Cut(part, "=")
			if !ok {
				return nil, fmt.Errorf("OCILESS_CACHE: %q is not prefix=upstream", part)
			}
			out = append(out, registry.CacheRule{Prefix: prefix, Upstream: up, TTL: ttl})
		}
		return out, nil
	}
	var rules []struct {
		registry.CacheRule
		PasswordEnv string `json:"passwordEnv"`
		TTL         string `json:"ttl"`
	}
	if err := json.Unmarshal([]byte(raw), &rules); err != nil {
		return nil, fmt.Errorf("OCILESS_CACHE: %w", err)
	}
	for _, r := range rules {
		c := r.CacheRule
		if r.PasswordEnv != "" {
			c.Password = os.Getenv(r.PasswordEnv)
		}
		c.TTL = ttl
		if r.TTL != "" {
			if c.TTL, err = parseDuration(r.TTL); err != nil {
				return nil, fmt.Errorf("OCILESS_CACHE %s: ttl: %w", c.Prefix, err)
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// webhooks reads OCILESS_WEBHOOKS (a JSON list of webhook.Hook, where
// "secretEnv" may name an environment variable holding the secret) or the
// single-hook form OCILESS_WEBHOOK_URL, OCILESS_WEBHOOK_SECRET,
// OCILESS_WEBHOOK_EVENTS and OCILESS_WEBHOOK_REPOS.
func webhooks() ([]webhook.Hook, error) {
	var out []webhook.Hook
	if raw := env("OCILESS_WEBHOOKS", ""); raw != "" {
		var hooks []struct {
			webhook.Hook
			SecretEnv string `json:"secretEnv"`
		}
		if err := json.Unmarshal([]byte(raw), &hooks); err != nil {
			return nil, fmt.Errorf("OCILESS_WEBHOOKS: %w", err)
		}
		for _, h := range hooks {
			if h.SecretEnv != "" {
				h.Secret = os.Getenv(h.SecretEnv)
			}
			out = append(out, h.Hook)
		}
	}
	if u := env("OCILESS_WEBHOOK_URL", ""); u != "" {
		out = append(out, webhook.Hook{URL: u, Secret: env("OCILESS_WEBHOOK_SECRET", ""),
			Events: list(env("OCILESS_WEBHOOK_EVENTS", "")), Repos: list(env("OCILESS_WEBHOOK_REPOS", ""))})
	}
	return out, nil
}

// client talks to a registry's management API.
type client struct {
	base, token string
	http        *http.Client
}

func newClient(fs *flag.FlagSet, args []string) (*client, []string, error) {
	reg := fs.String("registry", env("OCILESS_URL", ""), "registry URL (or OCILESS_URL)")
	tok := fs.String("token", env("OCILESS_TOKEN", ""), "token (or OCILESS_TOKEN); empty: sign in with Entra ID when the registry uses it")
	_ = fs.Parse(args)
	if *reg == "" {
		return nil, nil, errors.New("set -registry or OCILESS_URL")
	}
	base := *reg
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	c := &client{base: strings.TrimSuffix(base, "/"), token: *tok, http: &http.Client{Timeout: 30 * time.Minute}}
	if c.token == "" {
		t, err := c.entraToken(context.Background())
		if err != nil {
			return nil, nil, err
		}
		c.token = t
	}
	return c, fs.Args(), nil
}

// entraToken gets an Entra access token for the registry, with whatever
// Azure identity is at hand (az login, managed identity, workload identity
// such as GitHub OIDC).
func (c *client) entraToken(ctx context.Context) (string, error) {
	tok, err := c.entraAccessToken(ctx)
	return tok.Token, err
}

// entraAccessToken is entraToken with the token's expiry.
func (c *client) entraAccessToken(ctx context.Context) (azcore.AccessToken, error) {
	var none azcore.AccessToken
	resp, err := c.http.Get(c.base + "/ociless/api/config")
	if err != nil {
		return none, err
	}
	defer resp.Body.Close()
	var cfg struct {
		Entra *struct {
			TenantID string `json:"tenantId"`
			AppScope string `json:"appScope"`
		} `json:"entra"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&cfg) != nil {
		return none, fmt.Errorf("%s does not look like an ociless registry", c.base)
	}
	if cfg.Entra == nil {
		return none, errors.New("the registry does not use Entra ID: pass -token")
	}
	cred, err := azidentity.NewDefaultAzureCredential(&azidentity.DefaultAzureCredentialOptions{TenantID: cfg.Entra.TenantID})
	if err != nil {
		return none, err
	}
	tok, err := cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{cfg.Entra.AppScope}, TenantID: cfg.Entra.TenantID})
	if err != nil {
		return none, fmt.Errorf("getting an Entra token for %s: %w", cfg.Entra.AppScope, err)
	}
	return tok, nil
}

func (c *client) do(method, path string, body any) ([]byte, error) {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("ociless", c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		var e struct {
			Errors []struct{ Message string } `json:"errors"`
		}
		if json.Unmarshal(out, &e) == nil && len(e.Errors) > 0 {
			return nil, fmt.Errorf("%s", e.Errors[0].Message)
		}
		return nil, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// importImage: ociless import [-registry URL -token T] [-username U -password P] SOURCE [TARGET]
func importImage(args []string) error {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	user := fs.String("username", "", "username for the source registry")
	pass := fs.String("password", env("OCILESS_SOURCE_PASSWORD", ""), "password for the source registry (or OCILESS_SOURCE_PASSWORD)")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: ociless import [-registry URL] [-token T] [-username U -password P] SOURCE [TARGET]")
		fmt.Fprintln(os.Stderr, "  SOURCE: docker.io/library/nginx:1.27, ghcr.io/org/app@sha256:..., ...")
		fmt.Fprintln(os.Stderr, "  TARGET: repo[:tag] in this registry (default: the source's repository and tag)")
		fs.PrintDefaults()
	}
	c, rest, err := newClient(fs, args)
	if err != nil {
		return err
	}
	if len(rest) < 1 || len(rest) > 2 {
		fs.Usage()
		return errors.New("need SOURCE [TARGET]")
	}
	body := map[string]string{"source": rest[0], "username": *user, "password": *pass}
	if len(rest) == 2 {
		body["target"] = rest[1]
	}
	out, err := c.do(http.MethodPost, "/ociless/api/import", body)
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	return nil
}

// lock: ociless lock|unlock [-registry URL -token T] [-reason R] repo | repo:tag | repo@digest
func lock(args []string, on bool) error {
	name := "unlock"
	if on {
		name = "lock"
	}
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	reason := fs.String("reason", "", "why (stored with the lock)")
	c, rest, err := newClient(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return fmt.Errorf("usage: ociless %s [-registry URL] [-token T] repo | repo:tag | repo@sha256:...", name)
	}
	ref := rest[0]
	path := ""
	switch {
	case strings.Contains(ref, "@"):
		repo, d, _ := strings.Cut(ref, "@")
		path = repo + "/locks/manifests/" + d
	case strings.LastIndex(ref, ":") > strings.LastIndex(ref, "/"):
		i := strings.LastIndex(ref, ":")
		path = ref[:i] + "/locks/tags/" + ref[i+1:]
	default:
		path = ref + "/locks/repository"
	}
	method := http.MethodDelete
	if on {
		method = http.MethodPut
	}
	if _, err := c.do(method, "/ociless/api/repositories/"+path, map[string]string{"reason": *reason}); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "%sed %s\n", name, ref)
	return nil
}

// credentialHelper implements the Docker credential helper protocol
// (https://github.com/docker/docker-credential-helpers) for registries that
// use Entra ID: "get" reads a server URL on stdin and prints an Entra access
// token for that registry as the password. Put it on the PATH as
// docker-credential-ociless and add to ~/.docker/config.json:
//
//	{"credHelpers": {"myregistry.example.com": "ociless"}}
func credentialHelper(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: docker-credential-ociless get|store|erase|list")
	}
	switch args[0] {
	case "store", "erase":
		_, _ = io.Copy(io.Discard, os.Stdin)
		return nil
	case "list":
		fmt.Println("{}")
		return nil
	case "get":
	default:
		return fmt.Errorf("unknown action %q", args[0])
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && err != io.EOF {
		return err
	}
	server := strings.TrimSpace(line)
	base := server
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	c := &client{base: strings.TrimSuffix(base, "/"), http: &http.Client{Timeout: 60 * time.Second}}
	tok, err := c.entraToken(context.Background())
	if err != nil {
		// Docker treats this exact message as "no credentials".
		fmt.Fprintln(os.Stderr, "ociless:", err)
		fmt.Println("credentials not found in native keychain")
		os.Exit(1)
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]string{
		"ServerURL": server, "Username": "00000000-0000-0000-0000-000000000000", "Secret": tok,
	})
}
