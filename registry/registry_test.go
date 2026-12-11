package registry_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/nquandt/ociless/auth"
	"github.com/nquandt/ociless/registry"
	"github.com/nquandt/ociless/storage/fsstore"
)

const (
	pushToken = "push-token-0123456789"
	pullToken = "pull-token-0123456789"
	acmeToken = "acme-token-0123456789"
)

type env struct {
	t   *testing.T
	srv *httptest.Server
	st  *fsstore.Store
}

func newEnv(t *testing.T, mod func(*auth.Config)) *env { return newEnvWith(t, mod, nil) }

func newEnvWith(t *testing.T, mod func(*auth.Config), rmod func(*registry.Config)) *env {
	t.Helper()
	st, err := fsstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := auth.Config{
		Public: []string{"public/*"},
		Principals: []auth.Principal{
			{Name: "push", Token: pushToken, Access: auth.Access{Push: []string{"*"}, Delete: []string{"*"}}},
			{Name: "pull", Token: pullToken, Access: auth.Access{Pull: []string{"*"}}},
			{Name: "acme", Token: acmeToken, Access: auth.Access{Push: []string{"acme/*"}}},
		},
	}
	if mod != nil {
		mod(&cfg)
	}
	a, err := auth.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rcfg := registry.Config{Store: st, Auth: a, BlobReads: registry.ReadsProxy}
	if rmod != nil {
		rmod(&rcfg)
	}
	h, err := registry.New(rcfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, st: st}
}

// do sends a request with Basic auth (token "" = anonymous).
func (e *env) do(method, path, token string, body []byte, hdr ...string) *http.Response {
	e.t.Helper()
	u := path
	if !strings.HasPrefix(u, "http") {
		u = e.srv.URL + path
	}
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, _ := http.NewRequest(method, u, r)
	if token != "" {
		req.SetBasicAuth("x", token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp
}

func (e *env) expect(resp *http.Response, status int) []byte {
	e.t.Helper()
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != status {
		e.t.Fatalf("%s %s: got %d, want %d: %s", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, status, b)
	}
	return b
}

func digestOf(b []byte) string { return registry.DigestOf(b).String() }

// pushBlob uploads b with POST + PUT.
func (e *env) pushBlob(name, token string, b []byte) string {
	e.t.Helper()
	resp := e.do("POST", "/v2/"+name+"/blobs/uploads/", token, nil)
	e.expect(resp, http.StatusAccepted)
	loc := resp.Header.Get("Location")
	d := digestOf(b)
	e.expect(e.do("PUT", loc+"?digest="+url.QueryEscape(d), token, b), http.StatusCreated)
	return d
}

// pushImage pushes a one-layer image and tags it.
func (e *env) pushImage(name, tag, token string, layer []byte) (manifestDigest string) {
	e.t.Helper()
	cfg := []byte(fmt.Sprintf(`{"architecture":"amd64","os":"linux","layer":%q}`, digestOf(layer)))
	cd := e.pushBlob(name, token, cfg)
	ld := e.pushBlob(name, token, layer)
	m := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":%q,"size":%d}]}`,
		registry.MediaTypeOCIManifest, cd, len(cfg), ld, len(layer)))
	resp := e.do("PUT", "/v2/"+name+"/manifests/"+tag, token, m, "Content-Type", registry.MediaTypeOCIManifest)
	e.expect(resp, http.StatusCreated)
	return resp.Header.Get("Docker-Content-Digest")
}

func TestPushPull(t *testing.T) {
	e := newEnv(t, nil)
	layer := bytes.Repeat([]byte("layer"), 1000)
	md := e.pushImage("acme/api", "v1", pushToken, layer)
	if md == "" {
		t.Fatal("no digest header")
	}

	resp := e.do("GET", "/v2/acme/api/manifests/v1", pullToken, nil)
	body := e.expect(resp, http.StatusOK)
	if resp.Header.Get("Content-Type") != registry.MediaTypeOCIManifest || digestOf(body) != md {
		t.Fatalf("manifest: %s %s", resp.Header.Get("Content-Type"), digestOf(body))
	}
	e.expect(e.do("HEAD", "/v2/acme/api/manifests/"+md, pullToken, nil), http.StatusOK)

	ld := digestOf(layer)
	got := e.expect(e.do("GET", "/v2/acme/api/blobs/"+ld, pullToken, nil), http.StatusOK)
	if !bytes.Equal(got, layer) {
		t.Fatal("layer content differs")
	}
	resp = e.do("GET", "/v2/acme/api/blobs/"+ld, pullToken, nil, "Range", "bytes=5-9")
	if b := e.expect(resp, http.StatusPartialContent); string(b) != "layer" {
		t.Fatalf("range: %q", b)
	}

	// Content is per repository: the same digest is unknown elsewhere.
	e.expect(e.do("GET", "/v2/other/repo/blobs/"+ld, pullToken, nil), http.StatusNotFound)

	var tags struct{ Tags []string }
	_ = json.Unmarshal(e.expect(e.do("GET", "/v2/acme/api/tags/list", pullToken, nil), http.StatusOK), &tags)
	if strings.Join(tags.Tags, ",") != "v1" {
		t.Fatalf("tags: %v", tags.Tags)
	}
	e.expect(e.do("GET", "/v2/nope/tags/list", pullToken, nil), http.StatusNotFound)
}

func TestChunkedUpload(t *testing.T) {
	e := newEnv(t, nil)
	data := bytes.Repeat([]byte("0123456789"), 300)
	resp := e.do("POST", "/v2/acme/c/blobs/uploads/", pushToken, nil)
	e.expect(resp, http.StatusAccepted)
	loc := resp.Header.Get("Location")

	resp = e.do("PATCH", loc, pushToken, data[:1000], "Content-Range", "0-999", "Content-Type", "application/octet-stream")
	e.expect(resp, http.StatusAccepted)
	if resp.Header.Get("Range") != "0-999" {
		t.Fatalf("range after chunk 1: %q", resp.Header.Get("Range"))
	}
	// A chunk that does not start at the end is refused.
	e.expect(e.do("PATCH", loc, pushToken, data[500:600], "Content-Range", "500-599"), http.StatusRequestedRangeNotSatisfiable)
	e.expect(e.do("PATCH", loc, pushToken, data[1000:2000], "Content-Range", "1000-1999"), http.StatusAccepted)

	resp = e.do("GET", loc, pushToken, nil)
	e.expect(resp, http.StatusNoContent)
	if resp.Header.Get("Range") != "0-1999" {
		t.Fatalf("upload status range: %q", resp.Header.Get("Range"))
	}
	// Wrong digest: refused, and the upload is gone.
	e.expect(e.do("PUT", loc+"?digest="+digestOf([]byte("x")), pushToken, data[2000:]), http.StatusBadRequest)
	e.expect(e.do("GET", loc, pushToken, nil), http.StatusNotFound)

	// Again, finishing with the last chunk in the PUT.
	resp = e.do("POST", "/v2/acme/c/blobs/uploads/", pushToken, nil)
	loc = resp.Header.Get("Location")
	resp.Body.Close()
	e.expect(e.do("PATCH", loc, pushToken, data[:2000]), http.StatusAccepted)
	e.expect(e.do("PUT", loc+"?digest="+digestOf(data), pushToken, data[2000:]), http.StatusCreated)
	if got := e.expect(e.do("GET", "/v2/acme/c/blobs/"+digestOf(data), pushToken, nil), http.StatusOK); !bytes.Equal(got, data) {
		t.Fatal("chunked content differs")
	}
	// Uploads belong to their repository.
	resp = e.do("POST", "/v2/acme/c/blobs/uploads/", pushToken, nil)
	loc = resp.Header.Get("Location")
	resp.Body.Close()
	e.expect(e.do("PATCH", strings.Replace(loc, "acme/c", "acme/d", 1), pushToken, data), http.StatusNotFound)
}

func TestMonolithicAndMount(t *testing.T) {
	e := newEnv(t, nil)
	data := []byte("single post")
	d := digestOf(data)
	e.expect(e.do("POST", "/v2/acme/a/blobs/uploads/?digest="+d, pushToken, data), http.StatusCreated)
	e.expect(e.do("POST", "/v2/acme/a/blobs/uploads/?digest="+d, pushToken, []byte("other")), http.StatusBadRequest)

	// Mount into another repository.
	resp := e.do("POST", "/v2/acme/b/blobs/uploads/?mount="+d+"&from=acme/a", pushToken, nil)
	e.expect(resp, http.StatusCreated)
	e.expect(e.do("HEAD", "/v2/acme/b/blobs/"+d, pushToken, nil), http.StatusOK)

	// acme may push to acme/* but cannot mount from a repository it cannot
	// pull: the registry starts a normal upload instead.
	e.pushBlob("private/x", pushToken, []byte("secret"))
	resp = e.do("POST", "/v2/acme/c/blobs/uploads/?mount="+digestOf([]byte("secret"))+"&from=private/x", acmeToken, nil)
	e.expect(resp, http.StatusAccepted)
}

func TestManifestChecks(t *testing.T) {
	e := newEnv(t, nil)
	missing := digestOf([]byte("never pushed"))
	m := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":12},"layers":[]}`,
		registry.MediaTypeOCIManifest, missing))
	b := e.expect(e.do("PUT", "/v2/acme/m/manifests/v1", pushToken, m, "Content-Type", registry.MediaTypeOCIManifest), http.StatusBadRequest)
	if !strings.Contains(string(b), "MANIFEST_BLOB_UNKNOWN") {
		t.Fatalf("want MANIFEST_BLOB_UNKNOWN: %s", b)
	}
	e.expect(e.do("PUT", "/v2/acme/m/manifests/v1", pushToken, []byte("{"), "Content-Type", registry.MediaTypeOCIManifest), http.StatusBadRequest)
	e.expect(e.do("PUT", "/v2/acme/m/manifests/v1", pushToken, []byte(`{"schemaVersion":1}`), "Content-Type", "application/vnd.docker.distribution.manifest.v1+json"), http.StatusBadRequest)

	// By digest: the digest must match.
	md := e.pushImage("acme/m", "v1", pushToken, []byte("l"))
	body := e.expect(e.do("GET", "/v2/acme/m/manifests/v1", pushToken, nil), http.StatusOK)
	e.expect(e.do("PUT", "/v2/acme/m/manifests/"+digestOf([]byte("x")), pushToken, body, "Content-Type", registry.MediaTypeOCIManifest), http.StatusBadRequest)
	e.expect(e.do("PUT", "/v2/acme/m/manifests/"+md, pushToken, body, "Content-Type", registry.MediaTypeOCIManifest), http.StatusCreated)

	// An index needs its manifests in the repository.
	idx := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"manifests":[{"mediaType":%q,"digest":%q,"size":%d}]}`,
		registry.MediaTypeOCIIndex, registry.MediaTypeOCIManifest, md, len(body)))
	e.expect(e.do("PUT", "/v2/acme/other/manifests/multi", pushToken, idx, "Content-Type", registry.MediaTypeOCIIndex), http.StatusBadRequest)
	e.expect(e.do("PUT", "/v2/acme/m/manifests/multi", pushToken, idx, "Content-Type", registry.MediaTypeOCIIndex), http.StatusCreated)
}

func TestDelete(t *testing.T) {
	e := newEnv(t, nil)
	md := e.pushImage("acme/d", "v1", pushToken, []byte("l1"))
	e.pushImage("acme/d", "v2", pushToken, []byte("l2"))
	e.expect(e.do("DELETE", "/v2/acme/d/manifests/v2", pullToken, nil), http.StatusForbidden)
	e.expect(e.do("DELETE", "/v2/acme/d/manifests/v2", pushToken, nil), http.StatusAccepted)
	e.expect(e.do("GET", "/v2/acme/d/manifests/v2", pushToken, nil), http.StatusNotFound)
	// Deleting by digest removes the tags that point to it.
	e.expect(e.do("DELETE", "/v2/acme/d/manifests/"+md, pushToken, nil), http.StatusAccepted)
	e.expect(e.do("GET", "/v2/acme/d/manifests/v1", pushToken, nil), http.StatusNotFound)
	e.expect(e.do("GET", "/v2/acme/d/manifests/"+md, pushToken, nil), http.StatusNotFound)
}

func TestReferrers(t *testing.T) {
	e := newEnv(t, nil)
	md := e.pushImage("acme/r", "v1", pushToken, []byte("img"))
	empty := e.pushBlob("acme/r", pushToken, []byte("{}"))
	sig := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"artifactType":"application/vnd.example.sig","config":{"mediaType":"application/vnd.oci.empty.v1+json","digest":%q,"size":2},"layers":[],"subject":{"mediaType":%q,"digest":%q,"size":1}}`,
		registry.MediaTypeOCIManifest, empty, registry.MediaTypeOCIManifest, md))
	resp := e.do("PUT", "/v2/acme/r/manifests/"+digestOf(sig), pushToken, sig, "Content-Type", registry.MediaTypeOCIManifest)
	e.expect(resp, http.StatusCreated)
	if resp.Header.Get("OCI-Subject") != md {
		t.Fatalf("OCI-Subject: %q", resp.Header.Get("OCI-Subject"))
	}
	var idx registry.Manifest
	_ = json.Unmarshal(e.expect(e.do("GET", "/v2/acme/r/referrers/"+md, pullToken, nil), http.StatusOK), &idx)
	if len(idx.Manifests) != 1 || idx.Manifests[0].ArtifactType != "application/vnd.example.sig" {
		t.Fatalf("referrers: %+v", idx)
	}
	_ = json.Unmarshal(e.expect(e.do("GET", "/v2/acme/r/referrers/"+md+"?artifactType=other", pullToken, nil), http.StatusOK), &idx)
	if len(idx.Manifests) != 0 {
		t.Fatalf("filtered referrers: %+v", idx)
	}
}

// tokenFor runs the Docker token flow.
func (e *env) tokenFor(basic, scope string, extra ...string) (string, int) {
	e.t.Helper()
	q := url.Values{"service": {"ociless"}, "scope": {scope}}
	for i := 0; i+1 < len(extra); i += 2 {
		q.Set(extra[i], extra[i+1])
	}
	resp := e.do("GET", "/token?"+q.Encode(), basic, nil)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var out struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(b, &out)
	return out.Token, resp.StatusCode
}

func (e *env) bearer(method, path, tok string) *http.Response {
	return e.do(method, path, "", nil, "Authorization", "Bearer "+tok)
}

func TestAuth(t *testing.T) {
	e := newEnv(t, nil)
	e.pushImage("acme/api", "v1", pushToken, []byte("a"))
	e.pushImage("public/tool", "v1", pushToken, []byte("p"))

	// The base endpoint challenges anonymous callers with the token realm.
	resp := e.do("GET", "/v2/", "", nil)
	e.expect(resp, http.StatusUnauthorized)
	if ch := resp.Header.Get("WWW-Authenticate"); !strings.HasPrefix(ch, `Bearer realm="http://`) || !strings.Contains(ch, `/token"`) {
		t.Fatalf("challenge: %q", ch)
	}
	e.expect(e.do("GET", "/v2/", pullToken, nil), http.StatusOK)
	e.expect(e.do("GET", "/v2/", "wrong-token-0123456789", nil), http.StatusUnauthorized)

	// Anonymous: public repositories only.
	anon, code := e.tokenFor("", "repository:public/tool:pull")
	if code != 200 {
		t.Fatalf("anonymous token: %d", code)
	}
	e.expect(e.bearer("GET", "/v2/public/tool/manifests/v1", anon), http.StatusOK)
	e.expect(e.bearer("GET", "/v2/acme/api/manifests/v1", anon), http.StatusUnauthorized)
	e.expect(e.do("GET", "/v2/acme/api/manifests/v1", "", nil), http.StatusUnauthorized)
	tok, _ := e.tokenFor("", "repository:acme/api:pull")
	e.expect(e.bearer("GET", "/v2/acme/api/manifests/v1", tok), http.StatusUnauthorized)
	if _, code := e.tokenFor("wrong-token-0123456789", "repository:acme/api:pull"); code != 401 {
		t.Fatalf("token with bad credentials: %d", code)
	}

	// Pull token: reads, no writes.
	tok, _ = e.tokenFor(pullToken, "repository:acme/api:pull,push")
	e.expect(e.bearer("GET", "/v2/acme/api/manifests/v1", tok), http.StatusOK)
	e.expect(e.bearer("POST", "/v2/acme/api/blobs/uploads/", tok), http.StatusForbidden)
	e.expect(e.do("POST", "/v2/acme/api/blobs/uploads/", pullToken, nil), http.StatusForbidden)

	// A token is limited to its scope.
	tok, _ = e.tokenFor(pushToken, "repository:acme/api:pull")
	e.expect(e.bearer("GET", "/v2/acme/api/manifests/v1", tok), http.StatusOK)
	resp = e.bearer("GET", "/v2/public/tool/manifests/v1", tok)
	e.expect(resp, http.StatusUnauthorized)
	if !strings.Contains(resp.Header.Get("WWW-Authenticate"), `scope="repository:public/tool:pull"`) {
		t.Fatalf("scope challenge: %q", resp.Header.Get("WWW-Authenticate"))
	}

	// Project tokens stay in their project.
	e.expect(e.do("POST", "/v2/acme/new/blobs/uploads/", acmeToken, nil), http.StatusAccepted)
	e.expect(e.do("POST", "/v2/other/new/blobs/uploads/", acmeToken, nil), http.StatusForbidden)
	e.expect(e.do("GET", "/v2/public/tool/manifests/v1", acmeToken, nil), http.StatusForbidden)

	// A minted token works as a docker login password and cannot outlive itself.
	grant, _ := e.tokenFor(pushToken, "repository:acme/api:pull", "expires_in", "60")
	e.expect(e.do("GET", "/v2/acme/api/manifests/v1", grant, nil), http.StatusOK)
	e.expect(e.do("POST", "/v2/acme/api/blobs/uploads/", grant, nil), http.StatusUnauthorized)
	tok, _ = e.tokenFor(grant, "repository:acme/api:pull,push", "expires_in", "86400")
	e.expect(e.bearer("GET", "/v2/acme/api/manifests/v1", tok), http.StatusOK)
	e.expect(e.bearer("POST", "/v2/acme/api/blobs/uploads/", tok), http.StatusUnauthorized)

	// A tampered token is refused.
	e.expect(e.bearer("GET", "/v2/acme/api/manifests/v1", tok[:len(tok)-2]+"xx"), http.StatusUnauthorized)

	// The catalog lists what the caller can pull.
	var cat struct{ Repositories []string }
	_ = json.Unmarshal(e.expect(e.do("GET", "/v2/_catalog", acmeToken, nil), http.StatusOK), &cat)
	if strings.Join(cat.Repositories, ",") != "acme/api" {
		t.Fatalf("catalog for acme: %v", cat.Repositories)
	}
	_ = json.Unmarshal(e.expect(e.do("GET", "/v2/_catalog?n=1", pushToken, nil), http.StatusOK), &cat)
	if strings.Join(cat.Repositories, ",") != "acme/api" {
		t.Fatalf("catalog page: %v", cat.Repositories)
	}
}

func TestOpen(t *testing.T) {
	e := newEnv(t, func(c *auth.Config) { c.Open = true })
	e.expect(e.do("GET", "/v2/", "", nil), http.StatusOK)
	e.pushImage("any/thing", "v1", "", []byte("x"))
	e.expect(e.do("GET", "/v2/any/thing/manifests/v1", "", nil), http.StatusOK)
}

func TestRotatingTokensRevokesMinted(t *testing.T) {
	e := newEnv(t, nil)
	tok, _ := e.tokenFor(pushToken, "repository:acme/api:pull")
	// A registry with a new push token (same key derivation, different
	// secret) does not accept tokens minted before.
	e2 := newEnv(t, func(c *auth.Config) { c.Principals[0].Token = "push-token-rotated-000" })
	e2.pushImage("acme/api", "v1", "push-token-rotated-000", []byte("a"))
	e2.expect(e2.bearer("GET", "/v2/acme/api/manifests/v1", tok), http.StatusUnauthorized)
}

func TestNames(t *testing.T) {
	e := newEnv(t, nil)
	e.expect(e.do("GET", "/v2/Bad/Name/manifests/v1", pushToken, nil), http.StatusBadRequest)
	e.expect(e.do("GET", "/v2/a/_b/manifests/v1", pushToken, nil), http.StatusBadRequest)
	e.expect(e.do("GET", "/v2/a/b/manifests/bad:tag:x", pushToken, nil), http.StatusBadRequest)
	// Names may contain the route words.
	e.pushImage("a/manifests/blobs", "v1", pushToken, []byte("x"))
	e.expect(e.do("GET", "/v2/a/manifests/blobs/manifests/v1", pushToken, nil), http.StatusOK)
}
