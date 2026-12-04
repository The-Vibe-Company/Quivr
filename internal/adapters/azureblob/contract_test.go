package azureblob

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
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
	if _, _, err := store.PresignGet(t.Context(), "organization/uploads/invalid", 500*time.Millisecond); err == nil {
		t.Fatal("subsecond lifetime should be rejected")
	}
	for _, tc := range []struct {
		name     string
		bodySize int
		copy     bool
	}{
		{name: "single-PUT", bodySize: 64 << 10},
		{name: "server-side-copy", bodySize: (2 << 20) + 1, copy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			key := "organization/uploads/" + tc.name
			data := bytes.Repeat([]byte("v"), tc.bodySize)
			checksum := md5.Sum(data)
			deleted := make(chan int, 1)
			var beforeCopy func()
			verifier, err := newStore(Config{Endpoint: store.service.URL(), Container: store.name}, emulatorCredential{}, testRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPut && req.URL.Path == "/objects/"+key {
					length := req.Header.Get("Content-Length")
					if length == "" {
						length = strconv.FormatInt(req.ContentLength, 10)
					}
					if !tc.copy {
						if length != strconv.Itoa(tc.bodySize) || headerValue(req.Header, "Content-MD5") != base64.StdEncoding.EncodeToString(checksum[:]) {
							t.Error("verified upload must use one checksum-validated PUT")
						}
					} else {
						if length != "0" || headerValue(req.Header, "x-ms-copy-source") == "" {
							t.Error("verified upload must use a copy without an upload body")
						}
						if beforeCopy != nil {
							beforeCopy()
							beforeCopy = nil
						}
					}
				}
				resp, err := client.Transport.RoundTrip(req)
				if req.Method == http.MethodDelete && err == nil {
					deleted <- resp.StatusCode
				}
				return resp, err
			}))
			if err != nil {
				t.Fatal(err)
			}
			awaitDelete := func() {
				t.Helper()
				select {
				case status := <-deleted:
					if status != http.StatusAccepted {
						t.Fatalf("staging DELETE returned HTTP %d", status)
					}
				case <-ctx.Done():
					t.Fatal("staging cleanup did not finish")
				}
			}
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
			if present, err := store.HasUpload(ctx, key); err != nil || present {
				t.Fatalf("new upload presence = %t, %v", present, err)
			}
			stage(data)
			if present, err := store.HasUpload(ctx, key); err != nil || !present {
				t.Fatalf("staged upload presence = %t, %v", present, err)
			}
			// The retained SAS cannot overwrite a staged object even without the
			// cooperative If-None-Match header.
			delete(headers, "If-None-Match")
			if status := put([]byte("replacement")); status/100 == 2 {
				t.Fatalf("create-only SAS replaced the staged object: HTTP %d", status)
			}
			if err := verifier.Verify(ctx, key, size, digest, "image/png"); !errors.Is(err, uploads.ErrVerificationMismatch) {
				t.Fatalf("wrong staged content type verified: %v", err)
			}
			awaitDelete()
			stage(data)
			if err := verifier.Verify(ctx, key, size, content.Hash([]byte("wrong bytes")), "text/plain"); !errors.Is(err, uploads.ErrVerificationMismatch) {
				t.Fatalf("wrong staged checksum verified: %v", err)
			}
			awaitDelete()
			identity := content.Blob{Key: key, Size: size, SHA256: digest}
			if _, err := store.OpenVerified(ctx, identity); !errors.Is(err, content.ErrArtifactMissing) {
				t.Fatalf("failed verification published an object: %v", err)
			}
			if tc.copy {
				stage(data)
				beforeCopy = func() {
					if err := store.Delete(ctx, stagingPrefix+key); err != nil {
						t.Fatal(err)
					}
					stage(bytes.Repeat([]byte("x"), tc.bodySize))
				}
				if err := verifier.Verify(ctx, key, size, digest, "text/plain"); err == nil || errors.Is(err, uploads.ErrVerificationMismatch) {
					t.Fatalf("a replaced copy source must leave verification retryable, got %v", err)
				}
				if body, err := store.OpenVerified(ctx, identity); !errors.Is(err, content.ErrArtifactMissing) {
					if body != nil {
						body.Close()
					}
					t.Fatalf("a replaced copy source published an object: %v", err)
				}
				if err := store.Delete(ctx, stagingPrefix+key); err != nil {
					t.Fatal(err)
				}
			}
			stage(data)
			if err := verifier.Verify(ctx, key, size, digest, "text/plain"); err != nil {
				t.Fatal(err)
			}
			awaitDelete()
			if present, err := store.HasUpload(ctx, key); err != nil || !present {
				t.Fatalf("promoted upload presence after staging cleanup = %t, %v", present, err)
			}
			if err := verifier.Verify(ctx, key, size, digest, "text/plain"); err != nil {
				t.Fatalf("confirmation replay failed after cleanup: %v", err)
			}

			// After cleanup, the SAS can create another staging blob until it
			// expires. Its replacement body cannot change the verified object.
			stage([]byte("replacement"))
			if err := verifier.Verify(ctx, key, size, digest, "text/plain"); err != nil {
				t.Fatalf("confirmation replay failed after staging was recreated: %v", err)
			}
			awaitDelete()
			signed, _, err := store.PresignGet(ctx, key, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			status := blobtest.Request(t, ctx, client, http.MethodGet, signed, nil, nil, "text/plain", data)
			if status != http.StatusOK {
				t.Fatalf("verified object returned HTTP %d", status)
			}
		})
	}
	t.Run("direct attachment", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		data := []byte("<record/>")
		digest := content.Hash(data)
		checksum := md5.Sum(data)
		var calls []string
		loseChecksum := false
		writer, err := newStore(Config{Endpoint: store.service.URL(), Container: store.name}, emulatorCredential{}, testRoundTripper(func(req *http.Request) (*http.Response, error) {
			calls = append(calls, req.Method)
			if req.Method == http.MethodPut && (req.Header.Get("If-None-Match") != "*" ||
				headerValue(req.Header, "Content-MD5") != base64.StdEncoding.EncodeToString(checksum[:])) {
				t.Error("direct attachment PUT must be create-only with transactional MD5")
			}
			response, err := client.Transport.RoundTrip(req)
			if err == nil && req.Method == http.MethodPut && loseChecksum {
				response.Header.Del("Content-Md5")
			}
			return response, err
		}))
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name      string
			ambiguous bool
			wantCalls string
		}{
			{name: "acknowledged", wantCalls: "PUT"},
			{name: "no-checksum-acknowledgment", ambiguous: true, wantCalls: "PUT GET"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				calls = nil
				loseChecksum = tc.ambiguous
				b := content.VerifiedBlob{MediaType: "application/xml", Blob: content.Blob{
					Key: "organization/attachments/" + tc.name, Size: int64(len(data)), SHA256: digest,
				}}
				if err := writer.PutVerifiedAttachment(ctx, b, data); err != nil {
					t.Fatal(err)
				}
				if got := strings.Join(calls, " "); got != tc.wantCalls {
					t.Fatalf("storage operations %q, want %q", got, tc.wantCalls)
				}

				// An existing immutable object still needs full verification,
				// even if it has the expected size and media type.
				original := b.Blob.SHA256
				b.Blob.SHA256 = content.Hash([]byte("<alterx/>"))
				if err := writer.PutVerifiedAttachment(ctx, b, data); !errors.Is(err, content.ErrArtifactCorrupt) {
					t.Fatalf("existing object with a different SHA-256: %v", err)
				}
				b.Blob.SHA256 = original
				signed, _, err := store.PresignGet(ctx, b.Blob.Key, time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				if status := blobtest.Request(t, ctx, client, http.MethodGet, signed, nil, nil, b.MediaType, data); status != http.StatusOK {
					t.Fatalf("direct object returned HTTP %d", status)
				}
			})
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
		started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
		racing, err := newStore(Config{Endpoint: store.service.URL(), Container: store.name}, emulatorCredential{}, testRoundTripper(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodDelete {
				close(started)
				select {
				case <-release:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
				defer close(finished)
			}
			return client.Transport.RoundTrip(req)
		}))
		if err != nil {
			t.Fatal(err)
		}
		verified := make(chan error, 1)
		go func() { verified <- racing.Verify(ctx, key, int64(len(data)), digest, "text/plain") }()
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("cleanup never started")
		}
		select {
		case err := <-verified:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("verification waited for the staging DELETE")
		}
		if err := store.Delete(ctx, stagingKey); err != nil {
			t.Fatal(err)
		}
		stage(replacement)
		close(release)
		select {
		case <-finished:
		case <-ctx.Done():
			t.Fatal("conditional cleanup did not finish")
		}
		body, err := store.OpenVerified(ctx, content.Blob{Key: stagingKey, Size: int64(len(replacement)), SHA256: content.Hash(replacement)})
		if err != nil {
			t.Fatalf("newer staging generation disappeared: %v", err)
		}
		defer body.Close()
		if _, err := io.Copy(io.Discard, body); err != nil {
			t.Fatal(err)
		}
	})
}

type testRoundTripper func(*http.Request) (*http.Response, error)

func headerValue(headers http.Header, name string) string {
	for key, values := range headers {
		if strings.EqualFold(key, name) && len(values) == 1 {
			return values[0]
		}
	}
	return ""
}

func (f testRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
