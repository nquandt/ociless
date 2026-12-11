package auth_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/nquandt/ociless/auth"
	"github.com/nquandt/ociless/auth/entratest"
)

func TestEntra(t *testing.T) {
	is := entratest.New(t)
	other := entratest.New(t)
	a, err := auth.New(auth.Config{Entra: is.Config(), Principals: []auth.Principal{
		{Name: "team-a", Entra: "aaaaaaaa-0000-0000-0000-00000000000a", Access: auth.Access{Push: []string{"team-a/*"}}},
		{Name: "readers", Entra: "group-1", Access: auth.Access{Pull: []string{"shared/*"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	id, err := a.Password(ctx, is.Token(t, "user-1", []string{auth.RolePull}, nil))
	if err != nil || !id.Entra() || !id.Allowed("any/repo", auth.Pull) || id.Allowed("any/repo", auth.Push) {
		t.Fatalf("role pull: %v %+v", err, id)
	}
	if id.Name != "user-1@example.com" {
		t.Fatalf("name %q", id.Name)
	}

	// Access entries by object ID and by group.
	id, err = a.Password(ctx, is.Token(t, "aaaaaaaa-0000-0000-0000-00000000000A", nil, map[string]any{"groups": []string{"group-1"}}))
	if err != nil || !id.Allowed("team-a/api", auth.Push) || id.Allowed("team-b/api", auth.Pull) || !id.Allowed("shared/x", auth.Pull) {
		t.Fatalf("entries: %v %+v", err, id.Access())
	}

	// v1 audience form is accepted.
	if _, err := a.Password(ctx, is.Token(t, "u", []string{auth.RolePush}, map[string]any{"aud": "api://" + entratest.Client})); err != nil {
		t.Fatal(err)
	}
	for name, tok := range map[string]string{
		"other key":      other.Token(t, "u", []string{auth.RolePush}, nil),
		"wrong audience": is.Token(t, "u", []string{auth.RolePush}, map[string]any{"aud": "something-else"}),
		"expired":        is.Token(t, "u", []string{auth.RolePush}, map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}),
		"wrong issuer":   is.Token(t, "u", []string{auth.RolePush}, map[string]any{"iss": "https://evil.example/v2.0"}),
		"other tenant":   is.Token(t, "u", []string{auth.RolePush}, map[string]any{"tid": "99999999-9999-9999-9999-999999999999"}),
	} {
		if _, err := a.Password(ctx, tok); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// As a bearer token.
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer "+is.Token(t, "u", []string{auth.RolePush}, nil))
	if id, err := a.Identify(r); err != nil || !id.Allowed("x", auth.Push) {
		t.Fatalf("bearer: %v", err)
	}

	// Without a shared signing key the Entra token itself is handed back.
	raw := is.Token(t, "u", []string{auth.RolePull}, nil)
	id, _ = a.Password(ctx, raw)
	if tok, _ := a.Mint(id, nil, time.Minute); tok != raw {
		t.Fatal("expected the Entra token back")
	}
}

func TestEntraMint(t *testing.T) {
	is := entratest.New(t)
	a, err := auth.New(auth.Config{Entra: is.Config(), SigningKey: []byte("0123456789abcdef0123456789abcdef")})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id, err := a.Password(ctx, is.Token(t, "u", []string{auth.RolePush}, map[string]any{"exp": time.Now().Add(10 * time.Minute).Unix()}))
	if err != nil {
		t.Fatal(err)
	}
	tok, exp := a.Mint(id, id.Narrow(auth.ParseScopes([]string{"repository:x:pull,push,delete"})), time.Hour)
	if exp.After(time.Now().Add(11 * time.Minute)) {
		t.Fatal("minted token outlives the Entra token")
	}
	got, err := a.Password(ctx, tok)
	if err != nil || !got.Allowed("x", auth.Push) || got.Allowed("x", auth.Delete) || got.Allowed("y", auth.Pull) || got.Name != "u@example.com" {
		t.Fatalf("%v %+v", err, got)
	}
	// Another replica with the same key accepts it.
	b, _ := auth.New(auth.Config{Entra: is.Config(), SigningKey: []byte("0123456789abcdef0123456789abcdef")})
	if _, err := b.Password(ctx, tok); err != nil {
		t.Fatal(err)
	}
}

func TestEntraConfig(t *testing.T) {
	if _, err := auth.New(auth.Config{Principals: []auth.Principal{{Name: "x", Entra: "abc"}}}); err == nil {
		t.Fatal("entra principal without entra config")
	}
	if _, err := auth.New(auth.Config{Entra: &auth.Entra{TenantID: "t"}}); err == nil {
		t.Fatal("missing client id")
	}
}
