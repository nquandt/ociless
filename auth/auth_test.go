package auth

import (
	"context"
	"testing"
	"time"
)

func TestMatch(t *testing.T) {
	for _, c := range []struct {
		p, repo string
		want    bool
	}{
		{"*", "a/b", true},
		{"acme/*", "acme/api", true},
		{"acme/*", "acme/x/y", true},
		{"acme/*", "acme", false},
		{"acme/*", "acmeco/api", false},
		{"acme/api", "acme/api", true},
		{"acme/api", "acme/api2", false},
	} {
		if got := Match(c.p, c.repo); got != c.want {
			t.Errorf("Match(%q, %q) = %v", c.p, c.repo, got)
		}
	}
}

func TestParseScopes(t *testing.T) {
	g := ParseScopes([]string{"repository:acme/api:pull,push repository:a:b:c:pull", "registry:catalog:*", "bogus"})
	if len(g) != 3 || g[0].Name != "acme/api" || len(g[0].Actions) != 2 || g[1].Name != "a:b:c" || g[2].Type != "registry" {
		t.Fatalf("%+v", g)
	}
}

func TestConfig(t *testing.T) {
	if _, err := New(Config{Principals: []Principal{{Name: "x", Token: "short"}}}); err == nil {
		t.Fatal("short token accepted")
	}
	if _, err := New(Config{Principals: []Principal{{Name: "x", TokenSHA256: "zz"}}}); err == nil {
		t.Fatal("bad hash accepted")
	}
	a, err := New(Config{Principals: []Principal{
		{Name: "x", TokenSHA256: "7c8f6a3a1e5c1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a2"},
		{Name: "ci", Token: "0123456789abcdef", Access: Access{Push: []string{"acme/*"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	id, err := a.Password(context.Background(), "0123456789abcdef")
	if err != nil || id.Subject != "ci" || !id.Allowed("acme/api", Pull) || id.Allowed("acme/api", Delete) {
		t.Fatalf("%v %+v", err, id)
	}
	tok, exp := a.Mint(id, id.Narrow(ParseScopes([]string{"repository:acme/api:*"})), time.Hour)
	if time.Until(exp) > time.Hour+time.Second {
		t.Fatal("ttl")
	}
	got, err := a.Password(context.Background(), tok)
	if err != nil || !got.Bearer || !got.Allowed("acme/api", Push) || got.Allowed("acme/api", Delete) || got.Allowed("acme/web", Pull) {
		t.Fatalf("minted: %v %+v", err, got)
	}
}
