package registry

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nquandt/ociless/auth"
	"github.com/nquandt/ociless/storage"
)

// paginate applies the n and last parameters to a sorted list and sets the
// Link header for the next page.
func paginate(q *request, all []string, path string) ([]string, error) {
	qs := q.r.URL.Query()
	if last := qs.Get("last"); last != "" {
		i := sort.SearchStrings(all, last)
		if i < len(all) && all[i] == last {
			i++
		}
		all = all[i:]
	}
	if ns := qs.Get("n"); ns != "" {
		n, err := strconv.Atoi(ns)
		if err != nil || n < 0 {
			return nil, errf(http.StatusBadRequest, codeUnsupported, "invalid n")
		}
		if n < len(all) {
			all = all[:n]
			if n > 0 {
				q.w.Header().Set("Link", fmt.Sprintf(`<%s?n=%d&last=%s>; rel="next"`, path, n, url.QueryEscape(all[n-1])))
			}
		}
	}
	if all == nil {
		all = []string{}
	}
	return all, nil
}

func (s *Server) listTags(q *request) error {
	ctx := q.ctx()
	prefix := RepoPrefix(q.name) + "_tags/"
	var tags []string
	if err := s.store.List(ctx, prefix, func(i storage.Info) error {
		tags = append(tags, strings.TrimPrefix(i.Key, prefix))
		return nil
	}); err != nil {
		return err
	}
	if len(tags) == 0 {
		if _, err := s.store.Stat(ctx, CatalogKey(q.name)); isNotFound(err) {
			return errf(http.StatusNotFound, codeNameUnknown, "repository %s not found", q.name)
		} else if err != nil {
			return err
		}
	}
	sort.Strings(tags)
	page, err := paginate(q, tags, "/v2/"+q.name+"/tags/list")
	if err != nil {
		return err
	}
	writeJSON(q.w, http.StatusOK, map[string]any{"name": q.name, "tags": page})
	return nil
}

func (s *Server) catalog(q *request) error {
	if err := s.identify(q); err != nil {
		return s.challenge(q, err, "")
	}
	if q.id.Anonymous() && !s.auth.Open() && !s.auth.HasPublic() {
		return s.challenge(q, nil, "")
	}
	var names []string
	if err := s.store.List(q.ctx(), CatalogPrefix, func(i storage.Info) error {
		name := strings.TrimPrefix(i.Key, CatalogPrefix)
		if q.id.Could(name, auth.Pull) {
			names = append(names, name)
		}
		return nil
	}); err != nil {
		return err
	}
	sort.Strings(names)
	page, err := paginate(q, names, "/v2/_catalog")
	if err != nil {
		return err
	}
	writeJSON(q.w, http.StatusOK, map[string]any{"repositories": page})
	return nil
}

func (s *Server) referrers(q *request) error {
	ctx := q.ctx()
	subj, err := ParseDigest(q.ref)
	if err != nil {
		return errf(http.StatusBadRequest, codeDigestInvalid, "invalid digest %q", q.ref)
	}
	filter := q.r.URL.Query().Get("artifactType")
	out := []Descriptor{}
	err = s.store.List(ctx, ReferrersPrefix(q.name, subj), func(i storage.Info) error {
		body, err := readSmall(ctx, s.store, i.Key)
		if err != nil {
			return nil // deleted while listing
		}
		var d Descriptor
		if json.Unmarshal([]byte(body), &d) != nil {
			return nil
		}
		if filter == "" || d.ArtifactType == filter {
			out = append(out, d)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if filter != "" {
		q.w.Header().Set("OCI-Filters-Applied", "artifactType")
	}
	b, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": MediaTypeOCIIndex, "manifests": out})
	q.w.Header().Set("Content-Type", MediaTypeOCIIndex)
	q.w.Header().Set("Content-Length", fmt.Sprint(len(b)))
	q.w.WriteHeader(http.StatusOK)
	if q.r.Method != http.MethodHead {
		_, _ = q.w.Write(b)
	}
	return nil
}

// token is the Docker registry token endpoint: GET /token?service=..&scope=..
// with optional Basic credentials. It always answers with a token; the token
// holds only the part of the scope the caller is allowed (possibly nothing).
// OAuth2 password grants (POST, used by some clients) are accepted too.
func (s *Server) token(q *request) error {
	r := q.r
	var id *auth.Identity
	var err error
	var scopes []string
	switch r.Method {
	case http.MethodGet:
		id, err = s.auth.Identify(r)
		scopes = r.URL.Query()["scope"]
	case http.MethodPost:
		if err := r.ParseForm(); err != nil {
			return errf(http.StatusBadRequest, codeUnsupported, "invalid form")
		}
		scopes = r.PostForm["scope"]
		switch r.PostForm.Get("grant_type") {
		case "password":
			id, err = s.auth.Password(r.Context(), r.PostForm.Get("password"))
		case "refresh_token":
			id, err = s.auth.Password(r.Context(), r.PostForm.Get("refresh_token"))
		default:
			id, err = s.auth.Identify(r)
		}
	default:
		return errf(http.StatusMethodNotAllowed, codeUnsupported, "use GET or POST")
	}
	if err != nil {
		q.w.Header().Set("WWW-Authenticate", `Basic realm="ociless"`)
		return errf(http.StatusUnauthorized, codeUnauthorized, "invalid credentials")
	}
	q.id = id
	var ttl time.Duration
	if v := r.URL.Query().Get("expires_in"); v != "" {
		if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
			ttl = time.Duration(secs) * time.Second
		}
	}
	granted := id.Narrow(auth.ParseScopes(scopes))
	tok, exp := s.auth.Mint(id, granted, ttl)
	resp := map[string]any{
		"token":        tok,
		"access_token": tok,
		"expires_in":   int(time.Until(exp).Seconds()),
		"issued_at":    time.Now().UTC().Format(time.RFC3339),
		"scope":        formatScopes(granted),
	}
	if r.Method == http.MethodPost && r.PostForm.Get("grant_type") == "password" && !id.Anonymous() {
		// Lets OAuth2 clients refresh without resending the password.
		resp["refresh_token"] = tok
	}
	writeJSON(q.w, http.StatusOK, resp)
	return nil
}

func formatScopes(gs []auth.Grant) string {
	var parts []string
	for _, g := range gs {
		if len(g.Actions) > 0 {
			parts = append(parts, g.Type+":"+g.Name+":"+strings.Join(g.Actions, ","))
		}
	}
	return strings.Join(parts, " ")
}
