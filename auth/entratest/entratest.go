// Package entratest is a fake Microsoft Entra token issuer for tests.
package entratest

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/nquandt/ociless/auth"
)

// Tenant and Client are the IDs the fake issuer uses.
const (
	Tenant = "11111111-1111-1111-1111-111111111111"
	Client = "22222222-2222-2222-2222-222222222222"
)

// Issuer signs tokens and serves its keys.
type Issuer struct {
	Server *httptest.Server
	key    *rsa.PrivateKey
	signer jose.Signer
}

// New starts an issuer; it stops with the test.
func New(t testing.TB) *Issuer {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	if err != nil {
		t.Fatal(err)
	}
	is := &Issuer{key: key, signer: signer}
	is.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}}
		_ = json.NewEncoder(w).Encode(set)
	}))
	t.Cleanup(is.Server.Close)
	return is
}

// IssuerURL is the iss claim of the tokens.
func (is *Issuer) IssuerURL() string { return "https://login.microsoftonline.com/" + Tenant + "/v2.0" }

// Config is the auth configuration that trusts this issuer.
func (is *Issuer) Config() *auth.Entra {
	return &auth.Entra{TenantID: Tenant, ClientID: Client, Issuer: is.IssuerURL(), KeysURL: is.Server.URL}
}

// Token signs a token for the registry with the given object ID and roles.
// extra claims override the defaults.
func (is *Issuer) Token(t testing.TB, oid string, roles []string, extra map[string]any) string {
	c := map[string]any{
		"iss": is.IssuerURL(), "aud": Client, "tid": Tenant, "oid": oid, "sub": oid,
		"roles": roles, "azp": "33333333-3333-3333-3333-333333333333",
		"preferred_username": oid + "@example.com",
		"iat":                time.Now().Unix(), "nbf": time.Now().Add(-time.Minute).Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	for k, v := range extra {
		c[k] = v
	}
	tok, err := jwt.Signed(is.signer).Claims(c).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}
