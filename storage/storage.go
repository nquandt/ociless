// Package storage is the object-store interface ociless runs on.
//
// A registry needs very little from storage: whole objects addressed by key,
// a flat listing by prefix, resumable uploads, and (optionally) short-lived
// signed read URLs. Azure Blob Storage (azstore) and a local directory
// (fsstore) implement it; an S3/R2 store would implement the same methods.
package storage

import (
	"context"
	"errors"
	"io"
	"time"
)

var (
	// ErrNotFound: the key or upload does not exist.
	ErrNotFound = errors.New("not found")
	// ErrConflict: an upload changed since it was read (another request
	// appended to it). The caller should re-read it.
	ErrConflict = errors.New("conflict")
)

// Info describes one stored object.
type Info struct {
	Key      string
	Size     int64
	Modified time.Time
	// Meta holds small string metadata, keys in lower case.
	Meta map[string]string
}

// Upload is an in-progress blob upload. Data is appended to it; when it is
// complete it is moved to its content-addressed key.
type Upload struct {
	ID       string
	Size     int64
	Modified time.Time
	// State is the caller's state, stored atomically with each append
	// (ociless keeps the repository and the running SHA-256 here).
	State map[string]string
	// Version identifies this exact state for optimistic concurrency.
	Version string
}

// Store is an object store.
type Store interface {
	// Stat returns the object's size, time and metadata, or ErrNotFound.
	Stat(ctx context.Context, key string) (Info, error)
	// Open reads length bytes from offset (length < 0: to the end).
	Open(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
	// Put writes a small object in one call, replacing any object at key.
	Put(ctx context.Context, key string, data []byte, meta map[string]string) error
	// PutVerified streams r to key. The object becomes visible only if
	// verify returns nil after r is fully read; otherwise nothing changes.
	PutVerified(ctx context.Context, key string, r io.Reader, meta map[string]string, verify func(n int64) error) (int64, error)
	// Delete removes key. A missing key is not an error.
	Delete(ctx context.Context, key string) error
	// List calls fn for each object whose key starts with prefix, in key
	// order. Returning an error from fn stops the listing.
	List(ctx context.Context, prefix string, fn func(Info) error) error

	// CreateUpload starts an empty upload.
	CreateUpload(ctx context.Context, id string, state map[string]string) error
	// StatUpload returns the upload, or ErrNotFound.
	StatUpload(ctx context.Context, id string) (Upload, error)
	// AppendUpload appends r to u and stores state() with the new data, in
	// one step. It fails with ErrConflict if the upload is no longer at u.
	AppendUpload(ctx context.Context, u Upload, r io.Reader, state func() map[string]string) (Upload, error)
	// OpenUpload reads an upload's data.
	OpenUpload(ctx context.Context, id string) (io.ReadCloser, error)
	// CommitUpload moves the upload's data to key with meta, then deletes
	// the upload.
	CommitUpload(ctx context.Context, id, key string, meta map[string]string) error
	// DeleteUpload removes an upload. A missing upload is not an error.
	DeleteUpload(ctx context.Context, id string) error
	// ListUploads calls fn for each upload.
	ListUploads(ctx context.Context, fn func(Upload) error) error

	// SignedURL returns a URL that reads key without other credentials
	// until ttl passes, or "" when the store cannot sign URLs.
	SignedURL(ctx context.Context, key string, ttl time.Duration) (string, error)
	// Ping checks that the store is reachable.
	Ping(ctx context.Context) error
}
