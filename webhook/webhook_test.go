package webhook_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/nquandt/ociless/registry"
	"github.com/nquandt/ociless/webhook"
)

func TestDelivery(t *testing.T) {
	var mu sync.Mutex
	var got []webhook.Payload
	fails := 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !webhook.Verify("s3cret", body, r.Header.Get("X-Ociless-Signature-256")) || r.Header.Get("X-Api-Key") != "k" {
			t.Errorf("bad signature or header")
		}
		mu.Lock()
		defer mu.Unlock()
		if fails > 0 { // the first attempt fails: retried
			fails--
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var p webhook.Payload
		_ = json.Unmarshal(body, &p)
		got = append(got, p)
	}))
	defer srv.Close()

	d, err := webhook.New([]webhook.Hook{
		{URL: srv.URL, Secret: "s3cret", Repos: []string{"acme/*"}, Headers: map[string]string{"X-Api-Key": "k"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.Notify(registry.Event{Action: registry.ActionPush, Repository: "acme/api", Tag: "v1", Digest: "sha256:abc", Size: 10, Actor: "ci", Time: time.Now()})
	d.Notify(registry.Event{Action: registry.ActionPull, Repository: "acme/api"}) // not subscribed
	d.Notify(registry.Event{Action: registry.ActionPush, Repository: "other/x"})  // other repo
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := d.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Action != "push" || got[0].Target.Repository != "acme/api" || got[0].Target.Tag != "v1" ||
		got[0].Target.Digest != "sha256:abc" || got[0].Actor.Name != "ci" || got[0].ID == "" {
		t.Fatalf("got %+v", got)
	}
	d.Notify(registry.Event{Action: registry.ActionPush, Repository: "acme/api"}) // after Close: ignored
}

func TestInvalid(t *testing.T) {
	if _, err := webhook.New([]webhook.Hook{{URL: "ftp://x"}}, nil); err == nil {
		t.Fatal("accepted ftp url")
	}
}
