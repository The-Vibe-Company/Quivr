package azureblob

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/url"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/sas"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/service"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
)

// The signed upload targets a staging key outside the engine's object keyspace.
// The client never receives write permission for the verified object.
const stagingPrefix = "upload-staging/"

func (s *Store) PresignPut(ctx context.Context, key string, size int64, digest, mediaType string, ttl time.Duration) (string, map[string]string, error) {
	if key == "" || size < 1 || size > uploads.MaxUploadBytes || mediaType == "" {
		return "", nil, errors.New("invalid transfer expectation")
	}
	if sum, err := hex.DecodeString(digest); err != nil || len(sum) != 32 {
		return "", nil, errors.New("invalid transfer checksum")
	}
	signed, _, err := s.sign(ctx, stagingPrefix+key, ttl, sas.BlobPermissions{Create: true})
	if err != nil {
		return "", nil, err
	}
	return signed, map[string]string{
		"Content-Type":   mediaType,
		"If-None-Match":  "*",
		"X-Ms-Blob-Type": "BlockBlob",
	}, nil
}

func (s *Store) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, time.Time, error) {
	return s.sign(ctx, key, ttl, sas.BlobPermissions{Read: true})
}

func (s *Store) sign(ctx context.Context, key string, ttl time.Duration, permissions sas.BlobPermissions) (string, time.Time, error) {
	if key == "" || ttl < time.Second || ttl > 24*time.Hour {
		return "", time.Time{}, errors.New("invalid signed reference request")
	}
	expires := time.Now().UTC().Add(ttl).Truncate(time.Second)
	credential, err := s.signingCredential(ctx, expires)
	if err != nil {
		return "", time.Time{}, err
	}
	if !time.Now().Before(expires) {
		return "", time.Time{}, errors.New("signed reference expired during creation")
	}
	query, err := (sas.BlobSignatureValues{
		Protocol: sas.ProtocolHTTPS, ExpiryTime: expires, Permissions: permissions.String(),
		ContainerName: s.name, BlobName: key,
	}).SignWithUserDelegation(credential)
	if err != nil {
		return "", time.Time{}, errors.New("Azure Blob signed reference unavailable")
	}
	target, err := url.Parse(s.container.NewBlobClient(key).URL())
	if err != nil {
		return "", time.Time{}, errors.New("invalid Azure Blob signed reference")
	}
	target.RawQuery = query.Encode()
	return target.String(), expires, nil
}

func (s *Store) signingCredential(ctx context.Context, expires time.Time) (*service.UserDelegationCredential, error) {
	s.delegationMu.Lock()
	defer s.delegationMu.Unlock()
	const skew = 5 * time.Minute
	if s.delegation != nil && s.keyExpiry.After(expires.Add(skew)) {
		return s.delegation, nil
	}
	now := time.Now().UTC()
	keyExpiry := now.Add(time.Hour)
	if later := expires.Add(2 * skew); later.After(keyExpiry) {
		keyExpiry = later
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	s.recordCall(telemetry.OpDelegationKey)
	credential, err := s.service.GetUserDelegationCredential(ctx, service.KeyInfo{
		Start: ptr(now.Add(-skew).Format(sas.TimeFormat)), Expiry: ptr(keyExpiry.Format(sas.TimeFormat)),
	}, nil)
	if err != nil {
		return nil, errors.New("Azure Blob user delegation key unavailable")
	}
	s.delegation, s.keyExpiry = credential, keyExpiry
	return credential, nil
}

// Verify validates the staged type, length and SHA-256 before publishing
// an immutable object. Terminal outcomes remove staging on a best-effort basis.
func (s *Store) Verify(ctx context.Context, key string, size int64, digest, mediaType string) (err error) {
	if key == "" || size < 1 || size > uploads.MaxUploadBytes || mediaType == "" {
		return errors.New("invalid transfer expectation")
	}
	staged := content.Blob{Key: stagingPrefix + key, Size: size, SHA256: digest}
	etag, promoteErr := s.promote(ctx, staged, key, mediaType)
	defer func() {
		if etag == nil || (err != nil && !errors.Is(err, uploads.ErrVerificationMismatch)) {
			return
		}
		cleanup := context.WithoutCancel(ctx)
		if deleteErr := s.delete(cleanup, staged.Key, &blob.DeleteOptions{
			DeleteSnapshots:  ptr(blob.DeleteSnapshotsOptionTypeInclude),
			AccessConditions: &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfMatch: etag}},
		}); deleteErr != nil {
			slog.WarnContext(cleanup, "could not delete Azure Blob upload staging", "event", "quivr.azureblob.staging_cleanup_failed", "error", deleteErr)
		}
	}()

	if promoteErr == nil {
		return nil
	}
	// Cleanup after a previous confirmation, a concurrent verifier, or a
	// lost commit response can leave only the verified object. Prove its bytes
	// before reporting success, even if a retained grant recreated staging.
	storedErr := s.verifyStored(ctx, content.Blob{Key: key, Size: size, SHA256: digest}, mediaType)
	switch {
	case storedErr == nil:
		return nil
	case errors.Is(storedErr, content.ErrArtifactCorrupt),
		errors.Is(storedErr, content.ErrArtifactMissing) && errors.Is(promoteErr, content.ErrArtifactCorrupt):
		return uploads.ErrVerificationMismatch
	default:
		return errors.New("verified Azure Blob unavailable")
	}
}

func (s *Store) promote(ctx context.Context, staged content.Blob, key, mediaType string) (*azcore.ETag, error) {
	source, etag, err := s.openVerified(ctx, staged, mediaType)
	if err != nil {
		return etag, err
	}
	defer source.Close()

	// UploadStream commits only after the verified reader reaches EOF. The
	// read and write overlap and both use bounded memory.
	writeCtx, cancel := context.WithTimeout(ctx, transferTimeout(2*staged.Size))
	defer cancel()
	s.recordCall(telemetry.OpPutObject)
	_, err = s.container.NewBlockBlobClient(key).UploadStream(writeCtx, source, &blockblob.UploadStreamOptions{
		HTTPHeaders:      &blob.HTTPHeaders{BlobContentType: &mediaType},
		Metadata:         map[string]*string{"sha256": &staged.SHA256},
		AccessConditions: createOnly(),
	})
	return etag, err
}
