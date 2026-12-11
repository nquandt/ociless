package auth

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
)

// App roles defined on the registry's app registration. They apply to every
// repository; give narrower access with an access entry that names the
// caller's Entra object ID, app (client) ID or group ID.
const (
	RolePull   = "Registry.Pull"
	RolePush   = "Registry.Push" // includes pull
	RoleDelete = "Registry.Delete"
)

// Entra configures Microsoft Entra ID access tokens as credentials. People
// and apps get a token for the registry's app registration (scope
// api://<ClientID>/.default) and use it as the password, or as a bearer
// token.
type Entra struct {
	TenantID string
	ClientID string
	// Issuer and KeysURL default to the Entra v2 endpoints of TenantID.
	Issuer  string
	KeysURL string
}

// IssuerURL is the token issuer the registry accepts.
func (e *Entra) IssuerURL() string {
	if e.Issuer != "" {
		return e.Issuer
	}
	return "https://login.microsoftonline.com/" + e.TenantID + "/v2.0"
}

// Authority is the sign-in authority for browser clients.
func (e *Entra) Authority() string { return strings.TrimSuffix(e.IssuerURL(), "/v2.0") }

func (e *Entra) keysURL() string {
	if e.KeysURL != "" {
		return e.KeysURL
	}
	return "https://login.microsoftonline.com/" + e.TenantID + "/discovery/v2.0/keys"
}

type entraClaims struct {
	OID               string   `json:"oid"`
	TID               string   `json:"tid"`
	Name              string   `json:"name"`
	PreferredUsername string   `json:"preferred_username"`
	AZP               string   `json:"azp"`
	AppID             string   `json:"appid"`
	Roles             []string `json:"roles"`
	Groups            []string `json:"groups"`
}

func (c entraClaims) app() string {
	if c.AZP != "" {
		return c.AZP
	}
	return c.AppID
}

func newVerifier(e *Entra) *oidc.IDTokenVerifier {
	// The audience is checked by hand: v2 tokens carry the client ID, v1
	// tokens the application ID URI.
	return oidc.NewVerifier(e.IssuerURL(), oidc.NewRemoteKeySet(context.Background(), e.keysURL()),
		&oidc.Config{SkipClientIDCheck: true})
}

// looksLikeJWT reports whether s has the shape of a JSON Web Token.
func looksLikeJWT(s string) bool {
	return strings.HasPrefix(s, "eyJ") && strings.Count(s, ".") == 2
}

// entraIdentity validates an Entra access token and maps it to access: the
// app roles in the token, plus every access entry that names the caller.
func (a *Authorizer) entraIdentity(ctx context.Context, raw string) (*Identity, error) {
	if a.verifier == nil {
		return nil, ErrUnauthorized
	}
	tok, err := a.verifier.Verify(ctx, raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}
	e := a.cfg.Entra
	if !slices.Contains(tok.Audience, e.ClientID) && !slices.Contains(tok.Audience, "api://"+e.ClientID) {
		return nil, fmt.Errorf("%w: token audience is not this registry", ErrUnauthorized)
	}
	var c entraClaims
	if err := tok.Claims(&c); err != nil || c.OID == "" {
		return nil, fmt.Errorf("%w: token has no object id", ErrUnauthorized)
	}
	if e.TenantID != "" && c.TID != "" && !strings.EqualFold(c.TID, e.TenantID) {
		return nil, fmt.Errorf("%w: token is from another tenant", ErrUnauthorized)
	}
	acc := a.entraAccess(c)
	name := c.PreferredUsername
	if name == "" {
		name = c.Name
	}
	if name == "" {
		name = c.app()
	}
	return &Identity{Subject: EntraSubject + c.OID, Name: name, Expires: tok.Expiry,
		access: acc, raw: raw}, nil
}

// EntraSubject prefixes the subject of Entra callers (followed by the
// object ID).
const EntraSubject = "entra:"

func (a *Authorizer) entraAccess(c entraClaims) Access {
	var acc Access
	if slices.Contains(c.Roles, RolePull) {
		acc.Pull = append(acc.Pull, "*")
	}
	if slices.Contains(c.Roles, RolePush) {
		acc.Push = append(acc.Push, "*")
	}
	if slices.Contains(c.Roles, RoleDelete) {
		acc.Delete = append(acc.Delete, "*")
	}
	ids := append([]string{strings.ToLower(c.OID), strings.ToLower(c.app())}, lower(c.Groups)...)
	for _, p := range a.cfg.Principals {
		if p.Entra != "" && slices.Contains(ids, strings.ToLower(p.Entra)) {
			acc.Pull = append(acc.Pull, p.Pull...)
			acc.Push = append(acc.Push, p.Push...)
			acc.Delete = append(acc.Delete, p.Delete...)
		}
	}
	return acc
}

func lower(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, strings.ToLower(s))
	}
	return out
}
