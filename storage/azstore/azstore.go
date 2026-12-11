// Package azstore keeps ociless objects in one Azure Blob Storage container.
//
// Objects are block blobs. Large writes are staged as blocks while they are
// hashed and committed only when the digest checks out, so a bad upload never
// becomes visible. Uploads in progress are block blobs under _uploads/; each
// append stages new blocks and commits them together with the running hash
// state in the blob's metadata, guarded by the blob's ETag.
//
// Auth: an account key (Azurite, or accounts that allow shared keys) or an
// Entra credential (managed identity in Azure, `az login` on a laptop). Signed
// read URLs are service SAS with a key and user delegation SAS without one.
package azstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/streaming"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/sas"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/service"

	"github.com/nquandt/ociless/storage"
)

// Config selects the account and container.
type Config struct {
	Account string // storage account name
	Key     string // account key; empty: use Entra (managed identity / az login)
	// Endpoint is the blob service URL, default https://<account>.blob.core.windows.net/
	Endpoint string
	// ConnectionString, when set, replaces Account, Key and Endpoint.
	ConnectionString string
	Container        string // blob container, created if missing
	// Prefix is prepended to every key, so several registries can share
	// one container ("" or ending in "/").
	Prefix string
	// PublicEndpoint replaces Endpoint in signed URLs handed to clients,
	// e.g. http://localhost:10000/devstoreaccount1 for Azurite in Compose.
	PublicEndpoint string
	// BlockSize is the staged block size (default 4 MiB).
	BlockSize int
	// Parallel is the number of blocks staged at once per stream (default 4).
	Parallel int
	// ReadOnly skips creating the container (a replica reading a
	// geo-secondary endpoint or a replicated account).
	ReadOnly bool
	// DeferInit makes New do no network I/O: the caller runs Init (and
	// Warm) itself, e.g. in the background so a cold start can begin
	// serving before the managed-identity token and the container check
	// come back.
	DeferInit bool
}

// Store is an Azure Blob storage.Store.
type Store struct {
	cfg      Config
	svc      *service.Client
	ctr      *container.Client
	endpoint string
	shared   bool // the client signs with an account key
	key      *service.SharedKeyCredential

	udcMu  sync.Mutex
	udc    *service.UserDelegationCredential
	udcExp time.Time
}

var _ storage.Store = (*Store)(nil)

const uploadPrefix = "_uploads/"

// sharedKeySASVersion is the service version of account-key SAS.
const sharedKeySASVersion = "2025-01-05"

// New connects to the account and creates the container if it is missing.
func New(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.Container == "" {
		cfg.Container = "ociless"
	}
	if cfg.BlockSize <= 0 {
		cfg.BlockSize = 4 << 20
	}
	if cfg.Parallel <= 0 {
		cfg.Parallel = 4
	}
	if cfg.Prefix != "" && !strings.HasSuffix(cfg.Prefix, "/") {
		cfg.Prefix += "/"
	}
	s := &Store{cfg: cfg}
	var err error
	switch {
	case cfg.ConnectionString != "":
		var account, key string
		account, key, err = parseConnectionString(cfg.ConnectionString)
		if err == nil {
			s.svc, err = service.NewClientFromConnectionString(cfg.ConnectionString, nil)
		}
		if err == nil && key != "" {
			s.key, err = service.NewSharedKeyCredential(account, key)
			s.shared = true
		}
	case cfg.Account == "":
		return nil, errors.New("azstore: set the storage account or a connection string")
	default:
		ep := cfg.Endpoint
		if ep == "" {
			ep = fmt.Sprintf("https://%s.blob.core.windows.net/", cfg.Account)
		}
		if cfg.Key != "" {
			if s.key, err = service.NewSharedKeyCredential(cfg.Account, cfg.Key); err == nil {
				s.svc, err = service.NewClientWithSharedKeyCredential(ep, s.key, nil)
				s.shared = true
			}
		} else {
			// Managed identity in Azure (AZURE_CLIENT_ID picks a
			// user-assigned one), environment credentials or az login.
			var cred azcore.TokenCredential
			if cred, err = azidentity.NewDefaultAzureCredential(nil); err == nil {
				s.svc, err = service.NewClient(ep, cred, nil)
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("azstore: %w", err)
	}
	s.endpoint = strings.TrimSuffix(s.svc.URL(), "/")
	s.ctr = s.svc.NewContainerClient(cfg.Container)
	if cfg.DeferInit {
		return s, nil
	}
	if err := s.Init(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// Init creates the container if it is missing (a read-only store only
// checks that it can reach it). Either way it fetches the first
// access token, so later requests don't wait for one.
func (s *Store) Init(ctx context.Context) error {
	if s.cfg.ReadOnly {
		if err := s.Ping(ctx); err != nil {
			return fmt.Errorf("azstore: container %s: %w", s.cfg.Container, err)
		}
		return nil
	}
	if _, err := s.ctr.Create(ctx, nil); err != nil &&
		!bloberror.HasCode(err, bloberror.ContainerAlreadyExists, bloberror.AuthorizationPermissionMismatch, bloberror.AuthorizationFailure) {
		return fmt.Errorf("azstore: create container %s: %w", s.cfg.Container, err)
	}
	return nil
}

// Warm fetches the user delegation key that signs redirect URLs, so the
// first blob pull doesn't wait for it. A no-op with an account key.
func (s *Store) Warm(ctx context.Context) error {
	if s.shared || s.key != nil {
		return nil
	}
	_, err := s.delegation(ctx, time.Now().Add(time.Hour))
	return err
}

// parseConnectionString reads AccountName and AccountKey.
func parseConnectionString(cs string) (account, key string, err error) {
	for _, part := range strings.Split(cs, ";") {
		k, v, _ := strings.Cut(part, "=")
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "accountname":
			account = v
		case "accountkey":
			key = v
		}
	}
	if key != "" && account == "" {
		return "", "", errors.New("azstore: connection string has AccountKey but no AccountName")
	}
	if key == "" {
		return "", "", errors.New("azstore: connection string needs AccountName and AccountKey (or use the account name and a managed identity)")
	}
	return account, key, nil
}

func (s *Store) name(key string) string { return s.cfg.Prefix + key }

func (s *Store) bb(key string) *blockblob.Client { return s.ctr.NewBlockBlobClient(s.name(key)) }

func isNotFound(err error) bool {
	if bloberror.HasCode(err, bloberror.BlobNotFound, bloberror.ContainerNotFound) {
		return true
	}
	var re *azcore.ResponseError
	return errors.As(err, &re) && re.StatusCode == http.StatusNotFound
}

func wrap(err error) error {
	if err == nil {
		return nil
	}
	if isNotFound(err) {
		return storage.ErrNotFound
	}
	var re *azcore.ResponseError
	if errors.As(err, &re) && (re.StatusCode == http.StatusPreconditionFailed || re.StatusCode == http.StatusConflict) {
		return storage.ErrConflict
	}
	return err
}

func toMeta(m map[string]string) map[string]*string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]*string, len(m))
	for k, v := range m {
		out[strings.ToLower(k)] = to.Ptr(v)
	}
	return out
}

func fromMeta(m map[string]*string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		if v != nil {
			out[strings.ToLower(k)] = *v
		}
	}
	return out
}

func headers(meta map[string]string) *blob.HTTPHeaders {
	ct := meta["contenttype"]
	if ct == "" {
		ct = "application/octet-stream"
	}
	return &blob.HTTPHeaders{BlobContentType: to.Ptr(ct)}
}

func (s *Store) Stat(ctx context.Context, key string) (storage.Info, error) {
	p, err := s.bb(key).GetProperties(ctx, nil)
	if err != nil {
		return storage.Info{}, wrap(err)
	}
	return storage.Info{Key: key, Size: deref(p.ContentLength), Modified: derefT(p.LastModified), Meta: fromMeta(p.Metadata)}, nil
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func derefT(p *time.Time) time.Time {
	if p == nil {
		return time.Time{}
	}
	return *p
}

func (s *Store) Open(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	rng := blob.HTTPRange{Offset: offset}
	if length >= 0 {
		if length == 0 {
			// A zero count means "to the end" to the service.
			if _, err := s.Stat(ctx, key); err != nil {
				return nil, err
			}
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		rng.Count = length
	}
	resp, err := s.bb(key).DownloadStream(ctx, &blob.DownloadStreamOptions{Range: rng})
	if err != nil {
		return nil, wrap(err)
	}
	return resp.NewRetryReader(ctx, &blob.RetryReaderOptions{MaxRetries: 3}), nil
}

func (s *Store) Put(ctx context.Context, key string, data []byte, meta map[string]string) error {
	_, err := s.bb(key).Upload(ctx, streaming.NopCloser(bytes.NewReader(data)), &blockblob.UploadOptions{
		Metadata:    toMeta(meta),
		HTTPHeaders: headers(meta),
	})
	return wrap(err)
}

// stage reads r in blocks and stages them on b, several at a time. Block IDs
// are random per call (all of one length), so concurrent writers never
// overwrite each other's blocks.
func (s *Store) stage(ctx context.Context, b *blockblob.Client, r io.Reader) ([]string, int64, error) {
	tag := make([]byte, 6)
	_, _ = rand.Read(tag)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		ids    []string
		total  int64
		wg     sync.WaitGroup
		errMu  sync.Mutex
		first  error
		slots  = make(chan struct{}, s.cfg.Parallel)
		setErr = func(err error) {
			errMu.Lock()
			if first == nil {
				first = err
				cancel()
			}
			errMu.Unlock()
		}
	)
	for i := 0; ; i++ {
		buf := make([]byte, s.cfg.BlockSize)
		n, rerr := io.ReadFull(r, buf)
		if n > 0 {
			id := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%s-%08d", hex.EncodeToString(tag), i)))
			ids = append(ids, id)
			total += int64(n)
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
			}
			if ctx.Err() != nil {
				break
			}
			wg.Add(1)
			go func(data []byte) {
				defer wg.Done()
				defer func() { <-slots }()
				if _, err := b.StageBlock(ctx, id, streaming.NopCloser(bytes.NewReader(data)), nil); err != nil {
					setErr(err)
				}
			}(buf[:n])
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			setErr(rerr)
			break
		}
	}
	wg.Wait()
	if first != nil {
		return nil, total, first
	}
	return ids, total, ctx.Err()
}

func (s *Store) PutVerified(ctx context.Context, key string, r io.Reader, meta map[string]string, verify func(n int64) error) (int64, error) {
	b := s.bb(key)
	ids, n, err := s.stage(ctx, b, r)
	if err != nil {
		return n, wrap(err)
	}
	if err := verify(n); err != nil {
		return n, err // staged blocks are discarded by the service after a week
	}
	_, err = b.CommitBlockList(ctx, ids, &blockblob.CommitBlockListOptions{Metadata: toMeta(meta), HTTPHeaders: headers(meta)})
	return n, wrap(err)
}

func (s *Store) Delete(ctx context.Context, key string) error {
	_, err := s.bb(key).Delete(ctx, nil)
	if err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

func (s *Store) list(ctx context.Context, prefix string, fn func(name string, size int64, mod time.Time, meta map[string]string) error) error {
	pager := s.ctr.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{
		Prefix:  to.Ptr(s.name(prefix)),
		Include: container.ListBlobsInclude{Metadata: true},
	})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return wrap(err)
		}
		for _, it := range page.Segment.BlobItems {
			if it.Name == nil || it.Properties == nil {
				continue
			}
			if err := fn(strings.TrimPrefix(*it.Name, s.cfg.Prefix), deref(it.Properties.ContentLength),
				derefT(it.Properties.LastModified), fromMeta(it.Metadata)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) List(ctx context.Context, prefix string, fn func(storage.Info) error) error {
	return s.list(ctx, prefix, func(name string, size int64, mod time.Time, meta map[string]string) error {
		if strings.HasPrefix(name, uploadPrefix) {
			return nil
		}
		return fn(storage.Info{Key: name, Size: size, Modified: mod, Meta: meta})
	})
}

func (s *Store) CreateUpload(ctx context.Context, id string, state map[string]string) error {
	_, err := s.bb(uploadPrefix+id).Upload(ctx, streaming.NopCloser(bytes.NewReader(nil)), &blockblob.UploadOptions{
		Metadata: toMeta(state),
	})
	return wrap(err)
}

func (s *Store) StatUpload(ctx context.Context, id string) (storage.Upload, error) {
	if id == "" || strings.Contains(id, "/") {
		return storage.Upload{}, storage.ErrNotFound
	}
	p, err := s.bb(uploadPrefix+id).GetProperties(ctx, nil)
	if err != nil {
		return storage.Upload{}, wrap(err)
	}
	return storage.Upload{ID: id, Size: deref(p.ContentLength), Modified: derefT(p.LastModified),
		State: fromMeta(p.Metadata), Version: string(*p.ETag)}, nil
}

func (s *Store) AppendUpload(ctx context.Context, u storage.Upload, r io.Reader, state func() map[string]string) (storage.Upload, error) {
	b := s.bb(uploadPrefix + u.ID)
	var committed []string
	if u.Size > 0 {
		bl, err := b.GetBlockList(ctx, blockblob.BlockListTypeCommitted, nil)
		if err != nil {
			return storage.Upload{}, wrap(err)
		}
		for _, blk := range bl.CommittedBlocks {
			committed = append(committed, *blk.Name)
		}
	}
	ids, n, err := s.stage(ctx, b, r)
	if err != nil {
		return storage.Upload{}, wrap(err)
	}
	etag := azcore.ETag(u.Version)
	resp, err := b.CommitBlockList(ctx, append(committed, ids...), &blockblob.CommitBlockListOptions{
		Metadata:         toMeta(state()),
		AccessConditions: &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfMatch: &etag}},
	})
	if err != nil {
		return storage.Upload{}, wrap(err)
	}
	return storage.Upload{ID: u.ID, Size: u.Size + n, Modified: derefT(resp.LastModified), State: state(), Version: string(*resp.ETag)}, nil
}

func (s *Store) OpenUpload(ctx context.Context, id string) (io.ReadCloser, error) {
	if id == "" || strings.Contains(id, "/") {
		return nil, storage.ErrNotFound
	}
	return s.Open(ctx, uploadPrefix+id, 0, -1)
}

func (s *Store) CommitUpload(ctx context.Context, id, key string, meta map[string]string) error {
	src := s.bb(uploadPrefix + id)
	// Server-side copy; the source is read through a short SAS so this works
	// with both account keys and Entra credentials.
	srcURL, err := s.signedURL(ctx, uploadPrefix+id, 30*time.Minute, false)
	if err != nil {
		return err
	}
	dst := s.bb(key)
	if _, err := dst.StartCopyFromURL(ctx, srcURL, &blob.StartCopyFromURLOptions{Metadata: toMeta(meta)}); err != nil {
		return wrap(err)
	}
	deadline := time.Now().Add(20 * time.Minute)
	for wait := 100 * time.Millisecond; ; wait = min(wait*2, 2*time.Second) {
		p, err := dst.GetProperties(ctx, nil)
		if err != nil {
			return wrap(err)
		}
		st := blob.CopyStatusTypeSuccess
		if p.CopyStatus != nil {
			st = *p.CopyStatus
		}
		if st == blob.CopyStatusTypeSuccess {
			break
		}
		if st != blob.CopyStatusTypePending {
			return fmt.Errorf("azstore: copy of upload %s %s", id, st)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("azstore: copy of upload %s timed out", id)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	// Copy Blob carries the source's content type; set ours.
	if _, err := dst.SetHTTPHeaders(ctx, *headers(meta), nil); err != nil {
		return wrap(err)
	}
	_, _ = src.Delete(ctx, nil)
	return nil
}

func (s *Store) DeleteUpload(ctx context.Context, id string) error {
	if id == "" || strings.Contains(id, "/") {
		return nil
	}
	return s.Delete(ctx, uploadPrefix+id)
}

func (s *Store) ListUploads(ctx context.Context, fn func(storage.Upload) error) error {
	return s.list(ctx, uploadPrefix, func(name string, size int64, mod time.Time, meta map[string]string) error {
		return fn(storage.Upload{ID: strings.TrimPrefix(name, uploadPrefix), Size: size, Modified: mod, State: meta})
	})
}

func (s *Store) SignedURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return s.signedURL(ctx, key, ttl, true)
}

func (s *Store) signedURL(ctx context.Context, key string, ttl time.Duration, public bool) (string, error) {
	now := time.Now().UTC()
	start, expiry := now.Add(-5*time.Minute), now.Add(ttl)
	b := s.bb(key)
	var u string
	if s.shared {
		// Pinned to a service version the shared-key string-to-sign below
		// matches and Azurite understands (the SDK default can be newer).
		qp, err := sas.BlobSignatureValues{
			Version:       sharedKeySASVersion,
			Protocol:      sas.ProtocolHTTPSandHTTP,
			StartTime:     start,
			ExpiryTime:    expiry,
			Permissions:   (&sas.BlobPermissions{Read: true}).String(),
			ContainerName: s.cfg.Container,
			BlobName:      s.name(key),
		}.SignWithSharedKey(s.key)
		if err != nil {
			return "", err
		}
		u = b.URL() + "?" + qp.Encode()
	} else {
		udc, err := s.delegation(ctx, expiry)
		if err != nil {
			return "", err
		}
		proto := sas.ProtocolHTTPS
		if strings.HasPrefix(s.endpoint, "http://") {
			proto = sas.ProtocolHTTPSandHTTP
		}
		qp, err := sas.BlobSignatureValues{
			Protocol:      proto,
			StartTime:     start,
			ExpiryTime:    expiry,
			Permissions:   (&sas.BlobPermissions{Read: true}).String(),
			ContainerName: s.cfg.Container,
			BlobName:      s.name(key),
		}.SignWithUserDelegation(udc)
		if err != nil {
			return "", err
		}
		u = b.URL() + "?" + qp.Encode()
	}
	if public && s.cfg.PublicEndpoint != "" {
		u = strings.TrimSuffix(s.cfg.PublicEndpoint, "/") + strings.TrimPrefix(u, s.endpoint)
	}
	return u, nil
}

// delegation returns a user delegation key valid past need, refreshing a
// cached one (valid for a day) when it gets close to expiring.
func (s *Store) delegation(ctx context.Context, need time.Time) (*service.UserDelegationCredential, error) {
	s.udcMu.Lock()
	defer s.udcMu.Unlock()
	if s.udc != nil && s.udcExp.After(need.Add(time.Hour)) {
		return s.udc, nil
	}
	now := time.Now().UTC()
	exp := now.Add(24 * time.Hour)
	udc, err := s.svc.GetUserDelegationCredential(ctx, service.KeyInfo{
		Start:  to.Ptr(now.Add(-5 * time.Minute).Format(sas.TimeFormat)),
		Expiry: to.Ptr(exp.Format(sas.TimeFormat)),
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("azstore: user delegation key (the identity needs a Storage Blob Data role): %w", err)
	}
	s.udc, s.udcExp = udc, exp
	return udc, nil
}

func (s *Store) Ping(ctx context.Context) error {
	_, err := s.ctr.GetProperties(ctx, nil)
	return wrap(err)
}
