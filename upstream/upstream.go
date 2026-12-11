// Package upstream is a small client for pulling from other OCI registries
// (Docker Hub, GHCR, MCR, ACR, another ociless): manifests and blobs, with
// the Docker token flow and Basic auth.
package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ErrNotFound means the upstream has no such manifest or blob.
var ErrNotFound = errors.New("not found upstream")

// ManifestTypes is the Accept list for manifests.
var ManifestTypes = []string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}

// StatusError is an unexpected upstream HTTP status (429: rate limited).
type StatusError struct {
	Code int
	msg  string
}

func (e *StatusError) Error() string { return e.msg }

// Client pulls from one registry.
type Client struct {
	// Base is the registry's base URL, such as https://registry-1.docker.io.
	Base     string
	Username string
	Password string
	HTTP     *http.Client

	mu     sync.Mutex
	tokens map[string]token // by scope
}

type token struct {
	value string
	exp   time.Time
}

// New makes a client for a registry host ("ghcr.io", "docker.io") or base
// URL ("http://localhost:5000").
func New(hostOrURL, username, password string, hc *http.Client) *Client {
	base := hostOrURL
	if !strings.Contains(base, "://") {
		base = "https://" + NormalizeHost(base)
	}
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Minute}
	}
	return &Client{Base: strings.TrimSuffix(base, "/"), Username: username, Password: password, HTTP: hc}
}

// NormalizeHost maps Docker Hub's names to its registry host.
func NormalizeHost(h string) string {
	switch h {
	case "docker.io", "index.docker.io", "registry.hub.docker.com":
		return "registry-1.docker.io"
	}
	return h
}

// Reference is a parsed image reference.
type Reference struct {
	Host string // registry host as written ("docker.io")
	Repo string // repository on that host ("library/nginx")
	Tag  string
	Dgst string
}

// Ref is the tag or digest.
func (r Reference) Ref() string {
	if r.Dgst != "" {
		return r.Dgst
	}
	return r.Tag
}

func (r Reference) String() string {
	s := r.Host + "/" + r.Repo
	if r.Tag != "" {
		s += ":" + r.Tag
	}
	if r.Dgst != "" {
		s += "@" + r.Dgst
	}
	return s
}

// ParseReference parses "nginx", "nginx:1.27", "ghcr.io/org/app:v1",
// "mcr.microsoft.com/dotnet/aspnet@sha256:...", "localhost:5000/x:y".
// Without a registry host it is Docker Hub; single names there get
// "library/".
func ParseReference(s string) (Reference, error) {
	var r Reference
	if s == "" || strings.ContainsAny(s, " \t\n") {
		return r, fmt.Errorf("invalid reference %q", s)
	}
	if i := strings.Index(s, "@"); i >= 0 {
		r.Dgst, s = s[i+1:], s[:i]
	}
	first, rest, hasSlash := strings.Cut(s, "/")
	if hasSlash && (strings.ContainsAny(first, ".:") || first == "localhost") {
		r.Host, s = first, rest
	} else {
		r.Host = "docker.io"
	}
	if i := strings.LastIndex(s, ":"); i >= 0 && !strings.Contains(s[i:], "/") {
		r.Tag, s = s[i+1:], s[:i]
	}
	r.Repo = s
	if r.Repo == "" {
		return r, fmt.Errorf("invalid reference: no repository")
	}
	if NormalizeHost(r.Host) == "registry-1.docker.io" && !strings.Contains(r.Repo, "/") {
		r.Repo = "library/" + r.Repo
	}
	if r.Tag == "" && r.Dgst == "" {
		r.Tag = "latest"
	}
	return r, nil
}

// Manifest fetches a manifest. With head it only resolves the digest (Docker
// Hub does not count HEAD requests against its pull limit).
func (c *Client) Manifest(ctx context.Context, repo, ref string, head bool) (body []byte, mediaType, digest string, err error) {
	method := http.MethodGet
	if head {
		method = http.MethodHead
	}
	resp, err := c.do(ctx, method, repo, "manifests/"+ref, strings.Join(ManifestTypes, ", "))
	if err != nil {
		return nil, "", "", err
	}
	defer resp.Body.Close()
	mediaType = strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	digest = resp.Header.Get("Docker-Content-Digest")
	if head {
		return nil, mediaType, digest, nil
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, 4<<20+1))
	if err != nil {
		return nil, "", "", err
	}
	if len(body) > 4<<20 {
		return nil, "", "", errors.New("upstream manifest is larger than 4 MiB")
	}
	return body, mediaType, digest, nil
}

// Blob opens a blob.
func (c *Client) Blob(ctx context.Context, repo, digest string) (io.ReadCloser, int64, error) {
	resp, err := c.do(ctx, http.MethodGet, repo, "blobs/"+digest, "")
	if err != nil {
		return nil, 0, err
	}
	return resp.Body, resp.ContentLength, nil
}

func (c *Client) do(ctx context.Context, method, repo, path, accept string) (*http.Response, error) {
	u := c.Base + "/v2/" + repo + "/" + path
	scope := "repository:" + repo + ":pull"
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, u, nil)
		if err != nil {
			return nil, err
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		req.Header.Set("User-Agent", "ociless")
		if t := c.cached(scope); t != "" {
			req.Header.Set("Authorization", "Bearer "+t)
		} else if c.Username != "" || c.Password != "" {
			req.SetBasicAuth(c.Username, c.Password)
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		switch {
		case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent:
			return resp, nil
		case resp.StatusCode == http.StatusUnauthorized && attempt == 0:
			ch := resp.Header.Get("WWW-Authenticate")
			drain(resp)
			if err := c.authenticate(ctx, ch, scope); err != nil {
				return nil, err
			}
			continue
		case resp.StatusCode == http.StatusNotFound:
			drain(resp)
			return nil, fmt.Errorf("%w: %s %s", ErrNotFound, repo, path)
		default:
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			return nil, &StatusError{Code: resp.StatusCode,
				msg: fmt.Sprintf("upstream %s %s: %s: %s", method, u, resp.Status, strings.TrimSpace(string(b)))}
		}
	}
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}

func (c *Client) cached(scope string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.tokens[scope]
	if !ok || time.Now().After(t.exp) {
		return ""
	}
	return t.value
}

// authenticate answers a challenge: Bearer (fetch a token) or Basic (no
// token needed; the next attempt sends the credentials).
func (c *Client) authenticate(ctx context.Context, challenge, scope string) error {
	scheme, params := parseChallenge(challenge)
	switch scheme {
	case "basic":
		if c.Username == "" && c.Password == "" {
			return errors.New("upstream needs credentials")
		}
		return nil
	case "bearer":
	default:
		return fmt.Errorf("upstream: unsupported challenge %q", challenge)
	}
	realm := params["realm"]
	if realm == "" {
		return errors.New("upstream: challenge without realm")
	}
	if s := params["scope"]; s != "" {
		scope = s
	}
	u, err := url.Parse(realm)
	if err != nil {
		return err
	}
	qs := u.Query()
	if params["service"] != "" {
		qs.Set("service", params["service"])
	}
	qs.Set("scope", scope)
	u.RawQuery = qs.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	if c.Username != "" || c.Password != "" {
		req.SetBasicAuth(c.Username, c.Password)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("upstream token endpoint: %s", resp.Status)
	}
	var tr struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := decodeJSON(resp.Body, &tr); err != nil {
		return err
	}
	tok := tr.Token
	if tok == "" {
		tok = tr.AccessToken
	}
	if tok == "" {
		return errors.New("upstream token endpoint returned no token")
	}
	ttl := time.Duration(tr.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	c.mu.Lock()
	if c.tokens == nil {
		c.tokens = map[string]token{}
	}
	c.tokens[scopeKey(scope)] = token{value: tok, exp: time.Now().Add(ttl - 10*time.Second)}
	c.mu.Unlock()
	return nil
}

// scopeKey reduces "repository:x:pull,push" to the key used by cached.
func scopeKey(scope string) string {
	if i := strings.LastIndex(scope, ":"); i > 0 {
		return scope[:i] + ":pull"
	}
	return scope
}

func parseChallenge(h string) (string, map[string]string) {
	scheme, rest, _ := strings.Cut(strings.TrimSpace(h), " ")
	params := map[string]string{}
	for rest != "" {
		rest = strings.TrimLeft(rest, " ,")
		k, v, ok := strings.Cut(rest, "=")
		if !ok {
			break
		}
		k = strings.ToLower(strings.TrimSpace(k))
		if strings.HasPrefix(v, `"`) {
			end := strings.Index(v[1:], `"`)
			if end < 0 {
				params[k] = v[1:]
				break
			}
			params[k], rest = v[1:end+1], v[end+2:]
		} else {
			val, r, _ := strings.Cut(v, ",")
			params[k], rest = strings.TrimSpace(val), r
		}
	}
	return strings.ToLower(scheme), params
}

// PublicOnly returns an HTTP client that refuses to connect to loopback,
// private, link-local (cloud metadata) and other non-public addresses, for
// fetching URLs that callers choose. An HTTP proxy from the environment
// (HTTPS_PROXY, HTTP_PROXY) may be reached; it decides for the requests it
// carries.
func PublicOnly(timeout time.Duration) *http.Client {
	proxies := map[string]bool{}
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		u, err := url.Parse(os.Getenv(k))
		if err != nil || u.Host == "" {
			continue
		}
		port := u.Port()
		if port == "" {
			port = "80"
		}
		ips, _ := net.LookupIP(u.Hostname())
		for _, ip := range ips {
			proxies[net.JoinHostPort(ip.String(), port)] = true
		}
	}
	d := &net.Dialer{Timeout: 30 * time.Second, Control: func(network, address string, _ syscall.RawConn) error {
		if proxies[address] {
			return nil
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			return fmt.Errorf("refusing to connect to non-public address %s", host)
		}
		return nil
	}}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = d.DialContext
	return &http.Client{Timeout: timeout, Transport: tr}
}

func decodeJSON(r io.Reader, v any) error {
	return json.NewDecoder(io.LimitReader(r, 1<<20)).Decode(v)
}
