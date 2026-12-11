package registry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nquandt/ociless/auth"
	"github.com/nquandt/ociless/auth/entratest"
	"github.com/nquandt/ociless/prune"
	"github.com/nquandt/ociless/registry"
)

func TestLocksAndImmutableTags(t *testing.T) {
	e := newEnvWith(t, nil, func(c *registry.Config) { c.ImmutableTags = []string{"v*"} })
	md := e.pushImage("acme/api", "v1", pushToken, []byte("one"))
	// Same content again: fine (CI re-runs). Different content: refused.
	e.pushImage("acme/api", "v1", pushToken, []byte("one"))
	cfg := []byte(`{"architecture":"amd64","os":"linux"}`)
	cd := e.pushBlob("acme/api", pushToken, cfg)
	other := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[]}`,
		registry.MediaTypeOCIManifest, cd, len(cfg)))
	e.expect(e.do("PUT", "/v2/acme/api/manifests/v1", pushToken, other, "Content-Type", registry.MediaTypeOCIManifest), http.StatusForbidden)
	e.expect(e.do("DELETE", "/v2/acme/api/manifests/v1", pushToken, nil), http.StatusForbidden)
	e.expect(e.do("DELETE", "/v2/acme/api/manifests/"+md, pushToken, nil), http.StatusForbidden)

	// Tag lock.
	e.pushImage("acme/api", "latest", pushToken, []byte("two"))
	e.expect(e.do("PUT", "/ociless/api/repositories/acme/api/locks/tags/latest", pullToken, []byte(`{}`)), http.StatusForbidden)
	e.expect(e.do("PUT", "/ociless/api/repositories/acme/api/locks/tags/latest", pushToken, []byte(`{"reason":"prod"}`)), http.StatusOK)
	e.expect(e.do("PUT", "/v2/acme/api/manifests/latest", pushToken, other, "Content-Type", registry.MediaTypeOCIManifest), http.StatusForbidden)
	e.expect(e.do("DELETE", "/v2/acme/api/manifests/latest", pushToken, nil), http.StatusForbidden)
	var locks struct{ Locks []registry.Lock }
	_ = json.Unmarshal(e.expect(e.do("GET", "/ociless/api/repositories/acme/api/locks", pullToken, nil), http.StatusOK), &locks)
	if len(locks.Locks) != 1 || locks.Locks[0].Target != "latest" || locks.Locks[0].Reason != "prod" || locks.Locks[0].By != "push" {
		t.Fatalf("locks: %+v", locks)
	}
	e.expect(e.do("DELETE", "/ociless/api/repositories/acme/api/locks/tags/latest", pushToken, nil), http.StatusNoContent)
	e.expect(e.do("PUT", "/v2/acme/api/manifests/latest", pushToken, other, "Content-Type", registry.MediaTypeOCIManifest), http.StatusCreated)

	// Manifest lock.
	od := digestOf(other)
	e.expect(e.do("PUT", "/ociless/api/repositories/acme/api/locks/manifests/"+od, pushToken, nil), http.StatusOK)
	e.expect(e.do("DELETE", "/v2/acme/api/manifests/"+od, pushToken, nil), http.StatusForbidden)
	e.expect(e.do("DELETE", "/v2/acme/api/manifests/latest", pushToken, nil), http.StatusAccepted) // the tag alone may go

	// Repository lock: no pushes at all.
	e.expect(e.do("PUT", "/ociless/api/repositories/acme/api/locks/repository", pushToken, nil), http.StatusOK)
	e.expect(e.do("POST", "/v2/acme/api/blobs/uploads/", pushToken, nil), http.StatusForbidden)
	e.expect(e.do("PUT", "/v2/acme/api/manifests/new", pushToken, other, "Content-Type", registry.MediaTypeOCIManifest), http.StatusForbidden)
	e.expect(e.do("GET", "/v2/acme/api/manifests/v1", pullToken, nil), http.StatusOK)

	// Tags API shows sizes, locks and immutability.
	var tags struct {
		Locked bool
		Tags   []registry.TagInfo
	}
	_ = json.Unmarshal(e.expect(e.do("GET", "/ociless/api/repositories/acme/api/tags", pullToken, nil), http.StatusOK), &tags)
	if !tags.Locked || len(tags.Tags) != 1 || !tags.Tags[0].Immutable || tags.Tags[0].Size == 0 || tags.Tags[0].Digest != md {
		t.Fatalf("tags: %+v", tags)
	}

	// Prune keeps what the locks protect, even with KeepTags 1.
	e.expect(e.do("DELETE", "/ociless/api/repositories/acme/api/locks/repository", pushToken, nil), http.StatusNoContent)
	e.pushImage("acme/api", "a", pushToken, []byte("three"))
	e.pushImage("acme/api", "b", pushToken, []byte("four"))
	e.expect(e.do("PUT", "/ociless/api/repositories/acme/api/locks/tags/a", pushToken, nil), http.StatusOK)
	rep, err := prune.Run(context.Background(), e.st, prune.Options{KeepTags: 1, Pins: []string{"v*"}, Grace: time.Nanosecond})
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range []string{"v1", "a", "b"} {
		e.expect(e.do("GET", "/v2/acme/api/manifests/"+tag, pullToken, nil), http.StatusOK)
	}
	e.expect(e.do("GET", "/v2/acme/api/manifests/"+od, pullToken, nil), http.StatusOK) // locked manifest
	if rep.TagsDeleted != 0 {
		t.Fatalf("prune deleted tags: %+v", rep)
	}
}

func TestReadOnly(t *testing.T) {
	e := newEnv(t, nil)
	e.pushImage("acme/api", "v1", pushToken, []byte("one"))
	ro := newEnvWith(t, nil, func(c *registry.Config) { c.Store = e.st; c.ReadOnly = true })
	ro.expect(ro.do("GET", "/v2/acme/api/manifests/v1", pullToken, nil), http.StatusOK)
	ro.expect(ro.do("POST", "/v2/acme/api/blobs/uploads/", pushToken, nil), http.StatusMethodNotAllowed)
	ro.expect(ro.do("DELETE", "/v2/acme/api/manifests/v1", pushToken, nil), http.StatusMethodNotAllowed)
	ro.expect(ro.do("PUT", "/ociless/api/repositories/acme/api/locks/tags/v1", pushToken, nil), http.StatusMethodNotAllowed)
	var cfg struct{ ReadOnly bool }
	_ = json.Unmarshal(ro.expect(ro.do("GET", "/ociless/api/config", "", nil), http.StatusOK), &cfg)
	if !cfg.ReadOnly {
		t.Fatal("config does not say read-only")
	}
}

type recorder struct {
	mu     sync.Mutex
	events []registry.Event
}

func (r *recorder) notify(e registry.Event) {
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
}

func (r *recorder) actions() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, e := range r.events {
		out = append(out, e.Action+":"+e.Repository+":"+e.Tag)
	}
	return strings.Join(out, " ")
}

func TestEvents(t *testing.T) {
	rec := &recorder{}
	e := newEnvWith(t, nil, func(c *registry.Config) { c.Notify = rec.notify })
	md := e.pushImage("acme/api", "v1", pushToken, []byte("one"))
	e.expect(e.do("HEAD", "/v2/acme/api/manifests/v1", pullToken, nil), http.StatusOK) // not an event
	e.expect(e.do("GET", "/v2/acme/api/manifests/v1", pullToken, nil), http.StatusOK)
	e.expect(e.do("DELETE", "/v2/acme/api/manifests/v1", pushToken, nil), http.StatusAccepted)
	e.expect(e.do("DELETE", "/v2/acme/api/manifests/"+md, pushToken, nil), http.StatusAccepted)
	if got, want := rec.actions(), "push:acme/api:v1 pull:acme/api:v1 delete:acme/api:v1 delete:acme/api:"; got != want {
		t.Fatalf("events %q, want %q", got, want)
	}
	if ev := rec.events[0]; ev.Digest != md || ev.Actor != "push" || ev.Size == 0 || ev.MediaType != registry.MediaTypeOCIManifest {
		t.Fatalf("push event: %+v", ev)
	}
}

func TestEntraThroughRegistry(t *testing.T) {
	is := entratest.New(t)
	e := newEnv(t, func(c *auth.Config) {
		c.Entra = is.Config()
		c.Principals = append(c.Principals, auth.Principal{Name: "team", Entra: "team-oid", Access: auth.Access{Push: []string{"team/*"}}})
	})
	pusher := is.Token(t, "ci-oid", []string{auth.RolePush}, nil)
	// docker login -p <entra token>, then the token flow.
	resp := e.do("GET", "/token?service=ociless&scope=repository:x/y:pull,push", pusher, nil)
	var tr struct{ Token string }
	_ = json.Unmarshal(e.expect(resp, http.StatusOK), &tr)
	if tr.Token == "" {
		t.Fatal("no token")
	}
	req, _ := http.NewRequest("POST", e.srv.URL+"/v2/x/y/blobs/uploads/", nil)
	req.Header.Set("Authorization", "Bearer "+tr.Token)
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	e.expect(r2, http.StatusAccepted)
	// Pushing with the Entra token as Basic password works directly too.
	e.pushImage("x/y", "v1", pusher, []byte("entra"))

	team := is.Token(t, "team-oid", nil, nil)
	e.pushImage("team/app", "v1", team, []byte("team"))
	e.expect(e.do("POST", "/v2/x/z/blobs/uploads/", team, nil), http.StatusForbidden)

	var who struct {
		Entra bool
		Name  string
	}
	_ = json.Unmarshal(e.expect(e.do("GET", "/ociless/api/whoami", team, nil), http.StatusOK), &who)
	if !who.Entra || who.Name != "team-oid@example.com" {
		t.Fatalf("whoami %+v", who)
	}
	var cfg struct {
		Entra struct{ ClientID, AppScope string }
	}
	_ = json.Unmarshal(e.expect(e.do("GET", "/ociless/api/config", "", nil), http.StatusOK), &cfg)
	if cfg.Entra.ClientID != entratest.Client || cfg.Entra.AppScope != "api://"+entratest.Client+"/.default" {
		t.Fatalf("config %+v", cfg)
	}
	// A token from somewhere else is refused.
	e.expect(e.do("GET", "/v2/x/y/manifests/v1", entratest.New(t).Token(t, "ci-oid", []string{auth.RolePush}, nil), nil), http.StatusUnauthorized)
}

// pushIndex pushes a two-platform index.
func (e *env) pushIndex(name, tag, token string) string {
	e.t.Helper()
	a := e.pushImage(name, "tmp-a", token, []byte("amd64 layer"))
	b := e.pushImage(name, "tmp-b", token, []byte("arm64 layer"))
	sizeOf := func(d string) int {
		return len(e.expect(e.do("GET", "/v2/"+name+"/manifests/"+d, token, nil), http.StatusOK))
	}
	idx := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"manifests":[`+
		`{"mediaType":%q,"digest":%q,"size":%d,"platform":{"os":"linux","architecture":"amd64"}},`+
		`{"mediaType":%q,"digest":%q,"size":%d,"platform":{"os":"linux","architecture":"arm64"}}]}`,
		registry.MediaTypeOCIIndex, registry.MediaTypeOCIManifest, a, sizeOf(a), registry.MediaTypeOCIManifest, b, sizeOf(b)))
	resp := e.do("PUT", "/v2/"+name+"/manifests/"+tag, token, idx, "Content-Type", registry.MediaTypeOCIIndex)
	e.expect(resp, http.StatusCreated)
	e.expect(e.do("DELETE", "/v2/"+name+"/manifests/tmp-a", token, nil), http.StatusAccepted)
	e.expect(e.do("DELETE", "/v2/"+name+"/manifests/tmp-b", token, nil), http.StatusAccepted)
	return resp.Header.Get("Docker-Content-Digest")
}

func TestPullThroughCache(t *testing.T) {
	up := newEnv(t, nil) // the upstream, with token auth
	layer := bytes.Repeat([]byte("cached layer "), 100)
	md := up.pushImage("library/app", "v1", pushToken, layer)
	idx := up.pushIndex("org/multi", "latest", pushToken)

	rec := &recorder{}
	e := newEnvWith(t, nil, func(c *registry.Config) {
		c.Cache = []registry.CacheRule{{Prefix: "hub", Upstream: up.srv.URL, Username: "x", Password: pullToken, TTL: time.Hour}}
		c.Notify = rec.notify
	})
	resp := e.do("GET", "/v2/hub/library/app/manifests/v1", pullToken, nil)
	if b := e.expect(resp, http.StatusOK); digestOf(b) != md {
		t.Fatal("cached manifest differs")
	}
	if got := e.expect(e.do("GET", "/v2/hub/library/app/blobs/"+digestOf(layer), pullToken, nil), http.StatusOK); !bytes.Equal(got, layer) {
		t.Fatal("cached layer differs")
	}
	// Multi-platform: index by tag, then a child by digest.
	var index registry.Manifest
	_ = json.Unmarshal(e.expect(e.do("GET", "/v2/hub/org/multi/manifests/latest", pullToken, nil), http.StatusOK), &index)
	if len(index.Manifests) != 2 {
		t.Fatalf("index: %+v", index)
	}
	e.expect(e.do("GET", "/v2/hub/org/multi/manifests/"+index.Manifests[1].Digest, pullToken, nil), http.StatusOK)
	e.expect(e.do("GET", "/v2/hub/library/app/manifests/nope", pullToken, nil), http.StatusNotFound)
	// No pushes into a cache.
	e.expect(e.do("POST", "/v2/hub/library/app/blobs/uploads/", pushToken, nil), http.StatusForbidden)

	// The upstream goes away: cached content is still served.
	up.srv.Close()
	e.expect(e.do("GET", "/v2/hub/library/app/manifests/v1", pullToken, nil), http.StatusOK)
	e.expect(e.do("GET", "/v2/hub/org/multi/manifests/"+idx, pullToken, nil), http.StatusOK)
	e.expect(e.do("GET", "/v2/hub/library/app/blobs/"+digestOf(layer), pullToken, nil), http.StatusOK)
	// ... also after the TTL (stale, with a warning).
	old := time.Now().Add(-2 * time.Hour)
	if err := touch(e, "repositories/hub/library/app/_tags/v1", old); err != nil {
		t.Fatal(err)
	}
	e.expect(e.do("GET", "/v2/hub/library/app/manifests/v1", pullToken, nil), http.StatusOK)
	// Something never cached fails cleanly.
	e.expect(e.do("GET", "/v2/hub/library/other/manifests/v1", pullToken, nil), http.StatusBadGateway)
}

func touch(e *env, key string, t time.Time) error { return e.st.Touch(key, t) }

func TestCacheRefreshesMovedTag(t *testing.T) {
	up := newEnv(t, nil)
	up.pushImage("app", "latest", pushToken, []byte("old"))
	e := newEnvWith(t, nil, func(c *registry.Config) {
		c.Cache = []registry.CacheRule{{Prefix: "up", Upstream: up.srv.URL, Password: pullToken, TTL: time.Hour}}
	})
	e.expect(e.do("GET", "/v2/up/app/manifests/latest", pullToken, nil), http.StatusOK)
	nd := up.pushImage("app", "latest", pushToken, []byte("new"))
	// Within the TTL: the old one.
	if r := e.do("GET", "/v2/up/app/manifests/latest", pullToken, nil); r.Header.Get("Docker-Content-Digest") == nd {
		t.Fatal("refreshed before the TTL")
	} else {
		r.Body.Close()
	}
	if err := touch(e, "repositories/up/app/_tags/latest", time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	r := e.do("GET", "/v2/up/app/manifests/latest", pullToken, nil)
	e.expect(r, http.StatusOK)
	if r.Header.Get("Docker-Content-Digest") != nd {
		t.Fatal("tag not refreshed after the TTL")
	}
}

func TestImport(t *testing.T) {
	up := newEnv(t, nil)
	layer := []byte("imported layer")
	up.pushImage("org/app", "v2", pushToken, layer)
	idx := up.pushIndex("org/multi", "latest", pushToken)

	rec := &recorder{}
	e := newEnvWith(t, nil, func(c *registry.Config) { c.ImportPrivate = true; c.Notify = rec.notify })
	host := strings.TrimPrefix(up.srv.URL, "http://")
	body := fmt.Sprintf(`{"source":%q,"target":"mirror/app","username":"x","password":%q}`, host+"/org/app:v2", pullToken)
	e.expect(e.do("POST", "/ociless/api/import", pullToken, []byte(body)), http.StatusForbidden)
	var res struct {
		Target    string
		Manifests int
		Blobs     int
	}
	_ = json.Unmarshal(e.expect(e.do("POST", "/ociless/api/import", pushToken, []byte(body)), http.StatusOK), &res)
	if res.Target != "mirror/app:v2" || res.Manifests != 1 || res.Blobs != 2 {
		t.Fatalf("import: %+v", res)
	}
	if got := e.expect(e.do("GET", "/v2/mirror/app/blobs/"+digestOf(layer), pullToken, nil), http.StatusOK); !bytes.Equal(got, layer) {
		t.Fatal("imported layer differs")
	}
	body = fmt.Sprintf(`{"source":%q,"target":"mirror/multi:stable","password":%q}`, host+"/org/multi@"+idx, pullToken)
	_ = json.Unmarshal(e.expect(e.do("POST", "/ociless/api/import", pushToken, []byte(body)), http.StatusOK), &res)
	if res.Manifests != 3 {
		t.Fatalf("index import: %+v", res)
	}
	var index registry.Manifest
	_ = json.Unmarshal(e.expect(e.do("GET", "/v2/mirror/multi/manifests/stable", pullToken, nil), http.StatusOK), &index)
	for _, m := range index.Manifests {
		e.expect(e.do("GET", "/v2/mirror/multi/manifests/"+m.Digest, pullToken, nil), http.StatusOK)
	}
	if !strings.Contains(rec.actions(), "import:mirror/app:v2") {
		t.Fatalf("events: %s", rec.actions())
	}
	// Without ImportPrivate, loopback sources are refused.
	strict := newEnv(t, nil)
	b := strict.expect(strict.do("POST", "/ociless/api/import", pushToken, []byte(fmt.Sprintf(`{"source":%q,"password":%q}`, host+"/org/app:v2", pullToken))), http.StatusBadGateway)
	if !strings.Contains(string(b), "non-public address") {
		t.Fatalf("refused for another reason: %s", b)
	}
}
