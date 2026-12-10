// Package storetest is a behaviour suite every storage.Store must pass.
package storetest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/nquandt/ociless/storage"
)

// Run tests st. The store must be empty.
func Run(t *testing.T, st storage.Store) {
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func(key string, off, n int64) string {
		t.Helper()
		rc, err := st.Open(ctx, key, off, n)
		must(err)
		defer rc.Close()
		b, err := io.ReadAll(rc)
		must(err)
		return string(b)
	}

	t.Run("objects", func(t *testing.T) {
		if _, err := st.Stat(ctx, "a/missing"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("stat missing: %v", err)
		}
		if _, err := st.Open(ctx, "a/missing", 0, -1); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("open missing: %v", err)
		}
		must(st.Put(ctx, "a/b/one", []byte("0123456789"), map[string]string{"Digest": "x"}))
		must(st.Put(ctx, "a/b-c", nil, nil))
		must(st.Put(ctx, "a/b/two", []byte("2"), nil))
		info, err := st.Stat(ctx, "a/b/one")
		must(err)
		if info.Size != 10 || info.Meta["digest"] != "x" || info.Modified.IsZero() {
			t.Fatalf("stat: %+v", info)
		}
		if got := read("a/b/one", 0, -1); got != "0123456789" {
			t.Fatalf("read all: %q", got)
		}
		if got := read("a/b/one", 3, 4); got != "3456" {
			t.Fatalf("read range: %q", got)
		}
		if got := read("a/b/one", 7, -1); got != "789" {
			t.Fatalf("read tail: %q", got)
		}
		if got := read("a/b/one", 2, 0); got != "" {
			t.Fatalf("read empty: %q", got)
		}
		var keys []string
		must(st.List(ctx, "a/b", func(i storage.Info) error { keys = append(keys, i.Key); return nil }))
		if strings.Join(keys, ",") != "a/b-c,a/b/one,a/b/two" {
			t.Fatalf("list order: %v", keys)
		}
		keys = nil
		must(st.List(ctx, "a/b/", func(i storage.Info) error {
			keys = append(keys, i.Key)
			if i.Key == "a/b/one" && i.Meta["digest"] != "x" {
				t.Errorf("list meta: %v", i.Meta)
			}
			return nil
		}))
		if strings.Join(keys, ",") != "a/b/one,a/b/two" {
			t.Fatalf("list prefix: %v", keys)
		}
		must(st.Delete(ctx, "a/b/one"))
		must(st.Delete(ctx, "a/b/one"))
		if _, err := st.Stat(ctx, "a/b/one"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("deleted: %v", err)
		}
	})

	t.Run("put verified", func(t *testing.T) {
		data := bytes.Repeat([]byte("abcdefghij"), 1000)
		n, err := st.PutVerified(ctx, "v/ok", bytes.NewReader(data), map[string]string{"k": "v"}, func(n int64) error { return nil })
		must(err)
		if n != int64(len(data)) || read("v/ok", 0, -1) != string(data) {
			t.Fatal("verified write differs")
		}
		bad := errors.New("bad digest")
		if _, err := st.PutVerified(ctx, "v/bad", bytes.NewReader(data), nil, func(int64) error { return bad }); !errors.Is(err, bad) {
			t.Fatalf("verify error not returned: %v", err)
		}
		if _, err := st.Stat(ctx, "v/bad"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("failed verified write is visible: %v", err)
		}
		_, err = st.PutVerified(ctx, "v/empty", bytes.NewReader(nil), nil, func(int64) error { return nil })
		must(err)
		if info, err := st.Stat(ctx, "v/empty"); err != nil || info.Size != 0 {
			t.Fatalf("empty: %v %+v", err, info)
		}
	})

	t.Run("uploads", func(t *testing.T) {
		if _, err := st.StatUpload(ctx, "nope"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("missing upload: %v", err)
		}
		must(st.CreateUpload(ctx, "u1", map[string]string{"repo": "r", "n": "0"}))
		u, err := st.StatUpload(ctx, "u1")
		must(err)
		if u.Size != 0 || u.State["repo"] != "r" {
			t.Fatalf("new upload: %+v", u)
		}
		chunk := bytes.Repeat([]byte("x"), 2500)
		u2, err := st.AppendUpload(ctx, u, bytes.NewReader(chunk), func() map[string]string { return map[string]string{"repo": "r", "n": "1"} })
		must(err)
		if u2.Size != 2500 || u2.State["n"] != "1" {
			t.Fatalf("after append: %+v", u2)
		}
		// Appending at the old version must fail.
		if _, err := st.AppendUpload(ctx, u, bytes.NewReader([]byte("y")), func() map[string]string { return nil }); !errors.Is(err, storage.ErrConflict) {
			t.Fatalf("stale append: %v", err)
		}
		u3, err := st.AppendUpload(ctx, u2, bytes.NewReader([]byte("tail")), func() map[string]string { return map[string]string{"repo": "r", "n": "2"} })
		must(err)
		got, err := st.StatUpload(ctx, "u1")
		must(err)
		if got.Size != 2504 || got.State["n"] != "2" || got.Version != u3.Version {
			t.Fatalf("stat after appends: %+v vs %+v", got, u3)
		}
		rc, err := st.OpenUpload(ctx, "u1")
		must(err)
		b, _ := io.ReadAll(rc)
		rc.Close()
		if string(b) != string(chunk)+"tail" {
			t.Fatalf("upload content: %d bytes", len(b))
		}
		var ids []string
		must(st.ListUploads(ctx, func(u storage.Upload) error { ids = append(ids, u.ID); return nil }))
		if strings.Join(ids, ",") != "u1" {
			t.Fatalf("list uploads: %v", ids)
		}
		must(st.CommitUpload(ctx, "u1", "blobs/done", map[string]string{"mediatype": "m"}))
		if got := read("blobs/done", 0, -1); got != string(chunk)+"tail" {
			t.Fatalf("committed: %d bytes", len(got))
		}
		if info, _ := st.Stat(ctx, "blobs/done"); info.Meta["mediatype"] != "m" {
			t.Fatalf("committed meta: %v", info.Meta)
		}
		if _, err := st.StatUpload(ctx, "u1"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("committed upload still there: %v", err)
		}
		must(st.CreateUpload(ctx, "u2", nil))
		must(st.DeleteUpload(ctx, "u2"))
		must(st.DeleteUpload(ctx, "u2"))
		if _, err := st.StatUpload(ctx, "u2"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("deleted upload: %v", err)
		}
		// Uploads are not objects.
		must(st.List(ctx, "", func(i storage.Info) error {
			if strings.Contains(i.Key, "u1") || strings.Contains(i.Key, "u2") {
				t.Errorf("upload listed as object: %s", i.Key)
			}
			return nil
		}))
	})

	must(st.Ping(ctx))
}
