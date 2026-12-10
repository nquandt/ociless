package fsstore

import (
	"testing"

	"github.com/nquandt/ociless/storage/storetest"
)

func TestStore(t *testing.T) {
	st, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	storetest.Run(t, st)
}
