// Package fsstore keeps ociless objects in a local directory. It is meant for
// tests, local runs without Azurite, and single-node setups with a volume.
//
// Layout under the root:
//
//	objects/<key>         object data
//	meta/<key>.json       object metadata
//	uploads/<id>          upload data
//	uploads/<id>.json     upload state
package fsstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nquandt/ociless/storage"
)

// Store is a directory-backed storage.Store.
type Store struct {
	root string
	mu   sync.Mutex // serializes upload appends
}

var _ storage.Store = (*Store)(nil)

// New opens (and creates) a store rooted at dir.
func New(dir string) (*Store, error) {
	for _, d := range []string{"objects", "meta", "uploads", "tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			return nil, err
		}
	}
	return &Store{root: dir}, nil
}

func (s *Store) path(area, key string) (string, error) {
	if key == "" || strings.HasPrefix(key, "/") || strings.Contains(key, "..") || strings.Contains(key, "\\") {
		return "", fmt.Errorf("invalid key %q", key)
	}
	return filepath.Join(s.root, area, filepath.FromSlash(key)), nil
}

func notFound(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return storage.ErrNotFound
	}
	return err
}

// writeAtomic writes data from r to path via a temp file and rename.
func (s *Store) writeAtomic(path string, r io.Reader, check func(n int64) error) (int64, error) {
	tmp, err := os.CreateTemp(filepath.Join(s.root, "tmp"), "w-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, r)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, err
	}
	if check != nil {
		if err := check(n); err != nil {
			return n, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return n, err
	}
	return n, os.Rename(tmp.Name(), path)
}

func (s *Store) writeMeta(key string, meta map[string]string) error {
	p, err := s.path("meta", key+".json")
	if err != nil {
		return err
	}
	if len(meta) == 0 {
		err := os.Remove(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	b, _ := json.Marshal(lower(meta))
	_, err = s.writeAtomic(p, strings.NewReader(string(b)), nil)
	return err
}

func (s *Store) readMeta(key string) map[string]string {
	p, err := s.path("meta", key+".json")
	if err != nil {
		return nil
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var m map[string]string
	_ = json.Unmarshal(b, &m)
	return m
}

func lower(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[strings.ToLower(k)] = v
	}
	return out
}

func (s *Store) Stat(_ context.Context, key string) (storage.Info, error) {
	p, err := s.path("objects", key)
	if err != nil {
		return storage.Info{}, err
	}
	fi, err := os.Stat(p)
	if err != nil {
		return storage.Info{}, notFound(err)
	}
	if fi.IsDir() {
		return storage.Info{}, storage.ErrNotFound
	}
	return storage.Info{Key: key, Size: fi.Size(), Modified: fi.ModTime(), Meta: s.readMeta(key)}, nil
}

func (s *Store) Open(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	p, err := s.path("objects", key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, notFound(err)
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			f.Close()
			return nil, err
		}
	}
	if length < 0 {
		return f, nil
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(f, length), f}, nil
}

func (s *Store) Put(_ context.Context, key string, data []byte, meta map[string]string) error {
	p, err := s.path("objects", key)
	if err != nil {
		return err
	}
	if err := s.writeMeta(key, meta); err != nil {
		return err
	}
	_, err = s.writeAtomic(p, strings.NewReader(string(data)), nil)
	return err
}

func (s *Store) PutVerified(_ context.Context, key string, r io.Reader, meta map[string]string, verify func(n int64) error) (int64, error) {
	p, err := s.path("objects", key)
	if err != nil {
		return 0, err
	}
	n, err := s.writeAtomic(p, r, func(n int64) error {
		if err := verify(n); err != nil {
			return err
		}
		return s.writeMeta(key, meta)
	})
	return n, err
}

func (s *Store) Delete(_ context.Context, key string) error {
	p, err := s.path("objects", key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_ = s.writeMeta(key, nil)
	// Remove empty parent directories up to objects/.
	stop := filepath.Join(s.root, "objects")
	for d := filepath.Dir(p); d != stop && strings.HasPrefix(d, stop); d = filepath.Dir(d) {
		if os.Remove(d) != nil {
			break
		}
	}
	return nil
}

func (s *Store) List(ctx context.Context, prefix string, fn func(storage.Info) error) error {
	base := filepath.Join(s.root, "objects")
	// Walk from the deepest directory the prefix names.
	dir := base
	if i := strings.LastIndex(prefix, "/"); i >= 0 {
		dir = filepath.Join(base, filepath.FromSlash(prefix[:i]))
	}
	var keys []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(base, p)
		key := filepath.ToSlash(rel)
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := s.Stat(ctx, k)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if err := fn(info); err != nil {
			return err
		}
	}
	return nil
}

type uploadState struct {
	State   map[string]string `json:"state"`
	Version string            `json:"version"`
}

func (s *Store) uploadPaths(id string) (data, state string, err error) {
	if id == "" || strings.ContainsAny(id, "/\\.") {
		return "", "", fmt.Errorf("invalid upload id %q", id)
	}
	d := filepath.Join(s.root, "uploads", id)
	return d, d + ".json", nil
}

func newVersion() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Store) CreateUpload(_ context.Context, id string, state map[string]string) error {
	data, st, err := s.uploadPaths(id)
	if err != nil {
		return err
	}
	if err := os.WriteFile(data, nil, 0o644); err != nil {
		return err
	}
	b, _ := json.Marshal(uploadState{State: state, Version: newVersion()})
	_, err = s.writeAtomic(st, strings.NewReader(string(b)), nil)
	return err
}

func (s *Store) StatUpload(_ context.Context, id string) (storage.Upload, error) {
	data, st, err := s.uploadPaths(id)
	if err != nil {
		return storage.Upload{}, storage.ErrNotFound
	}
	b, err := os.ReadFile(st)
	if err != nil {
		return storage.Upload{}, notFound(err)
	}
	var us uploadState
	if err := json.Unmarshal(b, &us); err != nil {
		return storage.Upload{}, err
	}
	fi, err := os.Stat(data)
	if err != nil {
		return storage.Upload{}, notFound(err)
	}
	return storage.Upload{ID: id, Size: fi.Size(), Modified: fi.ModTime(), State: us.State, Version: us.Version}, nil
}

func (s *Store) AppendUpload(ctx context.Context, u storage.Upload, r io.Reader, state func() map[string]string) (storage.Upload, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.StatUpload(ctx, u.ID)
	if err != nil {
		return storage.Upload{}, err
	}
	if cur.Version != u.Version || cur.Size != u.Size {
		return storage.Upload{}, storage.ErrConflict
	}
	data, st, _ := s.uploadPaths(u.ID)
	f, err := os.OpenFile(data, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return storage.Upload{}, err
	}
	n, err := io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		// Roll back a partial append so size and state stay in step.
		_ = os.Truncate(data, u.Size)
		return storage.Upload{}, err
	}
	us := uploadState{State: state(), Version: newVersion()}
	b, _ := json.Marshal(us)
	if _, err := s.writeAtomic(st, strings.NewReader(string(b)), nil); err != nil {
		_ = os.Truncate(data, u.Size)
		return storage.Upload{}, err
	}
	return storage.Upload{ID: u.ID, Size: u.Size + n, Modified: time.Now(), State: us.State, Version: us.Version}, nil
}

func (s *Store) OpenUpload(_ context.Context, id string) (io.ReadCloser, error) {
	data, _, err := s.uploadPaths(id)
	if err != nil {
		return nil, storage.ErrNotFound
	}
	f, err := os.Open(data)
	return f, notFound(err)
}

func (s *Store) CommitUpload(_ context.Context, id, key string, meta map[string]string) error {
	data, st, err := s.uploadPaths(id)
	if err != nil {
		return err
	}
	p, err := s.path("objects", key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := s.writeMeta(key, meta); err != nil {
		return err
	}
	if err := os.Rename(data, p); err != nil {
		return notFound(err)
	}
	_ = os.Remove(st)
	return nil
}

func (s *Store) DeleteUpload(_ context.Context, id string) error {
	data, st, err := s.uploadPaths(id)
	if err != nil {
		return nil
	}
	_ = os.Remove(data)
	_ = os.Remove(st)
	return nil
}

func (s *Store) ListUploads(ctx context.Context, fn func(storage.Upload) error) error {
	entries, err := os.ReadDir(filepath.Join(s.root, "uploads"))
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".json") {
			continue
		}
		u, err := s.StatUpload(ctx, name)
		if err != nil {
			continue
		}
		if err := fn(u); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) SignedURL(context.Context, string, time.Duration) (string, error) { return "", nil }

func (s *Store) Ping(context.Context) error {
	_, err := os.Stat(filepath.Join(s.root, "objects"))
	return err
}

// Touch sets an object's modification time (tests use it to age objects).
func (s *Store) Touch(key string, t time.Time) error {
	p, err := s.path("objects", key)
	if err != nil {
		return err
	}
	return os.Chtimes(p, t, t)
}

// TouchUpload sets an upload's modification time.
func (s *Store) TouchUpload(id string, t time.Time) error {
	data, _, err := s.uploadPaths(id)
	if err != nil {
		return err
	}
	return os.Chtimes(data, t, t)
}
