package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nquandt/ociless/auth"
	"github.com/nquandt/ociless/upstream"
)

// CacheRule makes the repositories under Prefix a pull-through cache of
// another registry: <prefix>/<repo> pulls <repo> from Upstream on first use
// and keeps it. Tags are checked against the upstream again after TTL (a
// HEAD request, which Docker Hub does not count as a pull).
type CacheRule struct {
	// Prefix is the first part of the repository name here, such as
	// "docker.io" (docker.io/library/nginx) or "mcr".
	Prefix string `json:"prefix"`
	// Upstream is a registry host ("docker.io", "ghcr.io",
	// "mcr.microsoft.com") or base URL ("http://localhost:5000").
	Upstream string `json:"upstream"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	// TTL is how long a cached tag is served before it is checked again
	// (default 1h).
	TTL time.Duration `json:"-"`

	client *upstream.Client
}

func (s *Server) initCache() error {
	for i := range s.cfg.Cache {
		r := &s.cfg.Cache[i]
		r.Prefix = strings.Trim(r.Prefix, "/")
		if !ValidName(r.Prefix) {
			return fmt.Errorf("cache rule %d: invalid prefix %q", i, r.Prefix)
		}
		if r.Upstream == "" {
			return fmt.Errorf("cache rule %q: no upstream", r.Prefix)
		}
		if r.TTL <= 0 {
			r.TTL = time.Hour
		}
		r.client = upstream.New(r.Upstream, r.Username, r.Password, nil)
	}
	return nil
}

// cacheRule finds the rule for repository name and the repository's name
// upstream. Read-only registries do not fill the cache.
func (s *Server) cacheRule(name string) (*CacheRule, string) {
	if s.cfg.ReadOnly {
		return nil, ""
	}
	var best *CacheRule
	for i := range s.cfg.Cache {
		r := &s.cfg.Cache[i]
		if strings.HasPrefix(name, r.Prefix+"/") && (best == nil || len(r.Prefix) > len(best.Prefix)) {
			best = r
		}
	}
	if best == nil {
		return nil, ""
	}
	repo := strings.TrimPrefix(name, best.Prefix+"/")
	if strings.HasSuffix(best.client.Base, "://registry-1.docker.io") && !strings.Contains(repo, "/") {
		repo = "library/" + repo
	}
	return best, repo
}

func (s *Server) cacheInfo() []map[string]string {
	out := []map[string]string{}
	for _, r := range s.cfg.Cache {
		out = append(out, map[string]string{"prefix": r.Prefix, "upstream": r.Upstream, "ttl": r.TTL.String()})
	}
	return out
}

// flight runs one fetch per key at a time; concurrent callers wait for it.
type flight struct {
	mu    sync.Mutex
	calls map[string]*flightCall
}

type flightCall struct {
	done chan struct{}
	err  error
}

func (f *flight) do(key string, fn func() error) error {
	f.mu.Lock()
	if f.calls == nil {
		f.calls = map[string]*flightCall{}
	}
	if c, ok := f.calls[key]; ok {
		f.mu.Unlock()
		<-c.done
		return c.err
	}
	c := &flightCall{done: make(chan struct{})}
	f.calls[key] = c
	f.mu.Unlock()
	c.err = fn()
	f.mu.Lock()
	delete(f.calls, key)
	f.mu.Unlock()
	close(c.done)
	return c.err
}

// detached keeps a fetch going for the other waiters when the first client
// goes away.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 15*time.Minute)
}

func upstreamError(err error) error {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
		return err
	case errors.Is(err, upstream.ErrNotFound):
		return errf(http.StatusNotFound, codeManifestUnknown, "%v", err)
	}
	var se *upstream.StatusError
	if errors.As(err, &se) && se.Code == http.StatusTooManyRequests {
		return errf(http.StatusTooManyRequests, codeTooManyRequests, "upstream rate limit: %v", err)
	}
	return errf(http.StatusBadGateway, codeUnsupported, "upstream: %v", err)
}

// fillManifest makes sure the manifest q asks for is in the cache.
func (s *Server) fillManifest(q *request, rule *CacheRule, urepo string) error {
	ctx := q.ctx()
	if IsDigest(q.ref) {
		d, err := ParseDigest(q.ref)
		if err != nil {
			return nil // the normal path reports it
		}
		if ok, err := s.exists(ctx, ManifestLinkKey(q.name, d)); err != nil || ok {
			return err
		}
		err = s.flight.do("m:"+q.name+"@"+q.ref, func() error {
			ctx, cancel := detached(ctx)
			defer cancel()
			_, err := s.fetchManifest(ctx, rule.client, urepo, q.name, q.ref, "")
			return err
		})
		if err != nil {
			return upstreamError(err)
		}
		return nil
	}
	if !ValidTag(q.ref) {
		return nil
	}
	info, err := s.store.Stat(ctx, TagKey(q.name, q.ref))
	local := err == nil
	if err != nil && !isNotFound(err) {
		return err
	}
	if local && time.Since(info.Modified) < rule.TTL {
		return nil
	}
	err = s.flight.do("t:"+q.name+":"+q.ref, func() error {
		ctx, cancel := detached(ctx)
		defer cancel()
		_, _, dg, err := rule.client.Manifest(ctx, urepo, q.ref, true)
		if err != nil {
			return err
		}
		if local && dg != "" {
			if cur, err := s.resolve(ctx, q.name, q.ref); err == nil && cur.String() == dg {
				if ok, _ := s.exists(ctx, ManifestLinkKey(q.name, cur)); ok {
					// Unchanged upstream: restart the TTL.
					return s.store.Put(ctx, TagKey(q.name, q.ref), []byte(dg), map[string]string{"digest": dg})
				}
			}
		}
		ref := q.ref
		if dg != "" {
			ref = dg
		}
		_, err = s.fetchManifest(ctx, rule.client, urepo, q.name, ref, q.ref)
		return err
	})
	if err != nil {
		if local {
			s.log.Warn("cache: upstream check failed; serving the cached tag", "repo", q.name, "tag", q.ref, "err", err)
			return nil
		}
		return upstreamError(err)
	}
	return nil
}

// fillBlob makes sure blob d is in cached repository name.
func (s *Server) fillBlob(ctx context.Context, rule *CacheRule, urepo, name string, d Digest) error {
	if ok, err := s.inRepo(ctx, name, d); err != nil || ok {
		return err
	}
	err := s.flight.do("b:"+name+"@"+d.String(), func() error {
		ctx, cancel := detached(ctx)
		defer cancel()
		return s.fetchBlob(ctx, rule.client, urepo, name, d)
	})
	if err != nil {
		if errors.Is(err, upstream.ErrNotFound) {
			return errf(http.StatusNotFound, codeBlobUnknown, "%v", err)
		}
		return upstreamError(err)
	}
	return nil
}

func (s *Server) fetchBlob(ctx context.Context, c *upstream.Client, urepo, name string, d Digest) error {
	if ok, err := s.exists(ctx, BlobKey(d)); err != nil {
		return err
	} else if ok {
		return s.store.Put(ctx, LayerLinkKey(name, d), nil, nil)
	}
	rc, _, err := c.Blob(ctx, urepo, d.String())
	if err != nil {
		return err
	}
	defer rc.Close()
	return s.writeBlob(ctx, name, d, rc)
}

// fetchManifest copies one manifest (not its children) into name, tagging
// it when tag is set.
func (s *Server) fetchManifest(ctx context.Context, c *upstream.Client, urepo, name, ref, tag string) (*fetched, error) {
	body, mt, _, err := c.Manifest(ctx, urepo, ref, false)
	if err != nil {
		return nil, err
	}
	if !knownManifestType(mt) {
		var probe struct {
			MediaType string `json:"mediaType"`
		}
		_ = json.Unmarshal(body, &probe)
		mt = probe.MediaType
	}
	if !knownManifestType(mt) {
		return nil, errf(http.StatusBadRequest, codeManifestInvalid, "upstream manifest has unsupported media type %q", mt)
	}
	m, err := ParseManifest(body, mt)
	if err != nil {
		return nil, errf(http.StatusBadGateway, codeManifestInvalid, "upstream manifest: %v", err)
	}
	d := DigestOf(body)
	if IsDigest(ref) {
		want, err := ParseDigest(ref)
		if err != nil {
			return nil, errf(http.StatusBadRequest, codeDigestInvalid, "invalid digest %q", ref)
		}
		if d = DigestWith(want.Algo, body); d != want {
			return nil, fmt.Errorf("upstream manifest digest is %s, not %s", d, want)
		}
	}
	if err := s.storeManifest(ctx, name, d, body, mt, m, tag); err != nil {
		return nil, err
	}
	return &fetched{digest: d, mediaType: mt, manifest: m}, nil
}

type fetched struct {
	digest    Digest
	mediaType string
	manifest  *Manifest
}

// storeManifest writes a manifest that came from elsewhere (cache, import):
// content, link, referrer entry, tag and catalog.
func (s *Server) storeManifest(ctx context.Context, name string, d Digest, body []byte, mt string, m *Manifest, tag string) error {
	if ok, err := s.exists(ctx, BlobKey(d)); err != nil {
		return err
	} else if !ok {
		if err := s.store.Put(ctx, BlobKey(d), body, map[string]string{"mediatype": mt, "contenttype": mt}); err != nil {
			return err
		}
	}
	if err := s.store.Put(ctx, ManifestLinkKey(name, d), nil, map[string]string{"mediatype": mt}); err != nil {
		return err
	}
	if m.Subject != nil {
		if subj, err := ParseDigest(m.Subject.Digest); err == nil {
			desc := Descriptor{MediaType: mt, Digest: d.String(), Size: int64(len(body)), ArtifactType: m.ArtifactType, Annotations: m.Annotations}
			if desc.ArtifactType == "" && m.Config != nil {
				desc.ArtifactType = m.Config.MediaType
			}
			b, _ := json.Marshal(desc)
			if err := s.store.Put(ctx, ReferrerKey(name, subj, d), b, nil); err != nil {
				return err
			}
		}
	}
	if tag != "" {
		if err := s.store.Put(ctx, TagKey(name, tag), []byte(d.String()), map[string]string{"digest": d.String()}); err != nil {
			return err
		}
	}
	return s.store.Put(ctx, CatalogKey(name), nil, nil)
}

// importStats counts what an import copied.
type importStats struct {
	mu        sync.Mutex
	Manifests int   `json:"manifests"`
	Blobs     int   `json:"blobs"`
	Bytes     int64 `json:"bytes"`
}

// copyImage copies a manifest and everything it references (index
// children, config, layers) from the upstream into name.
func (s *Server) copyImage(ctx context.Context, c *upstream.Client, urepo, ref, name string, st *importStats, depth int) (*fetched, error) {
	if depth > 3 {
		return nil, errors.New("index nesting is too deep")
	}
	// Children first, so the manifest is never stored without them.
	body, mt, _, err := c.Manifest(ctx, urepo, ref, false)
	if err != nil {
		return nil, err
	}
	if !knownManifestType(mt) {
		var probe struct {
			MediaType string `json:"mediaType"`
		}
		_ = json.Unmarshal(body, &probe)
		mt = probe.MediaType
	}
	m, err := ParseManifest(body, mt)
	if err != nil || !knownManifestType(mt) {
		return nil, errf(http.StatusBadGateway, codeManifestInvalid, "upstream manifest %s is not an image or index (%q)", ref, mt)
	}
	blobs, manifests := m.Children()
	for _, child := range manifests {
		if _, err := s.copyImage(ctx, c, urepo, child.Digest, name, st, depth+1); err != nil {
			return nil, err
		}
	}
	errs := make([]error, len(blobs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, b := range blobs {
		if nonDistributable(b) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			d, err := ParseDigest(b.Digest)
			if err != nil {
				errs[i] = fmt.Errorf("invalid digest %q", b.Digest)
				return
			}
			if ok, err := s.inRepo(ctx, name, d); err != nil || ok {
				errs[i] = err
				return
			}
			if errs[i] = s.fetchBlob(ctx, c, urepo, name, d); errs[i] == nil {
				st.mu.Lock()
				st.Blobs++
				st.Bytes += b.Size
				st.mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	d := DigestOf(body)
	if IsDigest(ref) {
		if want, err := ParseDigest(ref); err == nil {
			if d = DigestWith(want.Algo, body); d != want {
				return nil, fmt.Errorf("upstream manifest digest is %s, not %s", d, want)
			}
		}
	}
	if err := s.storeManifest(ctx, name, d, body, mt, m, ""); err != nil {
		return nil, err
	}
	st.mu.Lock()
	st.Manifests++
	st.mu.Unlock()
	return &fetched{digest: d, mediaType: mt, manifest: m}, nil
}

// apiImport copies an image from another registry: POST /ociless/api/import
// {"source": "docker.io/library/nginx:1.27", "target": "mirror/nginx:1.27",
// "username": "...", "password": "..."}. Without a target the source's
// repository and tag are used.
func (s *Server) apiImport(q *request) error {
	var body struct {
		Source   string `json:"source"`
		Target   string `json:"target"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(io.LimitReader(q.r.Body, 64<<10)).Decode(&body); err != nil {
		return errf(http.StatusBadRequest, codeUnsupported, "invalid JSON body")
	}
	src, err := upstream.ParseReference(body.Source)
	if err != nil {
		return errf(http.StatusBadRequest, codeUnsupported, "%v", err)
	}
	name, tag := body.Target, ""
	if name == "" {
		name = src.Repo
		tag = src.Tag
	} else if i := strings.LastIndex(name, ":"); i >= 0 && !strings.Contains(name[i:], "/") {
		name, tag = name[:i], name[i+1:]
	} else {
		tag = src.Tag
	}
	if !ValidName(name) {
		return errf(http.StatusBadRequest, codeNameInvalid, "invalid repository name %q", name)
	}
	if tag != "" && !ValidTag(tag) {
		return errf(http.StatusBadRequest, codeManifestInvalid, "invalid tag %q", tag)
	}
	q.name = name
	if err := s.need(q, auth.Push); err != nil {
		return err
	}
	ctx := q.ctx()
	if err := s.writable(ctx, name); err != nil {
		return err
	}
	user, pass := body.Username, body.Password
	if user == "" && pass == "" {
		for _, r := range s.cfg.Cache {
			if upstream.New(r.Upstream, "", "", nil).Base == upstream.New(src.Host, "", "", nil).Base {
				user, pass = r.Username, r.Password
			}
		}
	}
	hc := upstream.PublicOnly(30 * time.Minute)
	if s.cfg.ImportPrivate {
		hc = &http.Client{Timeout: 30 * time.Minute}
	}
	c := upstream.New(src.Host, user, pass, hc)
	if strings.HasPrefix(src.Host, "localhost") || strings.HasPrefix(src.Host, "127.0.0.1") {
		c = upstream.New("http://"+src.Host, user, pass, hc)
	}
	st := &importStats{}
	f, err := s.copyImage(ctx, c, src.Repo, src.Ref(), name, st, 0)
	if err != nil {
		return upstreamError(err)
	}
	if tag != "" {
		if why, err := s.tagProtected(ctx, name, tag); err != nil {
			return err
		} else if why != "" {
			if cur, err := s.resolve(ctx, name, tag); err == nil && cur != f.digest {
				return errf(http.StatusForbidden, codeDenied, "tag %s is %s: it already points to %s", tag, why, cur)
			}
		}
		if err := s.store.Put(ctx, TagKey(name, tag), []byte(f.digest.String()), map[string]string{"digest": f.digest.String()}); err != nil {
			return err
		}
	}
	s.notify(q, Event{Action: ActionImport, Repository: name, Tag: tag, Digest: f.digest.String(), MediaType: f.mediaType, Source: src.String()})
	target := name + "@" + f.digest.String()
	if tag != "" {
		target = name + ":" + tag
	}
	writeJSON(q.w, http.StatusOK, map[string]any{"source": src.String(), "target": target, "digest": f.digest.String(),
		"mediaType": f.mediaType, "manifests": st.Manifests, "blobs": st.Blobs, "bytes": st.Bytes})
	return nil
}

func (s *Server) isCached(name string) bool {
	r, _ := s.cacheRule(name)
	return r != nil
}
