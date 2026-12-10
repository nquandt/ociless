package registry

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"hash"
	"regexp"
	"strings"
)

// Storage layout. Every object has one key; only tags change.
//
//	blobs/<algo>/<hex>                                layers, configs and manifests, by digest (global, deduplicated)
//	repositories/<name>/_layers/<algo>/<hex>          link: the blob was pushed to (or mounted into) <name>
//	repositories/<name>/_manifests/<algo>/<hex>       link: the manifest belongs to <name> (metadata: media type)
//	repositories/<name>/_tags/<tag>                   the digest the tag points to
//	repositories/<name>/_referrers/<algo>/<subject hex>/<algo>/<hex>
//	                                                  descriptor of a manifest whose subject is <subject>
//	catalog/<name>                                    marker: <name> has manifests
//	_uploads/<id>                                     uploads in progress (managed by the store)
//
// <algo> is sha256 (or sha512).
//
// Repository path components cannot start with "_", so the reserved
// "_layers", "_manifests", "_tags" and "_referrers" never collide with names.
const (
	BlobsPrefix   = "blobs/"
	ReposPrefix   = "repositories/"
	CatalogPrefix = "catalog/"
)

// Digest is a content digest: sha256 (the default) or sha512.
type Digest struct{ Algo, Hex string }

var errDigest = errors.New("invalid digest")

var hexLen = map[string]int{"sha256": 64, "sha512": 128}

// ParseDigest accepts "sha256:<64 hex>" and "sha512:<128 hex>" (lowercase).
func ParseDigest(s string) (Digest, error) {
	algo, h, ok := strings.Cut(s, ":")
	if !ok || hexLen[algo] == 0 || len(h) != hexLen[algo] {
		return Digest{}, errDigest
	}
	for _, c := range h {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return Digest{}, errDigest
		}
	}
	return Digest{Algo: algo, Hex: h}, nil
}

// IsDigest reports whether ref looks like a digest rather than a tag.
func IsDigest(ref string) bool { return strings.Contains(ref, ":") }

// NewHash returns a hash for algo.
func NewHash(algo string) hash.Hash {
	if algo == "sha512" {
		return sha512.New()
	}
	return sha256.New()
}

// DigestOf hashes b with sha256.
func DigestOf(b []byte) Digest { return DigestWith("sha256", b) }

// DigestWith hashes b with algo.
func DigestWith(algo string, b []byte) Digest {
	h := NewHash(algo)
	h.Write(b)
	return Digest{Algo: algo, Hex: hex.EncodeToString(h.Sum(nil))}
}

func (d Digest) String() string { return d.Algo + ":" + d.Hex }

// Path is "<algo>/<hex>", the digest as a key suffix.
func (d Digest) Path() string { return d.Algo + "/" + d.Hex }

// DigestFromPath parses "<algo>/<hex>".
func DigestFromPath(p string) (Digest, error) { return ParseDigest(strings.Replace(p, "/", ":", 1)) }

// BlobKey is where the content of d lives.
func BlobKey(d Digest) string { return BlobsPrefix + d.Path() }

// RepoPrefix is the prefix of everything that belongs to a repository.
func RepoPrefix(name string) string { return ReposPrefix + name + "/" }

// LayerLinkKey marks that blob d is in repository name.
func LayerLinkKey(name string, d Digest) string { return RepoPrefix(name) + "_layers/" + d.Path() }

// ManifestLinkKey marks that manifest d is in repository name.
func ManifestLinkKey(name string, d Digest) string {
	return RepoPrefix(name) + "_manifests/" + d.Path()
}

// TagKey holds the digest a tag points to.
func TagKey(name, tag string) string { return RepoPrefix(name) + "_tags/" + tag }

// ReferrersPrefix lists the referrers of subject in name.
func ReferrersPrefix(name string, subject Digest) string {
	return RepoPrefix(name) + "_referrers/" + subject.Path() + "/"
}

// ReferrerKey records that manifest d refers to subject.
func ReferrerKey(name string, subject, d Digest) string {
	return ReferrersPrefix(name, subject) + d.Path()
}

// CatalogKey marks that repository name exists.
func CatalogKey(name string) string { return CatalogPrefix + name }

var (
	nameRE = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
	tagRE  = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)
)

// ValidName reports whether name is a valid repository name.
func ValidName(name string) bool { return len(name) <= 255 && nameRE.MatchString(name) }

// ValidTag reports whether tag is a valid tag.
func ValidTag(tag string) bool { return tagRE.MatchString(tag) }
