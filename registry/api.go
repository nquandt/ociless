package registry

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nquandt/ociless/auth"
	"github.com/nquandt/ociless/storage"
)

// The management API (/ociless/api/...) is what the web UI and the ociless
// CLI use besides the distribution API. It takes the same credentials.
//
//	GET    /ociless/api/config                                  public settings (sign-in, features)
//	GET    /ociless/api/whoami                                  the caller and its access
//	GET    /ociless/api/repositories                            repositories the caller may pull
//	GET    /ociless/api/repositories/<name>/tags                tags with digest, size, platforms, locks
//	GET    /ociless/api/repositories/<name>/manifests/<digest>  a manifest with its tags, referrers, locks
//	GET    /ociless/api/repositories/<name>/locks               locks
//	PUT    /ociless/api/repositories/<name>/locks/repository    lock the repository     (delete access)
//	PUT    /ociless/api/repositories/<name>/locks/tags/<tag>    lock a tag              (delete access)
//	PUT    /ociless/api/repositories/<name>/locks/manifests/<d> lock a manifest         (delete access)
//	DELETE (same lock paths)                                    unlock                  (delete access)
//	POST   /ociless/api/import                                  copy an image from another registry (push access)
const apiPrefix = "/ociless/api/"

type apiErr struct {
	Error string `json:"error"`
}

func (s *Server) api(q *request, rest string) error {
	m := q.r.Method
	if rest == "config" {
		return s.apiConfig(q)
	}
	if err := s.identify(q); err != nil {
		return errf(http.StatusUnauthorized, codeUnauthorized, "invalid or expired credentials")
	}
	switch {
	case rest == "whoami" && m == http.MethodGet:
		return s.apiWhoami(q)
	case rest == "repositories" && m == http.MethodGet:
		return s.apiRepositories(q)
	case rest == "import" && m == http.MethodPost:
		return s.apiImport(q)
	case strings.HasPrefix(rest, "repositories/"):
		return s.apiRepository(q, strings.TrimPrefix(rest, "repositories/"))
	}
	return errf(http.StatusNotFound, codeUnsupported, "unknown endpoint")
}

// need fails unless the caller may do action on q.name.
func (s *Server) need(q *request, action string) error {
	if q.id.Allowed(q.name, action) {
		return nil
	}
	if q.id.Anonymous() {
		return errf(http.StatusUnauthorized, codeUnauthorized, "sign in to %s %s", action, q.name)
	}
	return errf(http.StatusForbidden, codeDenied, "%s may not %s %s", q.id.Subject, action, q.name)
}

// apiRepository routes /repositories/<name>/<kind>[/...]; names contain
// slashes, so the kind is found by the reserved segments.
func (s *Server) apiRepository(q *request, rest string) error {
	seg := strings.Split(rest, "/")
	at := -1
	for i, p := range seg {
		if i > 0 && (p == "tags" || p == "manifests" || p == "locks") {
			at = i
			break
		}
	}
	if at < 0 {
		return errf(http.StatusNotFound, codeUnsupported, "unknown endpoint")
	}
	q.name = strings.Join(seg[:at], "/")
	if !ValidName(q.name) {
		return errf(http.StatusBadRequest, codeNameInvalid, "invalid repository name %q", q.name)
	}
	kind, args := seg[at], seg[at+1:]
	m := q.r.Method
	switch {
	case kind == "tags" && len(args) == 0 && m == http.MethodGet:
		if err := s.need(q, auth.Pull); err != nil {
			return err
		}
		return s.apiTags(q)
	case kind == "manifests" && len(args) == 1 && m == http.MethodGet:
		if err := s.need(q, auth.Pull); err != nil {
			return err
		}
		return s.apiManifest(q, args[0])
	case kind == "locks" && len(args) == 0 && m == http.MethodGet:
		if err := s.need(q, auth.Pull); err != nil {
			return err
		}
		locks, err := ListLocks(q.ctx(), s.store, q.name)
		if err != nil {
			return err
		}
		if locks == nil {
			locks = []Lock{}
		}
		writeJSON(q.w, http.StatusOK, map[string]any{"locks": locks, "immutableTags": s.immutable()})
		return nil
	case kind == "locks" && (m == http.MethodPut || m == http.MethodDelete):
		if err := s.need(q, auth.Delete); err != nil {
			return err
		}
		if s.cfg.ReadOnly {
			return errReadOnly()
		}
		scope, target := "", ""
		switch {
		case len(args) == 1 && args[0] == "repository":
			scope = LockRepository
		case len(args) == 2 && args[0] == "tags":
			scope, target = LockTag, args[1]
		case len(args) == 2 && args[0] == "manifests":
			scope, target = LockManifest, args[1]
		default:
			return errf(http.StatusNotFound, codeUnsupported, "unknown lock")
		}
		return s.apiLock(q, scope, target)
	}
	return errf(http.StatusNotFound, codeUnsupported, "unknown endpoint")
}

func (s *Server) immutable() []string {
	if s.cfg.ImmutableTags == nil {
		return []string{}
	}
	return s.cfg.ImmutableTags
}

func (s *Server) apiConfig(q *request) error {
	cfg := map[string]any{
		"service":       s.auth.Service(),
		"version":       s.cfg.Version,
		"readOnly":      s.cfg.ReadOnly,
		"open":          s.auth.Open(),
		"tokens":        s.auth.HasTokens(),
		"public":        s.auth.HasPublic(),
		"immutableTags": s.immutable(),
		"cache":         s.cacheInfo(),
	}
	if e := s.auth.EntraConfig(); e != nil {
		cfg["entra"] = map[string]string{
			"tenantId":  e.TenantID,
			"clientId":  e.ClientID,
			"authority": e.Authority(),
			// Delegated scope for people signing in to the UI; apps and
			// pipelines use api://<clientId>/.default.
			"scope":    "api://" + e.ClientID + "/access_as_user",
			"appScope": "api://" + e.ClientID + "/.default",
		}
	}
	writeJSON(q.w, http.StatusOK, cfg)
	return nil
}

func (s *Server) apiWhoami(q *request) error {
	id := q.id
	writeJSON(q.w, http.StatusOK, map[string]any{
		"subject":   id.Subject,
		"name":      id.Name,
		"anonymous": id.Anonymous(),
		"entra":     id.Entra(),
		"access":    id.Access(),
	})
	return nil
}

type repoInfo struct {
	Name   string `json:"name"`
	Cached bool   `json:"cached,omitempty"`
}

func (s *Server) apiRepositories(q *request) error {
	out := []repoInfo{}
	if err := s.store.List(q.ctx(), CatalogPrefix, func(i storage.Info) error {
		name := strings.TrimPrefix(i.Key, CatalogPrefix)
		if q.id.Could(name, auth.Pull) {
			out = append(out, repoInfo{Name: name, Cached: s.isCached(name)})
		}
		return nil
	}); err != nil {
		return err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(q.w, http.StatusOK, map[string]any{"repositories": out})
	return nil
}

// TagInfo describes a tag for the UI.
type TagInfo struct {
	Tag          string    `json:"tag"`
	Digest       string    `json:"digest"`
	MediaType    string    `json:"mediaType,omitempty"`
	ArtifactType string    `json:"artifactType,omitempty"`
	Size         int64     `json:"size"`
	Platforms    []string  `json:"platforms,omitempty"`
	Pushed       time.Time `json:"pushed"`
	Locked       bool      `json:"locked,omitempty"`
	Immutable    bool      `json:"immutable,omitempty"`
}

func (s *Server) apiTags(q *request) error {
	ctx := q.ctx()
	prefix := RepoPrefix(q.name) + "_tags/"
	var tags []TagInfo
	if err := s.store.List(ctx, prefix, func(i storage.Info) error {
		tags = append(tags, TagInfo{Tag: strings.TrimPrefix(i.Key, prefix), Digest: i.Meta["digest"], Pushed: i.Modified})
		return nil
	}); err != nil {
		return err
	}
	locks, err := ListLocks(ctx, s.store, q.name)
	if err != nil {
		return err
	}
	locked := map[string]bool{}
	repoLocked := false
	for _, l := range locks {
		switch l.Scope {
		case LockTag:
			locked[l.Target] = true
		case LockRepository:
			repoLocked = true
		}
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i := range tags {
		t := &tags[i]
		t.Locked = locked[t.Tag]
		t.Immutable = MatchAny(s.cfg.ImmutableTags, t.Tag)
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if t.Digest == "" {
				if d, err := s.resolve(ctx, q.name, t.Tag); err == nil {
					t.Digest = d.String()
				}
			}
			s.summarize(ctx, t)
		}()
	}
	wg.Wait()
	sort.Slice(tags, func(i, j int) bool { return tags[i].Pushed.After(tags[j].Pushed) })
	if tags == nil {
		tags = []TagInfo{}
	}
	writeJSON(q.w, http.StatusOK, map[string]any{"name": q.name, "tags": tags, "locked": repoLocked})
	return nil
}

// summarize fills in media type, size and platforms from the manifest.
func (s *Server) summarize(ctx context.Context, t *TagInfo) {
	d, err := ParseDigest(t.Digest)
	if err != nil {
		return
	}
	body, err := readSmall(ctx, s.store, BlobKey(d))
	if err != nil {
		return
	}
	var m Manifest
	if json.Unmarshal([]byte(body), &m) != nil {
		return
	}
	t.MediaType, t.ArtifactType = m.MediaType, m.ArtifactType
	if m.Config != nil {
		t.Size += m.Config.Size
		if t.ArtifactType == "" && m.Config.MediaType != "application/vnd.oci.image.config.v1+json" &&
			m.Config.MediaType != "application/vnd.docker.container.image.v1+json" {
			t.ArtifactType = m.Config.MediaType
		}
	}
	for _, l := range m.Layers {
		t.Size += l.Size
	}
	for _, c := range m.Manifests {
		var p struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
			Variant      string `json:"variant"`
		}
		if json.Unmarshal(c.Platform, &p) == nil && p.OS != "" && p.OS != "unknown" {
			name := p.OS + "/" + p.Architecture
			if p.Variant != "" {
				name += "/" + p.Variant
			}
			t.Platforms = append(t.Platforms, name)
		}
		t.Size += c.Size
	}
}

func (s *Server) apiManifest(q *request, ref string) error {
	ctx := q.ctx()
	d, err := s.resolve(ctx, q.name, ref)
	if err != nil {
		return err
	}
	link, err := s.store.Stat(ctx, ManifestLinkKey(q.name, d))
	if isNotFound(err) {
		return errf(http.StatusNotFound, codeManifestUnknown, "manifest %s not found in %s", ref, q.name)
	} else if err != nil {
		return err
	}
	body, err := readSmall(ctx, s.store, BlobKey(d))
	if err != nil {
		return err
	}
	tags, err := TagsOf(ctx, s.store, q.name, d)
	if err != nil {
		return err
	}
	var referrers []Descriptor
	_ = s.store.List(ctx, ReferrersPrefix(q.name, d), func(i storage.Info) error {
		if b, err := readSmall(ctx, s.store, i.Key); err == nil {
			var desc Descriptor
			if json.Unmarshal([]byte(b), &desc) == nil {
				referrers = append(referrers, desc)
			}
		}
		return nil
	})
	k, _ := LockKey(q.name, LockManifest, d.String())
	locked, _ := s.exists(ctx, k)
	var config json.RawMessage
	var m Manifest
	if json.Unmarshal([]byte(body), &m) == nil && m.Config != nil && m.Config.Size < 1<<20 {
		if cd, err := ParseDigest(m.Config.Digest); err == nil {
			if c, err := readSmall(ctx, s.store, BlobKey(cd)); err == nil && json.Valid([]byte(c)) {
				config = json.RawMessage(c)
			}
		}
	}
	if tags == nil {
		tags = []string{}
	}
	if referrers == nil {
		referrers = []Descriptor{}
	}
	writeJSON(q.w, http.StatusOK, map[string]any{
		"name": q.name, "digest": d.String(), "mediaType": link.Meta["mediatype"], "size": len(body),
		"pushed": link.Modified, "manifest": json.RawMessage(body), "config": config,
		"tags": tags, "referrers": referrers, "locked": locked,
	})
	return nil
}

func (s *Server) apiLock(q *request, scope, target string) error {
	ctx := q.ctx()
	if q.r.Method == http.MethodDelete {
		if err := RemoveLock(ctx, s.store, q.name, scope, target); err != nil {
			return err
		}
		s.notify(q, Event{Action: ActionUnlock, Repository: q.name, Tag: tagOf(scope, target), Digest: digestOf(scope, target)})
		q.w.WriteHeader(http.StatusNoContent)
		return nil
	}
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(io.LimitReader(q.r.Body, 4096)).Decode(&body)
	switch scope {
	case LockTag:
		if _, err := s.resolve(ctx, q.name, target); err != nil {
			return err
		}
	case LockManifest:
		d, err := ParseDigest(target)
		if err != nil {
			return errf(http.StatusBadRequest, codeDigestInvalid, "invalid digest %q", target)
		}
		if ok, err := s.exists(ctx, ManifestLinkKey(q.name, d)); err != nil {
			return err
		} else if !ok {
			return errf(http.StatusNotFound, codeManifestUnknown, "manifest %s not found in %s", d, q.name)
		}
	case LockRepository:
		if ok, err := s.exists(ctx, CatalogKey(q.name)); err != nil {
			return err
		} else if !ok {
			return errf(http.StatusNotFound, codeNameUnknown, "repository %s not found", q.name)
		}
	}
	by := q.id.Subject
	if q.id.Name != "" {
		by = q.id.Name
	}
	l := Lock{Scope: scope, Target: target, By: by, Reason: body.Reason}
	if err := SetLock(ctx, s.store, q.name, l); err != nil {
		return err
	}
	s.notify(q, Event{Action: ActionLock, Repository: q.name, Tag: tagOf(scope, target), Digest: digestOf(scope, target)})
	writeJSON(q.w, http.StatusOK, l)
	return nil
}

func tagOf(scope, target string) string {
	if scope == LockTag {
		return target
	}
	return ""
}

func digestOf(scope, target string) string {
	if scope == LockManifest {
		return target
	}
	return ""
}
