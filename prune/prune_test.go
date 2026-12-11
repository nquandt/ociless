package prune_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nquandt/ociless/auth"
	"github.com/nquandt/ociless/prune"
	"github.com/nquandt/ociless/registry"
	"github.com/nquandt/ociless/storage"
	"github.com/nquandt/ociless/storage/fsstore"
)

type env struct {
	t   *testing.T
	st  *fsstore.Store
	srv *httptest.Server
}

func newEnv(t *testing.T) *env {
	st, err := fsstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, _ := auth.New(auth.Config{Open: true})
	h, err := registry.New(registry.Config{Store: st, Auth: a, BlobReads: registry.ReadsProxy})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &env{t: t, st: st, srv: srv}
}

func (e *env) req(method, path, ct string, body []byte) *http.Response {
	e.t.Helper()
	r, _ := http.NewRequest(method, e.srv.URL+path, bytes.NewReader(body))
	if ct != "" {
		r.Header.Set("Content-Type", ct)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		e.t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

func (e *env) blob(name string, b []byte) string {
	d := registry.DigestOf(b).String()
	if r := e.req("POST", "/v2/"+name+"/blobs/uploads/?digest="+d, "", b); r.StatusCode != 201 {
		e.t.Fatalf("blob: %d", r.StatusCode)
	}
	return d
}

func (e *env) manifest(name, ref string, body []byte, mt string) string {
	r := e.req("PUT", "/v2/"+name+"/manifests/"+ref, mt, body)
	if r.StatusCode != 201 {
		e.t.Fatalf("manifest %s:%s: %d", name, ref, r.StatusCode)
	}
	return r.Header.Get("Docker-Content-Digest")
}

// image pushes an image with a shared base layer and a unique layer.
func (e *env) image(name, tag, uniq string) (manifest, layer string) {
	base := []byte("shared base layer")
	l := []byte("layer " + uniq)
	cfg := []byte(`{"uniq":"` + uniq + `"}`)
	cd, bd, ld := e.blob(name, cfg), e.blob(name, base), e.blob(name, l)
	m := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":%q,"size":%d},{"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":%q,"size":%d}]}`,
		registry.MediaTypeOCIManifest, cd, len(cfg), bd, len(base), ld, len(l)))
	return e.manifest(name, tag, m, registry.MediaTypeOCIManifest), ld
}

func (e *env) exists(key string) bool {
	_, err := e.st.Stat(context.Background(), key)
	return err == nil
}

func key(d string) string {
	dg, _ := registry.ParseDigest(d)
	return registry.BlobKey(dg)
}

// age sets every object's time to t, then the tags to increasing times so
// tag order is defined.
func (e *env) age(t time.Time, tags ...string) {
	_ = e.st.List(context.Background(), "", func(i storage.Info) error { return e.st.Touch(i.Key, t) })
	for i, k := range tags {
		_ = e.st.Touch(k, t.Add(time.Duration(i+1)*time.Minute))
	}
}

func run(t *testing.T, st storage.Store, o prune.Options) prune.Report {
	t.Helper()
	o.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	rep, err := prune.Run(context.Background(), st, o)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func TestRetention(t *testing.T) {
	e := newEnv(t)
	m1, l1 := e.image("acme/api", "v1", "1")
	m2, l2 := e.image("acme/api", "v2", "2")
	m3, l3 := e.image("acme/api", "v3", "3")
	mp, lp := e.image("acme/api", "prod", "p")
	old := time.Now().Add(-30 * 24 * time.Hour)
	tk := func(tag string) string { return registry.TagKey("acme/api", tag) }
	e.age(old, tk("prod"), tk("v1"), tk("v2"), tk("v3")) // prod oldest, v3 newest

	// Dry run deletes nothing.
	rep := run(t, e.st, prune.Options{KeepTags: 2, Pins: []string{"prod"}, DryRun: true})
	if rep.TagsDeleted != 1 || rep.Manifests != 1 || !e.exists(tk("v1")) || !e.exists(key(l1)) {
		t.Fatalf("dry run: %+v", rep)
	}

	rep = run(t, e.st, prune.Options{KeepTags: 2, Pins: []string{"prod"}})
	if rep.TagsDeleted != 1 || rep.Manifests != 1 || rep.BlobsDeleted != 3 {
		t.Fatalf("report: %+v", rep)
	}
	if e.exists(tk("v1")) || e.exists(key(m1)) || e.exists(key(l1)) {
		t.Fatal("v1 not pruned")
	}
	for _, k := range []string{tk("v2"), tk("v3"), tk("prod"), key(m2), key(m3), key(mp), key(l2), key(l3), key(lp)} {
		if !e.exists(k) {
			t.Fatalf("%s pruned", k)
		}
	}
	// The shared base layer stays.
	if !e.exists(key(registry.DigestOf([]byte("shared base layer")).String())) {
		t.Fatal("shared layer pruned")
	}
	// Pulls still work.
	if r := e.req("GET", "/v2/acme/api/manifests/v2", "", nil); r.StatusCode != 200 {
		t.Fatalf("pull v2: %d", r.StatusCode)
	}
	// A second run finds nothing more.
	if rep := run(t, e.st, prune.Options{KeepTags: 2, Pins: []string{"prod"}}); rep.TagsDeleted+rep.Manifests+rep.BlobsDeleted != 0 {
		t.Fatalf("second run: %+v", rep)
	}
}

func TestGraceAndUntagged(t *testing.T) {
	e := newEnv(t)
	m1, l1 := e.image("acme/w", "latest", "1")
	e.age(time.Now().Add(-30 * 24 * time.Hour))
	// latest moves to a new image: the old one is untagged.
	m2, _ := e.image("acme/w", "latest", "2")
	if m1 == m2 {
		t.Fatal("same digest")
	}
	// A blob pushed recently without a manifest (a push in progress).
	inflight := e.blob("acme/w", []byte("in flight"))

	rep := run(t, e.st, prune.Options{KeepTags: 5, Pins: []string{"latest"}})
	if e.exists(key(m1)) || e.exists(key(l1)) {
		t.Fatalf("untagged image kept: %+v", rep)
	}
	if !e.exists(key(inflight)) || !e.exists(key(m2)) {
		t.Fatal("young content pruned")
	}

	// With KeepUntagged, untagged images stay.
	e2 := newEnv(t)
	m1, _ = e2.image("acme/w", "latest", "1")
	e2.age(time.Now().Add(-30 * 24 * time.Hour))
	e2.image("acme/w", "latest", "2")
	run(t, e2.st, prune.Options{KeepUntagged: true})
	if !e2.exists(key(m1)) {
		t.Fatal("KeepUntagged pruned")
	}
}

func TestIndexAndReferrers(t *testing.T) {
	e := newEnv(t)
	ma, la := e.image("acme/multi", "amd64-tmp", "a")
	mb, lb := e.image("acme/multi", "arm64-tmp", "b")
	size := func(d string) int {
		rc, _ := e.st.Open(context.Background(), key(d), 0, -1)
		b, _ := io.ReadAll(rc)
		rc.Close()
		return len(b)
	}
	idx := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"manifests":[{"mediaType":%q,"digest":%q,"size":%d},{"mediaType":%q,"digest":%q,"size":%d}]}`,
		registry.MediaTypeOCIIndex, registry.MediaTypeOCIManifest, ma, size(ma), registry.MediaTypeOCIManifest, mb, size(mb)))
	mi := e.manifest("acme/multi", "v1", idx, registry.MediaTypeOCIIndex)
	empty := e.blob("acme/multi", []byte("{}"))
	sig := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"artifactType":"application/vnd.example.sig","config":{"mediaType":"application/vnd.oci.empty.v1+json","digest":%q,"size":2},"layers":[],"subject":{"mediaType":%q,"digest":%q,"size":%d}}`,
		registry.MediaTypeOCIManifest, empty, registry.MediaTypeOCIIndex, mi, len(idx)))
	ms := e.manifest("acme/multi", registry.DigestOf(sig).String(), sig, registry.MediaTypeOCIManifest)
	// Delete the per-arch tags: the images are now only reachable through the index.
	e.req("DELETE", "/v2/acme/multi/manifests/amd64-tmp", "", nil)
	e.req("DELETE", "/v2/acme/multi/manifests/arm64-tmp", "", nil)
	e.age(time.Now().Add(-30 * 24 * time.Hour))

	run(t, e.st, prune.Options{KeepTags: 1})
	for _, d := range []string{ma, mb, la, lb, mi, ms} {
		if !e.exists(key(d)) {
			t.Fatalf("%s pruned though the index reaches it", d)
		}
	}
	// Removing the index tag lets everything go, including the signature.
	e.req("DELETE", "/v2/acme/multi/manifests/v1", "", nil)
	rep := run(t, e.st, prune.Options{KeepTags: 1})
	for _, d := range []string{ma, mb, la, lb, mi, ms} {
		if e.exists(key(d)) {
			t.Fatalf("%s kept: %+v", d, rep)
		}
	}
	if e.exists(registry.CatalogKey("acme/multi")) {
		t.Fatal("empty repository still in the catalog")
	}
	var left []string
	_ = e.st.List(context.Background(), "", func(i storage.Info) error { left = append(left, i.Key); return nil })
	if len(left) != 0 {
		t.Fatalf("left over: %s", strings.Join(left, "\n"))
	}
}

func TestSharedAcrossRepos(t *testing.T) {
	e := newEnv(t)
	e.image("a/one", "v1", "same")
	e.image("b/two", "v1", "same")
	e.age(time.Now().Add(-30*24*time.Hour), registry.TagKey("a/one", "v1"), registry.TagKey("b/two", "v1"))
	e.req("DELETE", "/v2/a/one/manifests/v1", "", nil)
	run(t, e.st, prune.Options{KeepTags: 3})
	if r := e.req("GET", "/v2/b/two/manifests/v1", "", nil); r.StatusCode != 200 {
		t.Fatal("b/two broken")
	}
	if !e.exists(key(registry.DigestOf([]byte("layer same")).String())) {
		t.Fatal("content still used by b/two was deleted")
	}
}

func TestStaleUploads(t *testing.T) {
	e := newEnv(t)
	r := e.req("POST", "/v2/acme/u/blobs/uploads/", "", nil)
	id := r.Header.Get("Docker-Upload-UUID")
	_ = e.st.TouchUpload(id, time.Now().Add(-48*time.Hour))
	rep := run(t, e.st, prune.Options{})
	if rep.UploadsDeleted != 1 {
		t.Fatalf("uploads: %+v", rep)
	}
}
