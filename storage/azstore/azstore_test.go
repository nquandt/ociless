package azstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/nquandt/ociless/storage"
	"github.com/nquandt/ociless/storage/storetest"
)

// These tests need Azurite (or a real account):
//
//	docker run -d -p 10000:10000 mcr.microsoft.com/azure-storage/azurite azurite-blob --blobHost 0.0.0.0 --skipApiVersionCheck --loose
//	OCILESS_TEST_AZURITE=http://localhost:10000/devstoreaccount1 go test ./storage/azstore/
const azuriteKey = "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw=="

func newTestStore(t *testing.T) *Store {
	ep := os.Getenv("OCILESS_TEST_AZURITE")
	if ep == "" {
		t.Skip("set OCILESS_TEST_AZURITE to the Azurite blob endpoint")
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	st, err := New(context.Background(), Config{
		Account: "devstoreaccount1", Key: azuriteKey, Endpoint: ep,
		Container: "test-" + hex.EncodeToString(b), BlockSize: 1024, Parallel: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = st.ctr.Delete(context.Background(), nil) })
	return st
}

func TestStore(t *testing.T) {
	st := newTestStore(t)
	storetest.Run(t, st)
}

func TestSignedURL(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	if err := st.Put(ctx, "blobs/sha256/abc", []byte("hello"), nil); err != nil {
		t.Fatal(err)
	}
	u, err := st.SignedURL(ctx, "blobs/sha256/abc", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(b) != "hello" {
		t.Fatalf("GET signed URL: %d %s\n%s", resp.StatusCode, b, u)
	}
}

var _ storage.Store = (*Store)(nil)
