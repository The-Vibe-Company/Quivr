package azureblob

import (
	"bytes"
	"context"
	"errors"
	"io"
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
		put := func(data []byte) int {
			return blobtest.Request(t, ctx, client, http.MethodPut, url, headers, data, "", nil)
		}
		stage := func(data []byte) {
			t.Helper()
			if status := put(data); status != http.StatusCreated {
				t.Fatalf("staging PUT returned HTTP %d", status)
			}
		}
		stage(data)
		// The retained SAS cannot overwrite a staged object even without the
		// cooperative If-None-Match header.
		delete(headers, "If-None-Match")
		if status := put([]byte("replacement")); status/100 == 2 {
			t.Fatalf("create-only SAS replaced the staged object: HTTP %d", status)
		}
		if err := store.Verify(ctx, key, size, digest, "image/png"); !errors.Is(err, uploads.ErrVerificationMismatch) {
			t.Fatalf("wrong staged content type verified: %v", err)
		}
		stage(data)
		if err := store.Verify(ctx, key, size, content.Hash([]byte("wrong bytes")), "text/plain"); !errors.Is(err, uploads.ErrVerificationMismatch) {
			t.Fatalf("wrong staged checksum verified: %v", err)
		}
		identity := content.Blob{Key: key, Size: size, SHA256: digest}
		if _, err := store.OpenVerified(ctx, identity); !errors.Is(err, content.ErrArtifactMissing) {
			t.Fatalf("failed verification published an object: %v", err)
		}
		stage(data)
		if err := store.Verify(ctx, key, size, digest, "text/plain"); err != nil {
			t.Fatal(err)
		}
		if err := store.Verify(ctx, key, size, digest, "text/plain"); err != nil {
			t.Fatalf("confirmation replay failed after cleanup: %v", err)
		}

		// After cleanup, the SAS can create another staging blob until it
		// expires. Its replacement body cannot change the verified object.
		stage([]byte("replacement"))
		if err := store.Verify(ctx, key, size, digest, "text/plain"); err != nil {
			t.Fatalf("confirmation replay failed after staging was recreated: %v", err)
		}
		signed, _, err := store.PresignGet(ctx, key, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		status := blobtest.Request(t, ctx, client, http.MethodGet, signed, nil, nil, "text/plain", data)
		if status != http.StatusOK {
			t.Fatalf("verified object returned HTTP %d", status)
		}
	})
	t.Run("cleanup preserves a newer staging generation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		key := "organization/uploads/concurrent"
		data := []byte("original upload")
		replacement := []byte("new staged upload")
		digest := content.Hash(data)
		url, headers, err := store.PresignPut(ctx, key, int64(len(data)), digest, "text/plain", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		stage := func(data []byte) {
			t.Helper()
			if status := blobtest.Request(t, ctx, client, http.MethodPut, url, headers, data, "", nil); status != http.StatusCreated {
				t.Fatalf("staging PUT returned HTTP %d", status)
			}
		}
		stage(data)
		stagingKey := stagingPrefix + key
		var replaced bool
		racing, err := newStore(Config{Endpoint: store.service.URL(), Container: store.name}, emulatorCredential{}, testRoundTripper(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodDelete && !replaced {
				replaced = true
				if err := store.Delete(ctx, stagingKey); err != nil {
					return nil, err
				}
				stage(replacement)
			}
			return client.Transport.RoundTrip(req)
		}))
		if err != nil {
			t.Fatal(err)
		}
		if err := racing.Verify(ctx, key, int64(len(data)), digest, "text/plain"); err != nil {
			t.Fatal(err)
		}
		body, err := store.OpenVerified(ctx, content.Blob{Key: stagingKey, Size: int64(len(replacement)), SHA256: content.Hash(replacement)})
		if err != nil {
			t.Fatalf("newer staging generation disappeared: %v", err)
		}
		defer body.Close()
		if !replaced {
			t.Fatal("the verification cleanup never attempted deletion")
		}
		if _, err := io.Copy(io.Discard, body); err != nil {
			t.Fatal(err)
		}
	})
}

type testRoundTripper func(*http.Request) (*http.Response, error)

func (f testRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
