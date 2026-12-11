package registry

import (
	"context"
	"encoding/json"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/nquandt/ociless/storage"
)

// Locks make content write-protected, like ACR's write-enabled=false:
//
//	repositories/<name>/_locks/repository              no push or delete in the repository
//	repositories/<name>/_locks/tags/<tag>              the tag cannot move or be deleted
//	repositories/<name>/_locks/manifests/<algo>/<hex>  the manifest cannot be deleted
//
// Prune keeps whatever a lock protects. Tags matching Config.ImmutableTags
// behave as if locked once they exist.

// Lock scopes.
const (
	LockRepository = "repository"
	LockTag        = "tag"
	LockManifest   = "manifest"
)

// Lock is a lock object's content.
type Lock struct {
	Scope  string    `json:"scope"`
	Target string    `json:"target,omitempty"` // tag or digest
	By     string    `json:"by,omitempty"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason,omitempty"`
}

// LocksPrefix lists a repository's locks.
func LocksPrefix(name string) string { return RepoPrefix(name) + "_locks/" }

// LockKey is where a lock lives. target is the tag or digest (ignored for
// the repository scope).
func LockKey(name, scope, target string) (string, error) {
	switch scope {
	case LockRepository:
		return LocksPrefix(name) + "repository", nil
	case LockTag:
		if !ValidTag(target) {
			return "", errf(http.StatusBadRequest, codeManifestInvalid, "invalid tag %q", target)
		}
		return LocksPrefix(name) + "tags/" + target, nil
	case LockManifest:
		d, err := ParseDigest(target)
		if err != nil {
			return "", errf(http.StatusBadRequest, codeDigestInvalid, "invalid digest %q", target)
		}
		return LocksPrefix(name) + "manifests/" + d.Path(), nil
	}
	return "", errf(http.StatusBadRequest, codeUnsupported, "unknown lock scope %q", scope)
}

// ParseLockKey reverses LockKey for a key under LocksPrefix (sub is the
// part after "_locks/").
func ParseLockKey(sub string) (scope, target string, ok bool) {
	switch {
	case sub == "repository":
		return LockRepository, "", true
	case strings.HasPrefix(sub, "tags/"):
		return LockTag, strings.TrimPrefix(sub, "tags/"), true
	case strings.HasPrefix(sub, "manifests/"):
		d, err := DigestFromPath(strings.TrimPrefix(sub, "manifests/"))
		return LockManifest, d.String(), err == nil
	}
	return "", "", false
}

// ListLocks returns a repository's locks.
func ListLocks(ctx context.Context, st storage.Store, name string) ([]Lock, error) {
	var out []Lock
	err := st.List(ctx, LocksPrefix(name), func(i storage.Info) error {
		scope, target, ok := ParseLockKey(strings.TrimPrefix(i.Key, LocksPrefix(name)))
		if !ok {
			return nil
		}
		l := Lock{Scope: scope, Target: target, At: i.Modified}
		if b, err := readSmall(ctx, st, i.Key); err == nil {
			_ = json.Unmarshal([]byte(b), &l)
			l.Scope, l.Target = scope, target
		}
		out = append(out, l)
		return nil
	})
	return out, err
}

// MatchAny reports whether tag matches one of the path.Match patterns.
func MatchAny(patterns []string, tag string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, tag); ok {
			return true
		}
	}
	return false
}

func (s *Server) exists(ctx context.Context, key string) (bool, error) {
	_, err := s.store.Stat(ctx, key)
	if isNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// writable fails when the registry is read-only or the repository is locked.
func (s *Server) writable(ctx context.Context, name string) error {
	if s.cfg.ReadOnly {
		return errReadOnly()
	}
	k, _ := LockKey(name, LockRepository, "")
	locked, err := s.exists(ctx, k)
	if err != nil {
		return err
	}
	if locked {
		return errf(http.StatusForbidden, codeDenied, "repository %s is locked", name)
	}
	return nil
}

func errReadOnly() error {
	return errf(http.StatusMethodNotAllowed, codeUnsupported, "this registry is read-only")
}

// tagProtected reports why a tag may not move or be deleted ("" if it may).
func (s *Server) tagProtected(ctx context.Context, name, tag string) (string, error) {
	if MatchAny(s.cfg.ImmutableTags, tag) {
		return "immutable", nil
	}
	k, _ := LockKey(name, LockTag, tag)
	locked, err := s.exists(ctx, k)
	if locked {
		return "locked", nil
	}
	return "", err
}

// deleteProtected reports why manifest d may not be deleted ("" if it may).
func (s *Server) deleteProtected(ctx context.Context, name string, d Digest) (string, error) {
	k, _ := LockKey(name, LockManifest, d.String())
	if locked, err := s.exists(ctx, k); err != nil || locked {
		return "it is locked", err
	}
	tags, err := TagsOf(ctx, s.store, name, d)
	if err != nil {
		return "", err
	}
	for _, t := range tags {
		why, err := s.tagProtected(ctx, name, t)
		if err != nil {
			return "", err
		}
		if why != "" {
			return "tag " + t + " is " + why, nil
		}
	}
	return "", nil
}

// TagsOf lists the tags of name that point to d.
func TagsOf(ctx context.Context, st storage.Store, name string, d Digest) ([]string, error) {
	var tags []string
	prefix := RepoPrefix(name) + "_tags/"
	err := st.List(ctx, prefix, func(i storage.Info) error {
		match := i.Meta["digest"] == d.String()
		if i.Meta["digest"] == "" {
			got, _ := readSmall(ctx, st, i.Key)
			match = strings.TrimSpace(got) == d.String()
		}
		if match {
			tags = append(tags, strings.TrimPrefix(i.Key, prefix))
		}
		return nil
	})
	return tags, err
}

// SetLock creates (or replaces) a lock.
func SetLock(ctx context.Context, st storage.Store, name string, l Lock) error {
	k, err := LockKey(name, l.Scope, l.Target)
	if err != nil {
		return err
	}
	if l.At.IsZero() {
		l.At = time.Now().UTC()
	}
	b, _ := json.Marshal(l)
	return st.Put(ctx, k, b, nil)
}

// RemoveLock deletes a lock; a missing lock is not an error.
func RemoveLock(ctx context.Context, st storage.Store, name, scope, target string) error {
	k, err := LockKey(name, scope, target)
	if err != nil {
		return err
	}
	if err := st.Delete(ctx, k); err != nil && !isNotFound(err) {
		return err
	}
	return nil
}
