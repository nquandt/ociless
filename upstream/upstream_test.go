package upstream

import "testing"

func TestParseReference(t *testing.T) {
	for in, want := range map[string]string{
		"nginx":                             "docker.io/library/nginx:latest",
		"nginx:1.27":                        "docker.io/library/nginx:1.27",
		"bitnami/redis:7":                   "docker.io/bitnami/redis:7",
		"docker.io/nginx":                   "docker.io/library/nginx:latest",
		"ghcr.io/org/app:v1":                "ghcr.io/org/app:v1",
		"localhost:5000/x/y":                "localhost:5000/x/y:latest",
		"mcr.microsoft.com/a/b@sha256:00":   "mcr.microsoft.com/a/b@sha256:00",
		"reg.example.com:443/a:b@sha256:00": "reg.example.com:443/a:b@sha256:00",
	} {
		r, err := ParseReference(in)
		if err != nil || r.String() != want {
			t.Errorf("%s: got %s, %v; want %s", in, r.String(), err, want)
		}
	}
	if _, err := ParseReference(""); err == nil {
		t.Error("empty accepted")
	}
}

func TestParseChallenge(t *testing.T) {
	s, p := parseChallenge(`Bearer realm="https://auth.docker.io/token",service="registry.docker.io",scope="repository:library/nginx:pull"`)
	if s != "bearer" || p["realm"] != "https://auth.docker.io/token" || p["service"] != "registry.docker.io" || p["scope"] != "repository:library/nginx:pull" {
		t.Fatalf("%s %v", s, p)
	}
	if s, _ := parseChallenge(`Basic realm="x"`); s != "basic" {
		t.Fatal(s)
	}
}
