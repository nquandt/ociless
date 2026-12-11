// Package auth decides who may pull, push and delete in which repositories.
//
// Callers present either a static token (HTTP Basic, any username, the token
// as password) or a short-lived bearer token minted by the registry's token
// endpoint (the Docker registry token flow that docker, containerd, podman,
// crane, oras and helm all speak). Anonymous callers get the public access.
//
// Each principal (a static token) has repository patterns for pull, push and
// delete:
//
//   - every repository
//     acme/*     acme/<anything>, at any depth
//     acme/api   exactly that repository
//
// Minted tokens carry the subject and the scope that was granted. On every
// request the scope is intersected with the subject's current access, so
// changing or removing a static token also revokes the tokens minted from it.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// Actions.
const (
	Pull   = "pull"
	Push   = "push"
	Delete = "delete"
)

// Anonymous is the subject of tokens minted without credentials.
const Anonymous = "anonymous"

// Access lists repository patterns per action. Push implies pull.
type Access struct {
	Pull   []string `json:"pull,omitempty"`
	Push   []string `json:"push,omitempty"`
	Delete []string `json:"delete,omitempty"`
}

// Allows reports whether the access covers action on repo.
func (a Access) Allows(repo, action string) bool {
	switch action {
	case Pull:
		return matchAny(a.Pull, repo) || matchAny(a.Push, repo)
	case Push:
		return matchAny(a.Push, repo)
	case Delete:
		return matchAny(a.Delete, repo)
	}
	return false
}

// Empty reports whether the access allows nothing.
func (a Access) Empty() bool { return len(a.Pull)+len(a.Push)+len(a.Delete) == 0 }

// Match reports whether a repository pattern covers repo.
func Match(pattern, repo string) bool {
	switch {
	case pattern == "*":
		return true
	case strings.HasSuffix(pattern, "/*"):
		return strings.HasPrefix(repo, strings.TrimSuffix(pattern, "*"))
	default:
		return pattern == repo
	}
}

func matchAny(patterns []string, repo string) bool {
	for _, p := range patterns {
		if Match(p, repo) {
			return true
		}
	}
	return false
}

// Principal is a static credential, or (with Entra) an Entra ID identity.
type Principal struct {
	Name string `json:"name"`
	// Token is the secret, at least 16 characters. TokenSHA256 (hex) may
	// be given instead, to keep the secret itself out of the config.
	Token       string `json:"token,omitempty"`
	TokenSHA256 string `json:"tokenSha256,omitempty"`
	// Entra is an Entra object ID (user, group, managed identity or
	// service principal) or app (client) ID, instead of a token: callers
	// with an Entra token whose oid, appid/azp or groups match get Access.
	Entra string `json:"entra,omitempty"`
	Access
	hash [32]byte
}

// Config is the access configuration.
type Config struct {
	// Open turns auth off: everyone may do everything (local runs only).
	Open bool
	// Public lists repository patterns anyone may pull without a token.
	Public []string
	// Principals are the static tokens.
	Principals []Principal
	// SigningKey signs minted tokens. Empty: derived from the principals'
	// token hashes, so every replica derives the same key and rotating a
	// token also invalidates the tokens minted before.
	SigningKey []byte
	// TokenTTL is the lifetime of tokens minted for clients (default 15m).
	TokenTTL time.Duration
	// MaxTokenTTL caps the lifetime a caller may ask for (default 24h).
	MaxTokenTTL time.Duration
	// Service is the token service name (default "ociless").
	Service string
	// Entra accepts Microsoft Entra ID access tokens (nil: off).
	Entra *Entra
}

// Authorizer checks credentials and access.
type Authorizer struct {
	cfg      Config
	byID     map[string]*Principal
	verifier interface {
		Verify(ctx context.Context, raw string) (*oidc.IDToken, error)
	}
	// stableKey: every replica signs with the same key (configured, or
	// derived from the static tokens), so minted tokens work everywhere.
	stableKey bool
}

// New validates cfg.
func New(cfg Config) (*Authorizer, error) {
	if cfg.TokenTTL <= 0 {
		cfg.TokenTTL = 15 * time.Minute
	}
	if cfg.MaxTokenTTL <= 0 {
		cfg.MaxTokenTTL = 24 * time.Hour
	}
	if cfg.Service == "" {
		cfg.Service = "ociless"
	}
	a := &Authorizer{cfg: cfg, byID: map[string]*Principal{}}
	var hashes []string
	for i := range cfg.Principals {
		p := &a.cfg.Principals[i]
		switch {
		case p.Name == "" || p.Name == Anonymous || strings.ContainsAny(p.Name, " \t,"):
			return nil, fmt.Errorf("auth: principal %d: invalid name %q", i, p.Name)
		case a.byID[p.Name] != nil:
			return nil, fmt.Errorf("auth: duplicate principal %q", p.Name)
		case p.Entra != "" && p.Token == "" && p.TokenSHA256 == "":
			if cfg.Entra == nil {
				return nil, fmt.Errorf("auth: principal %q names an Entra ID but Entra is not configured", p.Name)
			}
			a.byID[p.Name] = p
			continue
		case p.Entra != "":
			return nil, fmt.Errorf("auth: principal %q has both a token and an Entra ID", p.Name)
		case p.Token != "":
			if len(p.Token) < 16 {
				return nil, fmt.Errorf("auth: token of %q is shorter than 16 characters", p.Name)
			}
			p.hash = sha256.Sum256([]byte(p.Token))
			p.Token = ""
		case p.TokenSHA256 != "":
			b, err := hex.DecodeString(p.TokenSHA256)
			if err != nil || len(b) != 32 {
				return nil, fmt.Errorf("auth: tokenSha256 of %q is not 64 hex characters", p.Name)
			}
			copy(p.hash[:], b)
		default:
			return nil, fmt.Errorf("auth: principal %q has no token", p.Name)
		}
		a.byID[p.Name] = p
		hashes = append(hashes, p.Name+"="+hex.EncodeToString(p.hash[:]))
	}
	if cfg.Entra != nil {
		if cfg.Entra.ClientID == "" || (cfg.Entra.TenantID == "" && cfg.Entra.Issuer == "") {
			return nil, errors.New("auth: Entra needs a tenant ID and a client ID")
		}
		a.verifier = newVerifier(cfg.Entra)
	}
	a.stableKey = len(a.cfg.SigningKey) > 0 || len(hashes) > 0
	if len(a.cfg.SigningKey) == 0 {
		if len(hashes) == 0 {
			a.cfg.SigningKey = make([]byte, 32)
			_, _ = rand.Read(a.cfg.SigningKey)
		} else {
			sort.Strings(hashes)
			k := sha256.Sum256([]byte("ociless token key v1\n" + strings.Join(hashes, "\n")))
			a.cfg.SigningKey = k[:]
		}
	}
	return a, nil
}

// Open reports whether auth is off.
func (a *Authorizer) Open() bool { return a.cfg.Open }

// Service is the token service name.
func (a *Authorizer) Service() string { return a.cfg.Service }

// Public reports whether anonymous callers may pull repo.
func (a *Authorizer) Public(repo string) bool { return matchAny(a.cfg.Public, repo) }

// HasPublic reports whether any repository is public.
func (a *Authorizer) HasPublic() bool { return len(a.cfg.Public) > 0 }

// Identity is an authenticated (or anonymous) caller.
type Identity struct {
	Subject string
	// Name is a display name (Entra callers).
	Name string
	// Bearer: the caller used a minted token, limited to Scope.
	Bearer bool
	Scope  []Grant
	// Expires is set for minted tokens: tokens minted from this identity
	// never outlive it.
	Expires time.Time
	access  Access
	open    bool
	raw     string // Entra access token
}

// Access is the caller's access, before any token scope.
func (id *Identity) Access() Access {
	if id.open {
		return Access{Pull: []string{"*"}, Push: []string{"*"}, Delete: []string{"*"}}
	}
	return id.access
}

// Entra reports whether the caller signed in with an Entra token.
func (id *Identity) Entra() bool { return strings.HasPrefix(id.Subject, EntraSubject) }

// Anonymous reports whether the caller presented no credentials.
func (id *Identity) Anonymous() bool { return id.Subject == Anonymous }

// Allowed reports whether the caller may do action on repo.
func (id *Identity) Allowed(repo, action string) bool {
	if id.open {
		return true
	}
	if !id.access.Allows(repo, action) {
		return false
	}
	if !id.Bearer {
		return true
	}
	for _, g := range id.Scope {
		if g.Name == repo || (g.Name == "*" && g.Type == "repository") {
			for _, a := range g.Actions {
				if a == action || a == "*" || (a == Push && action == Pull) {
					return true
				}
			}
		}
	}
	return false
}

// Could reports whether the caller's principal may do action on repo,
// ignoring the scope of a minted token.
func (id *Identity) Could(repo, action string) bool {
	return id.open || id.access.Allows(repo, action)
}

// ErrUnauthorized means the credentials were present but wrong or expired.
var ErrUnauthorized = errors.New("invalid credentials")

func (a *Authorizer) anonymous() *Identity {
	return &Identity{Subject: Anonymous, access: Access{Pull: a.cfg.Public}, open: a.cfg.Open}
}

// Identify reads the request's credentials. No credentials: the anonymous
// identity. Wrong credentials: ErrUnauthorized.
func (a *Authorizer) Identify(r *http.Request) (*Identity, error) {
	h := r.Header.Get("Authorization")
	if a.cfg.Open || h == "" {
		return a.anonymous(), nil
	}
	scheme, cred, _ := strings.Cut(h, " ")
	cred = strings.TrimSpace(cred)
	switch strings.ToLower(scheme) {
	case "basic":
		_, pass, ok := r.BasicAuth()
		if !ok {
			return nil, ErrUnauthorized
		}
		return a.Password(r.Context(), pass)
	case "bearer":
		if looksLikeJWT(cred) {
			return a.entraIdentity(r.Context(), cred)
		}
		return a.verify(cred)
	}
	return nil, ErrUnauthorized
}

// Password checks a static token, a minted token used as a password
// (`docker login -p <minted token>`) or an Entra access token.
func (a *Authorizer) Password(ctx context.Context, pass string) (*Identity, error) {
	if strings.HasPrefix(pass, tokenPrefix) {
		return a.verify(pass)
	}
	if looksLikeJWT(pass) {
		return a.entraIdentity(ctx, pass)
	}
	sum := sha256.Sum256([]byte(pass))
	var found *Principal
	for i := range a.cfg.Principals {
		p := &a.cfg.Principals[i]
		if p.Entra != "" {
			continue
		}
		if subtle.ConstantTimeCompare(sum[:], p.hash[:]) == 1 {
			found = p
		}
	}
	if found == nil {
		return nil, ErrUnauthorized
	}
	return &Identity{Subject: found.Name, access: found.Access}, nil
}

// accessOf returns a subject's current access.
func (a *Authorizer) accessOf(subject string) (Access, bool) {
	if subject == Anonymous {
		return Access{Pull: a.cfg.Public}, true
	}
	p := a.byID[subject]
	if p == nil || p.Entra != "" {
		return Access{}, false
	}
	return p.Access, true
}

// Grant is one entry of a token scope: repository:<name>:<actions>.
type Grant struct {
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

// ParseScopes parses scope parameters such as
// "repository:acme/api:pull,push" (several may be given).
func ParseScopes(scopes []string) []Grant {
	var out []Grant
	for _, s := range scopes {
		for _, one := range strings.Fields(s) {
			typ, rest, ok := strings.Cut(one, ":")
			if !ok {
				continue
			}
			i := strings.LastIndex(rest, ":")
			if i < 0 {
				continue
			}
			name, acts := rest[:i], rest[i+1:]
			if typ == "registry" && name == "catalog" {
				out = append(out, Grant{Type: typ, Name: name, Actions: strings.Split(acts, ",")})
				continue
			}
			if typ != "repository" || name == "" {
				continue
			}
			out = append(out, Grant{Type: typ, Name: name, Actions: strings.Split(acts, ",")})
		}
	}
	return out
}

// Narrow keeps only the actions of want that id may do.
func (id *Identity) Narrow(want []Grant) []Grant {
	var out []Grant
	for _, g := range want {
		if g.Type == "registry" {
			if !id.Anonymous() || id.open {
				out = append(out, Grant{Type: g.Type, Name: g.Name, Actions: []string{"*"}})
			}
			continue
		}
		var acts []string
		seen := map[string]bool{}
		for _, act := range g.Actions {
			list := []string{act}
			if act == "*" {
				list = []string{Pull, Push, Delete}
			}
			for _, a := range list {
				if !seen[a] && id.Allowed(g.Name, a) {
					seen[a] = true
					acts = append(acts, a)
				}
			}
		}
		out = append(out, Grant{Type: g.Type, Name: g.Name, Actions: acts})
	}
	return out
}

const tokenPrefix = "olt1."

type claims struct {
	Sub   string  `json:"sub"`
	Name  string  `json:"name,omitempty"`
	Scope []Grant `json:"scope"`
	// Acc is the access of an Entra subject at minting (static subjects
	// are looked up live instead).
	Acc *Access `json:"acc,omitempty"`
	Iat int64   `json:"iat"`
	Exp int64   `json:"exp"`
}

// Mint issues a token for id limited to scope (already narrowed). An Entra
// caller gets its own Entra token back when replicas share no signing key.
func (a *Authorizer) Mint(id *Identity, scope []Grant, ttl time.Duration) (string, time.Time) {
	if id.raw != "" && !a.stableKey {
		return id.raw, id.Expires
	}
	if ttl <= 0 {
		ttl = a.cfg.TokenTTL
	}
	ttl = min(ttl, a.cfg.MaxTokenTTL)
	now := time.Now()
	exp := now.Add(ttl)
	if !id.Expires.IsZero() && exp.After(id.Expires) {
		exp = id.Expires
	}
	if scope == nil {
		scope = []Grant{}
	}
	c := claims{Sub: id.Subject, Scope: scope, Iat: now.Unix(), Exp: exp.Unix()}
	if id.Entra() {
		acc := id.access
		c.Acc, c.Name = &acc, id.Name
	}
	body, _ := json.Marshal(c)
	payload := base64.RawURLEncoding.EncodeToString(body)
	return tokenPrefix + payload + "." + a.sign(payload), exp
}

func (a *Authorizer) sign(payload string) string {
	m := hmac.New(sha256.New, a.cfg.SigningKey)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (a *Authorizer) verify(tok string) (*Identity, error) {
	rest, ok := strings.CutPrefix(tok, tokenPrefix)
	if !ok {
		return nil, ErrUnauthorized
	}
	payload, sig, ok := strings.Cut(rest, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(a.sign(payload))) {
		return nil, ErrUnauthorized
	}
	body, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, ErrUnauthorized
	}
	var c claims
	if json.Unmarshal(body, &c) != nil || time.Now().Unix() >= c.Exp {
		return nil, ErrUnauthorized
	}
	acc, ok := a.accessOf(c.Sub)
	if strings.HasPrefix(c.Sub, EntraSubject) && c.Acc != nil && a.verifier != nil {
		acc, ok = *c.Acc, true
	}
	if !ok {
		return nil, ErrUnauthorized
	}
	return &Identity{Subject: c.Sub, Name: c.Name, Bearer: true, Scope: c.Scope, Expires: time.Unix(c.Exp, 0), access: acc}, nil
}

// EntraConfig is the Entra configuration (nil when off).
func (a *Authorizer) EntraConfig() *Entra { return a.cfg.Entra }

// HasTokens reports whether static tokens are configured.
func (a *Authorizer) HasTokens() bool {
	for _, p := range a.cfg.Principals {
		if p.Entra == "" {
			return true
		}
	}
	return false
}
