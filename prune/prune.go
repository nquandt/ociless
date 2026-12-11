// Package prune applies retention to a registry's storage.
//
// It runs in three steps, in this order:
//
//  1. Uploads that were started but never finished and are older than the
//     upload TTL are removed.
//  2. Per repository, tag retention keeps the N newest tags (by push time) and
//     every pinned tag, and deletes the rest. Then a mark phase walks from the
//     kept tags (and every manifest younger than the grace age) through index
//     children, config and layers, and referrers (signatures, SBOMs).
//     Manifests and layer links that were not reached are removed.
//  3. A sweep deletes content (blobs/<algo>/<hex>) that no repository links to
//     any more and that is older than the grace age.
//
// The grace age protects pushes in progress: their blobs exist before the
// manifest that names them. Pin what must stay (a production tag).
package prune

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/nquandt/ociless/registry"
	"github.com/nquandt/ociless/storage"
)

// Options configure a run.
type Options struct {
	// KeepTags is the number of newest tags kept per repository; 0 keeps
	// every tag.
	KeepTags int
	// Pins are tag patterns (path.Match syntax: "prod", "v*", "release-*")
	// that are never deleted. Locked tags, manifests and repositories are
	// kept as well; pass the registry's immutable tag patterns here too.
	Pins []string
	// KeepUntagged keeps manifests that no kept tag reaches. Off by
	// default: an image whose tag moved or was deleted goes after Grace.
	KeepUntagged bool
	// Grace protects content and manifests younger than this (default 14 days).
	Grace time.Duration
	// UploadTTL is how long an unfinished upload is kept (default 24h).
	UploadTTL time.Duration
	// DryRun reports what would be deleted without deleting it.
	DryRun bool
	Logger *slog.Logger
	// Now is the clock (tests).
	Now func() time.Time
}

// Report counts what a run deleted (or, in a dry run, would delete).
type Report struct {
	Repositories   int   `json:"repositories"`
	TagsDeleted    int   `json:"tagsDeleted"`
	Manifests      int   `json:"manifestsDeleted"`
	LayerLinks     int   `json:"layerLinksDeleted"`
	Referrers      int   `json:"referrersDeleted"`
	BlobsDeleted   int   `json:"blobsDeleted"`
	BytesFreed     int64 `json:"bytesFreed"`
	BlobsKept      int   `json:"blobsKept"`
	BytesKept      int64 `json:"bytesKept"`
	UploadsDeleted int   `json:"uploadsDeleted"`
	DryRun         bool  `json:"dryRun"`
}

type tagEntry struct {
	key, name, digest string
	modified          time.Time
}

type entry struct {
	key      string
	digest   string // algo:hex
	modified time.Time
}

type repo struct {
	name      string
	tags      []tagEntry
	manifests map[string]entry   // digest -> link
	layers    map[string]entry   // digest -> link
	referrers map[string][]entry // subject digest -> referrer entries
	catalog   bool
	// Locks: a locked repository keeps everything.
	lockedRepo      bool
	lockedTags      map[string]bool
	lockedManifests map[string]bool
}

// Run prunes st.
func Run(ctx context.Context, st storage.Store, o Options) (Report, error) {
	if o.Grace <= 0 {
		o.Grace = 14 * 24 * time.Hour
	}
	if o.UploadTTL <= 0 {
		o.UploadTTL = 24 * time.Hour
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	p := &pruner{st: st, o: o, now: o.Now(), rep: Report{DryRun: o.DryRun}}
	err := p.run(ctx)
	return p.rep, err
}

type pruner struct {
	st  storage.Store
	o   Options
	now time.Time
	rep Report
}

func (p *pruner) delete(ctx context.Context, key, what string) error {
	p.o.Logger.Debug("prune", "delete", what, "key", key, "dryRun", p.o.DryRun)
	if p.o.DryRun {
		return nil
	}
	return p.st.Delete(ctx, key)
}

func (p *pruner) young(t time.Time) bool { return p.now.Sub(t) < p.o.Grace }

func (p *pruner) run(ctx context.Context) error {
	// 1. Stale uploads.
	var stale []string
	if err := p.st.ListUploads(ctx, func(u storage.Upload) error {
		if p.now.Sub(u.Modified) > p.o.UploadTTL {
			stale = append(stale, u.ID)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, id := range stale {
		if !p.o.DryRun {
			if err := p.st.DeleteUpload(ctx, id); err != nil {
				return err
			}
		}
		p.rep.UploadsDeleted++
	}

	// 2. Repositories.
	repos, err := p.load(ctx)
	if err != nil {
		return err
	}
	keep := map[string]bool{} // digests still linked somewhere
	names := make([]string, 0, len(repos))
	for n := range repos {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err := p.repo(ctx, repos[n], keep); err != nil {
			return fmt.Errorf("prune %s: %w", n, err)
		}
	}
	p.rep.Repositories = len(repos)

	// 3. Content no repository links to.
	return p.st.List(ctx, registry.BlobsPrefix, func(i storage.Info) error {
		d, err := registry.DigestFromPath(strings.TrimPrefix(i.Key, registry.BlobsPrefix))
		if err != nil || keep[d.String()] || p.young(i.Modified) {
			p.rep.BlobsKept++
			p.rep.BytesKept += i.Size
			return nil
		}
		p.rep.BlobsDeleted++
		p.rep.BytesFreed += i.Size
		return p.delete(ctx, i.Key, "blob")
	})
}

// load reads every repository's tags and links in one listing.
func (p *pruner) load(ctx context.Context) (map[string]*repo, error) {
	repos := map[string]*repo{}
	get := func(name string) *repo {
		r := repos[name]
		if r == nil {
			r = &repo{name: name, manifests: map[string]entry{}, layers: map[string]entry{}, referrers: map[string][]entry{},
				lockedTags: map[string]bool{}, lockedManifests: map[string]bool{}}
			repos[name] = r
		}
		return r
	}
	err := p.st.List(ctx, registry.ReposPrefix, func(i storage.Info) error {
		rest := strings.TrimPrefix(i.Key, registry.ReposPrefix)
		k := strings.Index(rest, "/_")
		if k < 0 {
			return nil
		}
		r := get(rest[:k])
		sub := rest[k+1:]
		switch {
		case strings.HasPrefix(sub, "_tags/"):
			t := tagEntry{key: i.Key, name: strings.TrimPrefix(sub, "_tags/"), digest: i.Meta["digest"], modified: i.Modified}
			if t.digest == "" {
				if b, err := read(ctx, p.st, i.Key); err == nil {
					t.digest = strings.TrimSpace(string(b))
				}
			}
			r.tags = append(r.tags, t)
		case strings.HasPrefix(sub, "_manifests/"):
			if d, err := registry.DigestFromPath(strings.TrimPrefix(sub, "_manifests/")); err == nil {
				r.manifests[d.String()] = entry{key: i.Key, digest: d.String(), modified: i.Modified}
			}
		case strings.HasPrefix(sub, "_layers/"):
			if d, err := registry.DigestFromPath(strings.TrimPrefix(sub, "_layers/")); err == nil {
				r.layers[d.String()] = entry{key: i.Key, digest: d.String(), modified: i.Modified}
			}
		case strings.HasPrefix(sub, "_locks/"):
			scope, target, ok := registry.ParseLockKey(strings.TrimPrefix(sub, "_locks/"))
			switch {
			case !ok:
			case scope == registry.LockRepository:
				r.lockedRepo = true
			case scope == registry.LockTag:
				r.lockedTags[target] = true
			case scope == registry.LockManifest:
				r.lockedManifests[target] = true
			}
		case strings.HasPrefix(sub, "_referrers/"):
			parts := strings.Split(strings.TrimPrefix(sub, "_referrers/"), "/")
			if len(parts) == 4 {
				subj, err1 := registry.DigestFromPath(parts[0] + "/" + parts[1])
				ref, err2 := registry.DigestFromPath(parts[2] + "/" + parts[3])
				if err1 == nil && err2 == nil {
					r.referrers[subj.String()] = append(r.referrers[subj.String()], entry{key: i.Key, digest: ref.String(), modified: i.Modified})
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = p.st.List(ctx, registry.CatalogPrefix, func(i storage.Info) error {
		get(strings.TrimPrefix(i.Key, registry.CatalogPrefix)).catalog = true
		return nil
	})
	return repos, err
}

func (p *pruner) pinned(tag string) bool {
	for _, pat := range p.o.Pins {
		if ok, _ := path.Match(pat, tag); ok {
			return true
		}
	}
	return false
}

func (p *pruner) repo(ctx context.Context, r *repo, keep map[string]bool) error {
	log := p.o.Logger.With("repo", r.name)

	// Tag retention: newest first; pins do not count against KeepTags.
	sort.Slice(r.tags, func(i, j int) bool {
		if !r.tags[i].modified.Equal(r.tags[j].modified) {
			return r.tags[i].modified.After(r.tags[j].modified)
		}
		return r.tags[i].name < r.tags[j].name
	})
	var roots []string
	kept, keptTags := 0, 0
	for _, t := range r.tags {
		pinned := p.pinned(t.name) || r.lockedRepo || r.lockedTags[t.name]
		keepIt := pinned || p.o.KeepTags <= 0 || kept < p.o.KeepTags
		if keepIt && !pinned {
			kept++
		}
		if keepIt {
			keptTags++
			if d, err := registry.ParseDigest(t.digest); err == nil {
				roots = append(roots, d.String())
			}
			continue
		}
		log.Info("prune: tag", "tag", t.name, "digest", t.digest, "dryRun", p.o.DryRun)
		p.rep.TagsDeleted++
		if err := p.delete(ctx, t.key, "tag"); err != nil {
			return err
		}
	}
	for h, m := range r.manifests {
		if p.o.KeepUntagged || p.young(m.modified) || r.lockedRepo || r.lockedManifests[h] {
			roots = append(roots, h)
		}
	}

	// Mark everything the roots reach in this repository.
	markedM := map[string]bool{}
	markedB := map[string]bool{}
	for len(roots) > 0 {
		h := roots[len(roots)-1]
		roots = roots[:len(roots)-1]
		if markedM[h] {
			continue
		}
		if _, ok := r.manifests[h]; !ok {
			continue
		}
		markedM[h] = true
		d, _ := registry.ParseDigest(h)
		body, err := read(ctx, p.st, registry.BlobKey(d))
		if err != nil {
			// Missing content: keep the link; nothing else to walk.
			log.Warn("prune: manifest content unreadable", "digest", h, "err", err)
			continue
		}
		var m registry.Manifest
		if json.Unmarshal(body, &m) != nil {
			continue
		}
		blobs, children := m.Children()
		for _, b := range blobs {
			if d, err := registry.ParseDigest(b.Digest); err == nil {
				markedB[d.String()] = true
			}
		}
		for _, c := range children {
			if d, err := registry.ParseDigest(c.Digest); err == nil {
				roots = append(roots, d.String())
			}
		}
		for _, ref := range r.referrers[h] {
			roots = append(roots, ref.digest)
		}
	}

	// Sweep the repository.
	remaining := 0
	for h, m := range r.manifests {
		if markedM[h] {
			keep[h] = true
			remaining++
			continue
		}
		log.Info("prune: manifest", "digest", h, "dryRun", p.o.DryRun)
		p.rep.Manifests++
		if err := p.delete(ctx, m.key, "manifest"); err != nil {
			return err
		}
	}
	for _, refs := range r.referrers {
		for _, ref := range refs {
			if !markedM[ref.digest] {
				p.rep.Referrers++
				if err := p.delete(ctx, ref.key, "referrer"); err != nil {
					return err
				}
			}
		}
	}
	for h, l := range r.layers {
		if markedB[h] || p.young(l.modified) {
			keep[h] = true
			remaining++
			continue
		}
		p.rep.LayerLinks++
		if err := p.delete(ctx, l.key, "layer link"); err != nil {
			return err
		}
	}
	if r.catalog && remaining == 0 && keptTags == 0 {
		log.Info("prune: repository is empty", "dryRun", p.o.DryRun)
		if err := p.delete(ctx, registry.CatalogKey(r.name), "catalog"); err != nil {
			return err
		}
	}
	return nil
}

func read(ctx context.Context, st storage.Store, key string) ([]byte, error) {
	rc, err := st.Open(ctx, key, 0, -1)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, 4<<20))
}
