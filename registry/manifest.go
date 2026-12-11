package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/nquandt/ociless/storage"
)

// Manifest media types the registry accepts.
const (
	MediaTypeOCIManifest    = "application/vnd.oci.image.manifest.v1+json"
	MediaTypeOCIIndex       = "application/vnd.oci.image.index.v1+json"
	MediaTypeDockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	MediaTypeDockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
)

// IsIndex reports whether mt is an index (a list of manifests).
func IsIndex(mt string) bool { return mt == MediaTypeOCIIndex || mt == MediaTypeDockerList }

func knownManifestType(mt string) bool {
	switch mt {
	case MediaTypeOCIManifest, MediaTypeOCIIndex, MediaTypeDockerManifest, MediaTypeDockerList:
		return true
	}
	return false
}

// Descriptor points to content by digest.
type Descriptor struct {
	MediaType    string            `json:"mediaType"`
	Digest       string            `json:"digest"`
	Size         int64             `json:"size"`
	ArtifactType string            `json:"artifactType,omitempty"`
	URLs         []string          `json:"urls,omitempty"`
	Annotations  map[string]string `json:"annotations,omitempty"`
	Platform     json.RawMessage   `json:"platform,omitempty"`
}

// Manifest is the union of the image manifest and the index.
type Manifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType,omitempty"`
	ArtifactType  string            `json:"artifactType,omitempty"`
	Config        *Descriptor       `json:"config,omitempty"`
	Layers        []Descriptor      `json:"layers,omitempty"`
	Manifests     []Descriptor      `json:"manifests,omitempty"`
	Subject       *Descriptor       `json:"subject,omitempty"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

// ParseManifest decodes a manifest of media type mt.
func ParseManifest(b []byte, mt string) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("not JSON: %v", err)
	}
	if m.SchemaVersion != 2 {
		return nil, fmt.Errorf("schemaVersion must be 2")
	}
	if m.MediaType != "" && mt != "" && m.MediaType != mt {
		return nil, fmt.Errorf("mediaType %q does not match Content-Type %q", m.MediaType, mt)
	}
	if IsIndex(mt) {
		if m.Config != nil || len(m.Layers) > 0 {
			return nil, fmt.Errorf("an index has no config or layers")
		}
	} else if m.Config == nil {
		return nil, fmt.Errorf("an image manifest needs a config")
	}
	return &m, nil
}

// Children returns the digests the manifest references: the config and
// layers (blobs), or the manifests of an index.
func (m *Manifest) Children() (blobs, manifests []Descriptor) {
	if m.Config != nil {
		blobs = append(blobs, *m.Config)
	}
	blobs = append(blobs, m.Layers...)
	return blobs, m.Manifests
}

// nonDistributable layers are not pushed to the registry (Windows base layers).
func nonDistributable(d Descriptor) bool {
	return len(d.URLs) > 0 && (strings.Contains(d.MediaType, "foreign") || strings.Contains(d.MediaType, "nondistributable"))
}

// resolve finds the digest a reference (tag or digest) names in q.name.
func (s *Server) resolve(ctx context.Context, name, ref string) (Digest, error) {
	if IsDigest(ref) {
		d, err := ParseDigest(ref)
		if err != nil {
			return Digest{}, errf(http.StatusBadRequest, codeDigestInvalid, "invalid digest %q", ref)
		}
		return d, nil
	}
	if !ValidTag(ref) {
		return Digest{}, errf(http.StatusBadRequest, codeManifestInvalid, "invalid tag %q", ref)
	}
	rc, err := s.store.Open(ctx, TagKey(name, ref), 0, -1)
	if isNotFound(err) {
		return Digest{}, errf(http.StatusNotFound, codeManifestUnknown, "tag %s not found in %s", ref, name)
	}
	if err != nil {
		return Digest{}, err
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, 200))
	if err != nil {
		return Digest{}, err
	}
	d, err := ParseDigest(strings.TrimSpace(string(b)))
	if err != nil {
		return Digest{}, fmt.Errorf("tag %s/%s holds an invalid digest", name, ref)
	}
	return d, nil
}

func (s *Server) getManifest(q *request) error {
	ctx := q.ctx()
	if rule, urepo := s.cacheRule(q.name); rule != nil {
		if err := s.fillManifest(q, rule, urepo); err != nil {
			return err
		}
	}
	d, err := s.resolve(ctx, q.name, q.ref)
	if err != nil {
		return err
	}
	link, err := s.store.Stat(ctx, ManifestLinkKey(q.name, d))
	if isNotFound(err) {
		return errf(http.StatusNotFound, codeManifestUnknown, "manifest %s not found in %s", q.ref, q.name)
	}
	if err != nil {
		return err
	}
	info, err := s.store.Stat(ctx, BlobKey(d))
	if isNotFound(err) {
		return errf(http.StatusNotFound, codeManifestUnknown, "manifest %s not found in %s", q.ref, q.name)
	}
	if err != nil {
		return err
	}
	mt := link.Meta["mediatype"]
	if mt == "" {
		mt = info.Meta["contenttype"]
	}
	h := q.w.Header()
	h.Set("Content-Type", mt)
	h.Set("Docker-Content-Digest", d.String())
	h.Set("ETag", `"`+d.String()+`"`)
	h.Set("Content-Length", fmt.Sprint(info.Size))
	if q.r.Method == http.MethodHead {
		q.w.WriteHeader(http.StatusOK)
		return nil
	}
	rc, err := s.store.Open(ctx, BlobKey(d), 0, -1)
	if err != nil {
		return err
	}
	defer rc.Close()
	q.w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(q.w, rc)
	tag := ""
	if !IsDigest(q.ref) {
		tag = q.ref
	}
	s.notify(q, Event{Action: ActionPull, Repository: q.name, Tag: tag, Digest: d.String(), MediaType: mt, Size: info.Size})
	return nil
}

func (s *Server) putManifest(q *request) error {
	ctx := q.ctx()
	if err := s.writable(ctx, q.name); err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(q.r.Body, s.cfg.MaxManifestSize+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > s.cfg.MaxManifestSize {
		return errf(http.StatusRequestEntityTooLarge, codeSizeInvalid, "manifest is larger than %d bytes", s.cfg.MaxManifestSize)
	}
	mt := strings.TrimSpace(strings.Split(q.r.Header.Get("Content-Type"), ";")[0])
	if mt == "" || mt == "application/json" {
		var probe struct {
			MediaType string `json:"mediaType"`
		}
		_ = json.Unmarshal(body, &probe)
		mt = probe.MediaType
	}
	if !knownManifestType(mt) {
		return errf(http.StatusBadRequest, codeManifestInvalid, "unsupported manifest media type %q", mt)
	}
	m, err := ParseManifest(body, mt)
	if err != nil {
		return errf(http.StatusBadRequest, codeManifestInvalid, "%v", err)
	}
	d := DigestOf(body)
	tag := ""
	if IsDigest(q.ref) {
		want, err := ParseDigest(q.ref)
		if err != nil {
			return errf(http.StatusBadRequest, codeDigestInvalid, "invalid digest %q", q.ref)
		}
		if d = DigestWith(want.Algo, body); want != d {
			return errf(http.StatusBadRequest, codeDigestInvalid, "manifest digest is %s, not %s", d, want)
		}
	} else if ValidTag(q.ref) {
		tag = q.ref
	} else {
		return errf(http.StatusBadRequest, codeManifestInvalid, "invalid tag %q", q.ref)
	}

	if tag != "" {
		why, err := s.tagProtected(ctx, q.name, tag)
		if err != nil {
			return err
		}
		if why != "" {
			if cur, err := s.resolve(ctx, q.name, tag); err == nil && cur != d {
				return errf(http.StatusForbidden, codeDenied, "tag %s is %s: it already points to %s", tag, why, cur)
			}
		}
	}
	if err := s.checkReferences(ctx, q.name, m); err != nil {
		return err
	}

	meta := map[string]string{"mediatype": mt, "contenttype": mt}
	if _, err := s.store.Stat(ctx, BlobKey(d)); isNotFound(err) {
		if err := s.store.Put(ctx, BlobKey(d), body, meta); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err := s.store.Put(ctx, ManifestLinkKey(q.name, d), nil, map[string]string{"mediatype": mt}); err != nil {
		return err
	}
	if m.Subject != nil {
		subj, err := ParseDigest(m.Subject.Digest)
		if err != nil {
			return errf(http.StatusBadRequest, codeManifestInvalid, "invalid subject digest")
		}
		desc := Descriptor{MediaType: mt, Digest: d.String(), Size: int64(len(body)),
			ArtifactType: m.ArtifactType, Annotations: m.Annotations}
		if desc.ArtifactType == "" && m.Config != nil {
			desc.ArtifactType = m.Config.MediaType
		}
		b, _ := json.Marshal(desc)
		if err := s.store.Put(ctx, ReferrerKey(q.name, subj, d), b, nil); err != nil {
			return err
		}
		q.w.Header().Set("OCI-Subject", subj.String())
	}
	if tag != "" {
		if err := s.store.Put(ctx, TagKey(q.name, tag), []byte(d.String()), map[string]string{"digest": d.String()}); err != nil {
			return err
		}
	}
	if err := s.store.Put(ctx, CatalogKey(q.name), nil, nil); err != nil {
		return err
	}
	s.notify(q, Event{Action: ActionPush, Repository: q.name, Tag: tag, Digest: d.String(), MediaType: mt, Size: int64(len(body))})
	h := q.w.Header()
	h.Set("Location", fmt.Sprintf("/v2/%s/manifests/%s", q.name, d))
	h.Set("Docker-Content-Digest", d.String())
	q.w.WriteHeader(http.StatusCreated)
	return nil
}

// checkReferences makes sure everything m points to is in the repository:
// the config and layers for an image, the child manifests for an index.
func (s *Server) checkReferences(ctx context.Context, name string, m *Manifest) error {
	blobs, manifests := m.Children()
	type check struct {
		desc     Descriptor
		manifest bool
	}
	var checks []check
	for _, b := range blobs {
		if !nonDistributable(b) {
			checks = append(checks, check{b, false})
		}
	}
	for _, mm := range manifests {
		checks = append(checks, check{mm, true})
	}
	errs := make([]error, len(checks))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, c := range checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			errs[i] = s.checkReference(ctx, name, c.desc, c.manifest)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) checkReference(ctx context.Context, name string, desc Descriptor, manifest bool) error {
	d, err := ParseDigest(desc.Digest)
	if err != nil {
		return errf(http.StatusBadRequest, codeManifestInvalid, "invalid digest %q in manifest", desc.Digest)
	}
	link := LayerLinkKey(name, d)
	if manifest {
		link = ManifestLinkKey(name, d)
	}
	unknown := &apiError{Status: http.StatusBadRequest, Code: codeManifestBlobUnknown,
		Message: fmt.Sprintf("%s is not in %s", d, name), Detail: map[string]string{"digest": d.String()}}
	if _, err := s.store.Stat(ctx, link); err != nil {
		if !isNotFound(err) {
			return err
		}
		if manifest {
			return unknown
		}
		// A config pushed as a manifest-less blob in another way (or a blob
		// that is a manifest) may only be linked as a manifest.
		if _, err := s.store.Stat(ctx, ManifestLinkKey(name, d)); err != nil {
			return unknown
		}
	}
	info, err := s.store.Stat(ctx, BlobKey(d))
	if isNotFound(err) {
		return unknown
	}
	if err != nil {
		return err
	}
	if desc.Size != info.Size {
		return errf(http.StatusBadRequest, codeManifestInvalid, "%s has size %d, the manifest says %d", d, info.Size, desc.Size)
	}
	return nil
}

func (s *Server) deleteManifest(q *request) error {
	ctx := q.ctx()
	if err := s.writable(ctx, q.name); err != nil {
		return err
	}
	if !IsDigest(q.ref) {
		// Deleting a tag removes only the tag.
		if !ValidTag(q.ref) {
			return errf(http.StatusBadRequest, codeManifestInvalid, "invalid tag %q", q.ref)
		}
		d, err := s.resolve(ctx, q.name, q.ref)
		if err != nil {
			return err
		}
		why, err := s.tagProtected(ctx, q.name, q.ref)
		if err != nil {
			return err
		}
		if why != "" {
			return errf(http.StatusForbidden, codeDenied, "tag %s is %s", q.ref, why)
		}
		if err := s.store.Delete(ctx, TagKey(q.name, q.ref)); err != nil {
			return err
		}
		s.notify(q, Event{Action: ActionDelete, Repository: q.name, Tag: q.ref, Digest: d.String()})
		q.w.WriteHeader(http.StatusAccepted)
		return nil
	}
	d, err := ParseDigest(q.ref)
	if err != nil {
		return errf(http.StatusBadRequest, codeDigestInvalid, "invalid digest %q", q.ref)
	}
	if _, err := s.store.Stat(ctx, ManifestLinkKey(q.name, d)); isNotFound(err) {
		return errf(http.StatusNotFound, codeManifestUnknown, "manifest %s not found in %s", d, q.name)
	} else if err != nil {
		return err
	}
	why, err := s.deleteProtected(ctx, q.name, d)
	if err != nil {
		return err
	}
	if why != "" {
		return errf(http.StatusForbidden, codeDenied, "manifest %s cannot be deleted: %s", d, why)
	}
	if err := DeleteManifest(ctx, s.store, q.name, d); err != nil {
		return err
	}
	s.notify(q, Event{Action: ActionDelete, Repository: q.name, Digest: d.String()})
	q.w.WriteHeader(http.StatusAccepted)
	return nil
}

// DeleteManifest removes manifest d from repository name: the tags that
// point to it, its referrer entry and its link. The content itself stays
// until the blob prune removes it.
func DeleteManifest(ctx context.Context, st storage.Store, name string, d Digest) error {
	tags, err := TagsOf(ctx, st, name, d)
	if err != nil {
		return err
	}
	for _, t := range tags {
		if err := st.Delete(ctx, TagKey(name, t)); err != nil {
			return err
		}
	}
	if body, err := readSmall(ctx, st, BlobKey(d)); err == nil {
		var m Manifest
		if json.Unmarshal([]byte(body), &m) == nil && m.Subject != nil {
			if subj, err := ParseDigest(m.Subject.Digest); err == nil {
				if err := st.Delete(ctx, ReferrerKey(name, subj, d)); err != nil {
					return err
				}
			}
		}
	}
	return st.Delete(ctx, ManifestLinkKey(name, d))
}

func readSmall(ctx context.Context, st storage.Store, key string) (string, error) {
	rc, err := st.Open(ctx, key, 0, -1)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	var buf bytes.Buffer
	_, err = io.Copy(&buf, io.LimitReader(rc, 4<<20))
	return buf.String(), err
}
