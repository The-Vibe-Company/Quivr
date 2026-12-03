// Package blobtest exercises the owned storage contract against real services.
package blobtest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
)

type Store interface {
	content.Blobs
	content.ObjectStreamer
	uploads.Transfer
	PresignGet(context.Context, string, time.Duration) (string, time.Time, error)
	ReadRange(context.Context, string, int64, int64) (io.ReadCloser, error)
	Delete(context.Context, string) error
	ListPrefix(context.Context, string) ([]string, error)
}

func Run(t *testing.T, store Store, client *http.Client, stagingPrefix string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	org := "contract-" + time.Now().UTC().Format(time.RFC3339Nano)
	prefix := content.Hash([]byte(org)) + "/"
	data := []byte("one immutable object")
	blob, err := store.Put(ctx, org, data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Delete(context.Background(), blob.Key); err != nil {
			t.Error(err)
		}
	})
	if blob.Key != prefix+"sha256/"+content.Hash(data) || blob.Size != int64(len(data)) || blob.SHA256 != content.Hash(data) {
		t.Fatalf("unexpected object identity: %+v", blob)
	}
	replay, err := store.Put(ctx, org, data)
	if err != nil || replay != blob {
		t.Fatalf("duplicate PUT changed identity: %v", err)
	}
	read, err := store.Read(ctx, blob)
	if err != nil || !bytes.Equal(read, data) {
		t.Fatalf("GET did not return the full body: %v", err)
	}
	stream, err := store.OpenVerified(ctx, blob)
	assertBody(t, stream, err, data)
	stream, err = store.ReadRange(ctx, blob.Key, 4, 9)
	assertBody(t, stream, err, data[4:13])
	corrupt := blob
	corrupt.SHA256 = content.Hash([]byte("different"))
	if _, err := store.Read(ctx, corrupt); !errors.Is(err, content.ErrArtifactCorrupt) {
		t.Fatalf("wrong SHA-256 should report corruption, got %v", err)
	}
	keys, err := store.ListPrefix(ctx, prefix)
	if err != nil || !slices.Equal(keys, []string{blob.Key}) {
		t.Fatalf("prefix listing = %v, %v", keys, err)
	}

	keys, err = store.ListPrefix(ctx, prefix+"nonmatching/")
	if err != nil || len(keys) != 0 {
		t.Fatalf("nonmatching prefix listed %v: %v", keys, err)
	}

	t.Run("signed transfer", func(t *testing.T) {
		key := prefix + "uploads/bytes + percent%"
		t.Cleanup(func() {
			cleanupKeys := []string{key}
			if stagingPrefix != "" {
				cleanupKeys = append(cleanupKeys, stagingPrefix+key)
			}
			for _, key := range cleanupKeys {
				if err := store.Delete(context.Background(), key); err != nil {
					t.Error(err)
				}
			}
		})
		mediaType := "text/plain"
		url, headers, err := store.PresignPut(ctx, key, blob.Size, blob.SHA256, mediaType, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		status := Request(t, ctx, client, http.MethodPut, url, headers, data, "", nil)
		if status/100 != 2 {
			t.Fatalf("signed PUT returned HTTP %d", status)
		}
		if err := store.Verify(ctx, key, blob.Size, blob.SHA256, mediaType); err != nil {
			t.Fatal(err)
		}
		if err := store.Verify(ctx, key, blob.Size, corrupt.SHA256, mediaType); !errors.Is(err, uploads.ErrVerificationMismatch) {
			t.Fatalf("wrong upload SHA-256 should fail verification, got %v", err)
		}
		signed, expires, err := store.PresignGet(ctx, key, time.Minute)
		if err != nil || !expires.After(time.Now()) {
			t.Fatalf("GET grant failed: %v", err)
		}
		if code := Request(t, ctx, client, http.MethodGet, signed, nil, nil, mediaType, data); code != http.StatusOK {
			t.Fatalf("signed GET returned HTTP %d", code)
		}
	})

	if stagingPrefix != "" {
		t.Run("oversized staged upload is removed before it can publish", func(t *testing.T) {
			key := prefix + "uploads/oversized"
			stagedKey := stagingPrefix + key
			oversized := bytes.Repeat(data, 2)
			digest := content.Hash(oversized)
			url, headers, err := store.PresignPut(ctx, key, blob.Size, digest, "text/plain", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := store.Delete(context.Background(), stagedKey); err != nil {
					t.Error(err)
				}
			})
			if code := Request(t, ctx, client, http.MethodPut, url, headers, oversized, "", nil); code/100 != 2 {
				t.Fatalf("oversized staging PUT returned HTTP %d", code)
			}
			if err := store.Verify(ctx, key, blob.Size, digest, "text/plain"); !errors.Is(err, uploads.ErrVerificationMismatch) {
				t.Fatalf("oversized body should fail verification, got %v", err)
			}

			// Observe asynchronous cleanup while the test fixture still owns
			// staging. Cleanup registered above only runs after this assertion.
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				keys, err := store.ListPrefix(ctx, stagedKey)
				if err != nil {
					t.Fatalf("listing staging before cleanup: %v", err)
				}
				if !slices.Contains(keys, stagedKey) {
					break
				}
				select {
				case <-ticker.C:
				case <-ctx.Done():
					t.Fatal("staging still exists after size-mismatch verification")
				}
			}
			body, err := store.OpenVerified(ctx, content.Blob{Key: key, Size: int64(len(oversized)), SHA256: digest})
			if body != nil {
				body.Close()
			}
			if !errors.Is(err, content.ErrArtifactMissing) {
				t.Fatalf("size mismatch published a destination: %v", err)
			}
		})
	}

	if err := store.Delete(ctx, blob.Key); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, blob.Key); err != nil {
		t.Fatalf("retrying DELETE should succeed: %v", err)
	}
	if _, err := store.Read(ctx, blob); !errors.Is(err, content.ErrArtifactMissing) {
		t.Fatalf("deleted object should be missing, got %v", err)
	}
	if stream, err := store.ReadRange(ctx, blob.Key, 1, 1); !errors.Is(err, content.ErrArtifactMissing) {
		if stream != nil {
			stream.Close()
		}
		t.Fatalf("deleted range should be missing, got %v", err)
	}
}

func assertBody(t *testing.T, body io.ReadCloser, err error, want []byte) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("read %d bytes (SHA-256 %s), want %d bytes (SHA-256 %s): %v", len(got), content.Hash(got), len(want), content.Hash(want), err)
	}
}

// Request uses the capability like a client. It redacts URLs from errors.
func Request(t *testing.T, ctx context.Context, client *http.Client, method, url string, headers map[string]string, data []byte, mediaType string, want []byte) int {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(data))
	if err != nil {
		t.Fatalf("invalid signed %s URL", method)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("signed %s request failed", method)
	}
	if want != nil && resp.StatusCode/100 == 2 {
		if got := resp.Header.Get("Content-Type"); got != mediaType {
			resp.Body.Close()
			t.Fatalf("content type = %q, want %q", got, mediaType)
		}
		assertBody(t, resp.Body, nil, want)
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	return resp.StatusCode
}
