package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestDockerConfigJSON(t *testing.T) {
	b, err := dockerConfigJSON("reg.example.com", "eyJ.a.b")
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Auths map[string]struct{ Username, Password, Auth string }
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	e := cfg.Auths["reg.example.com"]
	auth, _ := base64.StdEncoding.DecodeString(e.Auth)
	if e.Password != "eyJ.a.b" || string(auth) != e.Username+":eyJ.a.b" {
		t.Fatalf("bad entry %+v", e)
	}
}

func TestApplySecret(t *testing.T) {
	var mu sync.Mutex
	secrets := map[string]map[string]any{}
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer sa-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var s map[string]any
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &s)
		key := r.URL.Path
		switch r.Method {
		case http.MethodPut:
			if _, ok := secrets[key]; !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"message":"not found"}`)
				return
			}
		case http.MethodPost:
			key += "/" + s["metadata"].(map[string]any)["name"].(string)
		}
		secrets[key] = s
	}))
	defer srv.Close()
	k := &kube{base: srv.URL, token: "sa-token", http: srv.Client()}
	ctx := context.Background()
	for i, tok := range []string{"first", "second"} {
		cfg, _ := dockerConfigJSON("reg", tok)
		if err := k.applySecret(ctx, "apps", "ociless-pull", cfg); err != nil {
			t.Fatalf("apply %d: %v", i, err)
		}
	}
	want := []string{
		"PUT /api/v1/namespaces/apps/secrets/ociless-pull",
		"POST /api/v1/namespaces/apps/secrets",
		"PUT /api/v1/namespaces/apps/secrets/ociless-pull",
	}
	if len(calls) != len(want) {
		t.Fatalf("calls %v", calls)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Fatalf("calls %v", calls)
		}
	}
	s := secrets["/api/v1/namespaces/apps/secrets/ociless-pull"]
	if s["type"] != "kubernetes.io/dockerconfigjson" {
		t.Fatalf("type %v", s["type"])
	}
	data, _ := base64.StdEncoding.DecodeString(s["data"].(map[string]any)[".dockerconfigjson"].(string))
	var cfg struct {
		Auths map[string]struct{ Password string }
	}
	_ = json.Unmarshal(data, &cfg)
	if cfg.Auths["reg"].Password != "second" {
		t.Fatalf("secret not updated: %s", data)
	}

	k.token = "wrong"
	data, _ = dockerConfigJSON("reg", "x")
	if err := k.applySecret(ctx, "apps", "ociless-pull", data); err == nil {
		t.Fatal("expected an error for a rejected service account token")
	}
}
