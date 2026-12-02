package azureblob

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/internal/blobtest"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
)

func TestAzuriteObjectStorage(t *testing.T) {
	if os.Getenv("QUIVR_AZURITE") != "1" {
		t.Skip("set QUIVR_AZURITE=1 to run the Azurite contract")
	}
	store, client := startAzurite(t)
	if err := store.Bootstrap(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Run("contract", func(t *testing.T) { blobtest.Run(t, store, client, stagingPrefix) })
	t.Run("staged upload", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		key := "organization/uploads/staged"
		if _, _, err := store.PresignGet(ctx, key, 500*time.Millisecond); err == nil {
			t.Fatal("subsecond lifetime should be rejected")
		}
		data := bytes.Repeat([]byte("a verified upload"), 128<<10)
		digest := content.Hash(data)
		size := int64(len(data))
		url, headers, err := store.PresignPut(ctx, key, size, digest, "text/plain", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		status := blobtest.Request(t, ctx, client, http.MethodPut, url, headers, data, "", nil)
		if status != http.StatusCreated {
			t.Fatalf("staging PUT returned HTTP %d", status)
		}
		identity := content.Blob{Key: key, Size: size, SHA256: digest}
		if _, err := store.OpenVerified(ctx, identity); !errors.Is(err, content.ErrArtifactMissing) {
			t.Fatalf("unconfirmed bytes visible at the final key: %v", err)
		}
		for _, invalid := range []struct {
			size         int64
			digest, mime string
		}{{size - 1, digest, "text/plain"}, {size, digest, "image/png"}, {size, content.Hash([]byte("wrong bytes")), "text/plain"}} {
			if err := store.Verify(ctx, key, invalid.size, invalid.digest, invalid.mime); !errors.Is(err, uploads.ErrVerificationMismatch) {
				t.Fatalf("wrong staged length, type or digest verified: %v", err)
			}
		}
		if _, err := store.OpenVerified(ctx, identity); !errors.Is(err, content.ErrArtifactMissing) {
			t.Fatalf("failed verification published an object: %v", err)
		}
		for range 2 {
			if err := store.Verify(ctx, key, size, digest, "text/plain"); err != nil {
				t.Fatal(err)
			}
		}

		// Retry the retained SAS without the cooperative If-None-Match header.
		delete(headers, "If-None-Match")
		status = blobtest.Request(t, ctx, client, http.MethodPut, url, headers, []byte("replacement"), "", nil)
		if status/100 == 2 {
			t.Fatalf("create-only SAS replaced the staged object: HTTP %d", status)
		}
		signed, _, err := store.PresignGet(ctx, key, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		status = blobtest.Request(t, ctx, client, http.MethodGet, signed, nil, nil, "text/plain", data)
		if status != http.StatusOK {
			t.Fatalf("verified object returned HTTP %d", status)
		}
	})
}
