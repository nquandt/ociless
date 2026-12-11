package registry

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/nquandt/ociless/auth"
	"github.com/nquandt/ociless/storage"
)

// inRepo reports whether blob d may be read through repository name: it was
// pushed to or mounted into name, or it is one of name's manifests.
func (s *Server) inRepo(ctx context.Context, name string, d Digest) (bool, error) {
	_, err := s.store.Stat(ctx, LayerLinkKey(name, d))
	if err == nil {
		return true, nil
	}
	if !isNotFound(err) {
		return false, err
	}
	_, err = s.store.Stat(ctx, ManifestLinkKey(name, d))
	if isNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func (s *Server) getBlob(q *request) error {
	ctx := q.ctx()
	d, err := ParseDigest(q.ref)
	if err != nil {
		return errf(http.StatusBadRequest, codeDigestInvalid, "invalid digest %q", q.ref)
	}
	unknown := errf(http.StatusNotFound, codeBlobUnknown, "blob %s not found in %s", d, q.name)
	if rule, urepo := s.cacheRule(q.name); rule != nil {
		if err := s.fillBlob(ctx, rule, urepo, q.name, d); err != nil {
			return err
		}
	}
	ok, err := s.inRepo(ctx, q.name, d)
	if err != nil {
		return err
	}
	if !ok {
		return unknown
	}
	info, err := s.store.Stat(ctx, BlobKey(d))
	if isNotFound(err) {
		return unknown
	}
	if err != nil {
		return err
	}
	h := q.w.Header()
	h.Set("Docker-Content-Digest", d.String())
	h.Set("ETag", `"`+d.String()+`"`)
	h.Set("Accept-Ranges", "bytes")
	h.Set("Cache-Control", "max-age=31536000, immutable")
	h.Set("Content-Type", "application/octet-stream")
	if q.r.Method == http.MethodHead {
		h.Set("Content-Length", fmt.Sprint(info.Size))
		q.w.WriteHeader(http.StatusOK)
		return nil
	}
	// Blob storage does not serve suffix ranges ("bytes=-500"); stream those.
	suffix := strings.HasPrefix(strings.TrimSpace(q.r.Header.Get("Range")), "bytes=-")
	if s.cfg.BlobReads == ReadsRedirect && info.Size > 0 && !suffix {
		u, err := s.store.SignedURL(ctx, BlobKey(d), s.cfg.RedirectTTL)
		if err != nil {
			s.log.Warn("signing blob URL failed; streaming instead", "err", err)
		} else if u != "" {
			h.Set("Location", u)
			h.Set("Cache-Control", "no-store") // the redirect expires; the content does not
			q.w.WriteHeader(http.StatusTemporaryRedirect)
			return nil
		}
	}
	off, n, partial, err := parseRange(q.r.Header.Get("Range"), info.Size)
	if err != nil {
		h.Set("Content-Range", fmt.Sprintf("bytes */%d", info.Size))
		return errf(http.StatusRequestedRangeNotSatisfiable, codeBlobUnknown, "%v", err)
	}
	rc, err := s.store.Open(ctx, BlobKey(d), off, n)
	if err != nil {
		return err
	}
	defer rc.Close()
	h.Set("Content-Length", fmt.Sprint(n))
	if partial {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", off, off+n-1, info.Size))
		q.w.WriteHeader(http.StatusPartialContent)
	} else {
		q.w.WriteHeader(http.StatusOK)
	}
	_, _ = io.Copy(q.w, rc)
	return nil
}

// parseRange handles a single "bytes=a-b", "bytes=a-" or "bytes=-n" range.
func parseRange(h string, size int64) (off, n int64, partial bool, err error) {
	if h == "" {
		return 0, size, false, nil
	}
	spec, ok := strings.CutPrefix(h, "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return 0, size, false, nil // ignore what we do not support
	}
	a, b, _ := strings.Cut(spec, "-")
	switch {
	case a == "":
		k, e := strconv.ParseInt(b, 10, 64)
		if e != nil || k <= 0 {
			return 0, 0, false, errors.New("invalid range")
		}
		k = min(k, size)
		return size - k, k, true, nil
	default:
		start, e := strconv.ParseInt(a, 10, 64)
		if e != nil || start < 0 || start >= size {
			return 0, 0, false, errors.New("range not satisfiable")
		}
		end := size - 1
		if b != "" {
			if end, e = strconv.ParseInt(b, 10, 64); e != nil || end < start {
				return 0, 0, false, errors.New("invalid range")
			}
			end = min(end, size-1)
		}
		return start, end - start + 1, true, nil
	}
}

func (s *Server) deleteBlob(q *request) error {
	if err := s.writable(q.ctx(), q.name); err != nil {
		return err
	}
	d, err := ParseDigest(q.ref)
	if err != nil {
		return errf(http.StatusBadRequest, codeDigestInvalid, "invalid digest %q", q.ref)
	}
	if _, err := s.store.Stat(q.ctx(), LayerLinkKey(q.name, d)); isNotFound(err) {
		return errf(http.StatusNotFound, codeBlobUnknown, "blob %s not found in %s", d, q.name)
	} else if err != nil {
		return err
	}
	// Unlink only: the content goes when the prune finds nothing uses it.
	if err := s.store.Delete(q.ctx(), LayerLinkKey(q.name, d)); err != nil {
		return err
	}
	q.w.WriteHeader(http.StatusAccepted)
	return nil
}

// Upload state kept with each upload.
const (
	stateRepo = "repo"
	stateHash = "sha256state"
)

func newHash(state string) (hash.Hash, error) {
	h := sha256.New()
	if state == "" {
		return h, nil
	}
	b, err := base64.StdEncoding.DecodeString(state)
	if err != nil {
		return nil, err
	}
	if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(b); err != nil {
		return nil, err
	}
	return h, nil
}

func hashState(h hash.Hash) string {
	b, _ := h.(encoding.BinaryMarshaler).MarshalBinary()
	return base64.StdEncoding.EncodeToString(b)
}

func newUploadID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) uploadLocation(q *request, id string) string {
	return fmt.Sprintf("/v2/%s/blobs/uploads/%s", q.name, id)
}

func (s *Server) startUpload(q *request) error {
	if err := s.writable(q.ctx(), q.name); err != nil {
		return err
	}
	ctx := q.ctx()
	if q.ref != "" {
		return errf(http.StatusMethodNotAllowed, codeUnsupported, "POST starts an upload at /v2/<name>/blobs/uploads/")
	}
	qs := q.r.URL.Query()

	// Cross-repository mount: link a blob the caller can already pull.
	if mount := qs.Get("mount"); mount != "" {
		if d, err := ParseDigest(mount); err == nil {
			if from := qs.Get("from"); from != "" && ValidName(from) && q.id.Allowed(from, auth.Pull) {
				if ok, _ := s.inRepo(ctx, from, d); ok {
					if _, err := s.store.Stat(ctx, BlobKey(d)); err == nil {
						if err := s.store.Put(ctx, LayerLinkKey(q.name, d), nil, nil); err != nil {
							return err
						}
						return s.blobCreated(q, d)
					}
				}
			}
		}
		// Not mountable: fall through to a normal upload, as the spec says.
	}

	// Monolithic upload in one POST.
	if dg := qs.Get("digest"); dg != "" {
		d, err := ParseDigest(dg)
		if err != nil {
			return errf(http.StatusBadRequest, codeDigestInvalid, "invalid digest %q", dg)
		}
		if err := s.writeBlob(ctx, q.name, d, q.r.Body); err != nil {
			return err
		}
		return s.blobCreated(q, d)
	}

	id := newUploadID()
	if err := s.store.CreateUpload(ctx, id, map[string]string{stateRepo: q.name, stateHash: hashState(sha256.New())}); err != nil {
		return err
	}
	h := q.w.Header()
	h.Set("Location", s.uploadLocation(q, id))
	h.Set("Docker-Upload-UUID", id)
	h.Set("Range", "0-0")
	h.Set("Content-Length", "0")
	q.w.WriteHeader(http.StatusAccepted)
	return nil
}

func (s *Server) blobCreated(q *request, d Digest) error {
	h := q.w.Header()
	h.Set("Location", fmt.Sprintf("/v2/%s/blobs/%s", q.name, d))
	h.Set("Docker-Content-Digest", d.String())
	h.Set("Content-Length", "0")
	q.w.WriteHeader(http.StatusCreated)
	return nil
}

// writeBlob stores r as blob d, verifying the digest while streaming, and
// links it into name. If the content already exists it is only verified.
func (s *Server) writeBlob(ctx context.Context, name string, d Digest, r io.Reader) error {
	h := NewHash(d.Algo)
	verify := func(int64) error {
		if got := hex.EncodeToString(h.Sum(nil)); got != d.Hex {
			return errf(http.StatusBadRequest, codeDigestInvalid, "content digest is %s:%s, not %s", d.Algo, got, d)
		}
		return nil
	}
	if _, err := s.store.Stat(ctx, BlobKey(d)); err == nil {
		// Deduplicated: the content is there; check the caller has it too.
		if _, err := io.Copy(h, r); err != nil {
			return err
		}
		if err := verify(0); err != nil {
			return err
		}
	} else if !isNotFound(err) {
		return err
	} else if _, err := s.store.PutVerified(ctx, BlobKey(d), io.TeeReader(r, h), nil, verify); err != nil {
		return err
	}
	return s.store.Put(ctx, LayerLinkKey(name, d), nil, nil)
}

// loadUpload reads upload q.ref and checks it belongs to q.name.
func (s *Server) loadUpload(q *request) (storage.Upload, error) {
	u, err := s.store.StatUpload(q.ctx(), q.ref)
	if isNotFound(err) || (err == nil && u.State[stateRepo] != q.name) {
		return storage.Upload{}, errf(http.StatusNotFound, codeBlobUploadUnknown, "upload %s not found", q.ref)
	}
	return u, err
}

// appendBody appends the request body to u, checking Content-Range.
func (s *Server) appendBody(q *request, u storage.Upload) (storage.Upload, error) {
	if cr := q.r.Header.Get("Content-Range"); cr != "" {
		cr = strings.TrimPrefix(cr, "bytes ")
		start, _, _ := strings.Cut(cr, "-")
		if n, err := strconv.ParseInt(start, 10, 64); err != nil || n != u.Size {
			q.w.Header().Set("Location", s.uploadLocation(q, u.ID))
			q.w.Header().Set("Range", rangeHeader(u.Size))
			return u, errf(http.StatusRequestedRangeNotSatisfiable, codeBlobUploadInvalid,
				"chunk starts at %s, the upload is at %d", start, u.Size)
		}
	}
	h, err := newHash(u.State[stateHash])
	if err != nil {
		return u, errf(http.StatusInternalServerError, codeBlobUploadInvalid, "corrupt upload state")
	}
	nu, err := s.store.AppendUpload(q.ctx(), u, io.TeeReader(q.r.Body, h), func() map[string]string {
		return map[string]string{stateRepo: q.name, stateHash: hashState(h)}
	})
	if errors.Is(err, storage.ErrConflict) {
		return u, errf(http.StatusConflict, codeBlobUploadInvalid, "the upload changed during this request; resume it")
	}
	return nu, err
}

func rangeHeader(size int64) string {
	if size == 0 {
		return "0-0"
	}
	return fmt.Sprintf("0-%d", size-1)
}

func (s *Server) patchUpload(q *request) error {
	u, err := s.loadUpload(q)
	if err != nil {
		return err
	}
	if u, err = s.appendBody(q, u); err != nil {
		return err
	}
	h := q.w.Header()
	h.Set("Location", s.uploadLocation(q, u.ID))
	h.Set("Docker-Upload-UUID", u.ID)
	h.Set("Range", rangeHeader(u.Size))
	h.Set("Content-Length", "0")
	q.w.WriteHeader(http.StatusAccepted)
	return nil
}

func (s *Server) putUpload(q *request) error {
	ctx := q.ctx()
	d, err := ParseDigest(q.r.URL.Query().Get("digest"))
	if err != nil {
		return errf(http.StatusBadRequest, codeDigestInvalid, "the digest parameter is missing or invalid")
	}
	u, err := s.loadUpload(q)
	if err != nil {
		return err
	}
	hasBody := q.r.ContentLength > 0 || (q.r.ContentLength < 0 && q.r.Body != nil && q.r.Body != http.NoBody)
	if u.Size == 0 && hasBody {
		// The whole blob is in this request (containerd and buildkit push
		// this way): stream it straight to its final key.
		if err := s.writeBlob(ctx, q.name, d, q.r.Body); err != nil {
			if ae := (*apiError)(nil); errors.As(err, &ae) && ae.Code == codeDigestInvalid {
				_ = s.store.DeleteUpload(ctx, u.ID)
			}
			return err
		}
		_ = s.store.DeleteUpload(ctx, u.ID)
		return s.blobCreated(q, d)
	}
	if hasBody {
		if u, err = s.appendBody(q, u); err != nil {
			return err
		}
	}
	got, err := s.uploadDigest(ctx, u, d.Algo)
	if err != nil {
		return err
	}
	if got != d {
		_ = s.store.DeleteUpload(ctx, u.ID)
		return errf(http.StatusBadRequest, codeDigestInvalid, "content digest is %s, not %s", got, d)
	}
	if _, err := s.store.Stat(ctx, BlobKey(d)); err == nil {
		_ = s.store.DeleteUpload(ctx, u.ID)
	} else if !isNotFound(err) {
		return err
	} else if err := s.store.CommitUpload(ctx, u.ID, BlobKey(d), nil); err != nil {
		return err
	}
	if err := s.store.Put(ctx, LayerLinkKey(q.name, d), nil, nil); err != nil {
		return err
	}
	return s.blobCreated(q, d)
}

// uploadDigest is the digest of the upload's content. The running sha256 is
// kept with the upload; another algorithm means reading the content again.
func (s *Server) uploadDigest(ctx context.Context, u storage.Upload, algo string) (Digest, error) {
	if algo == "sha256" {
		h, err := newHash(u.State[stateHash])
		if err != nil {
			return Digest{}, errf(http.StatusInternalServerError, codeBlobUploadInvalid, "corrupt upload state")
		}
		return Digest{Algo: algo, Hex: hex.EncodeToString(h.Sum(nil))}, nil
	}
	rc, err := s.store.OpenUpload(ctx, u.ID)
	if err != nil {
		return Digest{}, err
	}
	defer rc.Close()
	h := NewHash(algo)
	if _, err := io.Copy(h, rc); err != nil {
		return Digest{}, err
	}
	return Digest{Algo: algo, Hex: hex.EncodeToString(h.Sum(nil))}, nil
}

func (s *Server) getUpload(q *request) error {
	u, err := s.loadUpload(q)
	if err != nil {
		return err
	}
	h := q.w.Header()
	h.Set("Location", s.uploadLocation(q, u.ID))
	h.Set("Docker-Upload-UUID", u.ID)
	h.Set("Range", rangeHeader(u.Size))
	h.Set("Content-Length", "0")
	q.w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) deleteUpload(q *request) error {
	u, err := s.loadUpload(q)
	if err != nil {
		return err
	}
	if err := s.store.DeleteUpload(q.ctx(), u.ID); err != nil {
		return err
	}
	q.w.WriteHeader(http.StatusNoContent)
	return nil
}
