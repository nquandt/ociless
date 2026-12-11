// Package registry serves the OCI distribution API on top of a storage.Store.
//
// The registry keeps no state of its own: every request reads and writes the
// store, so any number of replicas (or none, between requests) can serve it.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/nquandt/ociless/auth"
	"github.com/nquandt/ociless/storage"
)

// Blob read modes.
const (
	// ReadsRedirect answers blob GETs with a 307 to a short-lived signed
	// storage URL: the bytes go straight from storage to the client.
	ReadsRedirect = "redirect"
	// ReadsProxy streams blob bytes through the registry.
	ReadsProxy = "proxy"
)

// Config configures a Server.
type Config struct {
	Store storage.Store
	Auth  *auth.Authorizer
	// BlobReads is ReadsRedirect or ReadsProxy (default: redirect when the
	// store can sign URLs).
	BlobReads string
	// RedirectTTL is the lifetime of signed blob URLs (default 10m).
	RedirectTTL time.Duration
	// PublicURL is the registry's external base URL, used for the token
	// realm. Empty: taken from each request (Host, X-Forwarded-Proto).
	PublicURL string
	// MaxManifestSize caps manifest bodies (default 4 MiB).
	MaxManifestSize int64
	// ReadOnly refuses every write (a replica reading a copy of the storage).
	ReadOnly bool
	// ImmutableTags are tag patterns (path.Match syntax, such as "v*") that
	// can be created but never moved or deleted.
	ImmutableTags []string
	// Notify receives push, delete and pull events (webhooks). It must not
	// block.
	Notify func(Event)
	// Cache makes repository prefixes pull-through caches of other
	// registries.
	Cache []CacheRule
	// ImportPrivate lets imports reach private and loopback addresses
	// (local runs and tests; off in production).
	ImportPrivate bool
	// UI serves the web UI under /ui/ (nil: no UI).
	UI      http.Handler
	Logger  *slog.Logger
	Version string
}

// Server is the registry HTTP handler.
type Server struct {
	flight flight
	cfg    Config
	store  storage.Store
	auth   *auth.Authorizer
	log    *slog.Logger
}

// New creates a Server.
func New(cfg Config) (*Server, error) {
	if cfg.RedirectTTL <= 0 {
		cfg.RedirectTTL = 10 * time.Minute
	}
	if cfg.MaxManifestSize <= 0 {
		cfg.MaxManifestSize = 4 << 20
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.BlobReads == "" {
		cfg.BlobReads = ReadsRedirect
	}
	s := &Server{cfg: cfg, store: cfg.Store, auth: cfg.Auth, log: cfg.Logger}
	if err := s.initCache(); err != nil {
		return nil, err
	}
	return s, nil
}

// Error codes of the distribution spec.
const (
	codeBlobUnknown         = "BLOB_UNKNOWN"
	codeBlobUploadInvalid   = "BLOB_UPLOAD_INVALID"
	codeBlobUploadUnknown   = "BLOB_UPLOAD_UNKNOWN"
	codeDigestInvalid       = "DIGEST_INVALID"
	codeManifestBlobUnknown = "MANIFEST_BLOB_UNKNOWN"
	codeManifestInvalid     = "MANIFEST_INVALID"
	codeManifestUnknown     = "MANIFEST_UNKNOWN"
	codeNameInvalid         = "NAME_INVALID"
	codeNameUnknown         = "NAME_UNKNOWN"
	codeSizeInvalid         = "SIZE_INVALID"
	codeUnauthorized        = "UNAUTHORIZED"
	codeDenied              = "DENIED"
	codeUnsupported         = "UNSUPPORTED"
	codeTooManyRequests     = "TOOMANYREQUESTS"
)

type apiError struct {
	Status  int
	Code    string
	Message string
	Detail  any
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

func errf(status int, code, format string, args ...any) *apiError {
	return &apiError{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

// request is the parsed route.
type request struct {
	w      http.ResponseWriter
	r      *http.Request
	id     *auth.Identity
	name   string
	kind   string // base, catalog, manifest, blob, upload, tags, referrers
	ref    string
	status int
}

func (q *request) ctx() context.Context { return q.r.Context() }

// statusWriter records the status for the access log.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// ServeHTTP routes a request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	sw := &statusWriter{ResponseWriter: w}
	q := &request{w: sw, r: r}
	var err error
	path := r.URL.Path
	switch {
	case path == "/healthz":
		writeJSON(sw, http.StatusOK, map[string]string{"status": "ok"})
	case path == "/readyz":
		err = s.ready(q)
	case path == "/token" || path == "/v2/token":
		err = s.token(q)
	case path == "/" && s.cfg.UI != nil && strings.Contains(r.Header.Get("Accept"), "text/html"):
		http.Redirect(sw, r, "/ui/", http.StatusFound)
	case path == "/":
		writeJSON(sw, http.StatusOK, map[string]string{"service": "ociless", "version": s.cfg.Version, "api": "/v2/"})
	case s.cfg.UI != nil && path == "/ui":
		http.Redirect(sw, r, "/ui/", http.StatusMovedPermanently)
	case s.cfg.UI != nil && strings.HasPrefix(path, "/ui/"):
		s.cfg.UI.ServeHTTP(sw, r)
		return
	case path == "/v2" || path == "/v2/":
		q.kind = "base"
		err = s.base(q)
	case path == "/v2/_catalog":
		q.kind = "catalog"
		err = s.catalog(q)
	case strings.HasPrefix(path, "/v2/"):
		err = s.route(q, strings.TrimPrefix(path, "/v2/"))
	case strings.HasPrefix(path, apiPrefix):
		err = s.api(q, strings.TrimPrefix(path, apiPrefix))
	default:
		err = errf(http.StatusNotFound, codeUnsupported, "not found")
	}
	if err != nil {
		s.writeError(q, err)
	}
	if path == "/healthz" || path == "/readyz" {
		return
	}
	sub := ""
	if q.id != nil {
		sub = q.id.Subject
	}
	lvl := slog.LevelInfo
	if sw.status >= 500 {
		lvl = slog.LevelError
	}
	s.log.Log(r.Context(), lvl, "request", "method", r.Method, "path", path, "status", sw.status,
		"bytes", sw.bytes, "ms", time.Since(start).Milliseconds(), "sub", sub)
}

func (s *Server) ready(q *request) error {
	ctx, cancel := context.WithTimeout(q.ctx(), 5*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		return errf(http.StatusServiceUnavailable, codeUnsupported, "storage not reachable: %v", err)
	}
	writeJSON(q.w, http.StatusOK, map[string]string{"status": "ready"})
	return nil
}

// route parses /v2/<name>/<kind>/<ref>. Names contain slashes, so the kind is
// found from the right.
func (s *Server) route(q *request, rest string) error {
	seg := strings.Split(rest, "/")
	n := len(seg)
	switch {
	case n >= 4 && seg[n-3] == "blobs" && seg[n-2] == "uploads":
		q.kind, q.name, q.ref = "upload", strings.Join(seg[:n-3], "/"), seg[n-1]
	case n >= 3 && seg[n-2] == "blobs" && seg[n-1] == "uploads":
		q.kind, q.name = "upload", strings.Join(seg[:n-2], "/")
	case n >= 3 && seg[n-2] == "manifests":
		q.kind, q.name, q.ref = "manifest", strings.Join(seg[:n-2], "/"), seg[n-1]
	case n >= 3 && seg[n-2] == "blobs":
		q.kind, q.name, q.ref = "blob", strings.Join(seg[:n-2], "/"), seg[n-1]
	case n >= 3 && seg[n-2] == "tags" && seg[n-1] == "list":
		q.kind, q.name = "tags", strings.Join(seg[:n-2], "/")
	case n >= 3 && seg[n-2] == "referrers":
		q.kind, q.name, q.ref = "referrers", strings.Join(seg[:n-2], "/"), seg[n-1]
	default:
		return errf(http.StatusNotFound, codeUnsupported, "unknown endpoint")
	}
	if !ValidName(q.name) {
		return errf(http.StatusBadRequest, codeNameInvalid, "invalid repository name %q", q.name)
	}
	m := q.r.Method
	if s.cfg.ReadOnly && m != http.MethodGet && m != http.MethodHead {
		return errReadOnly()
	}
	if rule, _ := s.cacheRule(q.name); rule != nil && m != http.MethodGet && m != http.MethodHead && m != http.MethodDelete {
		return errf(http.StatusForbidden, codeDenied, "%s is a pull-through cache of %s; push elsewhere", rule.Prefix, rule.Upstream)
	}
	switch q.kind {
	case "manifest":
		switch m {
		case http.MethodGet, http.MethodHead:
			return s.withAccess(q, auth.Pull, s.getManifest)
		case http.MethodPut:
			return s.withAccess(q, auth.Push, s.putManifest)
		case http.MethodDelete:
			return s.withAccess(q, auth.Delete, s.deleteManifest)
		}
	case "blob":
		switch m {
		case http.MethodGet, http.MethodHead:
			return s.withAccess(q, auth.Pull, s.getBlob)
		case http.MethodDelete:
			return s.withAccess(q, auth.Delete, s.deleteBlob)
		}
	case "upload":
		switch m {
		case http.MethodPost:
			return s.withAccess(q, auth.Push, s.startUpload)
		case http.MethodPatch:
			return s.withAccess(q, auth.Push, s.patchUpload)
		case http.MethodPut:
			return s.withAccess(q, auth.Push, s.putUpload)
		case http.MethodGet:
			return s.withAccess(q, auth.Push, s.getUpload)
		case http.MethodDelete:
			return s.withAccess(q, auth.Push, s.deleteUpload)
		}
	case "tags":
		if m == http.MethodGet || m == http.MethodHead {
			return s.withAccess(q, auth.Pull, s.listTags)
		}
	case "referrers":
		if m == http.MethodGet || m == http.MethodHead {
			return s.withAccess(q, auth.Pull, s.referrers)
		}
	}
	return errf(http.StatusMethodNotAllowed, codeUnsupported, "method %s not allowed here", m)
}

// identify sets q.id from the request's credentials.
func (s *Server) identify(q *request) error {
	if q.id != nil {
		return nil
	}
	id, err := s.auth.Identify(q.r)
	if err != nil {
		return &apiError{Status: http.StatusUnauthorized, Code: codeUnauthorized, Message: "invalid or expired credentials"}
	}
	q.id = id
	return nil
}

// withAccess runs h when the caller may do action on q.name. Otherwise it
// answers with the challenge a client needs to get a token for the scope.
func (s *Server) withAccess(q *request, action string, h func(*request) error) error {
	if err := s.identify(q); err != nil {
		return s.challenge(q, err, action)
	}
	if q.id.Allowed(q.name, action) {
		return h(q)
	}
	// Anonymous callers and bearer tokens without this scope get a 401, so
	// the client fetches (another) token. Static tokens that lack the access
	// get a 403.
	if q.id.Anonymous() || (q.id.Bearer && q.id.Could(q.name, action)) {
		return s.challenge(q, nil, action)
	}
	return errf(http.StatusForbidden, codeDenied, "%s may not %s %s", q.id.Subject, action, q.name)
}

func (s *Server) realm(r *http.Request) string {
	if s.cfg.PublicURL != "" {
		return strings.TrimSuffix(s.cfg.PublicURL, "/") + "/token"
	}
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	if p := r.Header.Get("X-Forwarded-Proto"); p != "" {
		proto = strings.TrimSpace(strings.Split(p, ",")[0])
	}
	host := r.Host
	if h := r.Header.Get("X-Forwarded-Host"); h != "" {
		host = strings.TrimSpace(strings.Split(h, ",")[0])
	}
	return proto + "://" + host + "/token"
}

func (s *Server) challenge(q *request, cause error, action string) error {
	ch := fmt.Sprintf(`Bearer realm=%q,service=%q`, s.realm(q.r), s.auth.Service())
	if q.name != "" {
		acts := action
		if action == auth.Push {
			acts = "pull,push"
		}
		ch += fmt.Sprintf(`,scope="repository:%s:%s"`, q.name, acts)
		if cause == nil && q.id != nil && !q.id.Anonymous() {
			ch += `,error="insufficient_scope"`
		}
	} else if q.kind == "catalog" {
		ch += `,scope="registry:catalog:*"`
	}
	q.w.Header().Set("WWW-Authenticate", ch)
	msg := "authentication required"
	if cause != nil {
		msg = cause.(*apiError).Message
	}
	return &apiError{Status: http.StatusUnauthorized, Code: codeUnauthorized, Message: msg}
}

func (s *Server) base(q *request) error {
	if err := s.identify(q); err != nil {
		return s.challenge(q, err, "")
	}
	// Answer 401 to callers without credentials unless auth is off, so
	// clients learn where the token endpoint is (anonymous pulls then use
	// an anonymous token).
	if q.id.Anonymous() && !s.auth.Open() {
		return s.challenge(q, nil, "")
	}
	q.w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	writeJSON(q.w, http.StatusOK, struct{}{})
	return nil
}

func (s *Server) writeError(q *request, err error) {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
	case errors.Is(err, context.Canceled):
		ae = errf(499, codeUnsupported, "client went away")
	default:
		s.log.Error("internal error", "method", q.r.Method, "path", q.r.URL.Path, "err", err)
		ae = errf(http.StatusInternalServerError, codeUnsupported, "internal error")
	}
	q.w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	body := map[string]any{"code": ae.Code, "message": ae.Message}
	if ae.Detail != nil {
		body["detail"] = ae.Detail
	}
	if q.r.Method == http.MethodHead {
		q.w.WriteHeader(ae.Status)
		return
	}
	writeJSON(q.w, ae.Status, map[string]any{"errors": []any{body}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", fmt.Sprint(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func isNotFound(err error) bool { return errors.Is(err, storage.ErrNotFound) }
